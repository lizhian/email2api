package imapmail

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"golang.org/x/net/html"
)

const (
	// shortcut: bound a single message in memory, stream MIME parsing if larger messages are needed.
	maxMessageTextBytes = 32 << 20
	maxMessageTextParts = 8
	maxImageBytes       = 2 << 20
	maxImagesBytes      = 5 << 20
)

var errBodySize = errors.New("IMAP message body exceeds its size limit")

type bodyPart struct {
	section                      *imap.FetchItemBodySection
	kind, encoding, charset, cid string
}

type bodyPlan struct {
	parts       []bodyPart
	attachments []mailcontent.Attachment
	textBytes   uint64
}

var mimeType = regexp.MustCompile(`^[a-z0-9!#$&^_.+-]+/[a-z0-9!#$&^_.+-]+$`)

func planBody(root imap.BodyStructure) bodyPlan {
	plan := bodyPlan{attachments: []mailcontent.Attachment{}}
	var textCount, imageCount, imageBytes, unnamed int
	var walk func(imap.BodyStructure, []int, bool)
	walk = func(node imap.BodyStructure, path []int, related bool) {
		kind := node.MediaType()
		disposition := ""
		if d := node.Disposition(); d != nil {
			disposition = strings.ToLower(d.Value)
		}
		if multipart, ok := node.(*imap.BodyStructureMultiPart); ok {
			filename := ""
			if d := node.Disposition(); d != nil {
				filename = strings.TrimSpace(d.Params["filename"])
			}
			if filename == "" && multipart.Extended != nil {
				filename = strings.TrimSpace(multipart.Extended.Params["name"])
			}
			if (disposition == "attachment" || filename != "") && len(path) > 0 {
				if filename == "" {
					unnamed++
					filename = fmt.Sprintf("附件-%d", unnamed)
				}
				plan.attachments = append(plan.attachments, attachment(path, filename, kind, "", nil))
				return
			}
			for i, child := range multipart.Children {
				walk(child, append(path, i+1), related || kind == "multipart/related")
			}
			return
		}
		part := node.(*imap.BodyStructureSinglePart)
		if len(path) == 0 {
			path = []int{1}
		}
		filename := strings.TrimSpace(part.Filename())
		if decoded, err := (&mime.WordDecoder{CharsetReader: charset.Reader}).DecodeHeader(filename); err == nil {
			filename = strings.TrimSpace(decoded)
		}
		cid := mailcontent.NormalizeCID(part.ID)
		inline := strings.HasPrefix(kind, "image/") && disposition != "attachment" &&
			(disposition == "inline" || (cid != "" && (related || filename == "")))
		section := &imap.FetchItemBodySection{Part: append([]int(nil), path...), Peek: true}
		if inline {
			if cid != "" && rasterType(kind) && part.Size > 0 && part.Size <= maxImageBytes &&
				imageCount < 32 && imageBytes+int(part.Size) <= maxImagesBytes {
				plan.parts = append(plan.parts, bodyPart{section, kind, part.Encoding, "", cid})
				imageCount++
				imageBytes += int(part.Size)
			}
			return
		}
		if filename != "" || disposition == "attachment" {
			if filename == "" {
				unnamed++
				filename = fmt.Sprintf("附件-%d", unnamed)
			}
			plan.attachments = append(plan.attachments, attachment(path, filename, kind, part.Encoding, &part.Size))
			return
		}
		if textCount < maxMessageTextParts && (kind == "text/plain" || kind == "text/html") {
			plan.parts = append(plan.parts, bodyPart{section, kind, part.Encoding, part.Params["charset"], ""})
			plan.textBytes += uint64(part.Size)
			textCount++
		}
		if embedded := part.MessageRFC822; embedded != nil && embedded.BodyStructure != nil {
			if _, single := embedded.BodyStructure.(*imap.BodyStructureSinglePart); single {
				path = append(path, 1)
			}
			walk(embedded.BodyStructure, path, related)
		}
	}
	walk(root, nil, false)
	return plan
}

func attachment(path []int, filename, kind, encoding string, size *uint32) mailcontent.Attachment {
	if !mimeType.MatchString(kind) {
		kind = "application/octet-stream"
	}
	part := sectionNumber(path)
	digest := sha256.Sum256([]byte(part))
	return mailcontent.Attachment{ID: base64.RawURLEncoding.EncodeToString(digest[:12]), Part: part,
		Filename: filename, ContentType: kind, Size: size, Encoding: strings.ToLower(encoding)}
}

func sectionNumber(path []int) string {
	var sections []string
	for _, number := range path {
		sections = append(sections, strconv.Itoa(number))
	}
	return strings.Join(sections, ".")
}

