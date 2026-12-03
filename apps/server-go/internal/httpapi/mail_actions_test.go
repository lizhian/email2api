package httpapi_test

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestMarkReadUsesCachedMailboxAndCommitsAfterIMAP(t *testing.T) {
	var reject atomic.Bool
	tlsConfig, roots := loopbackTLS()
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, mailbox, command string) string {
		if mailbox != "Work/Receipts" {
			t.Errorf("STORE used mailbox %q", mailbox)
			return tag + " BAD wrong mailbox\r\n"
		}
		if reject.Load() {
			return tag + " NO permission denied\r\n"
		}
		switch command {
		case `UID STORE 42 +FLAGS (\Seen)`:
			return "* 1 FETCH (UID 42 FLAGS (\\Seen))\r\n" + tag + " OK stored\r\n"
		case `UID STORE 42 -FLAGS (\Seen)`:
			return "* 1 FETCH (FLAGS () UID 42)\r\n" + tag + " OK stored\r\n"
		default:
			t.Errorf("unexpected command %q", command)
			return tag + " BAD unexpected command\r\n"
		}
	})
	_, server, account, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{mailActionWindow("Work/Receipts", "custom", 7, 42)})
	path := "/api/v1/messages/" + ids["42"]
	stream, stop := openEvents(t, server, account)
	defer stop()
	configRequest(t, server, "PATCH", path+"/read", `{"read":"true"}`, 400)
	reject.Store(true)
	if body := configRequest(t, server, "PATCH", path+"/read", `{"read":true}`, 502); !strings.Contains(string(body), "IMAP_UPDATE_FAILED") {
		t.Fatalf("read rejection: %s", body)
	}
	if body := configRequest(t, server, "GET", path, "", 200); !strings.Contains(string(body), `"read":false`) {
		t.Fatalf("rejected STORE changed the cache: %s", body)
	}
	reject.Store(false)
	for _, read := range []string{"true", "false"} {
		result := `{"ok":true,"read":` + read + `}`
		if body := configRequest(t, server, "PATCH", path+"/read", `{"read":`+read+`}`, 200); strings.TrimSpace(string(body)) != result {
			t.Fatalf("mark read response: %s", body)
		}
		awaitFrame(t, stream, "event: messages.changed", `"folder":"inbox"`, `"updatedIds":["`+ids["42"]+`"]`)
		if body := configRequest(t, server, "GET", path, "", 200); !strings.Contains(string(body), `"read":`+read) {
			t.Fatalf("committed read state: %s", body)
		}
	}
	for _, want := range []string{`{"count":1,"failedFolders":[]}`, `{"count":0,"failedFolders":[]}`} {
		body := configRequest(t, server, "POST", "/api/v1/accounts/"+account+"/messages/read-all", "", 200)
		if strings.TrimSpace(string(body)) != want {
			t.Fatalf("bulk read response: %s", body)
		}
	}
}

func TestReadAllKeepsConfirmedUIDsWhenOtherMessagesFail(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, mailbox, command string) string {
		if mailbox != "Work/Receipts" || command != `UID STORE 42:43 +FLAGS (\Seen)` {
			t.Errorf("unexpected STORE in %s: %s", mailbox, command)
			return tag + " BAD wrong request\r\n"
		}
		return "* 1 FETCH (UID 42 FLAGS (\\Seen))\r\n" + tag + " OK stored\r\n"
	})
	work := mailActionWindow("Work/Receipts", "custom", 7, 42)
	work.Messages = append(work.Messages, mailActionWindow("Work/Receipts", "custom", 7, 43).Messages[0])
	_, server, account, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work, mailActionWindow("Rebuilt", "junk", 7, 99)})
	stream, stop := openEvents(t, server, account)
	defer stop()
	configRequest(t, server, "PATCH", "/api/v1/messages/"+ids["99"]+"/read", `{"read":true}`, 502)
	result := configRequest(t, server, "POST", "/api/v1/accounts/"+account+"/messages/read-all", "", 207)
	if strings.TrimSpace(string(result)) != `{"count":1,"failedFolders":["inbox","junk"]}` {
		t.Fatalf("partial result: %s", result)
	}
	awaitFrame(t, stream, "event: messages.changed", `"folder":"inbox"`, `"updatedIds":["`+ids["42"]+`"]`)
	for uid, read := range map[string]string{"42": "true", "43": "false", "99": "false"} {
		body := configRequest(t, server, "GET", "/api/v1/messages/"+ids[uid], "", 200)
		if !strings.Contains(string(body), `"read":`+read) {
			t.Fatalf("UID %s read state: %s", uid, body)
		}
	}
}

