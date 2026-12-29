package access

import (
	"reflect"
	"slices"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestRuleSetLastSaveWins(t *testing.T) {
	x := setup(t)
	draft := x.api("GET", "/api/rule-sets", nil).([]any)[0].(object)
	x.set(Action{Kind: "allow"})

	// The older draft still contains the original deny policy.
	draft["name"] = "Renamed"
	x.api("PUT", "/api/rule-sets/default", draft)
	got := x.api("GET", "/api/rule-sets", nil).([]any)[0].(object)
	if got["name"] != "Renamed" || got["version"] != draft["version"].(float64)+2 {
		t.Fatal(got)
	}
	m := x.put(model.Message{RemoteID: "one"})
	x.fail("get_email", object{"id": m.ID}, "not_found")
}

func TestRuleSetCopyIsolatesConcurrentReaders(t *testing.T) {
	x := setup(t)
	// A paused mailbox serves persisted mail without invoking the fixture's
	// synchronous refresh stub from the concurrent readers.
	if _, err := x.s.db.Exec("UPDATE mailboxes SET status='paused'"); err != nil {
		t.Fatal(err)
	}
	x.set(Action{Kind: "partial", Fields: []string{"subject"}})
	m := x.put(model.Message{RemoteID: "shared", Subject: "shared subject", Text: "private body"})
	clone := x.api("POST", "/api/rule-sets/default/duplicate", object{"name": "Copy"}).(object)
	if clone["token_count"] != float64(0) {
		t.Fatal(clone)
	}
	copyID := clone["id"].(string)
	y := *x
	y.token = x.createToken(copyID)
	args := object{"id": m.ID}
	partial := object{"id": m.ID, "received_at": date(m.ReceivedAt), "subject": m.Subject}
	if got := y.call("get_email", args); !reflect.DeepEqual(got, partial) {
		t.Fatal(got)
	}

	x.api("PUT", "/api/rule-sets/"+copyID, RuleSet{Name: "Copy", All: true, Global: RuleGroup{Default: Action{Kind: "allow"}}})
	check := func(originalAction Action) {
		t.Helper()
		t.Run(originalAction.Kind, func(t *testing.T) {
			t.Run("original", func(t *testing.T) {
				t.Parallel()
				reader := *x
				reader.t = t
				if originalAction.Kind == "deny" {
					reader.fail("get_email", args, "not_found")
				} else if got := reader.call("get_email", args); !reflect.DeepEqual(got, partial) {
					t.Fatal(got)
				}
			})
			t.Run("copy", func(t *testing.T) {
				t.Parallel()
				reader := y
				reader.t = t
				if got := reader.call("get_email", args); got["body"] != m.Text || got["subject"] != m.Subject {
					t.Fatal(got)
				}
			})
		})
	}
	check(Action{Kind: "partial"})
	x.set(deny)
	check(deny)
}

func TestRuleTruthTableAndIndependentMailboxRules(t *testing.T) {
	box := model.Mailbox{ID: "box"}
	other := model.Mailbox{ID: "other"}
	conditions := []Condition{
		{Field: "from", Op: "domain", Value: "example.org"},
		{Field: "subject", Op: "exact", Value: "invoice"},
	}
	for _, tc := range []struct {
		name, from, subject, and, or string
	}{
		{"neither", "sender@example.net", "receipt", "deny", "deny"},
		{"first", "sender@example.org", "receipt", "deny", "allow"},
		{"second", "sender@example.net", "invoice", "deny", "allow"},
		{"both", "sender@example.org", "invoice", "allow", "allow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Message{From: tc.from, Subject: tc.subject}
			for mode, want := range map[string]string{"and": tc.and, "or": tc.or} {
				r := RuleSet{All: true, Global: RuleGroup{Rules: []Rule{
					{Name: mode, Enabled: true, Mode: mode, Conditions: conditions, Action: Action{Kind: "allow"}},
				}}}
				if err := r.compile(); err != nil {
					t.Fatal(err)
				}
				if got := r.decide(m, box, nil).Kind; got != want {
					t.Errorf("%s: got %s, want %s", mode, got, want)
				}
			}
		})
	}

	r := RuleSet{All: true, Global: RuleGroup{Rules: []Rule{
		{Enabled: true, Mode: "or", Conditions: conditions, Action: Action{Kind: "allow"}},
	}}, Overrides: map[string]RuleGroup{box.ID: {
		Default: Action{Kind: "partial"},
		Rules: []Rule{{Enabled: true, Mode: "and", Action: deny, Conditions: []Condition{
			{Field: "subject", Op: "exact", Value: "block"},
		}}},
	}}}
	if err := r.compile(); err != nil {
		t.Fatal(err)
	}
	m := model.Message{From: "sender@example.org", Subject: "invoice"}
	if got := r.decide(m, box, nil).Kind; got != "partial" {
		t.Fatalf("an unmatched independent rule must use its own default: %s", got)
	}
	m.Subject = "block"
	if got := r.decide(m, box, nil).Kind; got != "deny" {
		t.Fatalf("an independent match must override a global match: %s", got)
	}
	if got := r.decide(m, other, nil).Kind; got != "allow" {
		t.Fatalf("other mailbox must still inherit the global rules: %s", got)
	}
}

