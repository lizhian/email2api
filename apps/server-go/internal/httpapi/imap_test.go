package httpapi_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestIMAPRoutesRequireBearer(t *testing.T) {
	server := httptest.NewServer(httpapi.New(token, nil))
	defer server.Close()
	for _, route := range []struct{ method, path string }{
		{"POST", "/accounts/id/test"}, {"POST", "/accounts/id/sync"},
		{"GET", "/accounts/id/mailboxes"}, {"PUT", "/accounts/id/sync-folders"}, {"GET", "/events"},
	} {
		status, body := request(t, server, route.method, "/api/v1"+route.path, "")
		if status != http.StatusUnauthorized || !strings.Contains(string(body), "UNAUTHORIZED") {
			t.Errorf("%s %s without auth: %d %s", route.method, route.path, status, body)
		}
	}
}

func TestSyncRecoversMalformedBodyStructure(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	var recoverOriginal atomic.Bool
	const badStructure = `(("TEXT" "PLAIN" ("CHARSET" ""UTF-8"") NIL NIL "8BIT" 20 1) "ALTERNATIVE")`
	const goodStructure = `("TEXT" "PLAIN" ("CHARSET" "UTF-8") NIL NIL "8BIT" 20 1)`
	const original = "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=fixture\r\n\r\n" +
		"--fixture\r\nContent-Type: text/html; charset=\"\"UTF-8\"\"\r\n\r\n<p>recovered</p><script>bad()</script>\r\n" +
		"--fixture\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=invoice.pdf\r\n\r\n%PDF-fixture\r\n" +
		"--fixture--\r\n"
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, mailbox, command string) string {
		if strings.HasPrefix(command, "LIST ") {
			return "* LIST () \"/\" INBOX\r\n* LIST (\\Junk) \"/\" Spam\r\n" + tag + " OK listed\r\n"
		}
		if strings.HasPrefix(command, "FETCH ") {
			_, fields, _ := strings.Cut(command, "BODY.PEEK[")
			header := "BODY[" + strings.TrimSuffix(fields, ")")
			var response strings.Builder
			for seq := 1; seq <= 3; seq++ {
				uid := 41 + seq
				if mailbox == "Spam" {
					uid += 100
				}
				row := fixtureMetadata(seq, uid, "03 Nov 2026", header, false)
				if strings.Contains(command, " BODYSTRUCTURE ") {
					end := strings.Index(row, " "+header+" {")
					structure := goodStructure
					if uid == 43 {
						structure = badStructure
					}
					row = row[:end] + " BODYSTRUCTURE " + structure + row[end:]
				}
				response.WriteString(row)
			}
			return response.String() + tag + " OK metadata\r\n"
		}
		var uid int
		if _, err := fmt.Sscanf(command, "UID FETCH %d", &uid); err != nil {
			t.Errorf("unexpected command: %s", command)
			return tag + " BAD unexpected command\r\n"
		}
		switch {
		case strings.HasSuffix(command, "(UID BODYSTRUCTURE)"):
			structure := goodStructure
			if uid == 43 {
				structure = badStructure
			}
			return fmt.Sprintf("* 1 FETCH (UID %d BODYSTRUCTURE %s)\r\n%s OK structure\r\n", uid, structure, tag)
		case strings.Contains(command, "BODY.PEEK[]<0."):
			if uid != 43 {
				t.Errorf("raw fetch used for normal UID %d", uid)
			}
			raw := original
			if !recoverOriginal.Load() {
				raw = "Content-Type: multipart/mixed\r\n\r\nmissing boundary"
			}
			return fmt.Sprintf("* 2 FETCH (UID %d BODY[]<0> {%d}\r\n%s)\r\n%s OK original\r\n", uid, len(raw), raw, tag)
		case strings.HasSuffix(command, "(UID BODY.PEEK[TEXT])"):
			return fmt.Sprintf("* 1 FETCH (UID %d %s)\r\n%s OK text\r\n", uid, fixtureLiteral("TEXT", "normal body"), tag)
		default:
			t.Errorf("unexpected FETCH: %s", command)
			return tag + " BAD unexpected command\r\n"
		}
	})
	window := mailActionWindow("INBOX", "inbox", 7, 43)
	window.Messages[0].Content.Text = "previously cached body"
	_, server, id, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{window})
	stream, stop := openEvents(t, server, id)
	defer stop()
	syncPath := "/api/v1/accounts/" + id + "/sync"
	configRequest(t, server, "POST", syncPath, "", 202)
	awaitFrame(t, stream, "event: account.changed", `"status":"warning"`)
	if accounts := configRequest(t, server, "GET", "/api/v1/accounts", "", 200); !strings.Contains(string(accounts), "1 封邮件未能解析，将重试") {
		t.Fatalf("partial sync warning missing: %s", accounts)
	}
	messagePath := "/api/v1/messages/" + ids["43"]
	if body := configRequest(t, server, "GET", messagePath, "", 200); !strings.Contains(string(body), "previously cached body") {
		t.Fatalf("failed retry changed cached content: %s", body)
	}
	body := configRequest(t, server, "GET", "/api/v1/messages?view=unread", "", 200)
	if !strings.Contains(string(body), "Café receipt 42") || !strings.Contains(string(body), "Café receipt 44") {
		t.Fatalf("bad MIME blocked adjacent messages: %s", body)
	}
	recoverOriginal.Store(true)
	configRequest(t, server, "POST", syncPath, "", 202)
	awaitFrame(t, stream, "event: account.changed", `"status":"connected"`)
	var page store.MessagePage
	require(t, json.Unmarshal(configRequest(t, server, "GET", "/api/v1/messages?view=unread", "", 200), &page))
	for _, uid := range []int{42, 43, 44} {
		i := slices.IndexFunc(page.Items, func(item store.MessageSummary) bool {
			return item.Subject == fmt.Sprintf("Café receipt %d", uid)
		})
		if i < 0 {
			t.Fatalf("UID %d did not sync as unread: %+v", uid, page.Items)
		}
		if uid == 43 {
			if page.Items[i].ID != ids["43"] {
				t.Fatal("retry replaced the cached message ID")
			}
			var detail store.MessageDetail
			body := configRequest(t, server, "GET", "/api/v1/messages/"+page.Items[i].ID, "", 200)
			require(t, json.Unmarshal(body, &detail))
			if detail.HTML == nil || *detail.HTML != "<p>recovered</p>" || len(detail.Attachments) != 1 ||
				detail.Attachments[0].Filename != "invoice.pdf" {
				t.Fatalf("raw MIME fallback did not preserve sanitized content and attachment: %s", body)
			}
		}
	}
}

