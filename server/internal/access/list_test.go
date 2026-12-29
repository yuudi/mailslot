package access

import (
	"slices"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestListWindowAndCursor(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	var ids []string
	for i, stamp := range []int64{0, 1, 1, 2, 3, 86400} {
		m := x.put(model.Message{RemoteID: string(rune('a' + i)), ReceivedAt: stamp, Subject: "sample"})
		ids = append(ids, m.ID)
	}
	slices.Sort(ids[1:3])
	check := func(page object, more bool, want ...string) {
		t.Helper()
		items := page["emails"].([]any)
		if len(items) != len(want) || page["has_more"] != more || (page["next_cursor"] != nil) != more {
			t.Fatalf("want %v, more=%v, got %v", want, more, page)
		}
		for i, item := range items {
			if item.(object)["id"] != want[i] {
				t.Fatal(want, page)
			}
		}
	}
	first := x.call("list_emails", object{"since": "1970-01-01T01:00:00.001+01:00", "before": "1970-01-02", "order": "asc", "limit": 1})
	check(first, true, ids[1])
	next := x.call("list_emails", object{"cursor": first["next_cursor"], "limit": 2})
	check(next, true, ids[2], ids[3])
	check(x.call("list_emails", object{"cursor": next["next_cursor"]}), false, ids[4])
	x.fail("list_emails", object{"cursor": first["next_cursor"], "limit": 101}, "invalid_request")
	x.fail("list_emails", object{"cursor": first["next_cursor"], "order": "desc"}, "cursor_expired")
	x.fail("list_emails", object{"order": "random"}, "invalid_request")
	x.fail("list_emails", object{"since": "2026-02-29"}, "invalid_request")
	x.fail("search_emails", object{"cursor": first["next_cursor"]}, "cursor_expired")
	check(x.call("list_emails", object{"since": "1970-01-01", "before": "1970-01-01T00:00:01.001Z"}), false, ids[2], ids[1], ids[0])
	check(x.call("search_emails", object{"query": "sample", "since": date(1), "before": date(2)}), false, ids[2], ids[1])
}

func TestSearchSchemaAndFilters(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	x.put(model.Message{RemoteID: "filtered", ReceivedAt: 123, Subject: "invoice", From: "sender@example.org", To: []string{"to@example.org"}, CC: []string{"cc@example.org"}, Folders: []string{"Inbox"}, Labels: []string{"Finance"}, Attachments: []model.Attachment{{Name: "invoice.pdf", RemoteID: "file"}}})
	args := object{"query": "invoice", "from": "sender@example.org", "from_domain": "example.org", "to": "to@example.org", "cc": "cc@example.org", "folder": "inbox", "label": "finance", "has_attachment": true, "mailbox_id": x.b.ID, "since": date(123), "before": date(124), "snippet_length": 0, "limit": 1}
	if page := x.call("search_emails", args); len(page["emails"].([]any)) != 1 {
		t.Fatal(page)
	}
	for _, item := range x.rpc("tools/list", object{}, 200)["tools"].([]any) {
		tool := item.(object)
		if tool["name"] != "search_emails" {
			continue
		}
		props := tool["inputSchema"].(object)["properties"].(object)
		if len(props) != len(args)+1 || props["cursor"] == nil {
			t.Fatal(props)
		}
		for name := range args {
			if props[name] == nil {
				t.Fatal(name, props)
			}
		}
		return
	}
	t.Fatal("missing search tool")
}

func TestMailboxAggregatesOnlyDisclosedMessages(t *testing.T) {
	x := setup(t)
	x.api("PUT", "/api/rule-sets/default", RuleSet{Name: "Default", All: true, Global: RuleGroup{
		Rules: []Rule{
			{Enabled: true, Mode: "and", Conditions: []Condition{{Field: "subject", Op: "exact", Value: "anonymous"}}, Action: Action{Kind: "partial"}},
			{Enabled: true, Mode: "and", Conditions: []Condition{{Field: "subject", Op: "exact", Value: "hidden"}}, Action: deny},
		}, Default: Action{Kind: "partial", Fields: []string{"mailbox"}},
	}})
	for i, sub := range []string{"first", "second", "anonymous", "hidden"} {
		x.put(model.Message{RemoteID: sub, Subject: sub, ReceivedAt: int64(i + 1)})
	}
	boxes := x.call("list_mailboxes", object{})["mailboxes"].([]any)
	if len(boxes) != 1 || boxes[0].(object)["visible_count"] != float64(2) || boxes[0].(object)["latest_received_at"] != date(2) {
		t.Fatal(boxes)
	}
	x.set(Action{Kind: "partial"})
	if boxes := x.call("list_mailboxes", object{})["mailboxes"].([]any); len(boxes) != 0 {
		t.Fatal(boxes)
	}
}
