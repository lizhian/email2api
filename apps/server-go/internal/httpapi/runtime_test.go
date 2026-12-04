package httpapi_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestRuntimeAPIContract(t *testing.T) {
	cert, roots := loopbackTLS()
	imapPort := loopbackIMAP(t, cert, runtimeIMAP)
	smtpPort := loopbackIMAP(t, nil, func(net.Conn) {})
	path := filepath.Join(t.TempDir(), "email2api.db")
	responses := readAPIResponses(t, "runtime-api", "-60001", strconv.Itoa(imapPort), "-60002", strconv.Itoa(smtpPort))
	if len(responses) != 20 {
		t.Fatalf("captured %d of 20 API entries", len(responses))
	}
	seedCompatibilityDatabase(t, "runtime", path)
	db, err := store.Open(path, token, 10)
	require(t, err)
	defer db.Close()
	accounts, err := db.ListAccounts(t.Context())
	require(t, err)
	secure := true
	updatedAt := make(map[string]string, len(accounts))
	for _, account := range accounts {
		updated, err := db.UpdateAccount(t.Context(), account.ID, nil, nil, store.AccountOptions{
			IMAP: &store.IMAPInput{Provider: "custom", MailServerInput: store.MailServerInput{
				Host: "127.0.0.1", Port: &imapPort, Secure: &secure,
			}},
			SMTP: &store.MailServerInput{Host: "127.0.0.1", Port: &smtpPort, Secure: &secure}, SMTPSet: true,
		})
		require(t, err)
		updatedAt[account.ID] = updated.Account.UpdatedAt
	}
	api := httpapi.NewWithOptions(token, db, httpapi.Options{IMAPTLSConfig: &tls.Config{RootCAs: roots}, EventHeartbeat: 15 * time.Millisecond})
	server := httptest.NewServer(api)
	defer server.Close()
	defer api.Close()

	for _, want := range responses {
		if (want.Method == "GET" && want.Path == "/api/v1/accounts") || (want.Method == "PUT" && want.Path == "/api/v1/accounts/order") {
			for _, record := range want.Body.([]any) {
				account := record.(map[string]any)
				account["updatedAt"] = updatedAt[account["id"].(string)]
			}
		}
		t.Run(want.Method+" "+want.Path, func(t *testing.T) {
			status, raw := request(t, server, want.Method, want.Path, "")
			var denied any
			require(t, json.Unmarshal(raw, &denied))
			if status != 401 || !reflect.DeepEqual(denied, want.Unauthorized) {
				t.Fatalf("unauthenticated: %d %s, want 401 %v", status, raw, want.Unauthorized)
			}
			var got any
			if want.Headers != nil {
				status, got = runtimeGoEvents(t, server, want)
			} else {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, want.Method, server.URL+want.Path, strings.NewReader(want.Payload))
				require(t, err)
				req.Header.Set("Authorization", "Bearer "+token)
				if want.ContentType != "" {
					req.Header.Set("Content-Type", want.ContentType)
				}
				response, err := server.Client().Do(req)
				require(t, err)
				defer response.Body.Close()
				status = response.StatusCode
				raw, err = io.ReadAll(response.Body)
				require(t, err)
				if len(raw) != 0 {
					require(t, json.Unmarshal(raw, &got))
				}
				accountChanged := status == 200 && (want.Method == "PATCH" && strings.HasPrefix(want.Path, "/api/v1/accounts/") ||
					want.Method == "PUT" && strings.HasSuffix(want.Path, "/sync-folders"))
				if status == want.Status && (status == http.StatusCreated || accountChanged) {
					normalizeRuntimeAccount(t, got, status == http.StatusCreated)
					normalizeRuntimeAccount(t, want.Body, status == http.StatusCreated)
				}
			}
			if status != want.Status || !reflect.DeepEqual(got, want.Body) {
				t.Errorf("got %d %+v, want %d %+v", status, got, want.Status, want.Body)
			}
		})
	}
}

func normalizeRuntimeAccount(t *testing.T, body any, created bool) {
	t.Helper()
	const layout = "2006-01-02T15:04:05.000Z"
	account := body.(map[string]any)
	updatedAt, err := time.Parse(layout, account["updatedAt"].(string))
	require(t, err)
	createdAt, err := time.Parse(layout, account["createdAt"].(string))
	require(t, err)
	if updatedAt.Before(createdAt) {
		t.Fatal("account update predates creation")
	}
	account["updatedAt"] = "<time>"
	if created {
		_, err := uuid.Parse(account["id"].(string))
		require(t, err)
		account["id"] = "<id>"
		account["createdAt"] = "<time>"
	}
}

func runtimeGoEvents(t *testing.T, server *httptest.Server, want apiResponseFixture) (int, any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, want.Method, server.URL+want.Path, nil)
	require(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(req)
	require(t, err)
	defer response.Body.Close()
	for name, value := range want.Headers {
		if got := response.Header.Get(name); got != value {
			t.Errorf("SSE header %s: got %q, want %q", name, got, value)
		}
	}
	reader := bufio.NewReader(response.Body)
	lines := strings.Split(frame(t, reader), "\n")
	if len(lines) != 4 || lines[1] != "event: ready" || !strings.HasPrefix(lines[0], "id: ") || !strings.HasPrefix(lines[2], "data: ") {
		t.Fatalf("unexpected SSE ready frame: %q", lines)
	}
	boot, seq, _ := strings.Cut(strings.TrimPrefix(lines[0], "id: "), ":")
	_, err = uuid.Parse(boot)
	require(t, err)
	if n, err := strconv.ParseUint(seq, 10, 64); err != nil || n == 0 {
		t.Fatalf("invalid SSE sequence %q", seq)
	}
	var data map[string]any
	require(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[2], "data: ")), &data))
	_, err = time.Parse("2006-01-02T15:04:05.000Z", data["serverTime"].(string))
	require(t, err)
	data["serverTime"] = "<time>"
	if ping := frame(t, reader); ping != ": ping\n" {
		t.Fatalf("unexpected SSE heartbeat: %q", ping)
	}
	return response.StatusCode, data
}

func runtimeIMAP(conn net.Conn) {
	const caps = "IMAP4rev1"
	_, _ = io.WriteString(conn, "* OK [CAPABILITY "+caps+"] local fixture\r\n")
	read := bufio.NewReader(conn)
	for {
		line, err := read.ReadString('\n')
		if err != nil {
			return
		}
		tag, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		command, args, _ := strings.Cut(rest, " ")
		var lines string
		switch command {
		case "LOGIN":
			lines = tag + " OK [CAPABILITY " + caps + "] logged in\r\n"
		case "CAPABILITY":
			lines = "* CAPABILITY " + caps + "\r\n" + tag + " OK capabilities\r\n"
		case "LIST":
			if args == `"" ""` {
				lines = "* LIST (\\Noselect) \"/\" \"\"\r\n"
			} else {
				lines = "* LIST () \"/\" INBOX\r\n* LIST () \"/\" Receipts\r\n"
			}
			lines += tag + " OK listed\r\n"
		case "LSUB":
			lines = tag + " OK subscribed\r\n"
		case "LOGOUT":
			_, _ = fmt.Fprintf(conn, "* BYE closing\r\n%s OK logout\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s NO command unavailable\r\n", tag)
			return
		}
		if _, err := io.WriteString(conn, lines); err != nil {
			return
		}
	}
}