func TestSyncHealsNULCorruptedExmailCache(t *testing.T) {
	const encoded = "PHA+xvPStc6i0MXTys/ktcfCvMzh0NE8L3A+PHNjcmlwdD5iYWQoKTwvc2NyaXB0Pg=="
	const decoded = "企业微信邮箱登录提醒"
	const body = encoded + "\r\n\x00"
	embeddedNUL := encoded[:4] + "\x00" + encoded[4:]
	tlsConfig, roots := loopbackTLS()
	var metadata, structures, bodies atomic.Int32
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, mailbox, command string) string {
		switch {
		case strings.HasPrefix(command, "LIST "):
			return "* LIST () \"/\" INBOX\r\n" + tag + " OK listed\r\n"
		case mailbox == "INBOX" && strings.HasPrefix(command, "FETCH 1:3 ") && strings.Contains(command, "BODY.PEEK[HEADER.FIELDS"):
			metadata.Add(1)
			_, fields, _ := strings.Cut(command, "BODY.PEEK[")
			header := "BODY[" + strings.TrimSuffix(fields, ")")
			var rows strings.Builder
			for uid := 1; uid <= 3; uid++ {
				rows.WriteString(fixtureMetadata(uid, uid, "03 Nov 2026", header, false))
			}
			return rows.String() + tag + " OK metadata\r\n"
		case command == "UID FETCH 1 (UID BODYSTRUCTURE)":
			structures.Add(1)
			return fmt.Sprintf("* 1 FETCH (UID 1 BODYSTRUCTURE (\"TEXT\" \"HTML\" (\"CHARSET\" \"GB18030\") NIL NIL \"BASE64\" %d 1))\r\n%s OK structure\r\n", len(body), tag)
		case command == "UID FETCH 3 (UID BODYSTRUCTURE)":
			structures.Add(1)
			return fmt.Sprintf("* 3 FETCH (UID 3 BODYSTRUCTURE (\"TEXT\" \"PLAIN\" NIL NIL NIL \"BASE64\" %d 1))\r\n%s OK structure\r\n", len(embeddedNUL), tag)
		case command == "UID FETCH 1 (UID BODY.PEEK[TEXT])":
			bodies.Add(1)
			return fmt.Sprintf("* 1 FETCH (UID 1 %s)\r\n%s OK text\r\n", fixtureLiteral("TEXT", body), tag)
		case command == "UID FETCH 3 (UID BODY.PEEK[TEXT])":
			bodies.Add(1)
			return fmt.Sprintf("* 3 FETCH (UID 3 %s)\r\n%s OK text\r\n", fixtureLiteral("TEXT", embeddedNUL), tag)
		default:
			t.Errorf("unexpected IMAP command in %s: %s", mailbox, command)
			return tag + " BAD unexpected command\r\n"
		}
	})
	window := mailActionWindow("INBOX", "inbox", 7, 1)
	window.Messages = append(window.Messages,
		mailActionWindow("INBOX", "inbox", 7, 2).Messages[0],
		mailActionWindow("INBOX", "inbox", 7, 3).Messages[0],
	)
	for _, message := range window.Messages {
		message.Content.HTMLPolicyVersion = 3
		message.Content.AttachmentMetadataVersion = mailcontent.AttachmentMetadataVersion
	}
	corruptedHTML := body
	window.Messages[0].Content.HTML = &corruptedHTML
	window.Messages[1].Content.Text = "healthy cached body"
	window.Messages[2].Content.HTML = nil
	window.Messages[2].Content.Text = "stale text\x00"
	_, server, accountID, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{window})
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"pollIntervalSeconds":3600}`, 200)
	stream, stop := openEvents(t, server, accountID)
	defer stop()
	syncPath := "/api/v1/accounts/" + accountID + "/sync"
	configRequest(t, server, "POST", syncPath, "", 202)
	awaitFrame(t, stream, "event: messages.changed", ids["1"], ids["3"])
	// The fixture only exposes INBOX, so a successful sync reports a missing junk folder.
	awaitFrame(t, stream, "event: account.changed", `"status":"warning"`, `"lastSyncedAt":"`)
	if metadata.Load() != 1 || structures.Load() != 2 || bodies.Load() != 2 {
		t.Fatalf("first sync FETCH counts: metadata=%d, structure=%d, body=%d", metadata.Load(), structures.Load(), bodies.Load())
	}

	var detail store.MessageDetail
	response := configRequest(t, server, "GET", "/api/v1/messages/"+ids["1"], "", 200)
	require(t, json.Unmarshal(response, &detail))
	if detail.ID != ids["1"] || detail.DisplayTime != window.Messages[0].DisplayTime ||
		detail.Text != decoded || detail.HTML == nil || *detail.HTML != "<p>"+decoded+"</p>" {
		t.Fatalf("cached Exmail body did not heal in place: %s", response)
	}
	response = configRequest(t, server, "GET", "/api/v1/messages/"+ids["3"], "", 200)
	require(t, json.Unmarshal(response, &detail))
	if detail.ID != ids["3"] || detail.DisplayTime != window.Messages[2].DisplayTime ||
		detail.Text != encoded || detail.HTML != nil {
		t.Fatalf("cached text-only NUL did not heal and strip embedded NUL: %s", response)
	}

	configRequest(t, server, "POST", syncPath, "", 202)
	awaitFrame(t, stream, "event: account.changed", `"status":"warning"`, `"lastSyncedAt":"`)
	if metadata.Load() != 2 || structures.Load() != 2 || bodies.Load() != 2 {
		t.Fatalf("second sync FETCH counts: metadata=%d, structure=%d, body=%d", metadata.Load(), structures.Load(), bodies.Load())
	}
}

