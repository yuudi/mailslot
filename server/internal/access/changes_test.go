package access

import (
	"testing"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestChangesInitializationArguments(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	x.put(model.Message{RemoteID: "old", ReceivedAt: 10})
	empty := x.call("get_email_changes", object{"initial_limit": 0})
	assertChangesPage(t, empty, true, false)
	cursor := empty["next_cursor"]

	for _, tc := range []struct {
		name string
		args object
	}{
		{"missing", object{}},
		{"page size only", object{"limit": 5}},
		{"empty date", object{"since": ""}},
		{"both", object{"since": "1970-01-01", "initial_limit": 0}},
		{"negative count", object{"initial_limit": -1}},
		{"malformed date", object{"since": "2025-02-29"}},
		{"timestamp without zone", object{"since": "2025-01-01T00:00:00"}},
		{"cursor with since", object{"cursor": cursor, "since": "1970-01-01"}},
		{"cursor with count", object{"cursor": cursor, "initial_limit": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := *x
			x.t = t
			x.fail("get_email_changes", tc.args, "invalid_request")
		})
	}

	assertChangesPage(t, x.call("get_email_changes", object{"cursor": cursor}), false, false)
	newMail := x.put(model.Message{RemoteID: "new", ReceivedAt: 10})
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": cursor}), false, false, newMail.ID)
}

func TestChangesSince(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	midnight := time.Date(2025, time.January, 3, 0, 0, 0, 0, time.UTC).Unix()
	x.put(model.Message{RemoteID: "before-date", ReceivedAt: midnight - 1})
	atDate := x.put(model.Message{RemoteID: "at-date", ReceivedAt: midnight})
	atOffset := x.put(model.Message{RemoteID: "at-offset", ReceivedAt: midnight + 3600})

	assertChangesPage(t, x.call("get_email_changes", object{"since": "2025-01-03"}), true, false, atOffset.ID, atDate.ID)
	assertChangesPage(t, x.call("get_email_changes", object{"since": "2025-01-02T20:00:00-05:00"}), true, false, atOffset.ID)

	empty := x.call("get_email_changes", object{"since": "2025-01-03T01:00:00.001Z"})
	assertChangesPage(t, empty, true, false)
	atOffset.Subject = "still outside the time range"
	x.put(atOffset)
	x.put(model.Message{RemoteID: "late-backfill", ReceivedAt: midnight})
	newMail := x.put(model.Message{RemoteID: "after", ReceivedAt: midnight + 3601})
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": empty["next_cursor"]}), false, false, newMail.ID)
}

func TestChangesInitialLimit(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	old := x.put(model.Message{RemoteID: "old", ReceivedAt: 1})
	deleted := x.put(model.Message{RemoteID: "deleted", ReceivedAt: 2})
	second := x.put(model.Message{RemoteID: "second", ReceivedAt: 3})
	first := x.put(model.Message{RemoteID: "first", ReceivedAt: 4})

	page := x.call("get_email_changes", object{"initial_limit": 2, "limit": 1})
	assertChangesPage(t, page, true, true, first.ID)

	sameTime := x.put(model.Message{RemoteID: "same-time", ReceivedAt: first.ReceivedAt})
	olderArrival := x.put(model.Message{RemoteID: "older-arrival", ReceivedAt: old.ReceivedAt})
	old.Subject = "changed"
	x.put(old)
	if _, err := x.s.db.Exec("DELETE FROM messages WHERE id=?", deleted.ID); err != nil {
		t.Fatal(err)
	}

	page = x.call("get_email_changes", object{"cursor": page["next_cursor"], "limit": 1})
	assertChangesPage(t, page, true, false, second.ID)
	page = x.call("get_email_changes", object{"cursor": page["next_cursor"]})
	assertChangesPage(t, page, false, false, sameTime.ID, olderArrival.ID)
	assertChangesPage(t, x.call("get_email_changes", object{"cursor": page["next_cursor"]}), false, false)
}

func TestChangesInitialSelectionSurvivesReplayAndPermissionChanges(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	x.put(model.Message{RemoteID: "skipped", ReceivedAt: 1})
	selected := x.put(model.Message{RemoteID: "selected", ReceivedAt: 2})
	start := x.call("get_email_changes", object{"initial_limit": 1})
	assertChangesPage(t, start, true, false, selected.ID)

	x.set(deny)
	forward := x.call("get_email_changes", object{"cursor": start["next_cursor"]})
	branch := x.call("get_email_changes", object{"cursor": start["next_cursor"]})
	x.set(Action{Kind: "allow"})
	for _, page := range []object{forward, branch} {
		if ids := page["removed"].([]any); len(ids) != 1 || ids[0] != selected.ID {
			t.Fatal(page)
		}
		assertChangesPage(t, x.call("get_email_changes", object{"cursor": page["next_cursor"]}), false, false, selected.ID)
	}
}

func assertChangesPage(t *testing.T, page object, snapshot, more bool, upsertIDs ...string) {
	t.Helper()
	cursor, _ := page["next_cursor"].(string)
	upserts := page["upserts"].([]any)
	if cursor == "" || page["snapshot"] != snapshot || page["has_more"] != more ||
		len(upserts) != len(upsertIDs) || len(page["removed"].([]any)) != 0 {
		t.Fatalf("want snapshot=%v has_more=%v upserts=%v and no removals, got %v", snapshot, more, upsertIDs, page)
	}
	for i, id := range upsertIDs {
		if upserts[i].(object)["id"] != id {
			t.Fatalf("want upsert %d to have id %s, got %v", i, id, upserts[i])
		}
	}
}
