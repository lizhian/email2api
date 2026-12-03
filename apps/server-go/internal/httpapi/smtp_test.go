package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestSMTPConnectionRequiresAccountConfiguration(t *testing.T) {
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	const missing = "/api/v1/accounts/00000000-0000-0000-0000-000000000000/smtp/test"
	status, body := request(t, server, "POST", missing, "")
	if status != 401 || !strings.Contains(string(body), "UNAUTHORIZED") {
		t.Fatalf("unauthenticated SMTP test: %d %s", status, body)
	}
	if body := configRequest(t, server, "POST", missing, "", 404); !strings.Contains(string(body), "ACCOUNT_NOT_FOUND") {
		t.Fatalf("missing account: %s", body)
	}
	id := createSMTPAccount(t, server, `{"email":"mail@example.test","password":"fixture-secret","imap":{"host":"imap.example.test"}}`)
	if body := configRequest(t, server, "POST", "/api/v1/accounts/"+id+"/smtp/test", "", 400); !strings.Contains(string(body), "SMTP_NOT_CONFIGURED") {
		t.Fatalf("missing SMTP configuration: %s", body)
	}
}

func createSMTPAccount(t *testing.T, server *httptest.Server, payload string) string {
	t.Helper()
	var account struct{ ID string }
	require(t, json.Unmarshal(configRequest(t, server, "POST", "/api/v1/accounts", payload, 201), &account))
	return account.ID
}

func TestSMTPSendsAfterFinalAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, final                         string
		startTLS, rejectFirst, rejectSecond bool
		status                              int
		code                                string
	}{
		{name: "accepted", final: "250 2.0.0 queued", status: 200},
		{name: "partial", final: "250 2.0.0 queued", startTLS: true, rejectSecond: true, status: 207},
		{name: "all rejected", rejectFirst: true, rejectSecond: true, status: 502, code: "SMTP_RECIPIENTS_REJECTED"},
		{name: "final rejection", final: "554 5.6.0 message rejected", status: 502, code: "SMTP_SEND_FAILED"},
		{name: "final reply lost", status: 502, code: "SMTP_SEND_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, roots := smtpCertificate(t)
			mail := make(chan []byte, 1)
			port := smtpPeer(t, cert, tc.startTLS, func(conn *textproto.Conn) error {
				steps := []smtpStep{{"MAIL FROM:<alias@example.test>", "250 sender"}, {"RCPT TO:<first@example.test>", recipientReply(tc.rejectFirst)},
					{"RCPT TO:<hidden@example.test>", recipientReply(tc.rejectSecond)}}
				if !tc.rejectFirst || !tc.rejectSecond {
					steps = append(steps, smtpStep{"DATA", "354 send data"})
				}
				if err := smtpExchange(conn, steps...); err != nil || tc.rejectFirst && tc.rejectSecond {
					return err
				}
				data, err := conn.ReadDotBytes()
				if err != nil {
					return err
				}
				mail <- data
				if tc.final != "" {
					return conn.PrintfLine("%s", tc.final)
				}
				return nil
			})
			server, id := smtpHTTPServer(t, roots, port, !tc.startTLS)
			messageJSON := smtpMessage(id)
			wantSender := "Account Sender"
			if tc.status == 200 {
				configRequest(t, server, "PATCH", "/api/v1/accounts/"+id, `{"defaultSenderName":null}`, 200)
				configRequest(t, server, "PATCH", "/api/v1/settings", `{"defaultSenderName":"System Sender"}`, 200)
				wantSender = "System Sender"
			} else if tc.status == 207 {
				messageJSON = strings.Replace(messageJSON, `"subject"`, `"senderName":" Custom Sender ","subject"`, 1)
				wantSender = "Custom Sender"
			}
			status, body := postSMTP(t, server, messageJSON, nil)
			if status != tc.status {
				t.Fatalf("send: %d %s, want %d", status, body, tc.status)
			}
			var result struct {
				MessageID          string
				Accepted, Rejected []string
				Error              struct {
					Code, Message string
					Details       struct{ Rejected []string }
				}
			}
			require(t, json.Unmarshal(body, &result))
			if result.Error.Code != tc.code {
				t.Fatalf("incorrect error: %s", body)
			}
			if tc.rejectFirst && tc.rejectSecond {
				if !slices.Equal(result.Error.Details.Rejected, []string{"first@example.test", "hidden@example.test"}) {
					t.Fatalf("incorrect rejections: %s", body)
				}
				return
			}
			if tc.final == "" && !strings.Contains(result.Error.Message, "发送结果未知") {
				t.Fatalf("ambiguous delivery: %s", body)
			}
			if tc.status >= 400 {
				return
			}
			wantAccepted, wantRejected := []string{"first@example.test", "hidden@example.test"}, []string{}
			if tc.rejectSecond {
				wantAccepted, wantRejected = wantAccepted[:1], []string{"hidden@example.test"}
			}
			if result.Rejected == nil || !slices.Equal(result.Accepted, wantAccepted) || !slices.Equal(result.Rejected, wantRejected) || result.MessageID == "" {
				t.Fatalf("incorrect delivery: %s", body)
			}
			message := <-mail
			if bytes.Contains(message, []byte("hidden@example.test")) {
				t.Fatal("Bcc address was disclosed in message")
			}
			if !bytes.Contains(message, []byte("From: \""+wantSender+"\" <alias@example.test>")) {
				t.Fatalf("expected sender %q, got %s", wantSender, message)
			}
		})
	}
}

