package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/lizhian/email2api/apps/server-go/internal/imapmail"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func (a *mailActionRoutes) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	ctx, done := a.mailActionContext(r)
	if ctx == nil {
		writeDownloadError(w, context.Canceled)
		return
	}
	defer done()
	account, location, attachment, err := a.db.AttachmentLocation(ctx, r.PathValue("id"), r.PathValue("attachmentId"))
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	settings, err := a.db.GetSettings(ctx)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	maximum := int64(settings.MaxAttachmentSizeMB) << 20
	if attachment.Size != nil {
		size := int64(*attachment.Size)
		if strings.EqualFold(attachment.Encoding, "base64") {
			size = size / 4 * 3
		}
		if size > maximum {
			writeDownloadError(w, imapmail.ErrAttachmentLarge)
			return
		}
	}
	release, err := a.downloads.acquire(ctx)
	if err != nil {
		if r.Context().Err() == nil {
			writeDownloadError(w, err)
		}
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	output := &attachmentOutput{w: w, remaining: maximum}
	err = a.streamAttachment(ctx, account, location, attachment, output)
	if err != nil {
		if output.started {
			panic(http.ErrAbortHandler)
		}
		if r.Context().Err() == nil {
			writeDownloadError(w, err)
		}
	}
}

func (a *mailActionRoutes) streamAttachment(ctx context.Context, account store.StoredAccount, location store.MessageLocation,
	attachment mailcontent.Attachment, output *attachmentOutput) error {
	if err := a.db.CheckMessageLocation(ctx, account, &location); err != nil {
		return err
	}
	transport, cancelTransport := context.WithCancel(ctx)
	defer cancelTransport()
	client, closeSession, err := imapmail.Dial(transport, account, &a.options)
	if err != nil {
		return err
	}
	defer closeSession()
	if err := imapmail.SelectMessageMailbox(client, location, true); err != nil {
		return err
	}
	if err := a.db.CheckMessageLocation(ctx, account, &location); err != nil {
		return err
	}
	defer func() {
		if output.clearDeadline != nil {
			output.clearDeadline()
		}
	}()
	err = imapmail.StreamAttachment(client, cancelTransport, location.UID, attachment, output.remaining, func(contentType string, source io.Reader) error {
		output.start = func() error {
			if err := a.db.CheckMessageLocation(ctx, account, &location); err != nil {
				return err
			}
			output.clearDeadline = attachmentWriteDeadline(ctx, output.w)
			setAttachmentHeaders(output.w.Header(), attachment.Filename, contentType)
			output.w.WriteHeader(http.StatusOK)
			output.started = true
			return nil
		}
		_, err := io.Copy(output, source)
		return err
	})
	if err != nil {
		return err
	}
	if !output.started {
		if err := output.start(); err != nil {
			return err
		}
	}
	return http.NewResponseController(output.w).Flush()
}

type attachmentOutput struct {
	w             http.ResponseWriter
	remaining     int64
	started       bool
	start         func() error
	clearDeadline func()
}

func (out *attachmentOutput) Write(chunk []byte) (int, error) {
	if int64(len(chunk)) > out.remaining {
		return 0, imapmail.ErrAttachmentLarge
	}
	if !out.started {
		if err := out.start(); err != nil {
			return 0, err
		}
	}
	n, err := out.w.Write(chunk)
	out.remaining -= int64(n)
	return n, err
}

func attachmentWriteDeadline(ctx context.Context, w http.ResponseWriter) func() {
	control := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	_ = control.SetWriteDeadline(deadline)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = control.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	return func() {
		if !stop() {
			<-interrupted
		}
		_ = control.SetWriteDeadline(time.Time{})
	}
}

func setAttachmentHeaders(headers http.Header, filename, contentType string) {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	if !smtpContentType.MatchString(contentType) {
		contentType = "application/octet-stream"
	}
	name := smtpFilename(filename)
	var fallback strings.Builder
	for _, unit := range utf16.Encode([]rune(name)) {
		if unit < 32 || unit > 126 || unit == '"' {
			unit = '_'
		}
		fallback.WriteByte(byte(unit))
	}
	encoded := strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
	headers.Set("Content-Type", contentType)
	headers.Set("Content-Disposition", `attachment; filename="`+fallback.String()+`"; filename*=UTF-8''`+encoded)
	headers.Set("Cache-Control", "private, no-store")
	headers.Set("X-Content-Type-Options", "nosniff")
}

func writeDownloadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrMessageNotFound):
		writeError(w, 404, "MESSAGE_NOT_FOUND", "邮件不存在")
	case errors.Is(err, store.ErrAttachmentNotFound):
		writeError(w, 404, "ATTACHMENT_NOT_FOUND", "附件不存在")
	case errors.Is(err, imapmail.ErrAttachmentMissing):
		writeError(w, 404, "ATTACHMENT_NOT_FOUND", "远端附件不存在")
	case errors.Is(err, imapmail.ErrStaleMailbox):
		writeError(w, 410, "ATTACHMENT_STALE", "邮件已发生变化，请同步后重试")
	case errors.Is(err, imapmail.ErrAttachmentLarge):
		writeError(w, 413, "ATTACHMENT_TOO_LARGE", "附件超过系统设置的大小上限")
	case errors.Is(err, errDownloadQueueFull):
		writeError(w, 429, "DOWNLOAD_QUEUE_FULL", "附件下载队列已满，请稍后重试")
	case errors.Is(err, errDownloadQueueTimeout):
		writeError(w, 429, "DOWNLOAD_QUEUE_TIMEOUT", "附件下载排队超时，请稍后重试")
	default:
		writeError(w, 502, "IMAP_DOWNLOAD_FAILED", "附件下载失败")
	}
}