func TestManualIMAPSyncAndEvents(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	var phase atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	hanging := make(chan struct{}, 1)
	hangClosed := make(chan struct{}, 1)
	port := loopbackIMAP(t, tlsConfig, func(conn net.Conn) {
		mailbox := ""
		selected := false
		read := bufio.NewReader(conn)
		if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1 IDLE] fixture\r\n"); err != nil {
			return
		}
		for {
			line, err := read.ReadString('\n')
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			operation, args, _ := strings.Cut(command, " ")
			step := phase.Load()
			reply := ""
			switch operation {
			case "LOGIN":
				if command != `LOGIN "local@example.test" "fixture-password"` {
					t.Errorf("unexpected local LOGIN: %q", command)
					return
				}
				reply = tag + " OK [CAPABILITY IMAP4rev1 IDLE] logged in\r\n"
			case "LIST":
				spam := "Spam"
				if step >= 4 {
					spam = "Spam-2"
				}
				reply = "* LIST () \"/\" INBOX\r\n* LIST (\\Sent) \"/\" Sent\r\n"
				if step != 7 {
					reply += fmt.Sprintf("* LIST (\\Junk) \"/\" %s\r\n", spam)
				}
				if step != 6 && step != 7 {
					reply += "* LIST (\\Noselect) \"/\" Work\r\n* LIST () \"/\" Work/Receipts\r\n"
				}
				if step == 3 {
					reply += tag + " NO temporary LIST failure\r\n"
				} else {
					reply += tag + " OK listed\r\n"
				}
			case "EXAMINE":
				mailbox = strings.Trim(args, "\"")
				count := 0
				switch mailbox {
				case "INBOX":
					count = 4
				case "Spam", "Spam-2":
					count = 1
				case "Work/Receipts":
				default:
					t.Errorf("unexpected mailbox selected: %q", mailbox)
				}
				validity := 7
				if step > 0 && mailbox == "INBOX" {
					validity = 8
				}
				selected = true
				reply = fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY %d] generation\r\n* OK [UIDNEXT 100] next UID\r\n%s OK [READ-ONLY] selected\r\n", count, validity, tag)
			case "IDLE":
				if _, err := io.WriteString(conn, "+ idling\r\n"); err != nil {
					return
				}
				if done, err := read.ReadString('\n'); err != nil {
					return
				} else if done != "DONE\r\n" {
					t.Errorf("overlapping IDLE command: %q", done)
					return
				}
				reply = tag + " OK idle ended\r\n"
			case "FETCH":
				if !selected || !strings.Contains(command, "BODY.PEEK[HEADER.FIELDS") {
					t.Errorf("unexpected metadata FETCH: %s", command)
					return
				}
				headers := "BODY[" + strings.SplitN(command, "BODY.PEEK[", 2)[1]
				headers = strings.TrimSuffix(headers, ")")
				if mailbox == "INBOX" {
					if step == 5 {
						hanging <- struct{}{}
						_, _ = read.ReadByte()
						hangClosed <- struct{}{}
						return
					}
					if !strings.HasPrefix(args, "2:4 ") {
						t.Errorf("expected a sequence window of 2:4, got %s", args)
					}
					if step == 0 {
						select {
						case started <- struct{}{}:
						default:
						}
						select {
						case <-release:
						case <-t.Context().Done():
							return
						}
					}
					reply = fixtureMetadata(2, 41, "02 Nov 2026", headers, false)
					if step != 1 {
						reply += fixtureMetadata(3, 42, "03 Nov 2026", headers, false)
						reply += fixtureMetadata(4, 43, "04 Nov 2026", headers, true)
					}
					if step == 6 || step == 7 {
						reply = strings.Replace(reply, "UID 42 FLAGS ()", "UID 42 FLAGS (\\Seen)", 1)
					}
				} else {
					if !strings.HasPrefix(args, "1 ") {
						t.Errorf("unexpected junk sequence window: %s", args)
					}
					reply = fixtureMetadata(1, 99, "02 Nov 2026", headers, false)
					// Tie with inbox UID 41 would favor inbox. The later time keeps junk.
					reply = strings.ReplaceAll(reply, "12:00:00", "13:00:00")
				}
				reply += tag + " OK metadata\r\n"
			case "UID":
				if step == 6 {
					t.Errorf("fetched a body again for a cached UID: %q", args)
					return
				}
				structure := strings.HasSuffix(args, "(UID BODYSTRUCTURE)")
				if !structure && !strings.HasSuffix(args, "(UID BODY.PEEK[1] BODY.PEEK[2.1] BODY.PEEK[2.2])") {
					t.Errorf("unexpected body FETCH: %q", args)
					return
				}
				fields := strings.Fields(args)
				seq := map[string]int{"41": 2, "42": 3, "43": 4, "99": 1}[fields[1]]
				if seq == 0 {
					t.Errorf("unexpected UID %s", fields[1])
					return
				}
				if structure {
					reply = fixtureStructure(tag, seq, fields[1])
					break
				}
				reply = fmt.Sprintf("* %d FETCH (UID %s ", seq, fields[1]) +
					fixtureLiteral("1", "Caf=E9 verification code: AB12CD") + " " + fixtureLiteral("2.1", fixtureHTML)
				if step != 2 || fields[1] != "43" {
					reply += " " + fixtureLiteral("2.2", "iVBORw0KGgo=")
				}
				reply += ")\r\n" + tag + " OK body\r\n"
			default:
				t.Errorf("unexpected IMAP command: %q", command)
				return
			}
			if _, err := io.WriteString(conn, reply); err != nil {
				return
			}
		}
	})

	pathDB := filepath.Join(t.TempDir(), "test.db")
	api, server, closeService := imapHTTP(t, roots, pathDB)
	id := createIMAPAccount(t, server, port, true)
	path := "/api/v1/accounts/" + id
	configRequest(t, server, "POST", path+"/test", "", 200)
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxMessagesPerAccount":3}`, 200)
	for _, payload := range []string{
		`{"folders":[{"path":"INBOX","mode":"idle"}]}`,
		`{"folders":[{"path":"Work/Receipts","mode":"idle"},{"path":"Work/Receipts","mode":"polling"}]}`,
	} {
		configRequest(t, server, "PUT", path+"/sync-folders", payload, 400)
	}
	configRequest(t, server, "PUT", path+"/sync-folders", `{"folders":[{"path":" Work/Receipts ","mode":"polling"}]}`, 200)
	boxes := string(configRequest(t, server, "GET", path+"/mailboxes", "", 200))
	for _, want := range []string{`"path":"INBOX"`, `"path":"Spam"`, `"name":"Receipts","depth":1`, `"selectedMode":"polling"`} {
		if !strings.Contains(boxes, want) {
			t.Fatalf("missing %q in %s", want, boxes)
		}
	}
	if strings.Contains(boxes, `"path":"Sent"`) || strings.Contains(boxes, `"path":"Work"`) {
		t.Fatalf("unselectable mailbox exposed: %s", boxes)
	}
	configRequest(t, server, "GET", "/api/v1/events?accountId=bad", "", 400)

	stream, stop := openEvents(t, server, id)
	defer stop()
	unrelated, stopUnrelated := openEvents(t, server, "b0af3313-c17c-45e7-a707-fcd2495a6cc0")
	defer stopUnrelated()
	if got := frame(t, unrelated); got != ": ping\n" {
		t.Fatalf("heartbeat: %q", got)
	}
	start := func(want string) {
		t.Helper()
		body := configRequest(t, server, "POST", path+"/sync", "", 202)
		if want != "" && strings.TrimSpace(string(body)) != fmt.Sprintf(`{"status":%q}`, want) {
			t.Fatalf("sync trigger: %s", body)
		}
	}
	wait := func(status string) {
		t.Helper()
		awaitFrame(t, stream, "event: account.changed", `"status":"`+status+`"`)
	}
	start("started")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("manual sync did not reach FETCH")
	}
	start("running")
	close(release)
	wait("connecting")
	added := awaitFrame(t, stream, "event: messages.changed", `"folder":"inbox"`)
	if strings.Contains(added, "example.test") || strings.Contains(added, "subject") {
		t.Fatalf("event exposed message content: %s", added)
	}
	wait("connected")
	for range 6 {
		if got := frame(t, unrelated); got != ": ping\n" {
			t.Fatalf("account filter leaked event: %s", got)
		}
	}
	stopUnrelated()

	type summary struct {
		ID, Subject          string
		Read, HasAttachments bool
	}
	list := func(view string) []summary {
		t.Helper()
		body := configRequest(t, server, "GET", "/api/v1/messages?accountId="+id+"&view="+view, "", 200)
		var page struct{ Items []summary }
		require(t, json.Unmarshal(body, &page))
		return page.Items
	}
	inbox, junk := list("all"), list("junk")
	if len(inbox) != 3 || len(junk) != 1 || !inbox[0].Read || !inbox[0].HasAttachments || inbox[0].Subject != "Café receipt 43" {
		t.Fatalf("unexpected inbox/junk: %+v / %+v", inbox, junk)
	}
	msgPath := "/api/v1/messages/" + inbox[0].ID
	detail := configRequest(t, server, "GET", msgPath, "", 200)
	var message struct {
		HTML, Text, VerificationCode, UnsubscribeURL, ForwardedVia string
		Attachments                                                []struct {
			ID, Filename, ContentType string
			Size                      int
		}
	}
	require(t, json.Unmarshal(detail, &message))
	if message.Text != "Café verification code: AB12CD" || message.VerificationCode != "AB12CD" ||
		message.UnsubscribeURL != "https://example.test/leave" || message.ForwardedVia != "relay@example.test" {
		t.Fatalf("unexpected MIME/classification: %s", detail)
	}
	if len(message.Attachments) != 1 || message.Attachments[0].Filename != "facture.pdf" ||
		message.Attachments[0].Size != 513 || message.Attachments[0].ContentType != "application/pdf" || message.Attachments[0].ID == "" {
		t.Fatalf("attachment metadata: %+v", message.Attachments)
	}
	for _, want := range []string{`data-safe-href="https://example.test/leave"`, `data-remote-src="https://images.example.test/p.png"`,
		`src="data:image/png;base64,iVBORw0KGgo="`, "background-image:url(data:image/png;base64,iVBORw0KGgo=)", "<style>"} {
		if !strings.Contains(message.HTML, want) {
			t.Errorf("safe HTML missing %q: %s", want, message.HTML)
		}
	}
	for _, forbidden := range []string{"javascript", "untrusted", "onerror", "data:image/svg", "evil.example", "<script", "@import"} {
		if strings.Contains(message.HTML, forbidden) {
			t.Errorf("unsafe HTML contains %q: %s", forbidden, message.HTML)
		}
	}

	configRequest(t, server, "PATCH", path, `{"aliases":["route@example.test","relay@example.test"]}`, 200)
	awaitFrame(t, stream, "event: messages.changed", inbox[0].ID, `"updatedIds":["`)
	after := configRequest(t, server, "GET", msgPath, "", 200)
	if strings.Contains(string(after), `"forwarded"`) || !strings.Contains(string(after), `"forwardedVia":null`) {
		t.Fatalf("alias reclassification: %s", after)
	}
	for _, failed := range []int32{1, 2, 3} {
		phase.Store(failed)
		if failed == 3 {
			// Changing credentials restarts account discovery and drains the old sessions.
			configRequest(t, server, "PATCH", path, `{"password":"fixture-password"}`, 200)
		} else {
			start("")
		}
		wait("error")
		if got := list("all"); !slices.Equal(got, inbox) {
			t.Fatalf("failure %d modified inbox: %+v", failed, got)
		}
		if got := list("junk"); !slices.Equal(got, junk) {
			t.Fatalf("failure %d modified junk: %+v", failed, got)
		}
	}
	phase.Store(4)
	wait("connected")
	newInbox, newJunk := list("all"), list("junk")
	if len(newInbox) != 3 || len(newJunk) != 1 || newInbox[0].ID == inbox[0].ID || newJunk[0].ID == junk[0].ID {
		t.Fatalf("UIDVALIDITY and mailbox move did not replace cached IDs: %+v / %+v", newInbox, newJunk)
	}
	configRequest(t, server, "GET", msgPath, "", 404)
	phase.Store(6)
	configRequest(t, server, "PATCH", path, `{"password":"fixture-password"}`, 200)
	awaitFrame(t, stream, "event: messages.changed", newInbox[1].ID, `"updatedIds":["`)
	wait("warning")
	if found := list("all"); len(found) != 3 || found[1].ID != newInbox[1].ID || !found[1].Read {
		t.Fatalf("metadata-only sync failed to update read state: %+v", found)
	}
	boxes = string(configRequest(t, server, "GET", path+"/mailboxes", "", 200))
	if !strings.Contains(boxes, `"available":false,"selectedMode":"polling"`) {
		t.Fatalf("missing saved folder was not reported: %s", boxes)
	}
	phase.Store(7)
	configRequest(t, server, "PATCH", path, `{"password":"fixture-password"}`, 200)
	awaitFrame(t, stream, "event: messages.changed", `"folder":"junk"`, `"deletedIds":["`+newJunk[0].ID+`"]`)
	if got := list("junk"); len(got) != 0 {
		t.Fatalf("successful discovery without a junk folder left old junk: %+v", got)
	}
	wait("warning")
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxMessagesPerAccount":1}`, 200)
	awaitFrame(t, stream, "event: messages.changed", `"deletedIds":["`)
	if len(list("all")) != 1 || len(list("junk")) != 0 {
		t.Fatal("account retention did not apply")
	}
	finalDetail := configRequest(t, server, "GET", "/api/v1/messages/"+newInbox[0].ID, "", 200)

	// Restore a three-message window before blocking a live sync on the IMAP socket.
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxMessagesPerAccount":3}`, 200)
	phase.Store(5)
	start("")
	select {
	case <-hanging:
	case <-time.After(3 * time.Second):
		t.Fatal("sync did not open the hanging FETCH")
	}
	api.Close()
	select {
	case <-hangClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown left the IMAP socket open")
	}
	for {
		if _, err := stream.ReadString('\n'); err != nil {
			if err != io.EOF {
				t.Fatalf("SSE shutdown: %v", err)
			}
			break
		}
	}
	closeService()
	reopened, err := store.Open(pathDB, token, 10)
	require(t, err)
	defer reopened.Close()
	var beforeReopen store.MessageDetail
	require(t, json.Unmarshal(finalDetail, &beforeReopen))
	detailAfterReopen, err := reopened.GetMessage(t.Context(), beforeReopen.ID)
	require(t, err)
	if !reflect.DeepEqual(detailAfterReopen, beforeReopen) {
		t.Fatal("reopening the cache changed the synchronized message detail")
	}
	_, location, attachment, err := reopened.AttachmentLocation(t.Context(), beforeReopen.ID, *beforeReopen.Attachments[0].ID)
	require(t, err)
	if location.Path != "INBOX" || location.UID != 43 || location.Validity != "8" || attachment.Part != "3" || attachment.Encoding != "base64" {
		t.Fatalf("reopening the cache changed the attachment reference: %+v %+v", location, attachment)
	}
}

