package access

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// Cursor handles are random, scoped to one token and its current assignment.
// Only hashes of visible content survive an incremental call. List cursors hold
// the original query so a continuation can omit all filters.
func (s *Service) save(ctx context.Context, p principal, kind string, v any) (string, error) {
	data, e := json.Marshal(v)
	if e != nil {
		return "", e
	}
	if _, e = s.db.ExecContext(ctx, "DELETE FROM cursors WHERE ts<=unixepoch()-5184000"); e != nil {
		return "", e
	}
	id := model.ID()
	_, e = s.db.ExecContext(ctx, "INSERT INTO cursors VALUES(?,?,?,?,unixepoch(),?)", id, p.id, p.epoch, kind, data)
	return id, e
}
func (s *Service) load(ctx context.Context, p principal, kind, id string, v any) error {
	var data []byte
	e := s.db.QueryRowContext(ctx, "SELECT data FROM cursors WHERE id=? AND token=? AND epoch=? AND kind=? AND ts>unixepoch()-5184000", id, p.id, p.epoch, kind).Scan(&data)
	if e != nil || json.Unmarshal(data, v) != nil {
		return expired
	}
	return nil
}

type position struct {
	Query    Search
	Received int64
	ID       string
}

func (s *Service) list(ctx context.Context, p principal, q Search, kind string) (object, error) {
	var pos position
	if q.Cursor != "" {
		if e := s.load(ctx, p, kind, q.Cursor, &pos); e != nil {
			return nil, e
		}
		q.Cursor = ""
		if q != (Search{}) {
			if e := q.validate(); e != nil {
				return nil, e
			}
			a, _ := json.Marshal(q)
			b, _ := json.Marshal(pos.Query)
			if string(a) != string(b) {
				return nil, expired
			}
		}
		q = pos.Query
	}
	if e := q.validate(); e != nil {
		return nil, e
	}
	if q.MailboxID != "" {
		// Explicit mailbox searches require a disclosed identity even when
		// the role includes the entire account for time-only access.
		visible := false
		if p.role.includes(q.MailboxID) {
			e := s.scan(ctx, &p, "", q.MailboxID, func(m model.Message, b model.Mailbox, gen string) bool {
				visible = active(m, b) && p.role.decide(m, b, nil).shows("mailbox")
				return !visible
			})
			if e != nil {
				return nil, e
			}
		}
		if !visible {
			return object{"emails": []object{}, "has_more": false, "mailboxes": []object{}}, nil
		}
	}
	if e := s.refresh(ctx, p, q.MailboxID); e != nil {
		return nil, e
	}
	list := []object{}
	statuses := []object{}
	seen := map[string]bool{}
	more := false
	next := position{Query: q}
	e := s.scan(ctx, &p, q.Query, q.MailboxID, func(m model.Message, b model.Mailbox, gen string) bool {
		if !active(m, b) || pos.ID != "" && (m.ReceivedAt > pos.Received || m.ReceivedAt == pos.Received && m.ID >= pos.ID) {
			return true
		}
		a := p.role.decide(m, b, nil)
		if !q.matches(m, b, a) {
			return true
		}
		p.reads[m.ID] = gen
		if len(list) == q.Limit {
			more = true
			return false
		}
		list = append(list, a.project(m, b, *q.Snippet))
		if !seen[b.ID] && a.shows("mailbox") {
			statuses = append(statuses, status(b))
			seen[b.ID] = true
		}
		next.ID = m.ID
		next.Received = m.ReceivedAt
		return true
	})
	if e != nil {
		return nil, e
	}
	out := object{"emails": list, "has_more": more, "mailboxes": statuses}
	if more {
		out["next_cursor"], e = s.save(ctx, p, kind, next)
	}
	return out, e
}

func fingerprint(v object, m model.Message, a Action) string {
	h := sha256.New()
	json.NewEncoder(h).Encode(v)
	if a.Kind == "allow" {
		json.NewEncoder(h).Encode([]string{m.Text, m.HTML})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) changes(ctx context.Context, p principal, q Page) (object, error) {
	if e := q.validate(); e != nil {
		return nil, e
	}
	state, e := s.resume(ctx, p, q.Cursor)
	if e != nil {
		return nil, e
	}
	if e := s.refresh(ctx, p, ""); e != nil {
		return nil, e
	}
	initial := q.Cursor == ""
	snapshot := initial || state.pending > 0

	seen := map[string]bool{}
	updates := []object{}
	removed := []string{}
	more := false
	e = s.scan(ctx, &p, "", "", func(m model.Message, b model.Mailbox, gen string) bool {
		old, exists := state.members[m.ID]
		if !active(m, b) || snapshot && !initial && (!exists || old != "") {
			return true
		}
		a := p.role.decide(m, b, nil)
		if a.Kind == "deny" {
			return true
		}
		seen[m.ID] = true
		if snapshot && len(updates) == q.Limit {
			more = true
			if initial {
				state.updates[m.ID] = ""
			}
			return true
		}
		v := a.project(m, b, 200)
		fp := fingerprint(v, m, a)
		if old == fp {
			return true
		}
		if len(updates) == q.Limit {
			more = true
			return true
		}
		p.reads[m.ID] = gen
		updates = append(updates, v)
		state.updates[m.ID] = fp
		return true
	})
	if e != nil {
		return nil, e
	}
	if snapshot && !initial {
		for id, fp := range state.members {
			if fp == "" && !seen[id] {
				state.removed = append(state.removed, id)
			}
		}
	}
	if !snapshot {
		for id := range state.members {
			if !seen[id] {
				removed = append(removed, id)
			}
		}
		sort.Strings(removed)
		n := q.Limit - len(updates)
		if len(removed) > n {
			removed = removed[:n]
			more = true
		}
		state.removed = removed
	}
	if !more {
		state.Started = time.Now().Unix()
	}
	id, e := s.advance(ctx, p, state)
	if e != nil {
		return nil, e
	}
	return object{"snapshot": snapshot, "upserts": updates, "removed": removed, "has_more": more, "next_cursor": id}, nil
}
