package access

import (
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestSearchUnicodeCase(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	x.put(model.Message{RemoteID: "dotted-i", Subject: "İstanbul"})
	x.put(model.Message{RemoteID: "plain-i", Subject: "Istanbul"})
	for _, query := range []string{"is", "ist", "IST", "İST"} {
		t.Run(query, func(t *testing.T) {
			emails := x.call("search_emails", object{"query": query})["emails"].([]any)
			if len(emails) != 2 {
				t.Fatalf("search for %q returned %v", query, emails)
			}
		})
	}
}
