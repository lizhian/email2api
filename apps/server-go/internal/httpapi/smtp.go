package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type smtpRoutes struct {
	db    *store.Store
	roots *x509.CertPool
}

func (routes smtpRoutes) register(mux *http.ServeMux, token string) {
	mux.HandleFunc("POST /api/v1/accounts/{id}/smtp/test", bearer(token, routes.test))
	mux.HandleFunc("POST /api/v1/messages/send", bearer(token, routes.send))
}

func (routes smtpRoutes) test(w http.ResponseWriter, r *http.Request) {
	defer abortCanceledSMTP(r.Context())
	account, ok := routes.account(w, r.Context(), r.PathValue("id"))
	if !ok {
		return
	}
	_, closeConnection, err := routes.connect(r.Context(), account)
	if err != nil {
		if r.Context().Err() == nil {
			writeError(w, 502, "SMTP_CONNECTION_FAILED", "SMTP 连接失败")
		}
		return
	}
	defer closeConnection()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (routes smtpRoutes) send(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer abortCanceledSMTP(ctx)
	settings, err := routes.db.GetSettings(ctx)
	if err != nil {
		if ctx.Err() == nil {
			writeInternalError(w, err)
		}
		return
	}
	var upload smtpUpload
	defer func() { upload.cleanup() }()
	if !upload.read(w, r, int64(settings.MaxAttachmentSizeMB)<<20) {
		return
	}
	message, ok := parseSMTPMessage(w, upload.message)
	if !ok {
		return
	}
	account, ok := routes.account(w, ctx, message.accountID)
	if !ok {
		return
	}
	if message.from != account.Email && !slices.Contains(account.Aliases, message.from) {
		writeError(w, 400, "VALIDATION_ERROR", "发件地址不属于所选邮箱账号")
		return
	}
	if message.sender == "" && account.DefaultSenderName != nil {
		message.sender = *account.DefaultSenderName
	}
	if message.sender == "" {
		message.sender = settings.DefaultSenderName
	}
	message.html, message.text = smtpBodies(message.html)
	if message.text == "" && len(upload.attachments) == 0 {
		writeError(w, 400, "VALIDATION_ERROR", "正文和附件不能同时为空")
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	result, err := routes.deliver(ctx, account, message, upload.attachments)
	if errors.Is(err, errSMTPDeliveryUnknown) {
		slog.Warn("SMTP delivery could not be confirmed", "messageId", result.MessageID)
	}
	if r.Context().Err() != nil {
		return
	}
	switch {
	case errors.Is(err, errSMTPDeliveryUnknown):
		writeError(w, 502, "SMTP_SEND_FAILED", "SMTP 服务器未确认是否接受邮件，发送结果未知")
	case errors.Is(err, errSMTPAllRejected):
		writeJSON(w, 502, map[string]any{"error": map[string]any{
			"code": "SMTP_RECIPIENTS_REJECTED", "message": "SMTP 服务器拒绝了全部收件人",
			"details": map[string]any{"rejected": result.Rejected},
		}})
	case err != nil:
		writeError(w, 502, "SMTP_SEND_FAILED", "邮件发送失败")
	case len(result.Rejected) != 0:
		writeJSON(w, 207, result)
	default:
		writeJSON(w, 200, result)
	}
}

func abortCanceledSMTP(ctx context.Context) {
	if ctx.Err() != nil {
		// Shutdown can cancel the request while its peer still expects a response.
		panic(http.ErrAbortHandler)
	}
}

type smtpDelivery struct {
	MessageID string   `json:"messageId"`
	Accepted  []string `json:"accepted"`
	Rejected  []string `json:"rejected"`
}

var (
	errSMTPAllRejected     = errors.New("SMTP rejected every recipient")
	errSMTPDeliveryUnknown = errors.New("SMTP final acceptance unknown")
)

func (routes smtpRoutes) deliver(ctx context.Context, account store.StoredAccount, message smtpMessage, attachments []smtpAttachment) (smtpDelivery, error) {
	result := smtpDelivery{Rejected: []string{}}
	client, closeConnection, err := routes.connect(ctx, account)
	if err != nil {
		return result, err
	}
	defer closeConnection()
	if err := client.Mail(message.from, nil); err != nil {
		return result, err
	}
	var accepted []string
	for _, address := range slices.Concat(message.to, message.cc, message.bcc) {
		err := client.Rcpt(address, nil)
		if err == nil {
			accepted = append(accepted, address)
			continue
		}
		if !smtpRefused(err) {
			return result, err
		}
		result.Rejected = append(result.Rejected, address)
	}
	if len(accepted) == 0 {
		return result, errSMTPAllRejected
	}
	data, err := client.Data()
	if err != nil {
		return result, err
	}
	header := message.header()
	result.MessageID = header.Get("Message-Id")
	if err := message.writeMIME(data, header, attachments); err != nil {
		return result, err
	}
	// Closing DATA submits the message. Missing confirmation after this point is ambiguous.
	if err := data.Close(); err != nil {
		var reply *smtp.SMTPError
		if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
			return result, err
		}
		return result, errSMTPDeliveryUnknown
	}
	result.Accepted = accepted
	return result, nil
}

func smtpRefused(err error) bool {
	var reply *smtp.SMTPError
	return errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 && reply.Code != 421
}

func (routes smtpRoutes) account(w http.ResponseWriter, ctx context.Context, id string) (store.StoredAccount, bool) {
	account, err := routes.db.GetStoredAccount(ctx, id)
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, store.ErrAccountNotFound):
		writeError(w, 404, "ACCOUNT_NOT_FOUND", err.Error())
	case err != nil:
		writeInternalError(w, err)
	case account.SMTP == nil:
		writeError(w, 400, "SMTP_NOT_CONFIGURED", "该邮箱账号尚未配置 SMTP")
	default:
		return account, true
	}
	return store.StoredAccount{}, false
}

