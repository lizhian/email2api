package httpapi_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lizhian/email2api/apps/server-go/internal/mailcontent"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestDownloadAttachmentRejectsStaleAndOversizeBeforeStreaming(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, mailbox, command string) string {
		if mailbox != "Work/Receipts" {
			t.Errorf("stale UID reached FETCH in mailbox %q", mailbox)
			return tag + " BAD stale\r\n"
		}
		switch command {
		case "UID FETCH 42 (UID BODY.PEEK[2.2.MIME])", "UID FETCH 42 (UID BODY.PEEK[2.3.MIME])":
			_, part, _ := strings.Cut(command, "[")
			part, _, _ = strings.Cut(part, "]")
			return "* 1 FETCH (UID 42 " + fixtureLiteral(part, "Content-Type: application/pdf\r\n\r\n") + ")\r\n" + tag + " OK MIME\r\n"
		case "UID FETCH 42 (UID BODY.PEEK[2.2])":
			return "* 1 FETCH (UID 42 BODY[2.2] {1048577}\r\n"
		case "UID FETCH 42 (UID BODY.PEEK[2.3])":
			return "* 1 FETCH (UID 42 BODY[2.3] NIL)\r\n" + tag + " OK missing\r\n"
		default:
			t.Errorf("unexpected attachment command: %s", command)
			return tag + " BAD unsupported\r\n"
		}
	})
	work := mailActionWindow("Work/Receipts", "custom", 7, 42)
	size := uint32(2 << 20)
	work.Messages[0].Content.Attachments = []mailcontent.Attachment{
		{ID: "cached-large", Part: "2.1", Size: &size, Encoding: "base64", Filename: "file.pdf", ContentType: "application/pdf"},
		{ID: "literal-large", Part: "2.2", Filename: "file.pdf", ContentType: "application/pdf"},
		{ID: "missing", Part: "2.3", Filename: "file.pdf", ContentType: "application/pdf"},
	}
	stale := mailActionWindow("Rebuilt", "junk", 7, 99)
	stale.Messages[0].Content.Attachments = work.Messages[0].Content.Attachments[1:2]
	_, server, _, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work, stale})
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxAttachmentSizeMb":1,"maxConcurrentDownloads":1}`, 200)
	for _, tc := range []struct {
		uid, id, code string
		status        int
	}{
		{"missing-id", "missing", "MESSAGE_NOT_FOUND", 404},
		{"42", "not-cached", "ATTACHMENT_NOT_FOUND", 404},
		{"42", "cached-large", "ATTACHMENT_TOO_LARGE", 413},
		{"42", "literal-large", "ATTACHMENT_TOO_LARGE", 413},
		{"42", "missing", "ATTACHMENT_NOT_FOUND", 404},
		{"99", "literal-large", "ATTACHMENT_STALE", 410},
	} {
		id := ids[tc.uid]
		if id == "" {
			id = tc.uid
		}
		body := configRequest(t, server, "GET", "/api/v1/messages/"+id+"/attachments/"+tc.id, "", tc.status)
		if !strings.Contains(string(body), `"code":"`+tc.code+`"`) {
			t.Errorf("download error for %s: %s", tc.id, body)
		}
	}
}

func TestDownloadAttachmentStreamsSinglePartText(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, _ string, command string) string {
		var data string
		switch command {
		case "UID FETCH 42 (UID BODYSTRUCTURE)":
			data = `BODYSTRUCTURE ("TEXT" "PLAIN" ("CHARSET" "ISO-8859-1") NIL NIL "QUOTED-PRINTABLE" 8 1 NIL ("INLINE" ("FILENAME" "notes.txt")))`
		case "UID FETCH 42 (UID BODY.PEEK[HEADER])":
			data = fixtureLiteral("HEADER", "Content-Type: text/plain; charset=ISO-8859-1; format=flowed; delsp=yes\r\nContent-Disposition: inline; filename=notes.txt\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		case "UID FETCH 42 (UID BODY.PEEK[TEXT])":
			data = fixtureLiteral("TEXT", "caf=E9=20\r\n noir\r\n--=20\r\n next\r\n")
		default:
			t.Errorf("unexpected single-part command: %s", command)
			return tag + " BAD unsupported\r\n"
		}
		return "* 1 FETCH (UID 42 " + data + ")\r\n" + tag + " OK fetched\r\n"
	})
	work := mailActionWindow("INBOX", "inbox", 7, 42)
	work.Messages[0].Content.Attachments = []mailcontent.Attachment{{ID: "notes", Part: "1", Filename: "notes.txt", ContentType: "text/plain"}}
	_, server, _, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work})
	path := "/api/v1/messages/" + ids["42"] + "/attachments/notes"
	if body := configRequest(t, server, "GET", path, "", 200); string(body) != "café noir\n-- \nnext" {
		t.Fatalf("single-part text: %q", body)
	}
}