const fixtureHTML = `<html><head><title>untrusted</title><style>.hero{width:32px}</style></head><body><script>untrusted()</script>
    <div class="hero" style="background-image:url(cid:LOGO@example.test)">Hello</div><img src="cid:LOGO@example.test" onerror="untrusted()">
    <img src="https://images.example.test/p.png"><img src="cid:svg@example.test"><img src="data:image/svg+xml,untrusted">
    <img data-remote-src="https://evil.example/p"><a data-safe-href="https://evil.example/a">forged</a>
    <a href="javascript:untrusted()">bad</a><div style="background-image:image-set('https://evil.example/img')">unsafe CSS</div>
    <div style="background-image:url(https://evil.example/img)">remote CSS</div>
    <p>To unsubscribe <a href="https://example.test/leave">click here</a></p></body></html>`

func fixtureMetadata(seq, uid int, date, header string, seen bool) string {
	flags, forwarding := "", "\r\n"
	if seen {
		flags, forwarding = "\\Seen", "Resent-Sender: Relay <relay@example.test>\r\n\r\n"
	}
	return fmt.Sprintf(`* %d FETCH (UID %d FLAGS (%s) INTERNALDATE "%s 12:00:00 +0000" ENVELOPE ("%s 12:00:00 +0000" "=?UTF-8?Q?Caf=C3=A9_receipt_%d?=" (("Sender" NIL "sender" "example.test")) NIL NIL ((NIL NIL "route" "example.test")) NIL NIL NIL NIL) %s {%d}`+"\r\n%s)\r\n",
		seq, uid, flags, strings.ReplaceAll(date, " ", "-"), date, uid, header, len(forwarding), forwarding)
}