func TestHiddenFieldsLeaveCountsSnippetsAndPageBoundariesUnchanged(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "partial", Fields: []string{"subject"}})
	first := x.put(model.Message{RemoteID: "first", Subject: "keyword first", ReceivedAt: 4})
	second := x.put(model.Message{RemoteID: "second", Subject: "keyword second", ReceivedAt: 2})
	third := x.put(model.Message{RemoteID: "third", Subject: "keyword third", ReceivedAt: 2})
	decoy := x.put(model.Message{RemoteID: "decoy", Subject: "decoy", ReceivedAt: 3})
	tail := x.put(model.Message{RemoteID: "tail", Subject: "tail", ReceivedAt: 1})
	sameTime := []string{second.ID, third.ID}
	slices.Sort(sameTime)

	search := func(cursor any) []object {
		t.Helper()
		pages := make([]object, 0, 3)
		for _, id := range []string{first.ID, sameTime[1], sameTime[0]} {
			args := object{"query": "keyword", "limit": 1, "snippet_length": 40}
			if cursor != nil {
				args = object{"cursor": cursor}
			}
			page := x.call("search_emails", args)
			rows := page["emails"].([]any)
			if len(rows) != 1 || rows[0].(object)["id"] != id || len(rows[0].(object)) != 3 ||
				rows[0].(object)["snippet"] != nil || len(page["mailboxes"].([]any)) != 0 {
				t.Fatal(page)
			}
			cursor = page["next_cursor"]
			if more := id != sameTime[0]; page["has_more"] != more || (cursor != nil) != more {
				t.Fatal(page)
			}
			delete(page, "next_cursor")
			pages = append(pages, page)
		}
		return pages
	}
	before := search(nil)
	previousFirst := x.call("search_emails", object{"query": "keyword", "limit": 1, "snippet_length": 40})
	for _, m := range []model.Message{first, decoy, tail} {
		m.Text = "keyword hidden term"
		m.From = "keyword@example.org"
		m.Attachments = []model.Attachment{{Name: "keyword.pdf", RemoteID: "file"}}
		x.put(m)
	}
	if after := search(nil); !reflect.DeepEqual(before, after) {
		t.Fatalf("hidden fields changed query results: before %v, after %v", before, after)
	}
	if page := x.call("search_emails", object{"cursor": previousFirst["next_cursor"]}); page["emails"].([]any)[0].(object)["id"] != sameTime[1] {
		t.Fatal(page)
	}
	for _, q := range []object{{"query": "hidden term"}, {"from": "keyword@example.org"}, {"has_attachment": true}, {"has_attachment": false}} {
		page := x.call("search_emails", q)
		if len(page["emails"].([]any)) != 0 || page["has_more"] != false || page["next_cursor"] != nil || len(page["mailboxes"].([]any)) != 0 {
			t.Fatal(q, page)
		}
	}
}

