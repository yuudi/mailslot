package access

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

// Each round fixes a set of candidate IDs, never a permission decision.
// Re-read pending messages at delivery time, including on a cursor replay.
func (s *Service) changes(ctx context.Context, p principal, q Changes) (object, error) {
	since, err := q.validate()
	if err != nil {
		return nil, err
	}
	c, err := s.resume(ctx, p, q.Cursor)
	if err != nil {
		return nil, err
	}
	if err := s.refresh(ctx, p, ""); err != nil {
		return nil, err
	}
	var floor, head, mailboxVersion int64
	err = s.db.QueryRowContext(ctx, `SELECT floor,max(floor,coalesce((SELECT max(seq) FROM message_changes),0)),mailbox_version
 FROM change_state WHERE id=1`).Scan(&floor, &head, &mailboxVersion)
	if err != nil {
		return nil, err
	}
	if q.Cursor != "" && c.Seq < floor {
		return nil, expired
	}
	if c.Batch != "" {
		err = s.deliver(ctx, p, &c, nil, q.Limit)
	} else {
		c.Started = time.Now().Unix()
		c.Snapshot = q.Cursor == ""
		after := c.Seq
		recheck := c.RuleVersion != p.version || c.MailboxVersion != mailboxVersion
		c.Seq, c.RuleVersion, c.MailboxVersion = head, p.version, mailboxVersion
		if c.Snapshot {
			c.Since = since
			if q.InitialLimit != nil {
				c.AfterSeq = &head
			}
			err = s.snapshot(ctx, p, &c, q)
		} else if recheck || after < head {
			var ids []string
			ids, err = s.changedIDs(ctx, c.revision, after, recheck)
			if err == nil {
				err = s.deliver(ctx, p, &c, ids, q.Limit)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	more := c.Batch != "" || len(c.pending) > 0
	if !more {
		c.Started = time.Now().Unix()
	}
	id, err := s.advance(ctx, p, c)
	if err != nil {
		return nil, err
	}
	return object{"snapshot": c.Snapshot, "upserts": c.upserts, "removed": c.removed, "has_more": more, "next_cursor": id}, nil
}

func (s *Service) snapshot(ctx context.Context, p principal, c *checkpoint, q Changes) error {
	if q.InitialLimit != nil && *q.InitialLimit == 0 {
		return nil
	}
	return s.scan(ctx, &p, messageFilter{changes: &c.revision}, func(m model.Message, b model.Mailbox, gen string) bool {
		a := p.ruleSet.decide(m, b, nil)
		if a.Kind == "deny" || !active(m, b) {
			return true
		}
		if q.InitialLimit != nil {
			c.initial = append(c.initial, m.ID)
		}
		if len(c.upserts) < q.Limit {
			v := a.project(m, b, 200)
			c.updates[m.ID] = fingerprint(v, m, a)
			p.reads[m.ID] = gen
			c.upserts = append(c.upserts, v)
		} else {
			if len(c.pending) == 0 {
				p.reads[m.ID] = gen
			}
			c.pending = append(c.pending, m.ID)
		}
		return q.InitialLimit == nil || len(c.initial) < *q.InitialLimit
	})
}

// The ordinary path only touches the bounded log range. A rule or mailbox
// change also needs previously hidden IDs, plus sent IDs that disappeared.
func (s *Service) changedIDs(ctx context.Context, r revision, after int64, recheck bool) ([]string, error) {
	query := `SELECT message FROM message_changes WHERE seq>? AND seq<=? GROUP BY message ORDER BY min(seq)`
	args := []any{after, r.Seq}
	if recheck {
		if r.AfterSeq == nil {
			query = `SELECT id FROM messages WHERE received_at>=? AND id NOT IN (SELECT message FROM message_arrivals WHERE seq>?)`
			args = []any{r.Since, r.Seq}
		} else {
			query = `SELECT message FROM stream_initial WHERE stream=? UNION SELECT message FROM message_arrivals WHERE seq>? AND seq<=?`
			args = []any{r.Stream, *r.AfterSeq, r.Seq}
		}
		query += ` UNION SELECT message FROM members WHERE stream=? AND first<=? AND (last IS NULL OR last>?) ORDER BY 1`
		args = append(args, r.Stream, r.Number, r.Number)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Page directly through the immutable queue on continuation. For a new round
// pass bounded groups of IDs in memory and persist only the unconsumed suffix.
func (s *Service) deliver(ctx context.Context, p principal, c *checkpoint, ids []string, limit int) error {
	if c.Batch != "" {
		more, err := s.readChanges(ctx, p, c, limit,
			"SELECT pos,message FROM change_items WHERE batch=? AND pos>=?", c.Batch, c.Next)
		if !more {
			c.Batch, c.Next = "", 0
		}
		return err
	}
	for len(ids) > 0 {
		n := min(len(ids), 128)
		raw, _ := json.Marshal(ids[:n])
		more, err := s.readChanges(ctx, p, c, limit,
			"SELECT key AS pos,value AS message FROM json_each(?)", string(raw))
		if err != nil {
			return err
		}
		if more {
			c.pending = ids[c.Next:]
			c.Next = 0
			break
		}
		ids = ids[n:]
	}
	return nil
}

// Look ahead until one actual visible difference is found. Hidden activity
// alone must never set has_more or occupy a result slot.
func (s *Service) readChanges(ctx context.Context, p principal, c *checkpoint, limit int, source string, args ...any) (bool, error) {
	args = append(args, p.version, c.Stream, c.Number, c.Number, p.ruleSet.ID)
	scope := "m.received_at>=?"
	if c.AfterSeq == nil {
		args = append(args, c.Since)
	} else {
		scope = `(a.seq>? OR EXISTS(SELECT 1 FROM stream_initial i WHERE i.stream=? AND i.message=q.message))`
		args = append(args, *c.AfterSeq, c.Stream)
	}
	if !p.ruleSet.All {
		boxes, _ := json.Marshal(p.ruleSet.Mailboxes)
		scope += " AND m.mailbox_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(boxes))
	}
	rows, err := s.db.QueryContext(ctx, `WITH q AS (`+source+`)
 SELECT q.pos,q.message,coalesce(h.fingerprint,''),hex(v.generation),
 CASE WHEN b.status IN ('active','paused') AND (v.version IS NOT ? OR v.action IS NOT 'deny') THEN m.data END,
 coalesce(b.id,''),coalesce(b.address,''),coalesce(b.status,''),coalesce(b.scope,''),coalesce(b.start_utc,0)
 FROM q LEFT JOIN members h ON h.stream=? AND h.message=q.message AND h.first<=? AND (h.last IS NULL OR h.last>?)
 LEFT JOIN visibility v ON v.rule_set_id=? AND v.message_id=q.message
 LEFT JOIN message_arrivals a ON a.message=q.message
 LEFT JOIN messages m ON m.id=q.message AND `+scope+`
 LEFT JOIN mailboxes b ON b.id=m.mailbox_id
 ORDER BY q.pos`, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		found = true
		var pos int
		var id, old, gen string
		var data []byte
		var b model.Mailbox
		if err := rows.Scan(&pos, &id, &old, &gen, &data, &b.ID, &b.Address, &b.Status, &b.Scope, &b.StartUTC); err != nil {
			return false, err
		}
		var v object
		var fp string
		if data != nil {
			var m model.Message
			if err := json.Unmarshal(data, &m); err != nil {
				return false, err
			}
			if active(m, b) {
				a := p.ruleSet.decide(m, b, nil)
				if a.Kind != "deny" {
					v = a.project(m, b, 200)
					fp = fingerprint(v, m, a)
				}
			}
		}
		if old == fp {
			continue
		}
		if v != nil {
			p.reads[id] = gen
		}
		if len(c.upserts)+len(c.removed) == limit {
			c.Next = pos
			return true, nil
		}
		if v == nil {
			c.removed = append(c.removed, id)
		} else {
			c.updates[id] = fp
			c.upserts = append(c.upserts, v)
		}
	}
	if !found && rows.Err() == nil {
		// A continuation always starts at an existing queue item.
		return false, expired
	}
	return false, rows.Err()
}