func fixtureStructure(tag string, seq int, uid string) string {
	structure := `(("TEXT" "PLAIN" ("CHARSET" "iso-8859-1") NIL NIL "QUOTED-PRINTABLE" 34 1 NIL NIL)
(("TEXT" "HTML" ("CHARSET" "UTF-8") NIL NIL "8BIT" 900 1 NIL NIL)
("IMAGE" "PNG" NIL "<LOGO@example.test>" NIL "BASE64" 12 NIL ("INLINE" ("FILENAME" "logo.png")))
("IMAGE" "SVG+XML" NIL "<svg@example.test>" NIL "8BIT" 10 NIL ("INLINE" NIL)) "RELATED" NIL NIL)
("APPLICATION" "PDF" NIL NIL NIL "BASE64" 513 NIL ("ATTACHMENT" ("FILENAME" "facture.pdf"))) "MIXED" NIL NIL)`
	structure = strings.ReplaceAll(structure, "\n", "")
	return fmt.Sprintf("* %d FETCH (UID %s BODYSTRUCTURE %s)\r\n%s OK structure\r\n", seq, uid, structure, tag)
}

func fixtureLiteral(part, data string) string {
	return fmt.Sprintf("BODY[%s] {%d}\r\n%s", part, len(data), data)
}

func TestIMAPConnectionRequiresVerifiedTLS(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	for _, scenario := range []struct {
		name            string
		trust, startTLS bool
		login           bool
		status          int
	}{
		{"STARTTLS with provider ID and PLAIN auth", true, true, false, 200},
		{"STARTTLS with two LOGIN prompts", true, true, true, 200},
		{"untrusted STARTTLS certificate", false, true, false, 502},
		{"STARTTLS unavailable", true, false, false, 502},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var authenticated atomic.Bool
			port := loopbackIMAP(t, nil, func(conn net.Conn) {
				send := func(reply string) bool {
					_, err := io.WriteString(conn, reply)
					return err == nil
				}
				if !send("* OK [CAPABILITY IMAP4rev1 STARTTLS] fixture\r\n") {
					return
				}
				read := bufio.NewReader(conn)
				line, err := read.ReadString('\n')
				if err != nil {
					return
				}
				tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
				if command != "STARTTLS" {
					t.Errorf("received %q before TLS", command)
					return
				}
				if !scenario.startTLS {
					send(tag + " NO TLS not available\r\n")
					if line, err := read.ReadString('\n'); err == nil {
						t.Errorf("received %q after STARTTLS refusal", line)
					}
					return
				}
				if !send(tag + " OK upgrade\r\n") {
					return
				}
				secure := tls.Server(conn, tlsConfig)
				if err := secure.Handshake(); err != nil {
					if scenario.trust {
						t.Errorf("TLS handshake: %v", err)
					}
					return
				}
				conn, read = secure, bufio.NewReader(secure)
				caps := "IMAP4rev1 ID LOGINDISABLED AUTH=PLAIN SASL-IR"
				if scenario.login {
					caps = "IMAP4rev1 ID LOGINDISABLED AUTH=LOGIN"
				}
				identified := false
				for {
					line, err := read.ReadString('\n')
					if err != nil {
						return
					}
					tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
					switch {
					case command == "CAPABILITY":
						send("* CAPABILITY " + caps + "\r\n" + tag + " OK capability\r\n")
					case command == `ID ("name" "email2api")`:
						identified = true
						send(`* ID ("name" "fixture")` + "\r\n" + tag + " OK ID\r\n")
					case scenario.login && command == "AUTHENTICATE LOGIN":
						for _, pair := range [][2]string{{"Username:", "local@example.test"}, {"Password:", "fixture-password"}} {
							if !send("+ " + base64.StdEncoding.EncodeToString([]byte(pair[0])) + "\r\n") {
								return
							}
							answer, err := read.ReadString('\n')
							if err != nil || strings.TrimSpace(answer) != base64.StdEncoding.EncodeToString([]byte(pair[1])) {
								t.Errorf("incorrect LOGIN response to %s", pair[0])
								return
							}
						}
						authenticated.Store(true)
						send(tag + " OK [CAPABILITY IMAP4rev1 ID] authenticated\r\n")
					case strings.HasPrefix(command, "AUTHENTICATE PLAIN "):
						secret := base64.StdEncoding.EncodeToString([]byte("\x00local@example.test\x00fixture-password"))
						if !identified || strings.TrimPrefix(command, "AUTHENTICATE PLAIN ") != secret {
							t.Errorf("incorrect provider identification or PLAIN credentials")
							return
						}
						authenticated.Store(true)
						send(tag + " OK [CAPABILITY IMAP4rev1 ID] authenticated\r\n")
					default:
						t.Errorf("unexpected IMAP command after STARTTLS: %q", command)
						return
					}
				}
			})
			trustedRoots := x509.NewCertPool()
			if scenario.trust {
				trustedRoots = roots
			}
			_, server, _ := imapHTTP(t, trustedRoots, filepath.Join(t.TempDir(), "test.db"))
			id := createIMAPAccount(t, server, port, false)
			body := configRequest(t, server, "POST", "/api/v1/accounts/"+id+"/test", "", scenario.status)
			if authenticated.Load() != (scenario.status == 200) {
				t.Fatalf("unexpected authentication after TLS: %s", body)
			}
			if scenario.status == 502 && !strings.Contains(string(body), "IMAP_CONNECTION_FAILED") {
				t.Fatalf("IMAP TLS error response: %s", body)
			}
		})
	}
}

