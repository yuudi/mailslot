package access

import (
	"net/http"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestChangesFinishesCurrentRoundBeforeNewArrivals(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	a := x.put(model.Message{RemoteID: "a", ReceivedAt: 1})
	b := x.put(model.Message{RemoteID: "b", ReceivedAt: 2})
	start := x.call("get_email_changes", object{"since": "1970-01-01"})["next_cursor"]

	a.Subject = "first edit"
	x.put(a)
	a.Subject = "final edit"
	x.put(a)
	b.Subject = "second message"
	x.put(b)

	first := x.call("get_email_changes", object{"cursor": start, "limit": 1})
	firstUpserts := first["upserts"].([]any)
	if len(firstUpserts) != 1 {
		t.Fatal(first)
	}
	firstID := firstUpserts[0].(object)["id"].(string)
	assertChangesPage(t, first, false, true, firstID)

	newMail := x.put(model.Message{RemoteID: "arrived mid-round", ReceivedAt: 3})
	want := map[string]string{a.ID: a.Subject, b.ID: b.Subject}
	if firstUpserts[0].(object)["subject"] != want[firstID] {
		t.Fatal(first)
	}
	delete(want, firstID)

	for range 2 {
		page := x.call("get_email_changes", object{"cursor": first["next_cursor"], "limit": 1})
		for id, subject := range want {
			assertChangesPage(t, page, false, false, id)
			if page["upserts"].([]any)[0].(object)["subject"] != subject {
				t.Fatal(page)
			}
		}
		next := x.call("get_email_changes", object{"cursor": page["next_cursor"]})
		assertChangesPage(t, next, false, false, newMail.ID)
		assertChangesPage(t, x.call("get_email_changes", object{"cursor": next["next_cursor"]}), false, false)
	}
}

func TestChangesSnapshotSkipsUnseenRemovalsAndDefersNewVisibility(t *testing.T) {
	x := setup(t)
	x.api("PUT", "/api/rule-sets/default", RuleSet{Name: "Default", All: true, Global: RuleGroup{
		Default: Action{Kind: "allow"},
		Rules: []Rule{{Enabled: true, Mode: "and", Conditions: []Condition{
			{Field: "subject", Op: "exact", Value: "hidden"},
		}, Action: deny}},
	}})
	revealed := x.put(model.Message{RemoteID: "revealed", ReceivedAt: 1, Subject: "hidden"})
	deleted := x.put(model.Message{RemoteID: "deleted", ReceivedAt: 2})
	toHide := x.put(model.Message{RemoteID: "to hide", ReceivedAt: 3})
	first := x.put(model.Message{RemoteID: "first", ReceivedAt: 4})

	page := x.call("get_email_changes", object{"since": "1970-01-01", "limit": 1})
	assertChangesPage(t, page, true, true, first.ID)

	if _, err := x.s.db.Exec("DELETE FROM messages WHERE id=?", deleted.ID); err != nil {
		t.Fatal(err)
	}
	toHide.Subject = "hidden"
	x.put(toHide)
	revealed.Subject = "visible"
	x.put(revealed)

	page = x.call("get_email_changes", object{"cursor": page["next_cursor"], "limit": 1})
	assertChangesPage(t, page, true, false)
	page = x.call("get_email_changes", object{"cursor": page["next_cursor"]})
	assertChangesPage(t, page, false, false, revealed.ID)
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": page["next_cursor"]}), false, false)
}

func TestChangesRechecksRestoredMailboxWithinInitialSelection(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	x.put(model.Message{RemoteID: "skipped", ReceivedAt: 1})
	a := x.put(model.Message{RemoteID: "a", ReceivedAt: 2})
	b := x.put(model.Message{RemoteID: "b", ReceivedAt: 3})
	page := x.call("get_email_changes", object{"initial_limit": 2})
	assertChangesPage(t, page, true, false, b.ID, a.ID)

	if _, err := x.s.db.Exec("UPDATE mailboxes SET status='archived' WHERE id=?", x.b.ID); err != nil {
		t.Fatal(err)
	}
	removed := map[any]bool{a.ID: true, b.ID: true}
	for i := range 2 {
		page = x.call("get_email_changes", object{"cursor": page["next_cursor"], "limit": 1})
		ids := page["removed"].([]any)
		if page["snapshot"] != false || page["has_more"] != (i == 0) ||
			len(page["upserts"].([]any)) != 0 || len(ids) != 1 || !removed[ids[0]] {
			t.Fatal(page)
		}
		delete(removed, ids[0])
	}

	if _, err := x.s.db.Exec("UPDATE mailboxes SET status='active' WHERE id=?", x.b.ID); err != nil {
		t.Fatal(err)
	}
	restored := map[any]bool{a.ID: true, b.ID: true}
	for i := range 2 {
		page = x.call("get_email_changes", object{"cursor": page["next_cursor"], "limit": 1})
		upserts := page["upserts"].([]any)
		if len(upserts) != 1 || !restored[upserts[0].(object)["id"]] {
			t.Fatal(page)
		}
		id := upserts[0].(object)["id"].(string)
		assertChangesPage(t, page, false, i == 0, id)
		delete(restored, id)
	}
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": page["next_cursor"]}), false, false)
}

func TestChangeLogRetentionAndRestart(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	before := x.call("get_email_changes", object{"initial_limit": 0})["next_cursor"]
	a := x.put(model.Message{RemoteID: "a", ReceivedAt: 1})
	b := x.put(model.Message{RemoteID: "b", ReceivedAt: 2})
	first := x.call("get_email_changes", object{"since": "1970-01-01", "limit": 1})
	assertChangesPage(t, first, true, true, b.ID)

	// Clear every old log row. The pending snapshot and a cursor exactly
	// at the retention floor remain usable after service initialization.
	if _, err := x.s.db.Exec("UPDATE message_changes SET changed_at=unixepoch()-5184000"); err != nil {
		t.Fatal(err)
	}
	s, err := New(x.s.db, x.f)
	if err != nil {
		t.Fatal(err)
	}
	api := http.NewServeMux()
	s.Register(api, api)
	x.h = api
	x.fail("get_email_changes", object{"cursor": before}, "cursor_expired")
	next := x.call("get_email_changes", object{"cursor": first["next_cursor"]})
	assertChangesPage(t, next, true, false, a.ID)
	empty := x.call("get_email_changes", object{"initial_limit": 0})
	a.Subject = "changed"
	x.put(a)
	c := x.put(model.Message{RemoteID: "c", ReceivedAt: 3})
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": empty["next_cursor"]}), false, false, c.ID)
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": next["next_cursor"]}), false, false, a.ID, c.ID)
}

func TestChangeLogHiddenEditsDoNotFillPage(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "partial", Fields: []string{"subject"}})
	a := x.put(model.Message{RemoteID: "a", ReceivedAt: 2})
	b := x.put(model.Message{RemoteID: "b", ReceivedAt: 1})
	base := x.call("get_email_changes", object{"since": "1970-01-01"})
	a.Subject = "updated"
	x.put(a)
	b.Text = "hidden edit"
	x.put(b)
	page := x.call("get_email_changes", object{"cursor": base["next_cursor"], "limit": 1})
	assertChangesPage(t, page, false, false, a.ID)
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": page["next_cursor"]}), false, false)
}

func TestChangeLogRecheckAfterRuleEditDuringPaging(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	start := x.call("get_email_changes", object{"initial_limit": 0})
	a := x.put(model.Message{RemoteID: "a"})
	x.put(model.Message{RemoteID: "b"})
	page := x.call("get_email_changes", object{"cursor": start["next_cursor"], "limit": 1})
	assertChangesPage(t, page, false, true, a.ID)
	x.set(deny)
	page = x.call("get_email_changes", object{"cursor": page["next_cursor"]})
	assertChangesPage(t, page, false, false)
	page = x.call("get_email_changes", object{"cursor": page["next_cursor"]})
	if ids := page["removed"].([]any); len(ids) != 1 || ids[0] != a.ID || len(page["upserts"].([]any)) != 0 {
		t.Fatal(page)
	}
}
