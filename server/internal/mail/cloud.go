package mail

import (
	"context"
	"encoding/base64"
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

// Validate pagination URLs before attaching a bearer credential.
func (p *cloud) get(ctx context.Context, path string, result any) error {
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
	if w, ok := result.(io.Writer); ok {
		_, e = io.Copy(w, resp.Body)
		return e
	}
	return json.NewDecoder(resp.Body).Decode(result)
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
	var list struct{ Labels []struct{ ID, Name string } }
	if e := p.get(ctx, gmail+"labels", &list); e != nil {
		return nil, e
	}
	var folders []string
	for _, l := range list.Labels {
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
	var payload struct{ Data string }
	if strings.HasPrefix(key, "inline:") {
		var msg gmailMessage
		if e := p.get(ctx, gmail+"messages/"+url.PathEscape(id), &msg); e != nil {
			return e
		}
		part := msg.Payload.find(strings.TrimPrefix(key, "inline:"))
		if part == nil {
			return errScan
		}
		payload.Data = part.Body.Data
	} else if e := p.get(ctx, gmail+"messages/"+url.PathEscape(id)+"/attachments/"+url.PathEscape(key), &payload); e != nil {
		return e
	}
	_, e := io.Copy(w, base64.NewDecoder(base64.RawURLEncoding, strings.NewReader(strings.TrimRight(payload.Data, "="))))
	return e
}
func appendBody(m *model.Message, kind, data string) {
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
	m.Raw = m.Text
	if m.HTML != "" && m.Text == "" {
		m.Raw = m.HTML
		doc, e := html.Parse(strings.NewReader(m.HTML))
		if e != nil {
			m.ParseError = true
			return
		}
		var out strings.Builder
		var walk func(*html.Node)
		walk = func(n *html.Node) {
			if n.Type == html.TextNode {
				out.WriteString(n.Data)
				return
			}
			if n.Type == html.ElementNode {
				switch n.Data {
				case "script", "style", "head":
					return
				case "br", "div", "p", "li", "blockquote", "tr", "td":
					out.WriteByte('\n')
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
		walk(doc)
		m.Text = strings.TrimSpace(out.String())
	}
	m.Text = strings.ReplaceAll(m.Text, "\r\n", "\n")
}
