package imapmail

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

var (
	ErrAttachmentMissing = errors.New("remote MIME part missing")
	ErrAttachmentLarge   = errors.New("attachment exceeds size limit")
)

func StreamAttachment(client *imapclient.Client, cancel context.CancelFunc, uid uint32, attachment mailcontent.Attachment, maximum int64,
	stream func(contentType string, source io.Reader) error) error {
	var part []int
	for _, number := range strings.Split(attachment.Part, ".") {
		value, err := strconv.ParseUint(number, 10, 31)
		if err != nil || value == 0 {
			return ErrAttachmentMissing
		}
		part = append(part, int(value))
	}
	body := &imap.FetchItemBodySection{Part: part, Peek: true}
	header := &imap.FetchItemBodySection{Part: part, Peek: true, Specifier: imap.PartSpecifierMIME}
	if attachment.Part == "1" {
		var structure imap.BodyStructure
		err := attachmentItems(client, cancel, uid, &imap.FetchOptions{BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}, func(item imapclient.FetchItemData) error {
			if value, ok := item.(imapclient.FetchItemDataBodyStructure); ok {
				structure = value.BodyStructure
			}
			return nil
		})
		if err != nil {
			return err
		}
		if structure == nil {
			return ErrAttachmentMissing
		}
		if _, single := structure.(*imap.BodyStructureSinglePart); single {
			body.Part, body.Specifier = nil, imap.PartSpecifierText
			header.Part, header.Specifier = nil, imap.PartSpecifierHeader
		}
	}
	contentType := attachment.ContentType
	encoding := strings.ToLower(attachment.Encoding)
	var textCharset string
	var flowed, deleteSpace bool
	_, err := attachmentSection(client, cancel, uid, header, func(literal imap.LiteralReader) error {
		data, err := readLiteral(literal, 64<<10)
		if err != nil {
			return err
		}
		fields, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(data))).ReadMIMEHeader()
		if err != nil {
			return err
		}
		if value := fields.Get("Content-Type"); value != "" {
			var params map[string]string
			contentType, params, _ = mime.ParseMediaType(value)
			disposition, _, _ := mime.ParseMediaType(fields.Get("Content-Disposition"))
			if (disposition == "" || disposition == "inline") &&
				(contentType == "text/plain" || contentType == "text/html" || contentType == "text/x-amp-html") {
				textCharset = strings.ToLower(params["charset"])
				flowed = strings.EqualFold(params["format"], "flowed")
				deleteSpace = strings.EqualFold(params["delsp"], "yes")
			}
		}
		if value := fields.Get("Content-Transfer-Encoding"); value != "" {
			value, _, _ = strings.Cut(value, "(")
			encoding = strings.ToLower(strings.TrimSpace(value))
		}
		return nil
	})
	if err != nil {
		return err
	}
	found, err := attachmentSection(client, cancel, uid, body, func(literal imap.LiteralReader) error {
		var source io.Reader = literal
		transferEncoded := encoding == "base64" || encoding == "quoted-printable"
		if transferEncoded {
			var header message.Header
			header.Set("Content-Transfer-Encoding", encoding)
			entity, err := message.New(header, literal)
			if err != nil {
				return err
			}
			source = entity.Body
		}
		if flowed {
			lines := bufio.NewScanner(source)
			lines.Split(flowedLine)
			source = &flowedReader{lines: lines, deleteSpace: deleteSpace}
		}
		transcoded := false
		if textCharset != "" && textCharset != "utf-8" && textCharset != "ascii" && textCharset != "us-ascii" {
			if decoded, err := charset.Reader(textCharset, source); err == nil {
				source = decoded
				transcoded = true
			}
		}
		if !transferEncoded && !transcoded && !flowed && literal.Size() > maximum {
			return ErrAttachmentLarge
		}
		return stream(contentType, source)
	})
	if err == nil && !found {
		return ErrAttachmentMissing
	}
	return err
}

type flowedReader struct {
	lines       *bufio.Scanner
	output      []byte
	offset      int
	logicalSize int
	firstLine   bool
	softBreak   bool
	deleteSpace bool
}

func (r *flowedReader) Read(p []byte) (int, error) {
	for r.offset == len(r.output) {
		if !r.lines.Scan() {
			if err := r.lines.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		r.output = r.output[:0]
		r.offset = 0
		if !r.softBreak {
			r.logicalSize = 0
			if r.firstLine {
				r.output = append(r.output, '\n')
			}
		}
		r.firstLine = true
		line := r.lines.Bytes()
		line, ended := bytes.CutSuffix(line, []byte{'\n'})
		if ended {
			line = bytes.TrimSuffix(line, []byte{'\r'})
		}
		signature := r.logicalSize == 0 && bytes.Equal(line, []byte("-- "))
		r.softBreak = ended && !signature && bytes.HasSuffix(line, []byte{' '})
		if r.softBreak && r.deleteSpace {
			line = line[:len(line)-1]
		}
		length := len(line)
		if r.logicalSize == 0 {
			line = bytes.TrimPrefix(line, []byte{' '})
		}
		r.logicalSize += length
		r.output = append(r.output, line...)
	}
	n := copy(p, r.output[r.offset:])
	r.offset += n
	return n, nil
}

func flowedLine(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	// shortcut: Scanner rejects physical lines over 64 KiB, use a fragment reader if larger nonconforming lines are needed.
	return 0, nil, nil
}

func attachmentSection(client *imapclient.Client, cancel context.CancelFunc, uid uint32, section *imap.FetchItemBodySection,
	consume func(imap.LiteralReader) error) (bool, error) {
	found := false
	err := attachmentItems(client, cancel, uid, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}, func(item imapclient.FetchItemData) error {
		value, ok := item.(imapclient.FetchItemDataBodySection)
		if !ok || value.Literal == nil || !value.MatchCommand(section) {
			return nil
		}
		if found {
			return errIncompleteFetch
		}
		found = true
		return consume(value.Literal)
	})
	return found, err
}

func attachmentItems(client *imapclient.Client, cancel context.CancelFunc, uid uint32, options *imap.FetchOptions,
	consume func(imapclient.FetchItemData) error) error {
	command := client.Fetch(imap.UIDSetNum(imap.UID(uid)), options)
	for response := command.Next(); response != nil; response = command.Next() {
		for item := response.Next(); item != nil; item = response.Next() {
			if err := consume(item); err != nil {
				// Stop the socket before Close drains unread literals.
				cancel()
				_ = command.Close()
				return err
			}
		}
	}
	return command.Close()
}