func TestDownloadAttachmentAbortsLateFailuresAndRecovers(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, _ *bufio.Reader, tag, _ string, command string) string {
		_, part, _ := strings.Cut(command, "[")
		part, _, _ = strings.Cut(part, "]")
		var data string
		status := "OK fetched"
		switch part {
		case "2.1.MIME", "2.2.MIME", "2.3.MIME":
			data = "Content-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n\r\n"
		case "2.4.MIME":
			data = "Content-Type: application/octet-stream\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"
		case "2.1":
			data = strings.Repeat("QUFB\r\n", 350000)
		case "2.2":
			data = strings.Repeat("QUFB", 4000) + "!!!!"
		case "2.3":
			data, status = strings.Repeat("QUFB", 4000), "NO late IMAP failure"
		case "2.4":
			data = "caf=E9=\r\n.pdf"
		default:
			t.Errorf("unexpected attachment command: %s", command)
			return tag + " BAD unsupported\r\n"
		}
		return "* 1 FETCH (UID 42 " + fixtureLiteral(part, data) + ")\r\n" + tag + " " + status + "\r\n"
	})
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	work := mailActionWindow("Work/Receipts", "custom", 7, 42)
	for i := 1; i <= 4; i++ {
		part := fmt.Sprintf("2.%d", i)
		work.Messages[0].Content.Attachments = append(work.Messages[0].Content.Attachments,
			mailcontent.Attachment{ID: part, Part: part, Filename: "file.bin", ContentType: "application/octet-stream"})
	}
	_, server, _, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work})
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxAttachmentSizeMb":1,"maxConcurrentDownloads":1}`, 200)
	path := "/api/v1/messages/" + ids["42"] + "/attachments/"
	for _, part := range []string{"2.1", "2.2", "2.3"} {
		response := attachmentResponse(t, server, path+part)
		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 || len(data) == 0 || len(data) > 1<<20 || err == nil || strings.Trim(string(data), "A") != "" {
			t.Fatalf("part %s should terminate with an incomplete bounded response, got %d, %d bytes, %v", part, response.StatusCode, len(data), err)
		}
		if body := configRequest(t, server, "GET", path+"2.4", "", 200); string(body) != "caf\xe9.pdf" {
			t.Fatalf("recovery download: %q", body)
		}
	}
	entries, err := os.ReadDir(tmp)
	require(t, err)
	if len(entries) != 0 {
		t.Fatalf("download left files: %v", entries)
	}
}

func TestDownloadAttachmentQueueRefreshCancelAndShutdown(t *testing.T) {
	tlsConfig, roots := loopbackTLS()
	started := make(chan string, 120)
	closed := make(chan string, 120)
	port := mailActionIMAP(t, tlsConfig, func(conn net.Conn, input *bufio.Reader, tag, _ string, command string) string {
		_, part, _ := strings.Cut(command, "[")
		part, _, _ = strings.Cut(part, "]")
		if strings.HasSuffix(part, ".MIME") {
			return "* 1 FETCH (UID 42 BODY[" + part + "] NIL)\r\n" + tag + " OK MIME\r\n"
		}
		if part == "2.4" {
			return "* 1 FETCH (UID 42 " + fixtureLiteral(part, "recovered") + ")\r\n" + tag + " OK fetched\r\n"
		}
		_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID 42 BODY[%s] {65536}\r\n%s", part, strings.Repeat("a", 8192))
		started <- part
		_, _ = input.ReadByte()
		closed <- part
		return ""
	})
	work := mailActionWindow("Work/Receipts", "custom", 7, 42)
	for _, part := range []string{"2.1", "2.2", "2.3", "2.4"} {
		work.Messages[0].Content.Attachments = append(work.Messages[0].Content.Attachments,
			mailcontent.Attachment{ID: part, Part: part, Filename: "file.bin", ContentType: "application/octet-stream"})
	}
	api, server, _, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work})
	path := "/api/v1/messages/" + ids["42"] + "/attachments/"
	setLimit := func(n int) {
		t.Helper()
		configRequest(t, server, "PATCH", "/api/v1/settings", fmt.Sprintf(`{"maxConcurrentDownloads":%d}`, n), 200)
	}
	setLimit(1)
	first := startDownload(t, server, path+"2.1")
	if part := takeDownloadResult(t, started); part != "2.1" {
		t.Fatalf("first active part %s", part)
	}
	older := fillDownloadQueue(t, server, path+"2.2", 51)
	winner := older[0]
	for _, req := range older[1:] {
		req.cancel()
		if result := takeDownloadResult(t, req.result); result.err == nil {
			t.Fatalf("cancelled queued request completed: %+v", result)
		}
	}
	newer := fillDownloadQueue(t, server, path+"2.3", 50)
	setLimit(2)
	if part := takeDownloadResult(t, started); part != "2.2" {
		t.Fatalf("settings refresh skipped the head of the queue, started %s", part)
	}
	setLimit(1)
	first.cancel()
	if part := takeDownloadResult(t, closed); part != "2.1" {
		t.Fatalf("wrong active stream closed on cancellation: %s", part)
	}
	select {
	case part := <-started:
		t.Fatalf("started %s at the lowered limit", part)
	case <-time.After(50 * time.Millisecond):
	}
	for _, req := range newer {
		req.cancel()
		_ = takeDownloadResult(t, req.result)
	}
	winner.cancel()
	if part := takeDownloadResult(t, closed); part != "2.2" {
		t.Fatalf("wrong stream closed: %s", part)
	}
	if body := configRequest(t, server, "GET", path+"2.4", "", 200); string(body) != "recovered" {
		t.Fatalf("slot did not recover after cancellation: %q", body)
	}
	last := startDownload(t, server, path+"2.1")
	takeDownloadResult(t, started)
	queue := fillDownloadQueue(t, server, path+"2.2", 51)
	api.Close()
	if part := takeDownloadResult(t, closed); part != "2.1" {
		t.Fatalf("shutdown closed unexpected part: %s", part)
	}
	if result := takeDownloadResult(t, last.result); result.err == nil {
		t.Fatalf("shutdown completed the active response: %+v", result)
	}
	for _, req := range queue {
		if result := takeDownloadResult(t, req.result); result.status == 200 {
			t.Fatalf("queued job succeeded during shutdown: %+v", result)
		}
	}
}

