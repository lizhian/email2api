package mailcontent

import (
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

const HTMLPolicyVersion = 2

const allowedTags = " a address article aside b big blockquote br center code col colgroup dd div dl dt em figcaption figure font footer h1 h2 h3 h4 h5 h6 header hr i img li main ol p pre s section small span strike strong style sub sup table tbody td tfoot th thead tr u ul "
const hiddenTags = " script textarea option title iframe object svg math template xmp noembed noframes noscript "

var tagAttributes = map[string]string{
	"a": " name ", "col": " span width ", "colgroup": " span width ", "font": " color face size ",
	"img": " alt width height ", "ol": " start type reversed ", "li": " value ",
	"table": " align bgcolor border cellpadding cellspacing height width ",
	"tbody": " align valign ", "td": " align bgcolor colspan height rowspan valign width ",
	"tfoot": " align valign ", "th": " align bgcolor colspan height rowspan scope valign width ",
	"thead": " align valign ", "tr": " align bgcolor height valign ",
}

func listed(set, value string) bool {
	return value != "" && !strings.ContainsAny(value, " \t\r\n\f") && strings.Contains(set, " "+value+" ")
}

func NormalizeCID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimPrefix(value, "cid:")
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, "<"), ">"))
}

// CleanHTML accepts only raster image URLs generated from fetched MIME parts.
func CleanHTML(value string, images map[string]string) string {
	tokens := html.NewTokenizer(strings.NewReader(value))
	inline := &inlineImages{images: images, remaining: 10 << 20}
	var out strings.Builder
	var open []string
	var hidden string
	var hiddenDepth int
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			if tokens.Err() != io.EOF {
				return ""
			}
			break
		}
		token := tokens.Token()
		tag := token.Data
		if hiddenDepth > 0 {
			if tag == hidden && kind == html.StartTagToken {
				hiddenDepth++
			} else if tag == hidden && kind == html.EndTagToken {
				hiddenDepth--
			}
			continue
		}
		if kind == html.TextToken {
			if len(open) > 0 && open[len(open)-1] == "style" {
				out.WriteString(safeCSS(token.Data, inline))
			} else {
				out.WriteString(html.EscapeString(token.Data))
			}
			continue
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken && kind != html.EndTagToken {
			continue
		}
		if listed(hiddenTags, tag) {
			if kind == html.StartTagToken {
				hidden, hiddenDepth = tag, 1
			}
			continue
		}
		if tag == "html" || tag == "body" {
			tag = "div"
		}
		if !listed(allowedTags, tag) {
			continue
		}
		if kind == html.EndTagToken {
			for i, current := range slices.Backward(open) {
				if current != tag {
					continue
				}
				for _, current := range slices.Backward(open[i:]) {
					out.WriteString("</" + current + ">")
				}
				open = open[:i]
				break
			}
			continue
		}
		out.WriteString("<" + tag)
		seen := make(map[string]bool)
		for _, attr := range token.Attr {
			key, value := attr.Key, attr.Val
			if seen[key] {
				continue
			}
			seen[key] = true
			switch {
			case key == "href" && tag == "a":
				if link := safeURL(value, true); link != "" {
					writeAttr(&out, "data-safe-href", link)
				}
			case key == "src" && tag == "img":
				if image := inline.cid(value); image != "" {
					writeAttr(&out, "src", image)
				} else if link := safeURL(value, false); link != "" {
					writeAttr(&out, "data-remote-src", link)
				}
			case key == "style":
				if css := safeCSS(value, inline); css != "" {
					writeAttr(&out, key, css)
				}
			case listed(" class id title dir lang role ", key), listed(tagAttributes[tag], key),
				strings.HasPrefix(key, "aria-") && ariaAttr.MatchString(key):
				writeAttr(&out, key, value)
			}
		}
		if listed(" br col hr img ", tag) {
			out.WriteString(" />")
		} else if kind == html.SelfClosingTagToken && tag != "style" {
			out.WriteString("></" + tag + ">")
		} else {
			out.WriteByte('>')
			open = append(open, tag)
		}
	}
	for _, current := range slices.Backward(open) {
		out.WriteString("</" + current + ">")
	}
	return out.String()
}

var ariaAttr = regexp.MustCompile(`^aria-[a-z0-9-]+$`)

func writeAttr(out *strings.Builder, key, value string) {
	out.WriteString(" " + key + "=\"" + html.EscapeString(value) + "\"")
}

func safeURL(value string, mailto bool) string {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "\\") || strings.ContainsFunc(value, unicode.IsControl) {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return ""
	}
	switch parsed.Scheme {
	case "http", "https":
		if parsed.Hostname() != "" {
			if parsed.Path == "" {
				parsed.Path = "/"
			}
			return parsed.String()
		}
	case "mailto":
		if mailto && parsed.Opaque != "" {
			return parsed.String()
		}
	}
	return ""
}

type inlineImages struct {
	images    map[string]string
	remaining int
}

func (i *inlineImages) cid(value string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "cid:") {
		image := i.images[NormalizeCID(value)]
		if len(image) <= i.remaining {
			i.remaining -= len(image)
			return image
		}
	}
	return ""
}

var (
	cssComment  = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssURL      = regexp.MustCompile(`(?i)\burl\(([^()]*)\)`)
	cssFunction = regexp.MustCompile(`(?i)([a-z_][a-z0-9_-]*)\(`)
	cssAtRule   = regexp.MustCompile(`(?i)@[a-z-]+`)
)

func safeCSS(value string, images *inlineImages) string {
	// shortcut: keep common CSS and generated CID URLs, use a CSS parser before expanding the accepted syntax.
	if strings.ContainsAny(value, "\\<>\x00") {
		return ""
	}
	value = cssComment.ReplaceAllString(value, "")
	if strings.Contains(value, "/*") {
		return ""
	}
	syntax := cssURL.ReplaceAllString(value, "none")
	for _, rule := range cssAtRule.FindAllString(syntax, -1) {
		if !strings.EqualFold(rule, "@media") {
			return ""
		}
	}
	for _, function := range cssFunction.FindAllStringSubmatch(syntax, -1) {
		if !listed(" rgb rgba hsl hsla calc min max clamp var repeat minmax linear-gradient radial-gradient translate translatex translatey scale rotate ", strings.ToLower(function[1])) {
			return ""
		}
	}
	return cssURL.ReplaceAllStringFunc(value, func(match string) string {
		src := strings.Trim(strings.TrimSpace(cssURL.FindStringSubmatch(match)[1]), "\"'")
		if image := images.cid(src); image != "" {
			return "url(" + image + ")"
		}
		return "none"
	})
}
