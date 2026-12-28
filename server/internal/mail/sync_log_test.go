package mail

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestInitialSyncDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	p := syncProgress{logger: slog.New(slog.NewJSONHandler(&logs, nil)), initial: true, started: time.Now()}
	p.enter("list_deltas")
	p.updated = time.Now().Add(-time.Minute)
	p.report("delta_pages", 4)
	p.finish(&url.Error{Op: "Get", URL: "https://graph.microsoft.com/v1.0/me/?secret=private-query", Err: statusError(403)})
	p.finish(&oauth2.RetrieveError{Response: &http.Response{StatusCode: 400}, Body: []byte("private-response")})
	p.finish(nil)

	want := []string{`"phase":"list_deltas"`, `"delta_pages":4`, `"reason":"provider_http"`, `"http_status":403`, `"reason":"oauth_token"`, `"http_status":400`, "mailbox initial sync completed"}
	for _, marker := range want {
		if !strings.Contains(logs.String(), marker) {
			t.Errorf("missing log field %q", marker)
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("sync logs included sensitive error details")
	}
}
