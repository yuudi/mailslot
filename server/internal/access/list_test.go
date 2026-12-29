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

func TestListMailboxesIndexedAndInFlightRevocation(t *testing.T) {
	x := setup(t)
	if _, err := x.s.db.Exec("INSERT INTO mailboxes(id,address,provider,scope,start_utc) VALUES('box2','two@example.org','imap','inbox',10)"); err != nil {
		t.Fatal(err)
	}
	b2, err := model.Lookup(x.s.db, "box2")
	if err != nil {
		t.Fatal(err)
	}
	x.api("PUT", "/api/rule-sets/default", RuleSet{
		Name: "Default", All: true,
		Global: RuleGroup{
			Rules: []Rule{
				{Enabled: true, Mode: "and", Conditions: []Condition{{Field: "subject", Op: "exact", Value: "no-box"}}, Action: Action{Kind: "partial"}},
				{Enabled: true, Mode: "and", Conditions: []Condition{{Field: "subject", Op: "exact", Value: "denied"}}, Action: deny},
			},
			Default: Action{Kind: "allow"},
		},
	})
	x.put(model.Message{RemoteID: "m1", Subject: "ok", ReceivedAt: 20})
	x.put(model.Message{RemoteID: "m2", Subject: "no-box", ReceivedAt: 30})
	x.put(model.Message{RemoteID: "m3", Subject: "denied", ReceivedAt: 40})
	if err := model.Publish(x.s.db, b2, model.Message{RemoteID: "b2-in", Subject: "ok", Folders: []string{"Inbox"}, ReceivedAt: 25}); err != nil {
		t.Fatal(err)
	}
	// Out-of-scope message inserted directly to verify indexBatch + list_mailboxes honor mailbox scope.
	if _, err := x.s.db.Exec(`INSERT INTO messages(id,mailbox_id,remote_id,received_at,data) VALUES('oos','box2','oos',50,'{"id":"oos","mailbox_id":"box2","remote_id":"oos","subject":"ok","folders":["Archive"],"received_at":50}')`); err != nil {
		t.Fatal(err)
	}

	assertResult := func(stage string) {
		t.Helper()
		boxes := x.call("list_mailboxes", object{})["mailboxes"].([]any)
		if len(boxes) != 2 {
			t.Fatalf("%s: expected 2 boxes, got %v", stage, boxes)
		}
		first, second := boxes[0].(object), boxes[1].(object)
		if first["id"] != "box2" || first["visible_count"] != float64(1) || first["latest_received_at"] != date(25) {
			t.Fatalf("%s: first=%v", stage, first)
		}
		if second["id"] != "box" || second["visible_count"] != float64(1) || second["latest_received_at"] != date(20) {
			t.Fatalf("%s: second=%v", stage, second)
		}
	}

	// Unindexed
	assertResult("unindexed")

	// Partially indexed (index everything, then mark one message dirty)
	if n, err := indexBatch(t.Context(), x.s.db); err != nil || n != 5 {
		t.Fatalf("indexBatch = %d, %v", n, err)
	}
	assertResult("fully-indexed")

	if _, err := x.s.db.Exec("UPDATE visibility SET action=NULL,mailbox_visible=NULL WHERE message_id IN (SELECT id FROM messages WHERE remote_id='m1')"); err != nil {
		t.Fatal(err)
	}
	assertResult("partially-indexed")

	// Changing mailbox scope invalidates cached mailbox_visible immediately.
	if _, err := x.s.db.Exec("UPDATE mailboxes SET scope='all' WHERE id='box2'"); err != nil {
		t.Fatal(err)
	}
	boxes := x.call("list_mailboxes", object{})["mailboxes"].([]any)
	if boxes[0].(object)["id"] != "box2" || boxes[0].(object)["visible_count"] != float64(2) || boxes[0].(object)["latest_received_at"] != date(50) {
		t.Fatalf("after scope widening: %v", boxes)
	}

	// In-flight revocation must reject stale list_mailboxes snapshots without O(N) p.reads.
	for _, mutation := range []string{
		"UPDATE mailboxes SET status='archived' WHERE id='box'",
		"UPDATE mailboxes SET scope='inbox' WHERE id='box'",
		"UPDATE mailboxes SET start_utc=999 WHERE id='box'",
		"DELETE FROM messages WHERE remote_id='m1'",
		"UPDATE messages SET data=json_set(data,'$.subject','edited') WHERE remote_id='m1'",
		"UPDATE rule_sets SET version=version+1 WHERE id='default'",
		"UPDATE tokens SET revoked=1",
	} {
		t.Run(mutation, func(t *testing.T) {
			fx := setup(t)
			fx.set(Action{Kind: "allow"})
			fx.put(model.Message{RemoteID: "m1", Subject: "ok", ReceivedAt: 10})
			if _, err := indexBatch(t.Context(), fx.s.db); err != nil {
				t.Fatal(err)
			}
			p, err := fx.s.authenticate(t.Context(), fx.token)
			if err != nil {
				t.Fatal(err)
			}
			p.reads = map[string]string{}
			p.snapshot = &snapshotGuard{}
			if _, err := fx.s.boxes(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			if len(p.reads) != 0 || !p.snapshot.active {
				t.Fatalf("expected O(1) snapshot guard, got reads=%d active=%v", len(p.reads), p.snapshot.active)
			}
			if !fx.s.valid(t.Context(), p) {
				t.Fatal("snapshot should be valid before mutation")
			}
			if _, err := fx.s.db.Exec(mutation); err != nil {
				t.Fatal(err)
			}
			if fx.s.valid(t.Context(), p) {
				t.Fatal("stale list_mailboxes response survived mutation")
			}
		})
	}
}