func TestMarkReadDoesNotCommitAfterAccountChanges(t *testing.T) {
	for _, method := range []string{"PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			started := make(chan struct{}, 1)
			confirm := make(chan struct{})
			tlsConfig, roots := loopbackTLS()
			port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, _ string, command string) string {
				if command != `UID STORE 42 +FLAGS (\Seen)` {
					t.Errorf("unexpected command %q", command)
					return tag + " BAD unexpected command\r\n"
				}
				started <- struct{}{}
				select {
				case <-confirm:
					return "* 1 FETCH (UID 42 FLAGS (\\Seen))\r\n" + tag + " OK stored\r\n"
				case <-t.Context().Done():
					return ""
				}
			})
			_, server, account, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{mailActionWindow("INBOX", "inbox", 7, 42)})
			path := "/api/v1/messages/" + ids["42"]
			stream, stop := openEvents(t, server, account)
			defer stop()
			req, err := http.NewRequestWithContext(t.Context(), "PATCH", server.URL+path+"/read", strings.NewReader(`{"read":true}`))
			require(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			pending := runMailRequest(server, req)
			takeDownloadResult(t, started)
			if method == "PATCH" {
				configRequest(t, server, method, "/api/v1/accounts/"+account, `{"password":"replacement-password"}`, 200)
			} else {
				configRequest(t, server, method, "/api/v1/accounts/"+account, "", 204)
			}
			close(confirm)
			result := takeDownloadResult(t, pending)
			if result.err != nil || result.status != 502 || !strings.Contains(result.body, "IMAP_UPDATE_FAILED") {
				t.Fatalf("read committed after account %s: %+v", method, result)
			}
			if method == "PATCH" {
				if body := configRequest(t, server, "GET", path, "", 200); !strings.Contains(string(body), `"read":false`) {
					t.Fatalf("credential change updated cached read state: %s", body)
				}
			} else {
				configRequest(t, server, "GET", path, "", 404)
			}
			for range 4 {
				if event := frame(t, stream); strings.Contains(event, `"updatedIds":["`+ids["42"]+`"]`) {
					t.Fatalf("uncommitted change appeared in SSE: %s", event)
				}
			}
		})
	}
}

