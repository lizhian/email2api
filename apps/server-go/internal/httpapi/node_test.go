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
	Path   string
	Status int
	Body   any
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

func nodeFixture(t *testing.T, mode, path string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "node", "--import", "tsx", "testdata/node-fixture.mjs", mode, path)
	cmd.Env = append(os.Environ(), "LOG_LEVEL=silent")
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("Node fixture %s: %v\n%s", mode, err, exit.Stderr)
		}
		t.Fatalf("Node fixture %s: %v", mode, err)
	}
	return out
}