func (routes smtpRoutes) connect(ctx context.Context, account store.StoredAccount) (*smtp.Client, func(), error) {
	const commandTimeout = 30 * time.Second
	server := account.SMTP
	address := net.JoinHostPort(server.Host, strconv.Itoa(server.Port))
	dialer := net.Dialer{Timeout: commandTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	closeConnection := func() {
		stop()
		_ = raw.Close()
	}
	initialTimeout := time.AfterFunc(commandTimeout, func() { _ = raw.Close() })
	defer initialTimeout.Stop()
	config := &tls.Config{ServerName: server.Host, RootCAs: routes.roots, MinVersion: tls.VersionTLS12}
	var client *smtp.Client
	if server.Secure {
		client = smtp.NewClient(tls.Client(raw, config))
	} else {
		client, err = smtp.NewClientStartTLS(raw, config)
		if err != nil {
			closeConnection()
			return nil, nil, err
		}
	}
	client.CommandTimeout = commandTimeout
	client.SubmissionTimeout = 10 * time.Minute
	if err := authenticateSMTP(client, account.Email, account.Password); err != nil {
		closeConnection()
		return nil, nil, err
	}
	return client, closeConnection, nil
}

func authenticateSMTP(client *smtp.Client, email, password string) error {
	_, mechanisms := client.Extension("AUTH")
	available := strings.Fields(strings.ToUpper(mechanisms))
	switch {
	case slices.Contains(available, "PLAIN"), len(available) == 0:
		return client.Auth(sasl.NewPlainClient("", email, password))
	case slices.Contains(available, "LOGIN"):
		return client.Auth(&smtpLogin{responses: []string{email, password}})
	case slices.Contains(available, "CRAM-MD5"):
		return client.Auth(smtpCRAMMD5{email, password})
	default:
		return errors.New("SMTP server does not advertise a supported authentication mechanism")
	}
}

type smtpLogin struct{ responses []string }

func (*smtpLogin) Start() (string, []byte, error) { return "LOGIN", nil, nil }

func (auth *smtpLogin) Next([]byte) ([]byte, error) {
	if len(auth.responses) == 0 {
		return nil, sasl.ErrUnexpectedServerChallenge
	}
	response := auth.responses[0]
	auth.responses = auth.responses[1:]
	return []byte(response), nil
}

type smtpCRAMMD5 struct{ email, password string }

func (smtpCRAMMD5) Start() (string, []byte, error) { return "CRAM-MD5", nil, nil }

func (auth smtpCRAMMD5) Next(challenge []byte) ([]byte, error) {
	digest := hmac.New(md5.New, []byte(auth.password))
	_, _ = digest.Write(challenge)
	return fmt.Appendf(nil, "%s %x", auth.email, digest.Sum(nil)), nil
}
