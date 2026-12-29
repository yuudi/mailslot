package access

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// Cursor handles are random, scoped to one token and its current assignment.
// Only hashes of visible content survive an incremental call. List cursors hold
// the original query so a continuation can omit all filters.
func (s *Service) save(ctx context.Context, p principal, kind string, v any) (string, error) {
	data, e := json.Marshal(v)
	if e != nil {
		return "", e
	}
	if _, e = s.db.ExecContext(ctx, "DELETE FROM cursors WHERE ts<=unixepoch()-5184000"); e != nil {
		return "", e
	}
	id := model.ID()
	_, e = s.db.ExecContext(ctx, "INSERT INTO cursors VALUES(?,?,?,?,unixepoch(),?)", id, p.id, p.epoch, kind, data)
	return id, e
}
func (s *Service) load(ctx context.Context, p principal, kind, id string, v any) error {
	var data []byte
	e := s.db.QueryRowContext(ctx, "SELECT data FROM cursors WHERE id=? AND token=? AND epoch=? AND kind=? AND ts>unixepoch()-5184000", id, p.id, p.epoch, kind).Scan(&data)
	if e != nil || json.Unmarshal(data, v) != nil {
		return expired
	}
	return nil
}

type position struct {
	Query    listing
	Received int64
	ID       string
}

func (s *Service) list(ctx context.Context, p principal, q listing, kind string) (object, error) {
	var pos position
	if q.Cursor != "" {
		if e := s.load(ctx, p, kind, q.Cursor, &pos); e != nil {
			return nil, e
		}
		q.Cursor = ""
		onlyPage := listing{}
		if kind == "list" {
			if q.Limit != 0 {
				pos.Query.Limit = q.Limit
			}
			q.Limit = pos.Query.Limit
			onlyPage.Limit = q.Limit
		}
		if q != onlyPage {
			if e := q.validate(kind); e != nil {
				return nil, e
			}
			a, _ := json.Marshal(q)
			b, _ := json.Marshal(pos.Query)
			if string(a) != string(b) {
				return nil, expired
			}
		}
		q = pos.Query
	}
	if e := q.validate(kind); e != nil {
		return nil, e
	}
	if q.MailboxID != "" {
		// Explicit mailbox searches require a disclosed identity even when
		// the rule set includes the entire account for time-only access.
		visible := false
		if p.ruleSet.includes(q.MailboxID) {
			e := s.scan(ctx, &p, messageFilter{mailboxID: q.MailboxID}, func(m model.Message, b model.Mailbox, gen string) bool {
				visible = active(m, b) && p.ruleSet.decide(m, b, nil).shows("mailbox")
				return !visible
			})
			if e != nil {
				return nil, e
			}
		}
		if !visible {
			return object{"emails": []object{}, "has_more": false, "mailboxes": []object{}}, nil
		}
	}
	if e := s.refresh(ctx, p, q.MailboxID); e != nil {
		return nil, e
	}
	list := []object{}
	statuses := []object{}
	seen := map[string]bool{}
	more := false
	next := position{Query: q}
	pos.Query = q
	filter := messageFilter{query: q.Query, mailboxID: q.MailboxID, page: &pos}
	e := s.scan(ctx, &p, filter, func(m model.Message, b model.Mailbox, gen string) bool {
		if !active(m, b) {
			return true
		}
		a := p.ruleSet.decide(m, b, nil)
		if !q.matches(m, b, a) {
			return true
		}
		p.reads[m.ID] = gen
		if len(list) == q.Limit {
			more = true
			return false
		}
		list = append(list, a.project(m, b, *q.Snippet))
		if !seen[b.ID] && a.shows("mailbox") {
			statuses = append(statuses, status(b))
			seen[b.ID] = true
		}
		next.ID = m.ID
		next.Received = m.ReceivedAt
		return true
	})
	if e != nil {
		return nil, e
	}
	out := object{"emails": list, "has_more": more, "mailboxes": statuses}
	if more {
		out["next_cursor"], e = s.save(ctx, p, kind, next)
	}
	return out, e
}

