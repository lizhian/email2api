package httpapi_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupervisorStartsSavedAccountAndKeepsIndependentIdleSessions(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	type idleRound struct {
		mailbox string
		conn    net.Conn
	}
	idling := make(chan idleRound, 10)
	var stallInbox, readInbox atomic.Bool
	stalled, closed := make(chan struct{}), make(chan struct{})
	port := loopbackIMAP(t, tlsConfig, func(conn net.Conn) {
		read := bufio.NewReader(conn)
		if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1 IDLE] fixture\r\n"); err != nil {
			return
		}
		var mailbox string
		for {
			line, err := read.ReadString('\n')
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			operation, args, _ := strings.Cut(command, " ")
			var reply string
			switch operation {
			case "LOGIN":
				reply = tag + " OK [CAPABILITY IMAP4rev1 IDLE] authenticated\r\n"
			case "LIST":
				reply = "* LIST () \"/\" INBOX\r\n* LIST (\\Junk) \"/\" Spam\r\n" +
					"* LIST () \"/\" Work/Updates\r\n" + tag + " OK listed\r\n"
			case "EXAMINE":
				mailbox = strings.Trim(args, "\"")
				count := 0
				if mailbox == "INBOX" {
					count = 1
				}
				reply = fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY 7] validity\r\n%s OK [READ-ONLY] selected\r\n", count, tag)
			case "FETCH":
				_, fields, ok := strings.Cut(args, "BODY.PEEK[")
				if mailbox != "INBOX" || !ok || !strings.HasPrefix(args, "1 ") {
					t.Errorf("unexpected notification refresh: %s", command)
					return
				}
				header := "BODY[" + strings.TrimSuffix(fields, ")")
				reply = fixtureMetadata(1, 42, "03 Nov 2026", header, readInbox.Load()) + tag + " OK metadata\r\n"
			case "UID":
				if args == "FETCH 42 (UID BODYSTRUCTURE)" {
					reply = fixtureStructure(tag, 1, "42")
					break
				}
				reply = "* 1 FETCH (UID 42 " + fixtureLiteral("1", "body") + " " + fixtureLiteral("2.1", "<p>body</p>") +
					" " + fixtureLiteral("2.2", "iVBORw0KGgo=") + ")\r\n" + tag + " OK body\r\n"
			case "IDLE":
				if mailbox == "" {
					t.Error("IDLE started without selecting a mailbox")
					return
				}
				if _, err := io.WriteString(conn, "+ idling\r\n"); err != nil {
					return
				}
				idling <- idleRound{mailbox, conn}
				if done, err := read.ReadString('\n'); err != nil {
					return
				} else if done != "DONE\r\n" {
					t.Errorf("command overlapped IDLE for %s: %q", mailbox, done)
					return
				}
				if mailbox == "INBOX" && stallInbox.CompareAndSwap(true, false) {
					close(stalled)
					if next, err := read.ReadString('\n'); err == nil {
						t.Errorf("command sent before the server acknowledged DONE: %q", next)
					}
					close(closed)
					return
				}
				reply = tag + " OK idle ended\r\n"
			default:
				t.Errorf("unexpected command: %s", command)
				return
			}
			if _, err := io.WriteString(conn, reply); err != nil {
				return
			}
		}
	})
	path := filepath.Join(t.TempDir(), "test.db")
	_, setup, closeSetup := imapHTTP(t, roots, path)
	id := createIMAPAccount(t, setup, port, true)
	configRequest(t, setup, "PUT", "/api/v1/accounts/"+id+"/sync-folders",
		`{"folders":[{"path":"Work/Updates","mode":"idle"}]}`, 200)
	closeSetup()

	api, server, _ := imapHTTP(t, roots, path)
	stream, stop := openEvents(t, server, id)
	defer stop()
	api.Start()
	awaitIdle := func() idleRound {
		t.Helper()
		select {
		case round := <-idling:
			return round
		case <-time.After(3 * time.Second):
			t.Fatal("waiting for an IDLE session")
			return idleRound{}
		}
	}
	seen := map[string]net.Conn{}
	for seen["INBOX"] == nil || seen["Spam"] == nil || seen["Work/Updates"] == nil {
		round := awaitIdle()
		seen[round.mailbox] = round.conn
	}
	if seen["INBOX"] == seen["Spam"] || seen["INBOX"] == seen["Work/Updates"] || seen["Spam"] == seen["Work/Updates"] {
		t.Fatal("IDLE mailboxes shared a connection")
	}
	accounts := string(configRequest(t, server, "GET", "/api/v1/accounts", "", 200))
	for _, want := range []string{fmt.Sprintf(`"id":%q`, id), `"status":"connected"`, `"syncMode":"idle"`, `"lastSyncedAt":"`} {
		if !strings.Contains(accounts, want) {
			t.Fatalf("missing %s in %s", want, accounts)
		}
	}
	status := configRequest(t, server, "POST", "/api/v1/accounts/"+id+"/sync", "", 202)
	if !strings.Contains(string(status), `"status":"started"`) {
		t.Fatalf("first manual sync returned %s", status)
	}
	for range 3 {
		round := awaitIdle()
		if seen[round.mailbox] != round.conn {
			t.Fatalf("manual sync replaced the live %s session", round.mailbox)
		}
	}
	readInbox.Store(true)
	_, err := io.WriteString(seen["INBOX"], "* 1 FETCH (UID 42 FLAGS (\\Seen))\r\n")
	require(t, err)
	awaitFrame(t, stream, "event: messages.changed", `"updatedIds":["`)
	messages := string(configRequest(t, server, "GET", "/api/v1/messages?accountId="+id, "", 200))
	if !strings.Contains(messages, `"read":true`) {
		t.Fatalf("IDLE flag change did not reach the cache: %s", messages)
	}
	if round := awaitIdle(); round.mailbox != "INBOX" || round.conn != seen["INBOX"] {
		t.Fatalf("flag update replaced the live inbox session: %s", round.mailbox)
	}

	stallInbox.Store(true)
	_, err = io.WriteString(seen["INBOX"], "* 1 EXISTS\r\n* 1 EXISTS\r\n")
	require(t, err)
	select {
	case <-stalled:
	case <-time.After(3 * time.Second):
		t.Fatal("mailbox notifications did not interrupt IDLE")
	}
	status = configRequest(t, server, "POST", "/api/v1/accounts/"+id+"/sync", "", 202)
	if !strings.Contains(string(status), `"status":"running"`) {
		t.Fatalf("duplicate sync during DONE returned %s", status)
	}
	for range 2 {
		round := awaitIdle()
		if round.mailbox == "INBOX" || round.conn != seen[round.mailbox] {
			t.Fatalf("optional folder did not sync independently while inbox was half-open: %s", round.mailbox)
		}
	}
	select {
	case <-closed:
	case <-time.After(7 * time.Second):
		t.Fatal("half-open IDLE connection was left open")
	}
	awaitFrame(t, stream, "event: account.changed", `"status":"error"`)
	if round := awaitIdle(); round.mailbox != "INBOX" || round.conn == seen["INBOX"] {
		t.Fatalf("inbox was not reconnected: %s", round.mailbox)
	}
	awaitFrame(t, stream, "event: account.changed", `"status":"connected"`)
}