func TestSMTPConnectionUsesTLSAndClosesWithoutSending(t *testing.T) {
	cert, roots := smtpCertificate(t)
	for _, startTLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("starttls=%t", startTLS), func(t *testing.T) {
			var auth []smtpStep
			if startTLS {
				auth = []smtpStep{{"EHLO localhost", "250-fixture\r\n250 AUTH LOGIN"}, {"AUTH LOGIN", "334 VXNlcm5hbWU6"},
					{"bWFpbEBleGFtcGxlLnRlc3Q=", "334 UGFzc3dvcmQ6"}, {"Zml4dHVyZS1zZWNyZXQ=", "235 authenticated"}}
			}
			port := smtpPeer(t, cert, startTLS, func(conn *textproto.Conn) error {
				if line, err := conn.ReadLine(); !errors.Is(err, io.EOF) {
					return fmt.Errorf("connection test should disconnect after authentication: %q, %w", line, err)
				}
				return nil
			}, auth...)
			server, id := smtpHTTPServer(t, roots, port, !startTLS)
			body := configRequest(t, server, "POST", "/api/v1/accounts/"+id+"/smtp/test", "", 200)
			if strings.TrimSpace(string(body)) != `{"ok":true}` {
				t.Fatalf("test result: %s", body)
			}
		})
	}
}