func fingerprint(v object, m model.Message, a Action) string {
	h := sha256.New()
	json.NewEncoder(h).Encode(v)
	if a.Kind == "allow" {
		json.NewEncoder(h).Encode([]string{m.Text, m.HTML})
	}
	return hex.EncodeToString(h.Sum(nil))
}

type Changes struct {
	Page
	Since        *string `json:"since,omitempty" jsonschema:"Start at this inclusive received time (RFC3339 or YYYY-MM-DD in UTC). Use 1970-01-01 for all mail."`
	InitialLimit *int    `json:"initial_limit,omitempty" jsonschema:"Select the newest N visible messages across all snapshot pages. Use 0 to skip existing mail."`
}

func (q *Changes) validate() (int64, error) {
	if err := q.Page.validate(); err != nil {
		return 0, err
	}
	if q.Cursor != "" {
		if q.Since != nil || q.InitialLimit != nil {
			return 0, invalid
		}
		return 0, nil
	}
	if q.InitialLimit != nil {
		if *q.InitialLimit < 0 || q.Since != nil {
			return 0, invalid
		}
		return 0, nil
	}
	if q.Since == nil {
		return 0, invalid
	}
	return receivedBound(*q.Since, true)
}

func (s *Service) changes(ctx context.Context, p principal, q Changes) (object, error) {
	since, e := q.validate()
	if e != nil {
		return nil, e
	}
	state, e := s.resume(ctx, p, q.Cursor)
	if e != nil {
		return nil, e
	}
	if e := s.refresh(ctx, p, ""); e != nil {
		return nil, e
	}
	initial := q.Cursor == ""
	if initial {
		state.Since = since
		if q.InitialLimit != nil {
			var seq int64
			if e := s.db.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM message_arrivals").Scan(&seq); e != nil {
				return nil, e
			}
			state.AfterSeq = &seq
		}
	}
	snapshot := initial || state.pending > 0

	seen := map[string]bool{}
	updates := []object{}
	removed := []string{}
	more := false
	visit := func(m model.Message, b model.Mailbox, gen string) bool {
		old, exists := state.members[m.ID]
		if !active(m, b) || snapshot && !initial && (!exists || old != "") {
			return true
		}
		a := p.ruleSet.decide(m, b, nil)
		if a.Kind == "deny" {
			return true
		}
		seen[m.ID] = true
		keepScanning := q.InitialLimit == nil || len(seen) < *q.InitialLimit
		if snapshot && len(updates) == q.Limit {
			more = true
			if initial {
				state.updates[m.ID] = ""
			}
			return keepScanning
		}
		v := a.project(m, b, 200)
		fp := fingerprint(v, m, a)
		if old == fp {
			return true
		}
		if len(updates) == q.Limit {
			more = true
			return true
		}
		p.reads[m.ID] = gen
		updates = append(updates, v)
		state.updates[m.ID] = fp
		return keepScanning
	}
	if q.InitialLimit == nil || *q.InitialLimit > 0 {
		if e := s.scan(ctx, &p, messageFilter{changes: &state.revision}, visit); e != nil {
			return nil, e
		}
	}
	if snapshot && !initial {
		for id, fp := range state.members {
			if fp == "" && !seen[id] {
				state.removed = append(state.removed, id)
			}
		}
	}
	if !snapshot {
		for id := range state.members {
			if !seen[id] {
				removed = append(removed, id)
			}
		}
		sort.Strings(removed)
		n := q.Limit - len(updates)
		if len(removed) > n {
			removed = removed[:n]
			more = true
		}
		state.removed = removed
	}
	if !more {
		state.Started = time.Now().Unix()
	}
	id, e := s.advance(ctx, p, state)
	if e != nil {
		return nil, e
	}
	return object{"snapshot": snapshot, "upserts": updates, "removed": removed, "has_more": more, "next_cursor": id}, nil
}
