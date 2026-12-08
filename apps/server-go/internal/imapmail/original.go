package imapmail

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
)

const maxOriginalBytes = 32 << 20

func fetchOriginal(client *imapclient.Client, row metadata) (*mailcontent.Content, error) {
	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: maxOriginalBytes + 1}}
	command := client.Fetch(imap.UIDSetNum(row.uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	defer command.Close()
	response := command.Next()
	if response == nil {
		if err := command.Close(); err != nil {
			return nil, err
		}
		return nil, errIncompleteFetch
	}
	var uid imap.UID
	var data []byte
	var readErr error
	for item := response.Next(); item != nil; item = response.Next() {
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			uid = item.UID
		case imapclient.FetchItemDataBodySection:
			if !item.MatchCommand(section) {
				continue
			}
			if data != nil || readErr != nil {
				return nil, errIncompleteFetch
			}
			data, readErr = readLiteral(item.Literal, maxOriginalBytes)
		}
	}
	extra := command.Next() != nil
	if err := command.Close(); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	if uid != row.uid || data == nil || extra {
		return nil, errIncompleteFetch
	}
	return parseOriginal(row, data)
}

type originalParts struct {
	data  map[string][]byte
	bytes int
	parts int
}

func parseOriginal(row metadata, data []byte) (*mailcontent.Content, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	parts := originalParts{data: make(map[string][]byte), bytes: maxOriginalBytes, parts: 1024}
	structure, err := parts.read(textproto.MIMEHeader(msg.Header), msg.Body, nil, 0)
	if err != nil {
		return nil, err
	}
	plan := planBody(structure)
	if plan.textBytes > maxMessageTextBytes {
		return nil, errBodySize
	}
	bodies := make([][]byte, len(plan.parts))
	for i, part := range plan.parts {
		key := sectionNumber(part.section.Part)
		if key == "" && part.section.Specifier == imap.PartSpecifierText {
			key = "1"
		}
		bodies[i] = parts.data[key]
	}
	return renderContent(row, plan, bodies)
}

func (p *originalParts) read(header textproto.MIMEHeader, body io.Reader, path []int, depth int) (imap.BodyStructure, error) {
	// shortcut: cap MIME nesting and part count to bound fallback work.
	if depth > 32 || p.parts == 0 {
		return nil, errors.New("original message has too many MIME parts")
	}
	p.parts--
	mediaType, params := partMediaType(header.Get("Content-Type"))
	kind, subtype, ok := strings.Cut(mediaType, "/")
	if !ok {
		return nil, errors.New("invalid original MIME type")
	}
	disposition, dispositionParams, _ := mime.ParseMediaType(header.Get("Content-Disposition"))
	var disp *imap.BodyStructureDisposition
	if disposition != "" {
		disp = &imap.BodyStructureDisposition{Value: disposition, Params: dispositionParams}
	}
	if kind == "multipart" {
		if params["boundary"] == "" {
			return nil, errors.New("missing original MIME boundary")
		}
		node := &imap.BodyStructureMultiPart{Subtype: subtype,
			Extended: &imap.BodyStructureMultiPartExt{Params: params, Disposition: disp}}
		reader := multipart.NewReader(body, params["boundary"])
		for {
			part, err := reader.NextRawPart()
			if err == io.EOF && len(node.Children) != 0 {
				return node, nil
			}
			if err != nil {
				return nil, err
			}
			child, err := p.read(part.Header, part, append(path, len(node.Children)+1), depth+1)
			if err != nil {
				return nil, err
			}
			node.Children = append(node.Children, child)
		}
	}
	if len(path) == 0 {
		path = []int{1}
	}
	raw, err := io.ReadAll(io.LimitReader(body, int64(p.bytes)+1))
	if err != nil {
		return nil, err
	}
	p.bytes -= len(raw)
	if p.bytes < 0 {
		return nil, errBodySize
	}
	encoding := strings.TrimSpace(header.Get("Content-Transfer-Encoding"))
	node := &imap.BodyStructureSinglePart{Type: kind, Subtype: subtype, Params: params,
		ID: header.Get("Content-ID"), Encoding: encoding, Size: uint32(len(raw)),
		Extended: &imap.BodyStructureSinglePartExt{Disposition: disp}}
	p.data[sectionNumber(path)] = raw
	if kind == "message" && (subtype == "rfc822" || subtype == "global") {
		embedded, err := decodePart(raw, bodyPart{encoding: encoding}, p.bytes)
		if err != nil {
			return nil, err
		}
		msg, err := mail.ReadMessage(bytes.NewReader(embedded))
		if err != nil {
			return nil, err
		}
		embeddedType, _ := partMediaType(msg.Header.Get("Content-Type"))
		if !strings.HasPrefix(embeddedType, "multipart/") {
			path = append(path, 1)
		}
		child, err := p.read(textproto.MIMEHeader(msg.Header), msg.Body, path, depth+1)
		if err != nil {
			return nil, err
		}
		node.MessageRFC822 = &imap.BodyStructureMessageRFC822{BodyStructure: child}
	}
	return node, nil
}

func partMediaType(value string) (string, map[string]string) {
	if value == "" {
		return "text/plain", nil
	}
	// ParseMediaType can recover a valid type from malformed parameters.
	mediaType, params, _ := mime.ParseMediaType(value)
	return mediaType, params
}
