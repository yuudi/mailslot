package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

const graphDeltaPageSize = "100"

type graphFolder struct {
	ID, DisplayName  string
	ChildFolderCount int
}

func (p *cloud) graphFolders(ctx context.Context) ([]string, error) {
	exclude := map[string]bool{}
	var inbox string
	for _, name := range []string{"inbox", "junkemail", "drafts", "deleteditems"} {
		var f graphFolder
		if e := p.get(ctx, graph+"mailFolders/"+name+"?$select=id", &f); e != nil {
			return nil, e
		}
		if f.ID == "" {
			return nil, errScan
		}
		if name == "inbox" {
			inbox = f.ID
			if p.box.Scope == "inbox" {
				p.names[inbox] = "Inbox"
				return []string{inbox}, nil
			}
		} else {
			exclude[f.ID] = true
		}
	}
	paths := []string{graph + "mailFolders?$top=100"}
	var folders []string
	for len(paths) > 0 {
		path := paths[0]
		paths = paths[1:]
		var page struct {
			Value []graphFolder
			Next  string `json:"@odata.nextLink"`
		}
		if e := p.get(ctx, path, &page); e != nil {
			return nil, e
		}
		if page.Next != "" {
			paths = append(paths, page.Next)
		}
		for _, f := range page.Value {
			if exclude[f.ID] {
				continue
			}
			if f.ID == inbox {
				f.DisplayName = "Inbox"
			} else if strings.EqualFold(f.DisplayName, "Inbox") {
				f.DisplayName = "Custom/Inbox"
			}
			p.names[f.ID] = f.DisplayName
			folders = append(folders, f.ID)
			if f.ChildFolderCount > 0 {
				paths = append(paths, graph+"mailFolders/"+url.PathEscape(f.ID)+"/childFolders?$top=100")
			}
		}
	}
	if !slices.Contains(folders, inbox) {
		return nil, errScan
	}
	return folders, nil
}

type address struct{ EmailAddress struct{ Address string } }
type graphMessage struct {
	ID                                 string
	Removed                            json.RawMessage `json:"@removed"`
	Subject, ParentFolderId, ChangeKey string
	IsDraft                            bool
	ReceivedDateTime, SentDateTime     time.Time
	From                               address
	ToRecipients, CcRecipients         []address
	Categories                         []string
	Body                               struct{ ContentType, Content string }
}

func (p *cloud) graphRead(ctx context.Context, st *scan, id string) error {
	var g graphMessage
	if e := p.get(ctx, graph+"messages/"+url.PathEscape(id)+"?$select=id,parentFolderId,subject,from,toRecipients,ccRecipients,categories,receivedDateTime,sentDateTime,body,isDraft,changeKey", &g); e != nil {
		if errors.Is(e, statusError(404)) {
			delete(st.seen, id)
			return nil
		}
		return e
	}
	if g.ID != id || g.ReceivedDateTime.IsZero() || g.ParentFolderId == "" {
		return errScan
	}
	folder, found := p.names[g.ParentFolderId]
	if !found || g.IsDraft {
		delete(st.seen, id)
		return nil
	}
	m := model.Message{RemoteID: g.ID, Subject: g.Subject, ReceivedAt: g.ReceivedDateTime.Unix(), From: g.From.EmailAddress.Address, Folders: []string{folder}, Labels: g.Categories}
	if !g.SentDateTime.IsZero() {
		m.SentAt = g.SentDateTime.Unix()
	}
	if m.From == "" {
		m.ParseError = true
	}
	for _, a := range g.ToRecipients {
		m.To = append(m.To, a.EmailAddress.Address)
	}
	for _, a := range g.CcRecipients {
		m.CC = append(m.CC, a.EmailAddress.Address)
	}
	if strings.EqualFold(g.Body.ContentType, "html") {
		appendBody(&m, "text/html", g.Body.Content)
	} else {
		appendBody(&m, "text/plain", g.Body.Content)
	}
	// hasAttachments omits inline parts. Always ask for metadata, never contentBytes.
	for path := graph + "messages/" + url.PathEscape(g.ID) + "/attachments?$select=id,name,size,contentType"; path != ""; {
		var page struct {
			Next  string `json:"@odata.nextLink"`
			Value []struct {
				ID, Name, ContentType string
				Size                  int64
				Type                  string `json:"@odata.type"`
			}
		}
		if e := p.get(ctx, path, &page); e != nil {
			return e
		}
		for _, a := range page.Value {
			m.Attachments = append(m.Attachments, model.Attachment{RemoteID: a.ID, Name: a.Name, Type: a.ContentType, Size: a.Size, Reference: strings.HasSuffix(a.Type, "referenceAttachment")})
		}
		path = page.Next
	}
	return st.emit(m)
}

