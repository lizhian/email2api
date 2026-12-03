package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/lizhian/email2api/apps/server-go/internal/jsstring"
)

type smtpMessage struct {
	accountID, from, sender, subject, html, text string
	to, cc, bcc                                  []string
}

func parseSMTPMessage(w http.ResponseWriter, raw []byte) (smtpMessage, bool) {
	var message smtpMessage
	if !json.Valid(raw) {
		writeError(w, 400, "VALIDATION_ERROR", "邮件参数不是有效的 JSON")
		return message, false
	}
	v := &configValidation{FormErrors: []string{}, FieldErrors: make(map[string][]string)}
	raw = bytes.TrimSpace(raw)
	if kind := jsonKind(raw); kind != "object" {
		v.FormErrors = append(v.FormErrors, typeError("object", kind))
		return message, v.valid(w)
	}
	var fields configObject
	_ = json.Unmarshal(raw, &fields)
	if id := configValue[string](v, "accountId", fields["accountId"], "string"); id != nil {
		message.accountID = *id
		if !accountIDPattern.MatchString(*id) {
			v.add("accountId", "Invalid UUID")
		}
	}
	if from := configEmail(v, "fromAddress", fields["fromAddress"], true); from != nil {
		message.from = strings.ToLower(*from)
	}
	if field, exists := fields["senderName"]; exists {
		if sender := configString(v, "senderName", field, true, 0, 200); sender != nil {
			message.sender = *sender
			if strings.ContainsAny(*sender, "\r\n") {
				v.add("senderName", "发件人名称不能包含换行")
			}
		}
	}
	for _, group := range []struct {
		name string
		dest *[]string
	}{{"to", &message.to}, {"cc", &message.cc}, {"bcc", &message.bcc}} {
		if field, exists := fields[group.name]; exists || group.name == "to" {
			*group.dest = configStrings(v, group.name, field, 100, func(raw json.RawMessage) *string {
				address := configEmail(v, group.name, raw, true)
				if address != nil {
					*address = strings.ToLower(*address)
				}
				return address
			})
		}
	}
	if subject := configString(v, "subject", fields["subject"], false, 0, 998); subject != nil {
		message.subject = *subject
		if strings.ContainsAny(*subject, "\r\n") {
			v.add("subject", "主题不能包含换行")
		}
	}
	if html := configString(v, "html", fields["html"], false, 0, 1<<20); html != nil {
		message.html = *html
	}
	if len(v.FieldErrors["to"])+len(v.FieldErrors["cc"])+len(v.FieldErrors["bcc"]) == 0 {
		switch count := len(message.to) + len(message.cc) + len(message.bcc); {
		case count == 0:
			v.add("to", "至少填写一个收件人")
		case count > 100:
			v.add("to", "收件人总数不能超过 100")
		}
	}
	return message, v.valid(w)
}

type smtpAttachment struct{ path, filename, contentType string }

type smtpUpload struct {
	dir         string
	message     []byte
	attachments []smtpAttachment
}

func (upload *smtpUpload) cleanup() {
	if upload.dir != "" {
		if err := os.RemoveAll(upload.dir); err != nil {
			slog.Warn("SMTP temporary upload cleanup failed")
		}
	}
}

const smtpMessageLimit = 1<<20 + 64<<10

func (upload *smtpUpload) read(w http.ResponseWriter, r *http.Request, maximum int64) bool {
	reader, err := r.MultipartReader()
	if err != nil || !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		writeError(w, 400, "VALIDATION_ERROR", "发信请求必须使用 multipart/form-data")
		return false
	}
	// Cancel a blocked body read before the server waits for this handler to exit.
	done := make(chan struct{})
	stop := context.AfterFunc(r.Context(), func() {
		defer close(done)
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	var total int64
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if r.Context().Err() == nil {
				if errors.Is(err, multipart.ErrMessageTooLarge) {
					writeError(w, 413, "ATTACHMENT_TOO_LARGE", "附件超过系统设置的大小上限")
				} else {
					writeError(w, 400, "VALIDATION_ERROR", "请求参数无效")
				}
			}
			return false
		}
		_, params, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		filename, file := params["filename"]
		if !file {
			if part.FormName() != "message" || upload.message != nil {
				writeError(w, 400, "VALIDATION_ERROR", "发信参数字段无效")
				return false
			}
			upload.message, err = io.ReadAll(io.LimitReader(part, smtpMessageLimit+1))
			if err != nil || len(upload.message) > smtpMessageLimit {
				if r.Context().Err() == nil {
					writeError(w, 400, "VALIDATION_ERROR", "邮件参数超过大小限制")
				}
				return false
			}
			continue
		}
		if part.FormName() != "attachments" {
			writeError(w, 400, "VALIDATION_ERROR", "附件字段无效")
			return false
		}
		if len(upload.attachments) == 20 {
			writeError(w, 413, "ATTACHMENT_TOO_LARGE", "附件超过系统设置的大小上限")
			return false
		}
		if upload.dir == "" {
			upload.dir, err = os.MkdirTemp("", "email2api-send-")
			if err != nil {
				writeError(w, 502, "SMTP_SEND_FAILED", "邮件发送失败")
				return false
			}
		}
		out, err := os.CreateTemp(upload.dir, "attachment-")
		if err != nil {
			writeError(w, 502, "SMTP_SEND_FAILED", "邮件发送失败")
			return false
		}
		remaining := maximum - total
		size, err := io.Copy(out, io.LimitReader(part, remaining+1))
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err == nil && size > remaining && size <= maximum {
			// Check the per-file limit first while keeping temporary disk use bounded by the total limit.
			var excess int64
			excess, err = io.Copy(io.Discard, io.LimitReader(part, maximum+1-size))
			size += excess
		}
		switch {
		case r.Context().Err() != nil:
			return false
		case err != nil:
			writeError(w, 502, "SMTP_SEND_FAILED", "邮件发送失败")
			return false
		case size > maximum:
			writeError(w, 413, "ATTACHMENT_TOO_LARGE", "附件超过系统设置的大小上限")
			return false
		case size > remaining:
			writeError(w, 413, "ATTACHMENT_TOTAL_TOO_LARGE", "附件总大小超过系统设置的大小上限")
			return false
		}
		total += size
		contentType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if !smtpContentType.MatchString(contentType) {
			contentType = "application/octet-stream"
		}
		upload.attachments = append(upload.attachments, smtpAttachment{out.Name(), smtpFilename(filename), contentType})
	}
	if len(upload.message) == 0 {
		writeError(w, 400, "VALIDATION_ERROR", "缺少邮件参数")
		return false
	}
	return true
}

var smtpContentType = regexp.MustCompile(`^[a-z0-9!#$&^_.+\-]+/[a-z0-9!#$&^_.+\-]+$`)

func smtpFilename(filename string) string {
	name := jsstring.TrimSpace(strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, filename))
	if name == "" {
		return "attachment"
	}
	chars := []rune(name)
	return string(chars[:min(len(chars), 255)])
}