func loopbackTLS() (*tls.Config, *x509.CertPool) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	return &tls.Config{Certificates: fixture.TLS.Certificates}, roots
}

func loopbackIMAP(t *testing.T, config *tls.Config, serve func(net.Conn)) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require(t, err)
	if config != nil {
		listener = tls.NewListener(listener, config)
	}
	var connections sync.WaitGroup
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				serve(conn)
			})
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-closed
		connections.Wait()
	})
	return listener.Addr().(*net.TCPAddr).Port
}

func imapHTTP(t *testing.T, roots *x509.CertPool, path string) (*httpapi.API, *httptest.Server, func()) {
	t.Helper()
	db, err := store.Open(path, token, 10)
	require(t, err)
	api := httpapi.NewWithOptions(token, db, httpapi.Options{IMAPTLSConfig: &tls.Config{RootCAs: roots}, EventHeartbeat: 15 * time.Millisecond})
	server := httptest.NewServer(api)
	closeService := sync.OnceFunc(func() {
		api.Close()
		server.Close()
		require(t, db.Close())
	})
	t.Cleanup(closeService)
	return api, server, closeService
}

func createIMAPAccount(t *testing.T, server *httptest.Server, port int, secure bool) string {
	t.Helper()
	payload := fmt.Sprintf(`{"email":"local@example.test","password":"fixture-password","imap":{"provider":"163","host":"127.0.0.1","port":%d,"secure":%t}}`, port, secure)
	var account struct{ ID string }
	require(t, json.Unmarshal(configRequest(t, server, "POST", "/api/v1/accounts", payload, 201), &account))
	return account.ID
}

