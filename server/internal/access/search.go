package access

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuudi/mailslot/server/internal/model"
)

type Page struct {
	Cursor string `json:"cursor,omitempty" jsonschema:"Opaque cursor from the previous response"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Page size (default 20, maximum 100)"`
}
type ListFields struct {
	Page
	MailboxID string `json:"mailbox_id,omitempty"`
	Snippet   *int   `json:"snippet_length,omitempty" jsonschema:"Up to 500 characters. Set to 0 to omit."`
}
type List struct {
	ListFields
	Since  string `json:"since,omitempty" jsonschema:"Inclusive received time (RFC3339 or YYYY-MM-DD in UTC)"`
	Before string `json:"before,omitempty" jsonschema:"Exclusive received time (RFC3339 or YYYY-MM-DD in UTC)"`
	Order  string `json:"order,omitempty" jsonschema:"Received time order: desc (default) or asc"`
}
type Search struct {
	ListFields
	Query      string `json:"query,omitempty" jsonschema:"Case insensitive substring in a visible field"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	CC         string `json:"cc,omitempty"`
	Domain     string `json:"from_domain,omitempty"`
	Folder     string `json:"folder,omitempty"`
	Label      string `json:"label,omitempty"`
	Attachment *bool  `json:"has_attachment,omitempty"`
	Since      string `json:"since,omitempty" jsonschema:"Inclusive received time (RFC3339)"`
	Before     string `json:"before,omitempty" jsonschema:"Exclusive received time (RFC3339)"`
}

// Keep list-only options out of the search tool schema.
type listing struct {
	Search
	Order         string `json:"order,omitempty"`
	since, before *int64
}

func (p *Page) validate() error {
	if p.Limit == 0 {
		p.Limit = 20
	}
	if p.Limit < 1 || p.Limit > 100 {
		return invalid
	}
	return nil
}

// The database stores whole seconds. Rounding upwards implements both
// inclusive lower and exclusive upper bounds for fractional timestamps.
func receivedBound(value string, allowDate bool) (int64, error) {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil && allowDate {
		t, err = time.Parse(time.DateOnly, value)
	}
	if err != nil {
		return 0, invalid
	}
	if t.Nanosecond() != 0 {
		return t.Unix() + 1, nil
	}
	return t.Unix(), nil
}

func (q *listing) validate(kind string) error {
	// Omit the default order when comparing cursor filters.
	if q.Order == "desc" {
		q.Order = ""
	}
	if q.Order != "" && q.Order != "asc" {
		return invalid
	}
	if q.Snippet == nil {
		n := 200
		q.Snippet = &n
	}
	if *q.Snippet < 0 || *q.Snippet > 500 {
		return invalid
	}
	if q.Since != "" {
		bound, err := receivedBound(q.Since, kind == "list")
		if err != nil {
			return err
		}
		q.since = &bound
	}
	if q.Before != "" {
		bound, err := receivedBound(q.Before, kind == "list")
		if err != nil {
			return err
		}
		q.before = &bound
	}
	return q.Page.validate()
}
func has(v []string, q string, addr bool) bool {
	return slices.ContainsFunc(v, func(s string) bool {
		if addr {
			s = address(s)
		}
		return strings.EqualFold(q, s)
	})
}
func (q Search) matches(m model.Message, b model.Mailbox, a Action) bool {
	if a.Kind == "deny" {
		return false
	}
	if q.MailboxID != "" && (!a.shows("mailbox") || b.ID != q.MailboxID) {
		return false
	}
	if q.From != "" && (!a.shows("from") || !strings.EqualFold(address(m.From), q.From)) {
		return false
	}
	if q.Domain != "" && (!a.shows("from") || !strings.HasSuffix(strings.ToLower(address(m.From)), "@"+strings.ToLower(q.Domain))) {
		return false
	}
	if q.To != "" && (a.Kind != "allow" || !has(m.To, q.To, true)) {
		return false
	}
	if q.CC != "" && (a.Kind != "allow" || !has(m.CC, q.CC, true)) {
		return false
	}
	if q.Folder != "" && (!a.shows("folders") || !has(m.Folders, q.Folder, false)) {
		return false
	}
	if q.Label != "" && (!a.shows("folders") || !has(m.Labels, q.Label, false)) {
		return false
	}
	if q.Attachment != nil && (!a.shows("attachments") || *q.Attachment != (len(m.Attachments) > 0)) {
		return false
	}
	if q.Query == "" {
		return true
	}
	if a.shows("subject") && contains(m.Subject, q.Query) || a.shows("from") && contains(m.From, q.Query) {
		return true
	}
	if a.shows("attachments") {
		for _, at := range m.Attachments {
			if contains(at.Name, q.Query) {
				return true
			}
		}
	}
	if a.Kind == "allow" {
		if contains(m.Text, q.Query) {
			return true
		}
		for _, list := range [][]string{m.To, m.CC} {
			for _, v := range list {
				if contains(v, q.Query) {
					return true
				}
			}
		}
	}
	return false
}
func active(m model.Message, b model.Mailbox) bool {
	return (b.Status == "active" || b.Status == "paused") && model.InScope(b, m)
}

func (s *Service) message(id, ruleSet string) (model.Message, model.Mailbox, string, error) {
	var data []byte
	var m model.Message
	var b model.Mailbox
	var generation string
	e := s.db.QueryRow(`SELECT m.data,hex(v.generation),
 b.id,b.address,b.provider,b.host,b.port,b.username,b.start_date,b.start_utc,b.scope,b.status,b.last_error,b.last_success,b.version,b.complete,b.identity,b.interval,b.cooldown
 FROM messages m JOIN mailboxes b ON b.id=m.mailbox_id LEFT JOIN visibility v ON v.message_id=m.id AND v.rule_set_id=? WHERE m.id=?`, ruleSet, id).Scan(
		&data, &generation,
		&b.ID, &b.Address, &b.Provider, &b.Host, &b.Port, &b.Username, &b.StartDate, &b.StartUTC, &b.Scope, &b.Status, &b.LastError, &b.LastSuccess, &b.Version, &b.Complete, &b.Identity, &b.Interval, &b.Cooldown,
	)
	if e == nil {
		e = json.Unmarshal(data, &m)
	}
	return m, b, generation, e
}

type messageFilter struct {
	query, mailboxID string
	changes          *revision
	page             *position
}

// FTS only selects candidates. The caller rechecks the keyword against
// individually visible fields before counting any result towards a page.
func (s *Service) scan(ctx context.Context, p *principal, filter messageFilter, visit func(model.Message, model.Mailbox, string) bool) error {
	sql := `SELECT m.data,b.id,b.address,b.status,b.scope,b.start_utc,b.complete,b.last_success,b.last_error,b.interval,hex(v.generation)
 FROM messages m JOIN mailboxes b ON b.id=m.mailbox_id LEFT JOIN visibility v ON v.message_id=m.id AND v.rule_set_id=? WHERE 1`
	ruleSet := ""
	if p != nil {
		ruleSet = p.ruleSet.ID
	}
	args := []any{ruleSet}
	// Use only negative cache hits. Grants are always recomputed from
	// current rules, even if a background index is already available.
	if p != nil {
		sql += " AND b.status IN ('active','paused') AND (v.version IS NOT ? OR v.action IS NOT 'deny')"
		args = append(args, p.version)
		if !p.ruleSet.All {
			boxes, _ := json.Marshal(p.ruleSet.Mailboxes)
			sql += " AND m.mailbox_id IN (SELECT value FROM json_each(?))"
			args = append(args, string(boxes))
		}
	}
	if filter.mailboxID != "" {
		sql += " AND m.mailbox_id=?"
		args = append(args, filter.mailboxID)
	}
	order := " ORDER BY m.received_at DESC,m.id DESC"
	if page := filter.page; page != nil {
		q := page.Query
		if q.since != nil {
			sql += " AND m.received_at>=?"
			args = append(args, *q.since)
		}
		if q.before != nil {
			sql += " AND m.received_at<?"
			args = append(args, *q.before)
		}
		op := "<"
		if q.Order == "asc" {
			order = " ORDER BY m.received_at ASC,m.id ASC"
			op = ">"
		}
		if page.ID != "" {
			sql += " AND (m.received_at,m.id)" + op + "(?,?)"
			args = append(args, page.Received, page.ID)
		}
	}
	if r := filter.changes; r != nil {
		sql += " AND m.id NOT IN (SELECT message FROM message_arrivals WHERE seq>?)"
		args = append(args, r.Seq)
		if r.AfterSeq == nil {
			sql += " AND m.received_at>=?"
			args = append(args, r.Since)
		}
	}
	q := strings.ToLower(filter.query)
	if utf8.RuneCountInString(q) >= 3 && !strings.ContainsRune(q, 0) {
		sql += " AND m.rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)"
		args = append(args, `"`+strings.ReplaceAll(q, `"`, `""`)+`"`)
	}
	rows, e := s.db.QueryContext(ctx, sql+order, args...)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var data []byte
		var b model.Mailbox
		var m model.Message
		var generation string
		if e = rows.Scan(&data, &b.ID, &b.Address, &b.Status, &b.Scope, &b.StartUTC, &b.Complete, &b.LastSuccess, &b.LastError, &b.Interval, &generation); e != nil {
			return e
		}
		if e = json.Unmarshal(data, &m); e != nil {
			return e
		}
		if !visit(m, b, generation) {
			break
		}
	}
	return rows.Err()
}
func status(b model.Mailbox) object {
	v := object{"id": b.ID, "address": b.Address, "status": b.Status, "complete": b.Complete, "stale": b.Status == "paused" || b.LastError != "" || !b.Complete || time.Now().Unix()-b.LastSuccess > int64(b.Interval)}
	if b.LastError != "" {
		v["last_error"] = "sync_failed"
	}
	if b.LastSuccess > 0 {
		v["last_success"] = date(b.LastSuccess)
	}
	return v
}
func (s *Service) boxes(ctx context.Context, p principal) (object, error) {
	if err := s.refresh(ctx, p, ""); err != nil {
		return nil, err
	}
	var allowedBoxes string
	if p.ruleSet.All {
		canDisclose := p.ruleSet.Global.canDiscloseMailbox()
		for _, ov := range p.ruleSet.Overrides {
			if ov.canDiscloseMailbox() {
				canDisclose = true
				break
			}
		}
		if !canDisclose {
			return object{"mailboxes": []object{}}, nil
		}
	} else {
		var ids []string
		for _, id := range p.ruleSet.Mailboxes {
			if p.ruleSet.rulesFor(id).canDiscloseMailbox() {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return object{"mailboxes": []object{}}, nil
		}
		raw, _ := json.Marshal(ids)
		allowedBoxes = string(raw)
	}
	// Aggregate already-indexed rows directly in SQL and only decode
	// unindexed ("dirty") rows, all within a single WAL read snapshot.
	boxFilter := ""
	args := []any{p.ruleSet.ID, p.version}
	if !p.ruleSet.All {
		boxFilter = " AND m.mailbox_id IN (SELECT value FROM json_each(?3))"
		args = append(args, allowedBoxes)
	}
	query := `WITH snap AS (
 SELECT mailbox_version,max(floor,coalesce((SELECT max(seq) FROM message_changes),0)) AS change_seq
 FROM change_state WHERE id=1
),
indexed AS (
 SELECT m.mailbox_id,count(*) AS visible_count,max(m.received_at) AS latest_received_at
 FROM visibility v
 JOIN messages m ON m.id=v.message_id
 JOIN mailboxes b ON b.id=m.mailbox_id
 WHERE v.rule_set_id=?1 AND v.version=?2 AND v.mailbox_visible=1
 AND b.status IN ('active','paused')` + boxFilter + `
 GROUP BY m.mailbox_id
)
SELECT -1,snap.mailbox_version,snap.change_seq,'','','','',0,0,0,'',0,0,0,NULL FROM snap
UNION ALL
SELECT 0,snap.mailbox_version,snap.change_seq,
 b.id,b.address,b.status,b.scope,b.start_utc,b.complete,b.last_success,b.last_error,b.interval,
 i.visible_count,i.latest_received_at,NULL
FROM indexed i JOIN mailboxes b ON b.id=i.mailbox_id CROSS JOIN snap
UNION ALL
SELECT 1,snap.mailbox_version,snap.change_seq,
 b.id,b.address,b.status,b.scope,b.start_utc,b.complete,b.last_success,b.last_error,b.interval,
 0,m.received_at,m.data
FROM visibility v
JOIN messages m ON m.id=v.message_id
JOIN mailboxes b ON b.id=m.mailbox_id
CROSS JOIN snap
WHERE v.rule_set_id=?1 AND v.action IS NULL
AND b.status IN ('active','paused')` + boxFilter
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type summary struct {
		box    model.Mailbox
		count  int
		latest int64
	}
	byMailbox := map[string]*summary{}
	addSummary := func(b model.Mailbox, count int, latest int64) {
		entry := byMailbox[b.ID]
		if entry == nil {
			byMailbox[b.ID] = &summary{box: b, count: count, latest: latest}
			return
		}
		entry.count += count
		if latest > entry.latest {
			entry.latest = latest
		}
	}
	for rows.Next() {
		var kind, count int
		var mailboxVersion, changeSeq, latest int64
		var b model.Mailbox
		var data []byte
		if err = rows.Scan(&kind, &mailboxVersion, &changeSeq,
			&b.ID, &b.Address, &b.Status, &b.Scope, &b.StartUTC, &b.Complete, &b.LastSuccess, &b.LastError, &b.Interval,
			&count, &latest, &data); err != nil {
			return nil, err
		}
		if kind == -1 {
			if p.snapshot != nil {
				*p.snapshot = snapshotGuard{active: true, mailboxVersion: mailboxVersion, changeSeq: changeSeq}
			}
			continue
		}
		if kind == 0 {
			addSummary(b, count, latest)
			continue
		}
		if !p.ruleSet.rulesFor(b.ID).canDiscloseMailbox() {
			continue
		}
		var m model.Message
		if err = json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		// A visible timestamp without a disclosed mailbox must not contribute
		// to either aggregate, even if other messages disclose this mailbox.
		if active(m, b) && p.ruleSet.decide(m, b, nil).shows("mailbox") {
			addSummary(b, 1, m.ReceivedAt)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	ordered := make([]*summary, 0, len(byMailbox))
	for _, entry := range byMailbox {
		ordered = append(ordered, entry)
	}
	slices.SortFunc(ordered, func(a, b *summary) int {
		if c := cmp.Compare(b.latest, a.latest); c != 0 {
			return c
		}
		return cmp.Compare(b.box.ID, a.box.ID)
	})
	list := make([]object, 0, len(ordered))
	for _, entry := range ordered {
		item := status(entry.box)
		item["visible_count"] = entry.count
		item["latest_received_at"] = date(entry.latest)
		list = append(list, item)
	}
	return object{"mailboxes": list}, nil
}
