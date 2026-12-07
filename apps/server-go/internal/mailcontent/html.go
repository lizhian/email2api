package mailcontent

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

const (
	HTMLPolicyVersion       = 3
	maxInlineImageBytes     = 2 << 20
	maxDataURLMetadataBytes = 256
)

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

// CleanHTML embeds validated raster data URLs and raster images from fetched MIME parts.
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
				if image := inline.image(value); image != "" {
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
	trimmed := strings.TrimSpace(value)
	if len(trimmed) >= 4 && strings.EqualFold(trimmed[:4], "cid:") {
		return i.take(i.images[NormalizeCID(trimmed)])
	}
	return ""
}

func (i *inlineImages) image(value string) string {
	if image := i.cid(value); image != "" {
		return image
	}
	value = strings.TrimLeftFunc(value, unicode.IsSpace)
	scheme, rest, ok := strings.Cut(value, ":")
	if !ok || !strings.EqualFold(scheme, "data") {
		return ""
	}
	return i.take(parseRasterDataURL(rest, i.remaining))
}

func (i *inlineImages) take(image string) string {
	if image == "" || len(image) > i.remaining {
		return ""
	}
	i.remaining -= len(image)
	return image
}

func RasterType(kind string) bool {
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func RasterDataURL(kind string, data []byte) string {
	var valid bool
	switch kind {
	case "image/png":
		valid = bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
	case "image/jpeg":
		valid = bytes.HasPrefix(data, []byte("\xff\xd8\xff"))
	case "image/gif":
		valid = bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
	case "image/webp":
		valid = len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	}
	if !valid {
		return ""
	}
	return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func parseRasterDataURL(value string, remaining int) string {
	head := value[:min(len(value), maxDataURLMetadataBytes+1)]
	comma := strings.IndexByte(head, ',')
	if comma < 0 {
		return ""
	}
	metadata, payload := value[:comma], value[comma+1:]
	encoding := strings.LastIndexByte(metadata, ';')
	if encoding < 0 || !strings.EqualFold(strings.Trim(metadata[encoding+1:], " \t"), "base64") {
		return ""
	}
	kind, _, err := mime.ParseMediaType(metadata[:encoding])
	if kind == "image/jpg" {
		kind = "image/jpeg"
	}
	if err != nil || !RasterType(kind) {
		return ""
	}
	maxEncoded := min(base64.StdEncoding.EncodedLen(maxInlineImageBytes), remaining-len("data:")-len(kind)-len(";base64,"))
	if maxEncoded <= 0 {
		return ""
	}
	var encoded strings.Builder
	for j := range len(payload) {
		switch payload[j] {
		case ' ', '\t', '\r', '\n':
			continue
		}
		if encoded.Len() == maxEncoded {
			return ""
		}
		encoded.WriteByte(payload[j])
	}
	clean := encoded.String()
	padding := len(clean) - len(strings.TrimRight(clean, "="))
	if len(clean) == 0 || len(clean)%4 != 0 || padding > 2 || base64.StdEncoding.DecodedLen(len(clean))-padding > maxInlineImageBytes {
		return ""
	}
	data, err := base64.StdEncoding.Strict().DecodeString(clean)
	if err != nil {
		return ""
	}
	return RasterDataURL(kind, data)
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