func TestDownloadAttachmentUsesCachedPartAndSafeHeaders(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, mailbox, command string) string {
		if mailbox != "Work/Receipts" {
			t.Errorf("attachment FETCH used mailbox %q", mailbox)
		}
		var part, data string
		switch command {
		case "UID FETCH 42 (UID BODY.PEEK[2.1.MIME])":
			part, data = "2.1.MIME", "Content-Type: Application/PDF; name=ignored.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\n"
		case "UID FETCH 42 (UID BODY.PEEK[2.1])":
			part, data = "2.1", "JVBE\r\n \tRi0=\r\n"
		default:
			t.Errorf("unexpected attachment command %q", command)
			return tag + " BAD wrong part\r\n"
		}
		return "* 1 FETCH (UID 42 " + fixtureLiteral(part, data) + ")\r\n" + tag + " OK fetched\r\n"
	})
	work := mailActionWindow("Work/Receipts", "custom", 7, 42)
	work.Messages[0].Content.Attachments = []mailcontent.Attachment{
		{ID: "opaque/part", Part: "2.1", Filename: `发票/one".pdf`, ContentType: "application/octet-stream"},
	}
	_, server, _, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work})
	path := "/api/v1/messages/" + ids["42"] + "/attachments/"
	status, _ := request(t, server, "GET", path+"opaque%2Fpart", "")
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated attachment status %d", status)
	}
	configRequest(t, server, "GET", path+"missing", "", 404)
	resp := attachmentResponse(t, server, path+"opaque%2Fpart")
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require(t, err)
	if resp.StatusCode != 200 || string(data) != "%PDF-" {
		t.Fatalf("attachment download: %d %q", resp.StatusCode, data)
	}
	for name, want := range map[string]string{
		"Content-Type": "application/pdf", "Cache-Control": "private, no-store", "X-Content-Type-Options": "nosniff",
		"Content-Disposition": `attachment; filename="___one_.pdf"; filename*=UTF-8''%E5%8F%91%E7%A5%A8_one%22.pdf`,
	} {
		if got := resp.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func attachmentResponse(t *testing.T, server *httptest.Server, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+path, nil)
	require(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := server.Client().Do(req)
	require(t, err)
	return resp
}

func mailActionWindow(path, kind string, validity, uid uint32) store.MailboxWindow {
	return store.MailboxWindow{Path: path, Kind: kind, Validity: validity, Messages: []store.IncomingMessage{{UID: uid,
		DisplayTime: "2026-11-01T12:00:00.000Z", Content: &mailcontent.Content{Subject: fmt.Sprint(uid),
			From: []mailcontent.Address{}, To: []mailcontent.Address{}, CC: []mailcontent.Address{}, Attachments: []mailcontent.Attachment{}}}}}
}

func mailActionHTTP(t *testing.T, roots *x509.CertPool, port int, windows []store.MailboxWindow) (*httpapi.API, *httptest.Server, string, map[string]string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"), token, 10)
	require(t, err)
	t.Cleanup(func() { require(t, db.Close()) })
	api := httpapi.NewWithOptions(token, db, httpapi.Options{IMAPTLSConfig: &tls.Config{RootCAs: roots}, EventHeartbeat: 15 * time.Millisecond})
	server := httptest.NewServer(api)
	t.Cleanup(func() { api.Close(); server.Close() })
	id := createIMAPAccount(t, server, port, true)
	account, err := db.GetStoredAccount(t.Context(), id)
	require(t, err)
	_, err = db.SaveMailboxWindows(t.Context(), account, windows, false)
	require(t, err)
	var page struct {
		Items []struct{ ID, Subject string }
	}
	body := configRequest(t, server, "GET", "/api/v1/messages?accountId="+id+"&view=unread", "", 200)
	require(t, json.Unmarshal(body, &page))
	ids := make(map[string]string)
	for _, item := range page.Items {
		ids[item.Subject] = item.ID
	}
	return api, server, id, ids
}

func mailActionIMAP(t *testing.T, config *tls.Config, respond func(net.Conn, *bufio.Reader, string, string, string) string) int {
	t.Helper()
	return loopbackIMAP(t, config, func(conn net.Conn) {
		_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
		if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] fixture\r\n"); err != nil {
			return
		}
		input := bufio.NewReader(conn)
		mailbox := ""
		for {
			line, err := input.ReadString('\n')
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			var reply string
			switch op, args, _ := strings.Cut(command, " "); op {
			case "LOGIN":
				reply = tag + " OK [CAPABILITY IMAP4rev1] logged in\r\n"
			case "SELECT", "EXAMINE":
				mailbox = strings.Trim(args, `"`)
				validity := 7
				if mailbox == "Rebuilt" {
					validity = 8
				}
				reply = fmt.Sprintf("* 3 EXISTS\r\n* OK [UIDVALIDITY %d] generation\r\n%s OK selected\r\n", validity, tag)
			default:
				reply = respond(conn, input, tag, mailbox, command)
			}
			if reply == "" {
				return
			}
			if _, err := io.WriteString(conn, reply); err != nil {
				return
			}
		}
	})
}