func openEvents(t *testing.T, server *httptest.Server, account string) (*bufio.Reader, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/v1/events?accountId="+account, nil)
	require(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := server.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := func() { cancel(); _ = res.Body.Close() }
	t.Cleanup(stop)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" || res.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("invalid SSE response: %d %v", res.StatusCode, res.Header)
	}
	reader := bufio.NewReader(res.Body)
	awaitFrame(t, reader, "id: ", "event: ready", `"serverTime":`)
	return reader, stop
}

func frame(t *testing.T, stream *bufio.Reader) string {
	t.Helper()
	var result strings.Builder
	for {
		line, err := stream.ReadString('\n')
		require(t, err)
		if line == "\n" {
			return result.String()
		}
		result.WriteString(line)
	}
}

func awaitFrame(t *testing.T, stream *bufio.Reader, pieces ...string) string {
	t.Helper()
	for {
		got := frame(t, stream)
		if strings.Contains(got, "event: account.changed") && !slices.Contains(pieces, "event: account.changed") &&
			strings.Contains(got, `"status":"error"`) {
			t.Fatalf("account failed while waiting for %v: %s", pieces, got)
		}
		if slices.ContainsFunc(pieces, func(want string) bool { return !strings.Contains(got, want) }) {
			continue
		}
		return got
	}
}