func TestSMTPDoesNotAuthenticateWithoutVerifiedTLS(t *testing.T) {
	for _, name := range []string{"no STARTTLS", "untrusted certificate", "wrong hostname"} {
		t.Run(name, func(t *testing.T) {
			cert, roots := smtpCertificate(t)
			if name == "untrusted certificate" {
				roots = nil
			}
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require(t, err)
			defer listener.Close()
			require(t, listener.SetDeadline(time.Now().Add(5*time.Second)))
			done := make(chan error, 1)
			go func() {
				connection, err := listener.Accept()
				if err != nil {
					done <- err
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
				if name != "no STARTTLS" {
					err := tls.Server(connection, cert).Handshake()
					if err == nil {
						done <- errors.New("client accepted an invalid TLS certificate")
					} else {
						done <- nil
					}
					return
				}
				peer := textproto.NewConn(connection)
				if err := peer.PrintfLine("220 fixture ESMTP"); err != nil {
					done <- err
					return
				}
				if err := smtpExchange(peer, smtpStep{"EHLO localhost", "250-fixture\r\n250 AUTH PLAIN"}); err != nil {
					done <- err
					return
				}
				line, err := peer.ReadLine()
				if !errors.Is(err, io.EOF) {
					done <- fmt.Errorf("unexpected plaintext SMTP command: %q, %w", line, err)
					return
				}
				done <- nil
			}()
			port := listener.Addr().(*net.TCPAddr).Port
			server, id := smtpHTTPServer(t, roots, port, name != "no STARTTLS")
			if name == "wrong hostname" {
				configRequest(t, server, "PATCH", "/api/v1/accounts/"+id, fmt.Sprintf(`{"smtp":{"host":"localhost","port":%d,"secure":true}}`, port), 200)
			}
			body := configRequest(t, server, "POST", "/api/v1/accounts/"+id+"/smtp/test", "", 502)
			if !strings.Contains(string(body), "SMTP_CONNECTION_FAILED") {
				t.Fatalf("TLS failure: %s", body)
			}
			require(t, <-done)
		})
	}
}

func TestSMTPRichMessageAndAttachment(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	cert, roots := smtpCertificate(t)
	sent := make(chan []byte, 1)
	port := smtpPeer(t, cert, false, func(conn *textproto.Conn) error {
		if err := smtpExchange(conn, smtpStep{"MAIL FROM:<alias@example.test>", "250 sender"},
			smtpStep{"RCPT TO:<first@example.test>", "250 recipient"}, smtpStep{"RCPT TO:<cc@example.test>", "250 recipient"},
			smtpStep{"RCPT TO:<hidden@example.test>", "250 recipient"}, smtpStep{"DATA", "354 send data"}); err != nil {
			return err
		}
		message, err := conn.ReadDotBytes()
		if err != nil {
			return err
		}
		sent <- message
		return conn.PrintfLine("250 queued")
	})
	server, id := smtpHTTPServer(t, roots, port, true)
	message := smtpMessage(id)
	var input map[string]any
	require(t, json.Unmarshal([]byte(message), &input))
	input["html"] = `<h2>Summary</h2><p>Hello <strong>world</strong><script>removed</script><a href="java&#x09;script:bad">bad</a></p>` +
		`<table style="border-collapse: collapse; width: 100%; position: fixed"><tr><th style="background-color: #f3f4f6">Header</th></tr></table>` +
		`<p><a href="https://example.test">external</a><a href="//example.test">relative</a></p>`
	input["cc"] = []string{"CC@example.test"}
	input["subject"] = strings.Repeat("S", 998)
	payload, err := json.Marshal(input)
	require(t, err)
	attachment := bytes.Repeat([]byte{0x00, 0x88, 0xff, 0x0a, 0x0d, 0x2e}, 57)
	filename := "../" + strings.Repeat("报告", 128) + "\\file.bin"
	status, result := postSMTP(t, server, string(payload), func(writer *multipart.Writer) {
		writeSMTPUploadFile(t, writer, filename, "invalid", attachment)
	})
	if status != 200 {
		t.Fatalf("send: %d %s", status, result)
	}
	mail, err := mail.CreateReader(bytes.NewReader(<-sent))
	require(t, err)
	defer mail.Close()
	from, err := mail.Header.AddressList("From")
	require(t, err)
	cc, err := mail.Header.AddressList("Cc")
	require(t, err)
	subject, err := mail.Header.Subject()
	require(t, err)
	if len(from) != 1 || from[0].Name != "Account Sender" || from[0].Address != "alias@example.test" ||
		len(cc) != 1 || cc[0].Address != "cc@example.test" || mail.Header.Has("Bcc") || subject != input["subject"] {
		t.Fatalf("incorrect message headers: From %v, Cc %v, Bcc %q, Subject %q", from, cc, mail.Header.Get("Bcc"), subject)
	}
	for _, contentType := range []string{"text/plain", "text/html", "application/octet-stream"} {
		part, err := mail.NextPart()
		require(t, err)
		value, err := io.ReadAll(part.Body)
		require(t, err)
		if !strings.HasPrefix(part.Header.Get("Content-Type"), contentType) {
			t.Fatalf("expected %s, got %q", contentType, part.Header.Get("Content-Type"))
		}
		switch contentType {
		case "text/plain":
			if !strings.Contains(string(value), "Hello worldbad") || !strings.Contains(string(value), "external [https://example.test]") {
				t.Fatalf("plain text: %s", value)
			}
		case "text/html":
			for _, expected := range []string{"<h2>Summary</h2>", "<strong>world</strong>", `border-collapse:collapse;width:100%`, `background-color:#f3f4f6`, `href="https://example.test"`} {
				if !bytes.Contains(value, []byte(expected)) {
					t.Fatalf("HTML missing %q: %s", expected, value)
				}
			}
			for _, forbidden := range []string{"script", "removed", "position:", `href="//`} {
				if bytes.Contains(value, []byte(forbidden)) {
					t.Fatalf("HTML contains %q: %s", forbidden, value)
				}
			}
		default:
			var want = ".._" + strings.Repeat("报告", 126)
			checkSMTPAttachment(t, part, want, value, attachment)
		}
	}
	_, err = mail.NextPart()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected extra MIME part: %v", err)
	}
	assertSMTPTempClean(t, temp)
}

