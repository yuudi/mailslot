package mail

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

func TestDecodeGmailAttachment(t *testing.T) {
	for _, tc := range []struct {
		json string
		want string
	}{
		{`{"size": 2, "data" : "-_8"}`, "\xfb\xff"},
		{`{"data":"-_8=", "size":2}`, "\xfb\xff"},
		{`{"data":"Z\u0067=="}`, "f"},
		{`{"data":"Zm9vYg=="}`, "foob"},
		{`{"data":""}`, ""},
		{`{"data":null}`, ""},
		{`{"size":0}`, ""},
	} {
		var out strings.Builder
		if err := decodeGmailAttachment(&out, iotest.OneByteReader(strings.NewReader(tc.json))); err != nil || out.String() != tc.want {
			t.Errorf("%s decoded to %q, %v", tc.json, out.String(), err)
		}
	}
	for _, malformed := range []string{
		`{"data":"AAAA`,
		`{"data":"AAAA"`,
		`{"data":"AAAA"} null`,
		`{"data":"AAAA="}`,
		`{"data":"AA=A"}`,
		`{"data":3}`,
		`{"data":"AAAA","data":"BBBB"}`,
		`{"data":"AAAA","data":null}`,
		`{"data":"AAAA",}`,
		`{}`,
		`{"size":5}`,
		`{"size":0,"data":"AAAA"}`,
		`{"data":"AAAA","size":5}`,
		`[{"data":"AAAA"}]`,
	} {
		if err := decodeGmailAttachment(io.Discard, strings.NewReader(malformed)); err == nil {
			t.Errorf("accepted malformed attachment %q", malformed)
		}
	}
}

func TestGmailAttachmentAcrossBuffers(t *testing.T) {
	for _, n := range []int{3072, 3073, 3074, 1 << 20} {
		data := strings.Repeat("z", n)
		for _, encoding := range []*base64.Encoding{base64.URLEncoding, base64.RawURLEncoding} {
			input := `{"data":"` + encoding.EncodeToString([]byte(data)) + `"}`
			var output strings.Builder
			if err := decodeGmailAttachment(&output, strings.NewReader(input)); err != nil || output.String() != data {
				t.Fatalf("decoded %d of %d bytes: %v", output.Len(), n, err)
			}
		}
	}
}

func TestGmailAttachmentLimitStopsReadingResponse(t *testing.T) {
	encoded := &gmailRepeatingData{}
	input := io.MultiReader(strings.NewReader(`{"data":"`), encoded)
	out := &bounded{w: io.Discard, remaining: 16}
	if err := decodeGmailAttachment(out, input); !errors.Is(err, model.ErrAttachmentUnavailable) {
		t.Fatalf("large attachment returned %v", err)
	}
	if encoded.bytesRead > 8192 {
		t.Fatalf("limit consumed %d bytes from the upstream attachment", encoded.bytesRead)
	}
}

type gmailRepeatingData struct{ bytesRead int }

func (r *gmailRepeatingData) Read(p []byte) (int, error) {
	if r.bytesRead >= 16<<10 {
		return 0, io.ErrUnexpectedEOF
	}
	for i := range p {
		p[i] = 'A'
	}
	r.bytesRead += len(p)
	return len(p), nil
}

func TestGmailAttachmentDownload(t *testing.T) {
	p := cloud{
		box:   model.Mailbox{Provider: "gmail"},
		token: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test"}),
		client: &http.Client{Transport: transport(func(r *http.Request) (string, int) {
			switch r.URL.Path {
			case "/gmail/v1/users/me/messages/message/attachments/part":
				if r.URL.Query().Get("fields") != "data,size" {
					t.Errorf("external attachment requested fields %q", r.URL.Query().Get("fields"))
				}
				return `{"data":"Wg","size":1}`, http.StatusOK
			case "/gmail/v1/users/me/messages/message":
				if r.URL.Query().Get("format") != "full" || !strings.Contains(r.URL.Query().Get("fields"), "parts") {
					t.Errorf("inline attachment query %q", r.URL.RawQuery)
				}
				return `{"payload":{"parts":[{"partId":"0","body":{"data":"` + strings.Repeat("A", 10<<10) +
					`"}},{"partId":"1","body":{"data":"Wg=="}}]}}`, http.StatusOK
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
				return "", http.StatusNotFound
			}
		})},
	}
	for _, key := range []string{"part", "inline:1"} {
		var out strings.Builder
		w := &bounded{w: &out, remaining: 1}
		if err := p.Download(t.Context(), "message", key, w); err != nil || out.String() != "Z" {
			t.Errorf("download of %q returned %q, %v", key, out.String(), err)
		}
	}
}

func TestGmailInlineResponseLimit(t *testing.T) {
	body := io.NopCloser(strings.NewReader(`{"payload":{"partId":"0","body":{"data":"` +
		strings.Repeat("A", 4096) + `"}}}`))
	if err := decodeGmailInline(io.Discard, body, "0", 1024); !errors.Is(err, model.ErrAttachmentUnavailable) {
		t.Fatalf("oversized inline response returned %v", err)
	}
}
