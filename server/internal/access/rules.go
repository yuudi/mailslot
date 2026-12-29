package access

import (
	"errors"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

type object = map[string]any
type RuleSet struct {
	ID         string               `json:"id"`
	Name       string               `json:"name"`
	All        bool                 `json:"all"`
	Mailboxes  []string             `json:"mailboxes"`
	PerMailbox bool                 `json:"per_mailbox"`
	Global     RuleGroup            `json:"global"`
	Overrides  map[string]RuleGroup `json:"overrides"`
}
type RuleGroup struct {
	Rules   []Rule `json:"rules"`
	Default Action `json:"default"`
}
type Rule struct {
	Name       string      `json:"name"`
	Enabled    bool        `json:"enabled"`
	Mode       string      `json:"mode"`
	Conditions []Condition `json:"conditions"`
	Action     Action      `json:"action"`
}
type Action struct {
	Kind   string   `json:"kind"`
	Fields []string `json:"fields"`
}
type Condition struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
	re    *regexp.Regexp
}

var invalidRule = errors.New("invalid_rule")
var deny = Action{Kind: "deny"}
var operators = map[string]string{
	"from": "exact domain contains regex", "to": "exact domain contains regex", "cc": "exact domain contains regex",
	"subject": "exact contains regex", "text": "contains regex", "mailbox": "exact", "folder": "exact contains", "label": "exact contains", "attachment": "exists name type regex",
}

func (a Action) valid() bool {
	for _, f := range a.Fields {
		switch f {
		case "from", "mailbox", "folders", "subject", "attachments":
		default:
			return false
		}
	}
	return a.Kind == "deny" || a.Kind == "partial" || a.Kind == "allow"
}
func (rs *RuleGroup) compile() error {
	if rs.Default.Kind == "" {
		rs.Default = deny
	}
	if !rs.Default.valid() {
		return invalidRule
	}
	if rs.Rules == nil {
		rs.Rules = []Rule{}
	}
	for _, r := range rs.Rules {
		if !r.Action.valid() || len(r.Conditions) == 0 || (r.Mode != "and" && r.Mode != "or") {
			return invalidRule
		}
		for i := range r.Conditions {
			c := &r.Conditions[i]
			if !slices.Contains(strings.Fields(operators[c.Field]), c.Op) || c.Value == "" {
				return invalidRule
			}
			switch c.Op {
			case "regex":
				re, err := regexp.Compile(c.Value)
				if err != nil {
					return invalidRule
				}
				c.re = re
			case "exists":
				if c.Value != "true" && c.Value != "false" {
					return invalidRule
				}
			}
		}
	}
	return nil
}
func (r *RuleSet) compile() error {
	if r.Mailboxes == nil {
		r.Mailboxes = []string{}
	}
	if r.Overrides == nil {
		r.Overrides = map[string]RuleGroup{}
	}
	for id, v := range r.Overrides {
		if err := v.compile(); err != nil {
			return err
		}
		r.Overrides[id] = v
	}
	r.PerMailbox = r.PerMailbox || len(r.Overrides) > 0
	return r.Global.compile()
}
func (r RuleSet) includes(id string) bool { return r.All || slices.Contains(r.Mailboxes, id) }

func address(v string) string {
	if a, e := mail.ParseAddress(v); e == nil {
		return a.Address
	}
	return v
}
func contains(s, q string) bool { return strings.Contains(strings.ToLower(s), strings.ToLower(q)) }
func (c Condition) match(m model.Message, b model.Mailbox) string {
	var values []string
	switch c.Field {
	case "mailbox":
		values = []string{b.ID, b.Address}
	case "folder":
		values = m.Folders
	case "label":
		values = m.Labels
	default:
		// MIME parse errors make content-based conditions indeterminate.
		if m.ParseError {
			return "unknown"
		}
		switch c.Field {
		case "from":
			values = []string{m.From}
		case "to":
			values = m.To
		case "cc":
			values = m.CC
		case "subject":
			values = []string{m.Subject}
		case "text":
			values = []string{m.Text}
		case "attachment":
			if c.Op == "exists" {
				if (c.Value == "true") == (len(m.Attachments) > 0) {
					return "match"
				}
				return "miss"
			}
			for _, a := range m.Attachments {
				if c.Op == "type" {
					values = append(values, a.Type)
				} else {
					values = append(values, a.Name)
				}
			}
		}
	}
	for _, v := range values {
		var ok bool
		switch c.Op {
		case "regex":
			ok = c.re.MatchString(v)
		case "contains", "name":
			ok = contains(v, c.Value)
		case "exact", "type":
			if c.Field == "from" || c.Field == "to" || c.Field == "cc" {
				v = address(v)
			}
			ok = strings.EqualFold(v, c.Value)
		case "domain":
			ok = strings.HasSuffix(strings.ToLower(address(v)), "@"+strings.ToLower(c.Value))
		}
		if ok {
			return "match"
		}
	}
	return "miss"
}