func checkSMTPAttachment(t *testing.T, part *mail.Part, want string, value, attachment []byte) {
	t.Helper()
	header, ok := part.Header.(*mail.AttachmentHeader)
	if !ok {
		t.Fatalf("attachment disposition missing: %v", part.Header)
	}
	name, err := header.Filename()
	require(t, err)
	if name != want || !bytes.Equal(value, attachment) {
		t.Fatalf("attachment filename is %q, want %q, contents match: %t", name, want, bytes.Equal(value, attachment))
	}
}

func TestSMTPUploadLimitsAndValidation(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	id := createSMTPAccount(t, server, `{"email":"mail@example.test","password":"fixture-secret","imap":{"host":"imap.example.test"},"smtp":{"host":"127.0.0.1","port":1}}`)
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxAttachmentSizeMb":1}`, 200)
	message := strings.ReplaceAll(smtpMessage(id), " Alias@Example.test ", "mail@example.test")
	for _, tc := range []struct {
		name, input, expected string
		sizes                 []int
		status                int
	}{
		{"single file", message, `"code":"ATTACHMENT_TOO_LARGE"`, []int{(1 << 20) + 1}, 413},
		{"aggregate size", message, `"code":"ATTACHMENT_TOTAL_TOO_LARGE"`, []int{1 << 19, (1 << 19) + 1}, 413},
		{"file count", message, `"code":"ATTACHMENT_TOO_LARGE"`, make([]int, 21), 413},
		{"safe From", smtpMessage(id), "发件地址不属于", []int{1}, 400},
		{"empty after sanitizing", strings.ReplaceAll(message, "<p>Message body</p>", "<script>discarded</script>"), "正文和附件不能同时为空", nil, 400},
		{"header injection", strings.ReplaceAll(message, "Hello", `hello\r\nBcc: other@example.test`), `"subject"`, nil, 400},
		{"invalid JSON", `{`, "邮件参数不是有效的 JSON", []int{1}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := postSMTP(t, server, tc.input, func(writer *multipart.Writer) {
				for _, size := range tc.sizes {
					writeSMTPUploadFile(t, writer, "part.bin", "application/octet-stream", make([]byte, size))
				}
			})
			if status != tc.status || !strings.Contains(string(body), tc.expected) {
				t.Fatalf("send: %d %s, expected %d %s", status, body, tc.status, tc.expected)
			}
			assertSMTPTempClean(t, temp)
		})
	}
}