func TestSupervisorReschedulesSharedFallbackPollingAndDrainsOnDelete(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	type mailboxEvent struct {
		path   string
		closed <-chan struct{}
	}
	examined := make(chan mailboxEvent, 20)
	polled := make(chan mailboxEvent, 20)
	port := loopbackIMAP(t, tlsConfig, func(conn net.Conn) {
		closed := make(chan struct{})
		defer close(closed)
		var selected string
		read := bufio.NewReader(conn)
		if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] fixture\r\n"); err != nil {
			return
		}
		for {
			line, err := read.ReadString('\n')
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			operation, args, _ := strings.Cut(command, " ")
			var reply string
			switch operation {
			case "LOGIN":
				reply = tag + " OK [CAPABILITY IMAP4rev1] authenticated\r\n"
			case "LIST":
				reply = "* LIST () \"/\" INBOX\r\n* LIST (\\Junk) \"/\" Spam\r\n" +
					"* LIST () \"/\" Work/A\r\n* LIST () \"/\" Work/B\r\n" + tag + " OK listed\r\n"
			case "EXAMINE":
				selected = strings.Trim(args, "\"")
				examined <- mailboxEvent{selected, closed}
				reply = "* 0 EXISTS\r\n* OK [UIDVALIDITY 7] validity\r\n" + tag + " OK [READ-ONLY] selected\r\n"
			case "CLOSE":
				if selected == "" {
					t.Error("CLOSE received without a read-only selection")
					return
				}
				selected = ""
				reply = tag + " OK closed\r\n"
			case "STATUS":
				path, _, _ := strings.Cut(args, " ")
				path = strings.Trim(path, "\"")
				if path == selected {
					t.Errorf("STATUS sent for selected mailbox %s", path)
					return
				}
				polled <- mailboxEvent{path, closed}
				if path == "INBOX" {
					if line, err := read.ReadString('\n'); err == nil {
						t.Errorf("command overlapped unresolved STATUS: %q", line)
					}
					return
				}
				reply = fmt.Sprintf("* STATUS \"%s\" (MESSAGES 0 UIDNEXT 1 UIDVALIDITY 7 UNSEEN 0)\r\n%s OK status\r\n", path, tag)
			default:
				t.Errorf("unexpected polling command: %q", command)
				return
			}
			if _, err := io.WriteString(conn, reply); err != nil {
				return
			}
		}
	})

	api, server, _ := imapHTTP(t, roots, filepath.Join(t.TempDir(), "test.db"))
	id := createIMAPAccount(t, server, port, true)
	path := "/api/v1/accounts/" + id
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"pollIntervalSeconds":3600}`, 200)
	configRequest(t, server, "PUT", path+"/sync-folders",
		`{"folders":[{"path":"Work/A","mode":"idle"},{"path":"Work/B","mode":"polling"}]}`, 200)
	stream, stop := openEvents(t, server, id)
	defer stop()
	api.Start()

	readPaths := func(ch <-chan mailboxEvent, timeout time.Duration) map[string]<-chan struct{} {
		t.Helper()
		deadline := time.After(timeout)
		paths := make(map[string]<-chan struct{})
		for len(paths) < 4 {
			select {
			case event := <-ch:
				paths[event.path] = event.closed
			case <-deadline:
				t.Fatalf("waiting for all polling mailboxes, reached %v", paths)
			}
		}
		return paths
	}
	waitClosed := func(paths map[string]<-chan struct{}) {
		t.Helper()
		for path, closed := range paths {
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Errorf("worker left the %s connection open", path)
			}
		}
	}
	initial := readPaths(examined, 3*time.Second)
	awaitFrame(t, stream, "event: account.changed", `"status":"warning"`, `"syncMode":"polling"`)
	if initial["Work/A"] != initial["Work/B"] || initial["INBOX"] == initial["Spam"] {
		t.Fatalf("unexpected polling connection allocation: %v", initial)
	}
	configRequest(t, server, "PUT", path+"/sync-folders",
		`{"folders":[{"path":"Work/A","mode":"polling"},{"path":"Work/B","mode":"idle"}]}`, 200)
	waitClosed(initial)
	restarted := readPaths(examined, 3*time.Second)
	awaitFrame(t, stream, "event: account.changed", `"status":"warning"`, `"syncMode":"polling"`)
	if restarted["Work/A"] != restarted["Work/B"] {
		t.Fatal("custom folders stopped sharing a connection after configuration changed")
	}
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"pollIntervalSeconds":5}`, 200)
	for path, conn := range readPaths(polled, 8*time.Second) {
		if restarted[path] != conn {
			t.Errorf("poll for %s replaced its live connection", path)
		}
	}
	configRequest(t, server, "DELETE", path, "", 204)
	waitClosed(restarted)
	configRequest(t, server, "POST", path+"/sync", "", 404)
}