func TestDownloadAttachmentQueueTimesOut(t *testing.T) {
	t.Parallel()
	tlsConfig, roots := loopbackTLS()
	started := make(chan struct{}, 1)
	closed := make(chan struct{}, 1)
	port := mailActionIMAP(t, tlsConfig, func(_ net.Conn, input *bufio.Reader, tag, _ string, command string) string {
		switch command {
		case "UID FETCH 42 (UID BODY.PEEK[2.1.MIME])":
			return "* 1 FETCH (UID 42 BODY[2.1.MIME] NIL)\r\n" + tag + " OK MIME\r\n"
		case "UID FETCH 42 (UID BODY.PEEK[2.1])":
			started <- struct{}{}
			_, _ = input.ReadByte()
			closed <- struct{}{}
			return ""
		default:
			t.Errorf("unexpected attachment command: %s", command)
			return tag + " BAD unexpected command\r\n"
		}
	})
	work := mailActionWindow("Work/Receipts", "custom", 7, 42)
	work.Messages[0].Content.Attachments = []mailcontent.Attachment{{ID: "file", Part: "2.1", Filename: "file.bin", ContentType: "application/octet-stream"}}
	_, server, _, ids := mailActionHTTP(t, roots, port, []store.MailboxWindow{work})
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxConcurrentDownloads":1}`, 200)
	path := "/api/v1/messages/" + ids["42"] + "/attachments/file"
	active := startDownload(t, server, path)
	takeDownloadResult(t, started)
	queuedAt := time.Now()
	queued := startDownload(t, server, path)
	select {
	case result := <-queued.result:
		if time.Since(queuedAt) < 30*time.Second || result.err != nil || result.status != 429 || !strings.Contains(result.body, "DOWNLOAD_QUEUE_TIMEOUT") {
			t.Fatalf("queue timeout: %+v after %s", result, time.Since(queuedAt))
		}
	case <-time.After(35 * time.Second):
		t.Fatal("queued request did not time out after 30 seconds")
	}
	active.cancel()
	takeDownloadResult(t, closed)
}

type downloadResult struct {
	status int
	body   string
	err    error
}

type pendingDownload struct {
	cancel context.CancelFunc
	result chan downloadResult
}

func startDownload(t *testing.T, server *httptest.Server, path string) pendingDownload {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+path, nil)
	require(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	return pendingDownload{cancel, runMailRequest(server, req)}
}

func runMailRequest(server *httptest.Server, req *http.Request) chan downloadResult {
	result := make(chan downloadResult, 1)
	go func() {
		response, err := server.Client().Do(req)
		if err != nil {
			result <- downloadResult{err: err}
			return
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		result <- downloadResult{response.StatusCode, string(body), err}
	}()
	return result
}

func takeDownloadResult[T any](t *testing.T, results <-chan T) T {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for download")
		var zero T
		return zero
	}
}

func fillDownloadQueue(t *testing.T, server *httptest.Server, path string, count int) []pendingDownload {
	t.Helper()
	completed := make(chan int, count)
	requests := make([]pendingDownload, count)
	for i := range requests {
		requests[i] = startDownload(t, server, path)
		original := requests[i].result
		requests[i].result = make(chan downloadResult, 1)
		go func() {
			requests[i].result <- <-original
			completed <- i
		}()
	}
	first := takeDownloadResult(t, completed)
	result := takeDownloadResult(t, requests[first].result)
	if result.status != 429 || !strings.Contains(result.body, "DOWNLOAD_QUEUE_FULL") {
		t.Fatalf("overloaded queue: %+v", result)
	}
	return append(requests[:first:first], requests[first+1:]...)
}