func TestSMTPCancelClosesConnectionAndRemovesUpload(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	cert, roots := smtpCertificate(t)
	awaitingConfirmation := make(chan struct{})
	disconnected := make(chan struct{})
	port := smtpPeer(t, cert, false, func(conn *textproto.Conn) error {
		if err := smtpExchange(conn, smtpStep{"MAIL FROM:<alias@example.test>", "250 sender"},
			smtpStep{"RCPT TO:<first@example.test>", "250 recipient"}, smtpStep{"RCPT TO:<hidden@example.test>", "250 recipient"},
			smtpStep{"DATA", "354 send data"}); err != nil {
			return err
		}
		if _, err := conn.ReadDotBytes(); err != nil {
			return err
		}
		close(awaitingConfirmation)
		line, err := conn.ReadLine()
		if !errors.Is(err, io.EOF) {
			return fmt.Errorf("expected SMTP disconnect: %q, %w", line, err)
		}
		close(disconnected)
		return nil
	})
	server, id := smtpHTTPServer(t, roots, port, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := smtpRequest(t, server, smtpMessage(id), func(writer *multipart.Writer) {
		writeSMTPUploadFile(t, writer, "part.bin", "application/octet-stream", []byte("body"))
	}).WithContext(ctx)
	done := make(chan error, 1)
	go func() {
		resp, err := server.Client().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-awaitingConfirmation:
	case <-time.After(5 * time.Second):
		t.Fatal("SMTP peer did not receive DATA")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled HTTP request, got %v", err)
	}
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("SMTP connection remained open after cancel")
	}
	server.Close()
	assertSMTPTempClean(t, temp)
}

func TestSMTPServerCancellationClosesHTTPWithoutSuccess(t *testing.T) {
	started := make(chan struct{})
	port := loopbackIMAP(t, nil, func(conn net.Conn) {
		var greeting [1]byte
		if _, err := io.ReadFull(conn, greeting[:]); err == nil {
			close(started)
			_, _ = io.Copy(io.Discard, conn)
		}
	})
	setup, id := smtpHTTPServer(t, nil, port, true)
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewUnstartedServer(setup.Config.Handler)
	server.Config.BaseContext = func(net.Listener) context.Context { return base }
	server.Start()
	defer server.Close()

	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/v1/accounts/"+id+"/smtp/test", nil)
	require(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	done := make(chan error, 1)
	go func() {
		resp, err := server.Client().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
			err = fmt.Errorf("unexpected HTTP status after SMTP cancellation: %d", resp.StatusCode)
		}
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("SMTP connection did not start")
	}
	cancel()
	if err := <-done; !errors.Is(err, io.EOF) {
		t.Fatalf("expected the HTTP connection to close, got %v", err)
	}
}

func TestSMTPShutdownInterruptsUnfinishedUpload(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	setup := configServer(t, filepath.Join(temp, "email2api.db"))
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewUnstartedServer(setup.Config.Handler)
	server.Config.BaseContext = func(net.Listener) context.Context { return base }
	server.Start()
	defer server.Close()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	require(t, err)
	defer conn.Close()
	require(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = fmt.Fprintf(conn, "POST /api/v1/messages/send HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: multipart/form-data; boundary=fixture\r\nContent-Length: 100000\r\n\r\n"+
		"--fixture\r\nContent-Disposition: form-data; name=\"attachments\"; filename=\"fixture.txt\"\r\n\r\nunfinished", token)
	require(t, err)
	deadline := time.Now().Add(3 * time.Second)
	for {
		files, err := filepath.Glob(filepath.Join(temp, "email2api-send-*", "attachment-*"))
		require(t, err)
		if len(files) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upload did not start writing the attachment")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	shutdown, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	require(t, server.Config.Shutdown(shutdown))
	if _, err := http.ReadResponse(bufio.NewReader(conn), nil); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected the unfinished HTTP request to abort, got %v", err)
	}
	assertSMTPTempClean(t, temp)
}

func assertSMTPTempClean(t *testing.T, temp string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(temp, "email2api-send-*"))
	require(t, err)
	if len(left) != 0 {
		t.Fatalf("temporary SMTP uploads remained: %v", left)
	}
}

func writeSMTPUploadFile(t *testing.T, writer *multipart.Writer, filename, contentType string, body []byte) {
	t.Helper()
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", `form-data; name="attachments"; filename="`+strings.ReplaceAll(filename, `\`, `\\`)+`"`)
	header.Set("Content-Type", contentType)
	part, err := writer.CreatePart(header)
	require(t, err)
	_, err = part.Write(body)
	require(t, err)
}

