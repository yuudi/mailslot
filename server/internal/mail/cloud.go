package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/net/html"
	"golang.org/x/oauth2"
)

const userInfo = "https://openidconnect.googleapis.com/v1/userinfo"
const gmail = "https://gmail.googleapis.com/gmail/v1/users/me/"
const graph = "https://graph.microsoft.com/v1.0/me/"

// Bound decoded message bodies and provider JSON responses during sync to
// prevent OOM from oversized emails. Oversized bodies mark ParseError so
// content-based access rules fail closed.
var (
	maxBodyBytes         int64 = 10 << 20
	maxRawBodyBytes      int64 = 32 << 20
	maxCloudResponseSize int64 = 96 << 20
)

type cloud struct {
	box     model.Mailbox
	client  *http.Client
	token   oauth2.TokenSource
	names   map[string]string
	profile string
}
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("provider returned HTTP %d", e) }
func (p *cloud) Close() error       { return nil }

func (p *cloud) get(ctx context.Context, path string, result any) error {
	return p.getResponse(ctx, path, func(resp *http.Response) error {
		if w, ok := result.(io.Writer); ok {
			_, err := io.Copy(w, resp.Body)
			return err
		}
		if resp.ContentLength > maxCloudResponseSize {
			return errScan
		}
		body := http.MaxBytesReader(nil, resp.Body, maxCloudResponseSize)
		if err := json.NewDecoder(body).Decode(result); err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				return errScan
			}
			return err
		}
		return nil
	})
}

// Validate pagination URLs before attaching a bearer credential.
func (p *cloud) getResponse(ctx context.Context, path string, read func(*http.Response) error) error {
	if p.box.Provider == "gmail" && path != userInfo && !strings.HasPrefix(path, gmail) || p.box.Provider == "graph" && !strings.HasPrefix(path, "https://graph.microsoft.com/v1.0/") {
		return errScan
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if e != nil {
		return e
	}
	tok, e := p.token.Token()
	if e != nil {
		return e
	}
	tok.SetAuthHeader(req)
	if p.box.Provider == "graph" {
		prefer := `IdType="ImmutableId", outlook.allow-unsafe-html`
		if strings.HasSuffix(req.URL.Path, "/messages/delta") {
			prefer += ", odata.maxpagesize=" + graphDeltaPageSize
		}
		req.Header.Set("Prefer", prefer)
	}
	resp, e := p.client.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return statusError(resp.StatusCode)
	}
	return read(resp)
}
func (p *cloud) Test(ctx context.Context) (string, error) {
	var identity, address string
	if p.box.Provider == "gmail" {
		var v struct{ EmailAddress, HistoryID string }
		if e := p.get(ctx, gmail+"profile", &v); e != nil {
			return "", e
		}
		p.profile = v.HistoryID
		address = v.EmailAddress
		var info struct{ Sub string }
		if e := p.get(ctx, userInfo, &info); e != nil {
			return "", e
		}
		identity = info.Sub
	} else {
		var v struct{ ID, Mail, UserPrincipalName string }
		if e := p.get(ctx, graph+"?$select=id,mail,userPrincipalName", &v); e != nil {
			return "", e
		}
		identity = v.ID
		address = v.Mail
		if address == "" {
			address = v.UserPrincipalName
		}
	}
	if address == "" || identity == "" {
		return "", errScan
	}
	if !strings.EqualFold(address, p.box.Address) {
		return "", errors.Join(errPending, oauthAccountDiffers)
	}
	return identity, nil
}
func (p *cloud) Folders(ctx context.Context) ([]string, error) {
	p.names = map[string]string{}
	if p.box.Provider == "graph" {
		return p.graphFolders(ctx)
	}
	// System labels use their reserved IDs as names when Gmail omits them
	// from the catalog. An absent custom label has no display name.
	for _, id := range []string{
		"INBOX", "SPAM", "TRASH", "UNREAD", "STARRED", "IMPORTANT", "SENT", "DRAFT", "CHAT",
		"CATEGORY_PERSONAL", "CATEGORY_SOCIAL", "CATEGORY_PROMOTIONS", "CATEGORY_UPDATES", "CATEGORY_FORUMS",
	} {
		p.names[id] = id
	}
	var list struct{ Labels []struct{ ID, Name string } }
	if e := p.get(ctx, gmail+"labels", &list); e != nil {
		return nil, e
	}
	// An incomplete catalog must not remove labels from every local message.
	if len(list.Labels) == 0 {
		return nil, errScan
	}
	var folders []string
	for _, l := range list.Labels {
		if l.ID == "" || l.Name == "" {
			return nil, errScan
		}
		p.names[l.ID] = l.Name
		folders = append(folders, l.ID)
	}
	return folders, nil
}
func (p *cloud) Sync(ctx context.Context, st *scan) (string, error) {
	st.progressLog.enter("list_folders")
	folders, e := p.Folders(ctx)
	if e != nil {
		return "", e
	}
	if p.box.Provider == "gmail" {
		return p.gmailSync(ctx, st)
	}
	return p.graphSync(ctx, st, folders)
}
func (p *cloud) Download(ctx context.Context, id, key string, w io.Writer) error {
	if p.box.Provider == "graph" {
		return p.get(ctx, graph+"messages/"+url.PathEscape(id)+"/attachments/"+url.PathEscape(key)+"/$value", w)
	}
	path := gmail + "messages/" + url.PathEscape(id)
	if strings.HasPrefix(key, "inline:") {
		return p.downloadGmailInline(ctx, path, strings.TrimPrefix(key, "inline:"), w)
	}
	return p.getResponse(ctx, path+"/attachments/"+url.PathEscape(key)+"?fields="+url.QueryEscape("data,size"), func(resp *http.Response) error {
		return decodeGmailAttachment(w, resp.Body)
	})
}
func remainingBodyBudget(m *model.Message) int64 {
	used := int64(len(m.Text) + len(m.HTML))
	if used >= maxBodyBytes {
		return 0
	}
	return maxBodyBytes - used
}

func appendBody(m *model.Message, kind, data string) {
	if int64(len(data)) > remainingBodyBudget(m) {
		m.ParseError = true
		return
	}
	if kind == "text/html" {
		if m.HTML != "" {
			m.HTML += "\n"
		}
		m.HTML += data
	} else {
		if m.Text != "" {
			m.Text += "\n"
		}
		m.Text += data
	}
}
func normalize(m *model.Message) {
	if m.HTML != "" && m.Text == "" {
		doc, e := html.Parse(strings.NewReader(m.HTML))
		if e != nil {
			m.ParseError = true
			return
		}
		m.Text = model.HTMLText(doc)
	}
	m.Text = strings.ReplaceAll(m.Text, "\r\n", "\n")
}
