package httpapi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestNodeMessageAPI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "email2api.db")
	fixture := seedNode(t, "seed", path)

	db, err := store.Open(path, token, 10)
	require(t, err)
	defer db.Close()
	server := httptest.NewServer(httpapi.New(token, db))
	defer server.Close()
	for _, want := range fixture.Responses {
		t.Run(want.Path, func(t *testing.T) {
			assertNodeResponse(t, server, want)
		})
	}

	for _, url := range []string{"/api/v1/messages", "/api/v1/messages/node-z"} {
		status, body := request(t, server, "GET", url, "")
		if status != 401 || !json.Valid(body) {
			t.Errorf("%s without auth: got %d %s", url, status, body)
		}
	}
}

func TestNodeDatabaseCompatibility(t *testing.T) {
	for _, mode := range []string{"seed", "v1", "legacy-mailboxes", "wal-snapshot"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "email2api.db")
			fixture := seedNode(t, mode, path)
			if mode == "v1" {
				assertDatabaseRejected(t, path, token+"-wrong", store.ErrDatabaseToken)
			}
			db, err := store.Open(path, token, 25)
			require(t, err)
			server := httptest.NewServer(httpapi.New(token, db))
			assertNodeResponse(t, server, fixture.Responses[0])
			assertNodeResponse(t, server, fixture.response("/api/v1/messages/node-z"))
			server.Close()
			require(t, db.Close())

			verified := verifyNode(t, path)
			if !reflect.DeepEqual(verified.Data, fixture.Data) {
				t.Fatal("Node read different cache rows or ciphertext after Go")
			}
			wantName, wantPageSize := "Fixture", 20
			if mode == "v1" || mode == "legacy-mailboxes" {
				wantName, wantPageSize = "", 100
			}
			if verified.Settings.DefaultSenderName != wantName || verified.Settings.PageSize != wantPageSize {
				t.Errorf("Node read settings %+v after Go", verified.Settings)
			}
		})
	}
}

func TestNodeGoNodeAccountAndSettingsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "email2api.db")
	fixture := seedNode(t, "config-seed", path)
	db, err := store.Open(path, token, 25)
	require(t, err)
	server := httptest.NewServer(httpapi.New(token, db))
	t.Cleanup(func() { server.Close(); db.Close() })
	for _, want := range fixture.Responses {
		if want.Method == "" {
			continue
		}
		t.Run(want.Method+" "+want.Path, func(t *testing.T) {
			body := configRequest(t, server, want.Method, want.Path, want.Payload, want.Status)
			var got any
			require(t, json.Unmarshal(body, &got))
			if !reflect.DeepEqual(got, want.Body) {
				t.Errorf("Go returned %s, Node returned %+v", body, want.Body)
			}
		})
	}

	const accounts = "/api/v1/accounts"
	var initial []store.Account
	require(t, json.Unmarshal(configRequest(t, server, "GET", accounts, "", 200), &initial))
	if len(initial) != 2 || initial[0].Email != "fixture@gmail.com" || initial[0].MessageCount != 3 ||
		initial[0].UnreadCount != 2 || initial[0].SyncFolderCount != 1 || initial[1].Email != "other@qq.com" {
		t.Fatalf("unexpected accounts in Node snapshot: %+v", initial)
	}
	configRequest(t, server, "PATCH", accounts+"/"+initial[0].ID, `{"aliases":[" Operations@Example.net "],"defaultSenderName":null}`, 200)
	var custom store.Account
	body := configRequest(t, server, "POST", accounts,
		`{"email":"CUSTOM@example.net","password":"original-secret","imap":{"provider":"custom","host":" imap.example.net ","port":143,"secure":false},
		"smtp":{"host":"smtp.example.net","port":587,"secure":false}}`, 201)
	require(t, json.Unmarshal(body, &custom))
	body = configRequest(t, server, "PATCH", accounts+"/"+custom.ID, `{"password":"  rotated-\u6388\u6743\u7801  "}`, 200)
	if strings.Contains(string(body), "password") || strings.Contains(string(body), "rotated-") {
		t.Fatalf("public update exposed credentials: %s", body)
	}
	configRequest(t, server, "PATCH", "/api/v1/settings", `{"maxMessagesPerAccount":1,"pollIntervalSeconds":40,"autoLoadRemoteImages":true,
		"remoteImageAllowlist":[" Gallery@Example.NET "],"defaultSenderName":" Go sender "}`, 200)
	configRequest(t, server, "GET", "/api/v1/messages/node-a", "", 200)
	configRequest(t, server, "GET", "/api/v1/messages/node-z", "", 404)
	configRequest(t, server, "GET", "/api/v1/messages/node-junk", "", 404)
	configRequest(t, server, "GET", "/api/v1/messages/node-old", "", 200)
	body = configRequest(t, server, "PATCH", accounts+"/"+initial[1].ID, `{"password":"new-secret"}`, 200)
	var reset store.Account
	require(t, json.Unmarshal(body, &reset))
	if reset.Status != "pending" || reset.SyncMode != nil || reset.LastError != nil || reset.LastSyncedAt == nil ||
		!reflect.DeepEqual(reset.LastSyncedAt, initial[1].LastSyncedAt) || reset.MessageCount != 1 || reset.UnreadCount != 1 {
		t.Fatalf("connection reset changed cached mail or last sync time: %s", body)
	}
	configRequest(t, server, "DELETE", accounts+"/"+initial[1].ID, "", 204)
	configRequest(t, server, "GET", "/api/v1/messages/node-old", "", 404)
	configRequest(t, server, "PUT", accounts+"/order", `{"accountIds":["`+custom.ID+`","`+initial[0].ID+`"]}`, 200)
	server.Close()
	require(t, db.Close())

	var rollback struct {
		AccountID string
		Settings  any
	}
	require(t, json.Unmarshal(nodeFixture(t, "config-verify-and-write", path), &rollback))
	if rollback.AccountID != custom.ID {
		t.Fatalf("Node reopened account %q, want %q", rollback.AccountID, custom.ID)
	}
	reopened := configServer(t, path)
	assertNodeResponse(t, reopened, nodeResponse{Path: "/api/v1/settings", Status: 200, Body: rollback.Settings})
	body = configRequest(t, reopened, "GET", accounts, "", 200)
	var final []store.Account
	require(t, json.Unmarshal(body, &final))
	if len(final) != 2 || final[0].ID != custom.ID || !reflect.DeepEqual(final[0].Aliases, []string{"rollback@example.net"}) {
		t.Fatalf("Go did not read Node's rollback write: %s", body)
	}
}

func TestNodeCanOpenGoDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new data", "email2api.db")
	db, err := store.Open(path, token, 25)
	require(t, err)
	server := httptest.NewServer(httpapi.New(token, db))
	assertNodeResponse(t, server, nodeResponse{
		Path: "/api/v1/messages", Status: 200,
		Body: map[string]any{"items": []any{}, "nextCursor": nil, "total": float64(0)},
	})
	server.Close()
	require(t, db.Close())
	if got := verifyNode(t, path).Settings.PollIntervalSeconds; got != 25 {
		t.Errorf("Node read initial poll interval %d, want 25", got)
	}
}

func TestNodeRejectsTamperedDatabaseData(t *testing.T) {
	t.Run("key check", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "email2api.db")
		seedNode(t, "seed", path)
		nodeFixture(t, "tamper-key", path)
		assertDatabaseRejected(t, path, token, store.ErrDatabaseToken)
	})
	t.Run("legacy migration", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "email2api.db")
		seedNode(t, "legacy-mailboxes", path)
		nodeFixture(t, "tamper-path", path)
		assertDatabaseRejected(t, path, token, nil)
	})
	t.Run("message content", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "email2api.db")
		fixture := seedNode(t, "seed", path)
		nodeFixture(t, "tamper-message", path)
		db, err := store.Open(path, token, 10)
		require(t, err)
		defer db.Close()
		server := httptest.NewServer(httpapi.New(token, db))
		defer server.Close()
		want := map[string]any{"error": map[string]any{"code": "INTERNAL_ERROR", "message": "服务器内部错误"}}
		for _, url := range []string{"/api/v1/messages", "/api/v1/messages/node-z"} {
			assertNodeResponse(t, server, nodeResponse{Path: url, Status: 500, Body: want})
		}
		assertNodeResponse(t, server, fixture.response("/api/v1/messages/node-old"))
	})
}

func assertDatabaseRejected(t *testing.T, path, suppliedToken string, want error) {
	t.Helper()
	before, err := os.ReadFile(path)
	require(t, err)
	db, err := store.Open(path, suppliedToken, 10)
	if err == nil {
		db.Close()
		t.Fatal("opened database with invalid key or ciphertext")
	}
	if want != nil && !errors.Is(err, want) {
		t.Fatalf("opening database: got %v, want %v", err, want)
	}
	after, err := os.ReadFile(path)
	require(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("failed startup changed the Node database file")
	}
}

type nodeResponse struct {
	Method, Path, Payload string
	Status                int
	Body                  any
	ContentType           string
	Headers               map[string]string
	Unauthorized          any
}

type nodeFixtureData struct {
	Responses []nodeResponse
	Data      any
}

func (f nodeFixtureData) response(path string) nodeResponse {
	for _, response := range f.Responses {
		if response.Path == path {
			return response
		}
	}
	panic("missing expected Node response: " + path)
}

func seedNode(t *testing.T, mode, path string) nodeFixtureData {
	t.Helper()
	var fixture nodeFixtureData
	require(t, json.Unmarshal(nodeFixture(t, mode, path), &fixture))
	return fixture
}

type nodeVerification struct {
	Data     any
	Settings struct {
		DefaultSenderName   string
		PageSize            int
		PollIntervalSeconds int
	}
}

func verifyNode(t *testing.T, path string) nodeVerification {
	t.Helper()
	var verified nodeVerification
	require(t, json.Unmarshal(nodeFixture(t, "verify", path), &verified))
	return verified
}

func assertNodeResponse(t *testing.T, server *httptest.Server, want nodeResponse) {
	t.Helper()
	status, body := request(t, server, "GET", want.Path, "Bearer "+token)
	var decoded any
	require(t, json.Unmarshal(body, &decoded))
	if status != want.Status || !reflect.DeepEqual(decoded, want.Body) {
		t.Errorf("%s: got %d %s, want %d %+v", want.Path, status, body, want.Status, want.Body)
	}
}

func nodeFixture(t *testing.T, mode, path string, extraEnv ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "node", "--import", "tsx", "testdata/node-fixture.mjs", mode, path)
	cmd.Env = append(append(os.Environ(), "LOG_LEVEL=silent"), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("Node fixture %s: %v\n%s", mode, err, exit.Stderr)
		}
		t.Fatalf("Node fixture %s: %v", mode, err)
	}
	return out
}