func smtpMessage(id string) string {
	return fmt.Sprintf(`{"accountId":%q,"fromAddress":" Alias@Example.test ","to":["First@Example.test"],"bcc":["hidden@example.test"],"subject":"Hello","html":"<p>Message body</p>"}`, id)
}

type smtpStep struct{ command, reply string }

func smtpExchange(conn *textproto.Conn, steps ...smtpStep) error {
	for _, step := range steps {
		line, err := conn.ReadLine()
		if err != nil {
			return fmt.Errorf("reading SMTP command: %w", err)
		}
		if line != step.command {
			return fmt.Errorf("SMTP command %q, want %q", line, step.command)
		}
		if err := conn.PrintfLine("%s", step.reply); err != nil {
			return err
		}
	}
	return nil
}

func recipientReply(reject bool) string {
	if reject {
		return "550 5.1.1 unknown recipient"
	}
	return "250 recipient"
}

func smtpCertificate(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return &tls.Config{Certificates: server.TLS.Certificates}, roots
}

func smtpPeer(t *testing.T, cert *tls.Config, startTLS bool, afterAuth func(*textproto.Conn) error, auth ...smtpStep) int {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require(t, err)
	require(t, ln.SetDeadline(time.Now().Add(5*time.Second)))
	done := make(chan error, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer raw.Close()
		_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
		done <- serveSMTPPeer(raw, cert, startTLS, afterAuth, auth)
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		if err := <-done; err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	return ln.Addr().(*net.TCPAddr).Port
}

func serveSMTPPeer(raw net.Conn, cert *tls.Config, startTLS bool, afterAuth func(*textproto.Conn) error, auth []smtpStep) error {
	var transport net.Conn = raw
	if !startTLS {
		transport = tls.Server(raw, cert)
	}
	conn := textproto.NewConn(transport)
	if err := conn.PrintfLine("220 fixture ESMTP"); err != nil {
		return err
	}
	if startTLS {
		if err := smtpExchange(conn, smtpStep{"EHLO localhost", "250-fixture\r\n250 STARTTLS"}, smtpStep{"STARTTLS", "220 ready"}); err != nil {
			return err
		}
		conn = textproto.NewConn(tls.Server(raw, cert))
	}
	if len(auth) == 0 {
		credentials := base64.StdEncoding.EncodeToString([]byte("\x00mail@example.test\x00fixture-secret"))
		auth = []smtpStep{{"EHLO localhost", "250-fixture\r\n250 AUTH PLAIN"}, {"AUTH PLAIN " + credentials, "235 authenticated"}}
	}
	if err := smtpExchange(conn, auth...); err != nil {
		return err
	}
	return afterAuth(conn)
}

func smtpHTTPServer(t *testing.T, roots *x509.CertPool, port int, secure bool) (*httptest.Server, string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "email2api.db"), token, 25)
	require(t, err)
	t.Cleanup(func() { require(t, db.Close()) })
	server := httptest.NewServer(httpapi.SMTPHandlerWithRoots(t, token, db, roots))
	t.Cleanup(server.Close)
	id := createSMTPAccount(t, server, fmt.Sprintf(`{"email":"mail@example.test","password":"fixture-secret","aliases":["alias@example.test"],"defaultSenderName":"Account Sender","imap":{"host":"imap.example.test"},"smtp":{"host":"127.0.0.1","port":%d,"secure":%t}}`, port, secure))
	return server, id
}

func postSMTP(t *testing.T, server *httptest.Server, message string, files func(*multipart.Writer)) (int, []byte) {
	t.Helper()
	resp, err := server.Client().Do(smtpRequest(t, server, message, files))
	require(t, err)
	defer resp.Body.Close()
	response, err := io.ReadAll(resp.Body)
	require(t, err)
	return resp.StatusCode, response
}

func smtpRequest(t *testing.T, server *httptest.Server, message string, files func(*multipart.Writer)) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if files != nil {
		files(writer)
	}
	require(t, writer.WriteField("message", message))
	require(t, writer.Close())
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/api/v1/messages/send", &body)
	require(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}