type folderCheckpoint struct{ Link, Name string }

func (p *cloud) graphSync(ctx context.Context, st *scan, folders []string) (string, error) {
	st.progressLog.enter("list_deltas")
	pages := 0
	prior := map[string]folderCheckpoint{}
	json.Unmarshal([]byte(st.checkpoint), &prior)
	next := map[string]folderCheckpoint{}
	type update struct {
		id, folder, changeKey string
		received              time.Time
		repeated              bool
	}
	updates := map[string]update{}
	removed := map[string]bool{}
	for _, f := range folders {
		path := prior[f].Link
		if prior[f].Name != p.names[f] {
			path = ""
		}
		if path == "" {
			// A date filter would cap Graph's delta results at 5,000 messages.
			path = graph + "mailFolders/" + url.PathEscape(f) + "/messages/delta?$select=id,receivedDateTime,isDraft,changeKey&$top=" + graphDeltaPageSize
		}
		for {
			var page struct {
				Value []graphMessage
				Next  string `json:"@odata.nextLink"`
				Delta string `json:"@odata.deltaLink"`
			}
			if e := p.get(ctx, path, &page); e != nil {
				if (errors.Is(e, statusError(410)) || errors.Is(e, statusError(404))) && st.checkpoint != "" {
					st.checkpoint = ""
					return p.graphSync(ctx, st, folders)
				}
				return "", e
			}
			pages++
			st.progressLog.report("delta_pages", pages)
			for _, g := range page.Value {
				if g.ID == "" {
					return "", errScan
				}
				if len(g.Removed) == 0 && g.ReceivedDateTime.IsZero() {
					return "", errScan
				}
				if len(g.Removed) != 0 || g.IsDraft || st.box.StartUTC != 0 && g.ReceivedDateTime.Unix() < st.box.StartUTC {
					removed[g.ID] = true
					continue
				}
				// Delta pages are unordered. Keep a live candidate even when
				// another page reports the same ID as removed.
				_, repeated := updates[g.ID]
				updates[g.ID] = update{g.ID, f, g.ChangeKey, g.ReceivedDateTime, repeated}
			}
			if page.Next == "" {
				if page.Delta == "" {
					return "", errScan
				}
				next[f] = folderCheckpoint{page.Delta, p.names[f]}
				break
			}
			path = page.Next
		}
	}
	// A removed/renamed folder invalidates the old membership snapshot.
	if len(prior) > 0 {
		for f, old := range prior {
			if next[f].Name != old.Name || next[f].Link == "" {
				st.checkpoint = ""
				return p.graphSync(ctx, st, folders)
			}
		}
		for id := range st.known {
			if !removed[id] {
				st.seen[id] = true
			}
		}
	}
	queue := make([]update, 0, len(updates))
	for _, u := range updates {
		queue = append(queue, u)
	}
	slices.SortFunc(queue, func(a, b update) int { return b.received.Compare(a.received) })
	st.progressLog.enter("fetch_messages", "delta_pages", pages, "messages_queued", len(queue))
	for i, u := range queue {
		st.progressLog.report("messages_processed", i)
		// A repeated ID has no single reliable delta revision for resuming.
		var revision string
		if !removed[u.id] && !u.repeated && u.changeKey != "" {
			revision = encode([]string{u.folder, p.names[u.folder], u.changeKey})
		}
		if revision != "" && st.resume[u.id] == revision {
			st.seen[u.id] = true
			continue
		}
		if e := p.graphRead(ctx, st, u.id); e != nil {
			return "", e
		}
		if st.progress != nil && revision != "" && st.seen[u.id] {
			if e := st.progress(u.id, revision, ""); e != nil {
				return "", e
			}
		}
	}
	return encode(next), nil
}