func (r Rule) evaluate(m model.Message, b model.Mailbox) string {
	if !r.Enabled {
		return "disabled"
	}
	decisive, other := "miss", "match"
	if r.Mode == "or" {
		decisive, other = other, decisive
	}
	for _, c := range r.Conditions {
		result := c.match(m, b)
		if result == decisive {
			return decisive
		}
		if result == "unknown" {
			other = "unknown"
		}
	}
	return other
}

func (r RuleSet) rulesFor(id string) RuleGroup {
	if !r.includes(id) {
		return RuleGroup{Default: deny}
	}
	if rs, ok := r.Overrides[id]; ok {
		return rs
	}
	return r.Global
}

// A statically denied account cannot contribute even if new mail arrives.
func (rs RuleGroup) canRead() bool {
	if rs.Default.Kind != "deny" {
		return true
	}
	return slices.ContainsFunc(rs.Rules, func(rule Rule) bool { return rule.Enabled && rule.Action.Kind != "deny" })
}

func (rs RuleGroup) canDiscloseMailbox() bool {
	if rs.Default.shows("mailbox") {
		return true
	}
	return slices.ContainsFunc(rs.Rules, func(rule Rule) bool { return rule.Enabled && rule.Action.shows("mailbox") })
}

func (r RuleSet) decide(m model.Message, b model.Mailbox, trace *[]object) Action {
	rs := r.rulesFor(b.ID)
	for _, rule := range rs.Rules {
		result := rule.evaluate(m, b)
		if trace != nil {
			*trace = append(*trace, object{"name": rule.Name, "result": result})
		}
		switch result {
		case "match":
			return rule.Action
		case "unknown":
			return deny
		}
	}
	return rs.Default
}

func date(sec int64) string { return time.Unix(sec, 0).UTC().Format(time.RFC3339) }
func (a Action) shows(f string) bool {
	return a.Kind == "allow" || a.Kind == "partial" && slices.Contains(a.Fields, f)
}

// Build all external records from an allowlist. Remote provider IDs and local
// parser state must never appear in a tool result.
func (a Action) project(m model.Message, b model.Mailbox, snippet int) object {
	if a.Kind == "deny" {
		return nil
	}
	v := object{"id": m.ID, "received_at": date(m.ReceivedAt)}
	if a.shows("mailbox") {
		v["mailbox_id"] = b.ID
		v["mailbox"] = b.Address
	}
	if a.shows("folders") {
		v["folders"] = m.Folders
		v["labels"] = m.Labels
	}
	if a.shows("from") {
		v["from"] = m.From
	}
	if a.shows("subject") {
		v["subject"] = m.Subject
	}
	if a.shows("attachments") {
		aa := []object{}
		for _, at := range m.Attachments {
			item := object{"name": at.Name, "type": at.Type, "size": at.Size}
			if a.Kind == "allow" {
				item["id"] = at.ID
				item["reference"] = at.Reference
			}
			aa = append(aa, item)
		}
		v["attachments"] = aa
	}
	if a.Kind == "allow" {
		v["to"] = m.To
		v["cc"] = m.CC
		if m.SentAt != 0 {
			v["sent_at"] = date(m.SentAt)
		}
		if snippet > 0 {
			body := []rune(m.Text)
			v["snippet"] = string(body[:min(len(body), snippet)])
		}
	}
	return v
}
