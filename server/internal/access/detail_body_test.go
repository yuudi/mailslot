package access

import (
	"reflect"
	"strings"
	"testing"

	"github.com/yuudi/mailslot/server/internal/model"
)

func TestDetailTextPagesAndVersion(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	m := x.put(model.Message{
		RemoteID: "text-version", Text: "你😊好\r\nOn Tue, Pat wrote:\r\n> old",
		HTML: "<p>HTML alternative</p>",
	})
	page := x.call("get_email", object{"id": m.ID, "format": "text", "strip_quotes": true, "limit": 2})
	version, ok := page["version"].(string)
	if !ok || version == "" || page["body"] != "你😊" || page["format"] != "text" || page["total_length"] != float64(3) || page["next_offset"] != float64(2) {
		t.Fatal(page)
	}
	next := object{"id": m.ID, "format": "text", "strip_quotes": true, "offset": page["next_offset"], "version": version}
	if got := x.call("get_email", next); got["body"] != "好" || got["version"] != version || got["has_more"] != false {
		t.Fatal(got)
	}
	x.fail("get_email", object{"id": m.ID, "format": "text", "offset": 2, "version": version}, "content_changed")
	x.fail("get_email", object{"id": m.ID, "format": "html", "strip_quotes": true, "offset": 2, "version": version}, "content_changed")
	other := x.put(model.Message{RemoteID: "another", Text: m.Text, HTML: m.HTML})
	x.fail("get_email", object{"id": other.ID, "format": "text", "strip_quotes": true, "offset": 2, "version": version}, "content_changed")

	m.Subject = "Changed metadata"
	m = x.put(m)
	if got := x.call("get_email", next); got["version"] != version || got["subject"] != m.Subject {
		t.Fatal(got)
	}
	if got := x.call("get_email", object{"id": m.ID, "format": "text"}); got["body"] != "你😊好\nOn Tue, Pat wrote:\n> old" || got["version"] == version {
		t.Fatal(got)
	}
	m.Text = "新"
	x.put(m)
	x.fail("get_email", next, "content_changed")
	delete(next, "version")
	x.fail("get_email", next, "invalid_request")
}

func TestDetailVersionDoesNotDisclosePartialBody(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	m := x.put(model.Message{RemoteID: "partial-version", Text: "old body"})
	full := x.call("get_email", object{"id": m.ID})
	x.set(Action{Kind: "partial", Fields: []string{"subject"}})
	base := x.call("get_email", object{"id": m.ID})
	page := x.call("get_email", object{"id": m.ID, "offset": 4, "version": full["version"]})
	if !reflect.DeepEqual(base, page) || page["version"] != nil || page["body"] != nil {
		t.Fatal(page)
	}
}

func TestDetailStripsRecognizedHTMLQuotes(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	m := x.put(model.Message{
		RemoteID: "html-quotes",
		HTML:     `<p>你好</p><blockquote>authored quotation</blockquote><div class="gmail_attr">On Tuesday, Pat wrote:</div><div class="gmail_quote"><p>old Gmail</p></div><blockquote type="cite">old cite</blockquote><p>inline answer</p>`,
	})
	plain := x.call("get_email", object{"id": m.ID, "format": "text", "strip_quotes": true})
	if plain["body"] != "你好\nauthored quotation\ninline answer" {
		t.Fatal(plain)
	}
	for _, format := range []string{"markdown", "html"} {
		t.Run(format, func(t *testing.T) {
			page := x.call("get_email", object{"id": m.ID, "format": format, "strip_quotes": true})
			body := page["body"].(string)
			for _, kept := range []string{"你好", "authored quotation", "inline answer"} {
				if !strings.Contains(body, kept) {
					t.Fatal(page)
				}
			}
			for _, removed := range []string{"wrote:", "old Gmail", "old cite"} {
				if strings.Contains(body, removed) {
					t.Fatal(page)
				}
			}
			if format == "html" && body != "<p>你好</p><blockquote>authored quotation</blockquote><p>inline answer</p>" {
				t.Fatal(page)
			}
		})
	}
}

func TestStripPlainQuotes(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"inline", "Intro\nOn Tuesday,\nPat wrote:\n\n> old\n> history\n\nMy answer", "Intro\nMy answer"},
		{"outlook", "Intro\n\n-----Original Message-----\nFrom: Pat\nSent: Today\nTo: Reader\nSubject: Subject\n\nOld body", "Intro"},
		{"Chinese attribution", "回复\n在 2026 年 1 月 2 日，张三写道：\n> 上一封", "回复"},
		{"generic quotation", "Intro\r\n> quotation", "Intro\r\n> quotation"},
		{"ambiguous separator", "Intro\n-----Original Message-----\nNew content", "Intro\n-----Original Message-----\nNew content"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripPlainQuotes(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
