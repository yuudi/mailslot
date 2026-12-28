package access

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

func detailVersion(q Detail, format, body string) string {
	hash := sha256.New()
	_ = json.NewEncoder(hash).Encode([]any{q.ID, q.Format, q.StripQuotes, format})
	hash.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}

func renderDetailBody(m model.Message, q Detail) (string, string, error) {
	if m.HTML == "" {
		body := m.Text
		if q.Format == "text" {
			body = normalizeLineEndings(body)
		}
		if q.StripQuotes {
			body = stripPlainQuotes(body)
		}
		return body, "text", nil
	}

	if q.Format == "text" {
		body := normalizeLineEndings(m.Text)
		if body == "" || q.StripQuotes {
			doc, err := html.Parse(strings.NewReader(m.HTML))
			if err != nil {
				return "", "", err
			}
			fromHTML := normalizeLineEndings(model.HTMLText(doc))
			// Use structural filtering with text derived from HTML. Prefer
			// the stored text when there is an independent plain MIME part.
			if body == "" || body == fromHTML {
				body = fromHTML
				if q.StripQuotes && removeHTMLQuotes(doc) {
					body = normalizeLineEndings(model.HTMLText(doc))
				}
			}
		}
		if q.StripQuotes {
			body = stripPlainQuotes(body)
		}
		return body, "text", nil
	}

	body := m.HTML
	var err error
	if q.StripQuotes {
		body, err = stripHTMLQuotes(body)
		if err != nil {
			return "", "", err
		}
	}
	if q.Format == "markdown" {
		conv := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(), commonmark.NewCommonmarkPlugin(), table.NewTablePlugin()))
		body, err = conv.ConvertString(body)
	}
	return body, q.Format, err
}

func normalizeLineEndings(body string) string {
	return strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
}

var (
	replyAttribution = regexp.MustCompile(`(?i)^(On\s+.+\s+wrote:|在\s*.+写道[：:])\s*$`)
	replySeparator   = regexp.MustCompile(`(?i)^-{2,}\s*original message\s*-{2,}$`)
	replyHeader      = regexp.MustCompile(`(?i)^(from|sent|date|to|cc|subject):\s*\S`)
)

func stripPlainQuotes(body string) string {
	lines := strings.Split(normalizeLineEndings(body), "\n")
	var kept []string
	changed := false
	for i := 0; i < len(lines); {
		line := strings.TrimSpace(lines[i])
		if replySeparator.MatchString(line) {
			headers := make(map[string]bool)
			for _, candidate := range lines[i+1 : min(i+9, len(lines))] {
				if m := replyHeader.FindStringSubmatch(strings.TrimSpace(candidate)); m != nil {
					headers[strings.ToLower(m[1])] = true
				} else if len(headers) > 0 || strings.TrimSpace(candidate) != "" {
					break
				}
			}
			if headers["from"] && len(headers) >= 3 {
				changed = true
				break
			}
		}

		// An attribution can wrap across lines. Require a following quote
		// marker and stop at the first unquoted line to keep inline replies.
		nextLine := i + 1
		attribution := line
		for j := i + 1; j < len(lines) && j <= i+3; j++ {
			if replyAttribution.MatchString(attribution) {
				end := j
				for end < len(lines) && strings.TrimSpace(lines[end]) == "" {
					end++
				}
				if end < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[end]), ">") {
					for end < len(lines) {
						quoted := strings.TrimSpace(lines[end])
						if quoted != "" && !strings.HasPrefix(quoted, ">") {
							break
						}
						end++
					}
					nextLine = end
					changed = true
					break
				}
			}
			next := strings.TrimSpace(lines[j])
			if next == "" || strings.HasPrefix(next, ">") {
				break
			}
			attribution += " " + next
		}
		if nextLine == i+1 {
			kept = append(kept, lines[i])
		}
		i = nextLine
	}
	if !changed {
		return body
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n")
}

func stripHTMLQuotes(body string) (string, error) {
	// Preserve the representation of fragments when we serialize a change.
	t := html.NewTokenizer(strings.NewReader(body))
	document := false
	for {
		kind := t.Next()
		if kind == html.CommentToken || (kind == html.TextToken && strings.TrimSpace(string(t.Text())) == "") {
			continue
		}
		name, _ := t.TagName()
		document = kind == html.DoctypeToken || (kind == html.StartTagToken && (string(name) == "html" || string(name) == "head" || string(name) == "body"))
		break
	}

	var root *html.Node
	if document {
		doc, err := html.Parse(strings.NewReader(body))
		if err != nil {
			return "", err
		}
		root = doc
	} else {
		root = &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
		children, err := html.ParseFragment(strings.NewReader(body), root)
		if err != nil {
			return "", err
		}
		for _, child := range children {
			root.AppendChild(child)
		}
	}
	if !removeHTMLQuotes(root) {
		return body, nil
	}
	var out strings.Builder
	if document {
		if err := html.Render(&out, root); err != nil {
			return "", err
		}
	} else {
		for node := root.FirstChild; node != nil; node = node.NextSibling {
			if err := html.Render(&out, node); err != nil {
				return "", err
			}
		}
	}
	return out.String(), nil
}

func removeHTMLQuotes(root *html.Node) bool {
	changed := false
	for child := root.FirstChild; child != nil; {
		next := child.NextSibling
		if child.Type == html.ElementNode {
			marked := hasHTMLClass(child, "gmail_quote") || hasHTMLClass(child, "yahoo_quoted") ||
				(child.DataAtom == atom.Blockquote && strings.EqualFold(htmlAttribute(child, "type"), "cite"))
			if marked || child.DataAtom == atom.Blockquote {
				attribution := previousHTMLAttribution(child)
				if marked || attribution != nil {
					if attribution != nil {
						root.RemoveChild(attribution)
					}
					root.RemoveChild(child)
					changed = true
					child = next
					continue
				}
			}
		}
		if removeHTMLQuotes(child) {
			changed = true
		}
		child = next
	}
	return changed
}

func previousHTMLAttribution(node *html.Node) *html.Node {
	for previous := node.PrevSibling; previous != nil; previous = previous.PrevSibling {
		switch previous.Type {
		case html.CommentNode:
			continue
		case html.TextNode:
			if strings.TrimSpace(previous.Data) == "" {
				continue
			}
			if replyAttribution.MatchString(strings.TrimSpace(previous.Data)) {
				return previous
			}
		case html.ElementNode:
			if hasHTMLClass(previous, "gmail_attr") || hasHTMLClass(previous, "moz-cite-prefix") ||
				replyAttribution.MatchString(model.HTMLText(previous)) {
				return previous
			}
		}
		break
	}
	return nil
}

func hasHTMLClass(node *html.Node, class string) bool {
	for _, name := range strings.Fields(htmlAttribute(node, "class")) {
		if name == class {
			return true
		}
	}
	return false
}

func htmlAttribute(node *html.Node, key string) string {
	for _, attr := range node.Attr {
		if attr.Namespace == "" && attr.Key == key {
			return attr.Val
		}
	}
	return ""
}