func rasterType(kind string) bool {
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func rasterURL(kind string, data []byte) string {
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

func decodePart(data []byte, part bodyPart, limit int) ([]byte, error) {
	var reader io.Reader = bytes.NewReader(data)
	switch strings.ToLower(part.encoding) {
	case "base64":
		// MIME base64 may contain whitespace beyond CRLF.
		data = bytes.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, data)
		reader = base64.NewDecoder(base64.StdEncoding, bytes.NewReader(data))
	case "quoted-printable":
		reader = quotedprintable.NewReader(reader)
	}
	if part.charset != "" && !strings.EqualFold(part.charset, "utf-8") {
		if decoder, err := charset.Reader(part.charset, reader); err == nil {
			reader = decoder
		}
	}
	decoded, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if len(decoded) > limit {
		return nil, errBodySize
	}
	return decoded, err
}

func fetchContent(client *imapclient.Client, row metadata, plan bodyPlan) (*mailcontent.Content, error) {
	if plan.textBytes > maxMessageTextBytes {
		return nil, errBodySize
	}
	if len(plan.parts) == 0 {
		return renderContent(row, plan, nil)
	}
	var sections []*imap.FetchItemBodySection
	for _, part := range plan.parts {
		sections = append(sections, part.section)
	}
	cmd := client.Fetch(imap.UIDSetNum(row.uid), &imap.FetchOptions{UID: true, BodySection: sections})
	defer cmd.Close()
	response := cmd.Next()
	if response == nil {
		if err := cmd.Close(); err != nil {
			return nil, err
		}
		return nil, errIncompleteFetch
	}
	data := make([][]byte, len(plan.parts))
	var uid imap.UID
	var literalErr error
	textRemaining, imageRemaining := maxMessageTextBytes, maxImagesBytes
	for item := response.Next(); item != nil; item = response.Next() {
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			uid = item.UID
		case imapclient.FetchItemDataBodySection:
			if literalErr != nil {
				continue
			}
			for i, part := range plan.parts {
				if item.MatchCommand(part.section) {
					if data[i] != nil {
						literalErr = errIncompleteFetch
						break
					}
					remaining, perPart := &textRemaining, maxMessageTextBytes
					if part.cid != "" {
						remaining, perPart = &imageRemaining, maxImageBytes
					}
					data[i], literalErr = readLiteral(item.Literal, min(*remaining, perPart))
					*remaining -= len(data[i])
					break
				}
			}
		}
	}
	extra := cmd.Next() != nil
	if err := cmd.Close(); err != nil {
		return nil, err
	}
	if literalErr != nil {
		return nil, literalErr
	}
	if uid != row.uid || extra {
		return nil, errIncompleteFetch
	}
	return renderContent(row, plan, data)
}

func renderContent(row metadata, plan bodyPlan, data [][]byte) (*mailcontent.Content, error) {
	env := row.envelope
	subject := strings.TrimSpace(env.Subject)
	if subject == "" {
		subject = "（无主题）"
	}
	content := &mailcontent.Content{
		HTMLPolicyVersion: mailcontent.HTMLPolicyVersion, AttachmentMetadataVersion: mailcontent.AttachmentMetadataVersion,
		Subject: subject, From: addresses(env.From), To: addresses(env.To), CC: addresses(env.Cc), Attachments: plan.attachments,
	}
	var text, rich strings.Builder
	images := make(map[string]string)
	imageBytes := 0
	textRemaining := maxMessageTextBytes
	for i, part := range plan.parts {
		if data[i] == nil {
			return nil, errIncompleteFetch
		}
		limit := textRemaining
		if part.cid != "" {
			limit = min(maxImageBytes, maxImagesBytes-imageBytes)
		}
		decoded, err := decodePart(data[i], part, limit)
		if err != nil {
			// Some nonconforming senders declare bad transfer encoding; preserve the text
			// and ignore any image whose bytes cannot be authenticated by its signature.
			if part.cid != "" {
				continue
			}
			if errors.Is(err, errBodySize) {
				return nil, err
			}
			decoded = data[i]
		}
		if part.cid != "" {
			if uri := rasterURL(part.kind, decoded); uri != "" {
				images[part.cid] = uri
				imageBytes += len(decoded)
			}
			continue
		}
		value := strings.ToValidUTF8(string(decoded), "\uFFFD")
		textRemaining -= len(value)
		if textRemaining < 0 {
			return nil, errBodySize
		}
		if part.kind == "text/html" {
			rich.WriteString(value)
		} else {
			text.WriteString(value)
			text.WriteByte('\n')
		}
	}
	content.Text = strings.TrimSpace(text.String())
	if rich.Len() != 0 {
		safe := mailcontent.CleanHTML(rich.String(), images)
		content.HTML = &safe
		if content.Text == "" && safe != "" {
			if doc, err := html.Parse(strings.NewReader(safe)); err == nil {
				content.Text = strings.TrimSpace(mailcontent.HTMLText(doc))
			}
		}
	}
	content.Preview = previewText(content.Text)
	return content, nil
}

func previewText(text string) string {
	var units [181]uint16
	preview := units[:0]
	for word := range strings.FieldsSeq(text) {
		if len(preview) != 0 {
			preview = append(preview, ' ')
		}
		for _, r := range word {
			preview = utf16.AppendRune(preview, r)
			if len(preview) >= 180 {
				return string(utf16.Decode(preview[:180]))
			}
		}
	}
	return string(utf16.Decode(preview))
}

func addresses(values []imap.Address) []mailcontent.Address {
	result := make([]mailcontent.Address, 0, len(values))
	for _, value := range values {
		if address := value.Addr(); address != "" {
			result = append(result, mailcontent.Address{Name: value.Name, Address: address})
		}
	}
	return result
}
