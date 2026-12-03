package httpapi

import (
	"bufio"
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"os"
	"strings"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"github.com/google/uuid"
)

func (message smtpMessage) header() mail.Header {
	var header mail.Header
	header.Set("MIME-Version", "1.0")
	header.SetDate(time.Now().UTC())
	_, domain, _ := strings.Cut(message.from, "@")
	header.SetMessageID(uuid.NewString() + "@" + domain)
	header.SetAddressList("From", []*mail.Address{{Name: message.sender, Address: message.from}})
	for _, list := range []struct {
		name  string
		items []string
	}{{"To", message.to}, {"Cc", message.cc}} {
		addresses := make([]*mail.Address, 0, len(list.items))
		for _, address := range list.items {
			addresses = append(addresses, &mail.Address{Address: address})
		}
		header.SetAddressList(list.name, addresses)
	}
	header.SetSubject(message.subject)
	if len(message.subject) > 980 && header.Get("Subject") == message.subject {
		// Encoded words let a long unbroken ASCII subject fold without changing its value.
		var encoded []string
		for from := 0; from < len(message.subject); from += 45 {
			chunk := message.subject[from:min(from+45, len(message.subject))]
			encoded = append(encoded, "=?UTF-8?B?"+base64.StdEncoding.EncodeToString([]byte(chunk))+"?=")
		}
		header.Set("Subject", strings.Join(encoded, " "))
	}
	return header
}

func (message smtpMessage) writeMIME(w io.Writer, header mail.Header, attachments []smtpAttachment) error {
	boundary := uuid.NewString()
	contentType := mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": boundary})
	if len(attachments) == 0 {
		header.Set("Content-Type", contentType)
		if err := textproto.WriteHeader(w, header.Header.Header); err != nil {
			return err
		}
		return message.writeAlternative(w, boundary)
	}
	mixed := textproto.NewMultipartWriter(w)
	header.SetContentType("multipart/mixed", map[string]string{"boundary": mixed.Boundary()})
	if err := textproto.WriteHeader(w, header.Header.Header); err != nil {
		return err
	}
	var alternativeHeader textproto.Header
	alternativeHeader.Set("Content-Type", contentType)
	part, err := mixed.CreatePart(alternativeHeader)
	if err != nil {
		return err
	}
	if err := message.writeAlternative(part, boundary); err != nil {
		return err
	}
	for _, attachment := range attachments {
		var h mail.AttachmentHeader
		h.Set("Content-Type", attachment.contentType)
		h.Set("Content-Transfer-Encoding", "base64")
		h.SetFilename(attachment.filename)
		part, err := mixed.CreatePart(h.Header.Header)
		if err != nil {
			return err
		}
		if err := writeSMTPAttachment(part, attachment.path); err != nil {
			return err
		}
	}
	return mixed.Close()
}

func (message smtpMessage) writeAlternative(w io.Writer, boundary string) error {
	alternative := textproto.NewMultipartWriter(w)
	if err := alternative.SetBoundary(boundary); err != nil {
		return err
	}
	for _, body := range []struct{ contentType, content string }{{"text/plain", message.text}, {"text/html", message.html}} {
		var header textproto.Header
		header.Set("Content-Type", body.contentType+"; charset=utf-8")
		header.Set("Content-Transfer-Encoding", "quoted-printable")
		part, err := alternative.CreatePart(header)
		if err != nil {
			return err
		}
		encoded := quotedprintable.NewWriter(part)
		if _, err := io.WriteString(encoded, body.content); err != nil {
			return err
		}
		if err := encoded.Close(); err != nil {
			return err
		}
	}
	return alternative.Close()
}

func writeSMTPAttachment(w io.Writer, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var raw [57]byte
	var line [78]byte
	for {
		n, err := io.ReadFull(reader, raw[:])
		if err == io.EOF {
			return nil
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			return err
		}
		length := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(line[:length], raw[:n])
		copy(line[length:], "\r\n")
		if _, err := w.Write(line[:length+2]); err != nil {
			return err
		}
		if n < len(raw) {
			return nil
		}
	}
}