func TestChangesRetentionAndClientRemovalSets(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	a := x.put(model.Message{RemoteID: "shared", Subject: "shared"})
	b := x.put(model.Message{RemoteID: "private", Subject: "private"})
	ruleSet := x.api("POST", "/api/rule-sets", RuleSet{Name: "Limited", All: true, Global: RuleGroup{Rules: []Rule{
		{Enabled: true, Mode: "and", Conditions: []Condition{{Field: "subject", Op: "exact", Value: "shared"}}, Action: Action{Kind: "partial"}},
	}}}).(object)
	y := *x
	y.token = x.createToken(ruleSet["id"].(string))

	expiredSnapshot := x.call("get_email_changes", object{"since": "1970-01-01"})["next_cursor"]
	fullSnapshot := x.call("get_email_changes", object{"since": "1970-01-01"})
	limitedSnapshot := y.call("get_email_changes", object{"since": "1970-01-01"})
	if len(fullSnapshot["upserts"].([]any)) != 2 || len(limitedSnapshot["upserts"].([]any)) != 1 ||
		limitedSnapshot["upserts"].([]any)[0].(object)["id"] != a.ID {
		t.Fatal(fullSnapshot, limitedSnapshot)
	}
	a.Text = "visible edit for full rule set"
	x.put(a)
	current := x.call("get_email_changes", object{"cursor": fullSnapshot["next_cursor"]})
	if len(current["upserts"].([]any)) != 1 || current["upserts"].([]any)[0].(object)["id"] != a.ID {
		t.Fatal(current)
	}

	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"UPDATE cursors SET ts=unixepoch()-5184000 WHERE id IN (?,?)", []any{expiredSnapshot, fullSnapshot["next_cursor"]}},
		{"UPDATE streams SET touched=unixepoch()-5184000 WHERE id=(SELECT json_extract(data,'$.Stream') FROM cursors WHERE id=?)", []any{expiredSnapshot}},
		{"UPDATE members SET retired=unixepoch()-5184000 WHERE retired IS NOT NULL", nil},
		{"UPDATE cursors SET ts=unixepoch()-5184000+3600, data=json_set(data,'$.Started',unixepoch()-5184000+3600) WHERE id IN (?,?)", []any{current["next_cursor"], limitedSnapshot["next_cursor"]}},
	} {
		if _, err := x.s.db.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := New(x.s.db, x.f); err != nil {
		t.Fatal(err)
	}
	for _, table := range []struct {
		name string
		want int
	}{{"cursors", 2}, {"streams", 2}, {"members", 3}} {
		var n int
		if err := x.s.db.QueryRow("SELECT count(*) FROM " + table.name).Scan(&n); err != nil || n != table.want {
			t.Fatalf("%s: got %d, want %d, err %v", table.name, n, table.want, err)
		}
	}
	x.fail("get_email_changes", object{"cursor": expiredSnapshot}, "cursor_expired")
	x.fail("get_email_changes", object{"cursor": fullSnapshot["next_cursor"]}, "cursor_expired")
	x.fail("get_email_changes", object{"cursor": limitedSnapshot["next_cursor"]}, "cursor_expired")

	x.set(deny)
	y.api("PUT", "/api/rule-sets/"+ruleSet["id"].(string), RuleSet{Name: "Limited", All: true, Global: RuleGroup{Default: deny}})
	full := x.call("get_email_changes", object{"cursor": current["next_cursor"]})
	limited := y.call("get_email_changes", object{"cursor": limitedSnapshot["next_cursor"]})
	fullWant := []string{a.ID, b.ID}
	slices.Sort(fullWant)
	if !reflect.DeepEqual(full["removed"], []any{fullWant[0], fullWant[1]}) ||
		!reflect.DeepEqual(limited["removed"], []any{a.ID}) ||
		len(full["upserts"].([]any)) != 0 || len(limited["upserts"].([]any)) != 0 {
		t.Fatal(full, limited)
	}
}

func TestRestoringMailboxDoesNotExposePersistedMessages(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	m := x.put(model.Message{
		RemoteID: "restoring", Subject: "matched keyword",
		Attachments: []model.Attachment{{Name: "file.pdf", RemoteID: "file"}},
	})
	snapshot := x.call("get_email_changes", object{"since": "1970-01-01"})
	if len(snapshot["upserts"].([]any)) != 1 {
		t.Fatal(snapshot)
	}
	if _, err := x.s.db.Exec("UPDATE mailboxes SET status='restoring' WHERE id=?", x.b.ID); err != nil {
		t.Fatal(err)
	}
	refreshes := x.f.refresh
	x.fail("get_email", object{"id": m.ID}, "not_found")
	x.fail("get_attachment", object{"id": m.ID, "attachment_id": m.Attachments[0].ID}, "not_found")
	for _, call := range []struct {
		name string
		args object
	}{
		{"list_emails", object{}},
		{"search_emails", object{"query": "keyword"}},
	} {
		if page := x.call(call.name, call.args); len(page["emails"].([]any)) != 0 || page["has_more"] != false {
			t.Fatal(page)
		}
	}
	if boxes := x.call("list_mailboxes", object{}); len(boxes["mailboxes"].([]any)) != 0 {
		t.Fatal(boxes)
	}
	changes := x.call("get_email_changes", object{"cursor": snapshot["next_cursor"]})
	if len(changes["upserts"].([]any)) != 0 || !reflect.DeepEqual(changes["removed"], []any{m.ID}) {
		t.Fatal(changes)
	}
	if x.f.refresh != refreshes || x.f.downloads != 0 {
		t.Fatal("restoring mailbox triggered provider access")
	}
}
