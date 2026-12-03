package httpapi

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/lizhian/email2api/apps/server-go/internal/jsstring"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

func smtpBodies(input string) (string, string) {
	context := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	children, err := html.ParseFragment(strings.NewReader(input), context)
	if err != nil {
		return "", ""
	}
	document := &html.Node{Type: html.DocumentNode}
	for _, child := range children {
		appendSMTPHTML(document, child)
	}
	var safe strings.Builder
	_ = html.Render(&safe, document)
	var plain smtpPlainText
	plain.visit(document, false)
	return safe.String(), jsstring.TrimSpace(plain.body.String())
}

func appendSMTPHTML(parent, node *html.Node) {
	if node.Namespace != "" {
		return
	}
	switch node.Type {
	case html.TextNode:
		parent.AppendChild(&html.Node{Type: html.TextNode, Data: node.Data})
		return
	case html.ElementNode:
		switch node.DataAtom {
		case atom.Script, atom.Style, atom.Textarea, atom.Option:
			return
		case atom.P, atom.Br, atom.H1, atom.H2, atom.H3, atom.Strong, atom.B, atom.Em, atom.I, atom.U, atom.S, atom.Strike,
			atom.Blockquote, atom.Hr, atom.Ul, atom.Ol, atom.Li, atom.A, atom.Table, atom.Thead, atom.Tbody, atom.Tfoot, atom.Tr, atom.Th, atom.Td:
			clean := &html.Node{Type: html.ElementNode, Data: node.Data, DataAtom: node.DataAtom}
			for _, attr := range node.Attr {
				if attr.Namespace != "" {
					continue
				}
				switch {
				case node.DataAtom == atom.A && (attr.Key == "title" || attr.Key == "href" && smtpLinkAllowed(attr.Val)):
					clean.Attr = append(clean.Attr, attr)
				case (node.DataAtom == atom.Td || node.DataAtom == atom.Th) && (attr.Key == "colspan" || attr.Key == "rowspan"):
					clean.Attr = append(clean.Attr, attr)
				case attr.Key == "style":
					if value := smtpTableStyle(node.DataAtom, attr.Val); value != "" {
						clean.Attr = append(clean.Attr, html.Attribute{Key: "style", Val: value})
					}
				}
			}
			parent.AppendChild(clean)
			parent = clean
		}
	default:
		return
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		appendSMTPHTML(parent, child)
	}
}

func smtpLinkAllowed(value string) bool {
	normalized := strings.TrimFunc(value, func(r rune) bool { return r <= ' ' })
	normalized = smtpURLNormalizer.Replace(normalized)
	if strings.HasPrefix(normalized, "//") {
		return false
	}
	link, err := url.Parse(normalized)
	return err == nil && (link.Scheme == "" || link.Scheme == "https" || link.Scheme == "http" || link.Scheme == "mailto")
}

var smtpURLNormalizer = strings.NewReplacer("\t", "", "\r", "", "\n", "", "\\", "/")

func smtpTableStyle(tag atom.Atom, raw string) string {
	var styles []string
	for declaration := range strings.SplitSeq(raw, ";") {
		key, value, _ := strings.Cut(declaration, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch tag {
		case atom.Table:
			if key == "border-collapse" && value == "collapse" || key == "width" && value == "100%" || key == "table-layout" && value == "fixed" {
				styles = append(styles, key+":"+value)
			}
		case atom.Th, atom.Td:
			if key == "border" && strings.EqualFold(value, "1px solid #d1d5db") || key == "padding" && value == "6px 8px" || key == "vertical-align" && value == "top" ||
				tag == atom.Th && (key == "background-color" && strings.EqualFold(value, "#f3f4f6") || key == "text-align" && value == "left") {
				styles = append(styles, key+":"+value)
			}
		}
	}
	return strings.Join(styles, ";")
}

type smtpPlainText struct {
	body   strings.Builder
	breaks int
	space  bool
}

func (plain *smtpPlainText) lineBreak(count int) {
	plain.breaks = max(plain.breaks, count)
	plain.space = false
}

func (plain *smtpPlainText) write(text string) {
	for _, r := range text {
		switch r {
		case '\t', '\r', '\n', '\f', ' ':
			plain.space = true
		case '\u200b':
		default:
			if plain.body.Len() > 0 {
				if plain.breaks != 0 {
					plain.body.WriteString(strings.Repeat("\n", plain.breaks))
				} else if plain.space {
					plain.body.WriteByte(' ')
				}
			}
			plain.space, plain.breaks = false, 0
			plain.body.WriteRune(r)
		}
	}
}

func (plain *smtpPlainText) visit(node *html.Node, upper bool) {
	if node.Type == html.TextNode {
		text := node.Data
		if upper {
			text = strings.ToUpper(text)
		}
		plain.write(text)
		return
	}
	spacing := 0
	switch node.DataAtom {
	case atom.Br:
		plain.lineBreak(plain.breaks + 1)
		return
	case atom.P, atom.Ul, atom.Ol, atom.Hr, atom.Blockquote:
		spacing = 2
	case atom.H1, atom.H2, atom.H3:
		spacing, upper = 3, true
	}
	if spacing > 0 {
		plain.lineBreak(spacing)
	}
	switch node.DataAtom {
	case atom.Hr:
		plain.write(strings.Repeat("-", 40))
	case atom.Blockquote:
		plain.write("> ")
	}
	start := plain.body.Len()
	item := 0
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.DataAtom == atom.Li && (node.DataAtom == atom.Ul || node.DataAtom == atom.Ol) {
			plain.lineBreak(1)
			item++
			if node.DataAtom == atom.Ul {
				plain.write("* ")
			} else {
				plain.write(strconv.Itoa(item) + ". ")
			}
		}
		plain.visit(child, upper)
	}
	if node.DataAtom == atom.A {
		for _, attr := range node.Attr {
			if attr.Key != "href" {
				continue
			}
			href := strings.TrimPrefix(attr.Val, "mailto:")
			text := strings.TrimSpace(plain.body.String()[start:])
			if href != "" && !strings.HasPrefix(href, "#") && href != text {
				if text == "" {
					plain.write(href)
				} else {
					plain.write(" [" + href + "]")
				}
			}
		}
	}
	if spacing > 0 {
		plain.lineBreak(spacing)
	}
}
