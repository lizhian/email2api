package httpapi_test

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestLegacyMessageAPI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "email2api.db")
	seedCompatibilityDatabase(t, "legacy-current", path)

	db, err := store.Open(path, token, 10)
	require(t, err)
	defer db.Close()
	server := httptest.NewServer(httpapi.New(token, db))
	defer server.Close()
	for _, want := range readAPIResponses(t, "legacy-api") {
		if want.Method != "" {
			continue
		}
		t.Run(want.Path, func(t *testing.T) {
			assertAPIResponse(t, server, want)
		})
	}

	for _, url := range []string{"/api/v1/messages", "/api/v1/messages/node-z"} {
		status, body := request(t, server, "GET", url, "")
		if status != 401 || !json.Valid(body) {
			t.Errorf("%s without auth: got %d %s", url, status, body)
		}
	}
}

func TestLegacyDatabaseCompatibility(t *testing.T) {
	for _, mode := range []string{"legacy-current", "legacy-v1", "legacy-mailboxes", "wal-snapshot"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "email2api.db")
			seedCompatibilityDatabase(t, mode, path)
			if mode == "legacy-v1" {
				assertDatabaseRejected(t, path, token+"-wrong", store.ErrDatabaseToken)
			}
			referencePath := path
			if mode == "wal-snapshot" {
				// Leave the copied WAL untouched until the production store opens it.
				referencePath = path + ".expected"
				seedCompatibilityDatabase(t, "legacy-current", referencePath)
			}
			before := encryptedCache(t, referencePath)
			sourceBefore, err := os.ReadFile(path)
			require(t, err)
			walBefore, err := os.ReadFile(path + "-wal")
			if !errors.Is(err, os.ErrNotExist) {
				require(t, err)
			}
			db, err := store.Open(path, token, 25)
			require(t, err)
			server := httptest.NewServer(httpapi.New(token, db))
			account, location, attachment, err := db.AttachmentLocation(t.Context(), "node-z", "receipt")
			require(t, err)
			if account.Password != "fixture-password" || location.Path != "Archive/\u8d26\u5355" ||
				location.Validity != "9" || attachment.Part != "2.1" {
				t.Fatalf("legacy account or attachment failed to migrate: %+v %+v", location, attachment)
			}
			expected := findAPIResponse(t, "/api/v1/messages/node-z")
			expected.Body.(map[string]any)["accountId"] = account.ID
			assertAPIResponse(t, server, expected)
			settings, err := db.GetSettings(t.Context())
			require(t, err)
			if after := pocketBaseEncryptedCache(t, db); !reflect.DeepEqual(after, before) {
				t.Fatal("migration changed cached IDs or ciphertext")
			}
			server.Close()
			require(t, db.Close())

			sourceAfter, err := os.ReadFile(path)
			require(t, err)
			if !bytes.Equal(sourceAfter, sourceBefore) {
				t.Fatal("migration changed the legacy database")
			}
			if walBefore != nil {
				walAfter, err := os.ReadFile(path + "-wal")
				require(t, err)
				if !bytes.Equal(walAfter, walBefore) {
					t.Fatal("migration changed the legacy WAL")
				}
			}
			wantName, wantPageSize := "Fixture", 20
			if mode == "legacy-v1" || mode == "legacy-mailboxes" {
				wantName, wantPageSize = "", 100
			}
			if settings.DefaultSenderName != wantName || settings.PageSize != wantPageSize {
				t.Errorf("unexpected migrated settings %+v", settings)
			}
		})
	}
}

func TestLegacyAccountAndSettingsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "email2api.db")
	seedCompatibilityDatabase(t, "legacy-current", path)
	db, err := store.Open(path, token, 25)
	require(t, err)
	server := httptest.NewServer(httpapi.New(token, db))
	t.Cleanup(func() { server.Close(); db.Close() })
	for _, want := range readAPIResponses(t, "legacy-api") {
		if want.Method == "" {
			continue
		}
		t.Run(want.Method+" "+want.Path, func(t *testing.T) {
			body := configRequest(t, server, want.Method, want.Path, want.Payload, want.Status)
			var got any
			require(t, json.Unmarshal(body, &got))
			if !reflect.DeepEqual(got, want.Body) {
				t.Errorf("Go returned %s, want %+v", body, want.Body)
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

	persisted, err := store.Open(path, token, 25)
	require(t, err)
	defer persisted.Close()
	stored, err := persisted.GetStoredAccount(t.Context(), custom.ID)
	require(t, err)
	if stored.Password != "  rotated-\u6388\u6743\u7801  " || stored.IMAP.Host != "imap.example.net" ||
		stored.IMAP.Port != 143 || stored.IMAP.Secure || stored.SMTP == nil ||
		stored.SMTP.Host != "smtp.example.net" || stored.SMTP.Port != 587 || stored.SMTP.Secure {
		t.Fatal("credentials or transport settings changed after reopen")
	}
	stored, err = persisted.GetStoredAccount(t.Context(), initial[0].ID)
	require(t, err)
	if stored.Password != "fixture-password" || stored.DefaultSenderName != nil ||
		!reflect.DeepEqual(stored.Aliases, []string{"operations@example.net"}) ||
		!reflect.DeepEqual(stored.SyncFolders, []store.SyncFolder{{Path: "Archive/\u8d26\u5355", Mode: "polling"}}) {
		t.Fatal("legacy account settings changed after reopen")
	}
	settings, err := persisted.GetSettings(t.Context())
	require(t, err)
	if settings.MaxMessagesPerAccount != 1 || settings.PollIntervalSeconds != 40 || settings.PageSize != 20 ||
		settings.MaxConcurrentDownloads != 3 || settings.MaxAttachmentSizeMB != 100 || !settings.AutoLoadRemoteImages ||
		!reflect.DeepEqual(settings.RemoteImageAllowlist, []string{"gallery@example.net"}) || settings.DefaultSenderName != "Go sender" {
		t.Fatalf("unexpected persisted settings: %+v", settings)
	}
	reopened := httptest.NewServer(httpapi.New(token, persisted))
	defer reopened.Close()
	body = configRequest(t, reopened, "GET", accounts, "", 200)
	var final []store.Account
	require(t, json.Unmarshal(body, &final))
	if len(final) != 2 || final[0].ID != custom.ID || final[1].Status != "warning" || final[1].SyncMode == nil ||
		*final[1].SyncMode != "polling" || final[1].LastError == nil || *final[1].LastError != "Synthetic sync warning" ||
		final[1].MessageCount != 1 || final[1].UnreadCount != 0 {
		t.Fatalf("unexpected accounts after reopen: %s", body)
	}
}

func TestGoCanReopenDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new data", "email2api.db")
	db, err := store.Open(path, token, 25)
	require(t, err)
	server := httptest.NewServer(httpapi.New(token, db))
	assertAPIResponse(t, server, apiResponseFixture{
		Path: "/api/v1/messages", Status: 200,
		Body: map[string]any{"items": []any{}, "nextCursor": nil, "total": float64(0)},
	})
	server.Close()
	require(t, db.Close())
	reopened, err := store.Open(path, token, 10)
	require(t, err)
	defer reopened.Close()
	settings, err := reopened.GetSettings(t.Context())
	require(t, err)
	if got := settings.PollIntervalSeconds; got != 25 {
		t.Errorf("reopened initial poll interval %d, want 25", got)
	}
}

func TestRejectsTamperedLegacyDatabaseData(t *testing.T) {
	t.Run("key check", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "email2api.db")
		seedCompatibilityDatabase(t, "legacy-current", path)
		execFixtureSQL(t, path, "UPDATE meta SET value = zeroblob(length(value)) WHERE key = 'key_check'")
		assertDatabaseRejected(t, path, token, store.ErrDatabaseToken)
	})
	t.Run("legacy migration", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "email2api.db")
		seedCompatibilityDatabase(t, "legacy-mailboxes", path)
		execFixtureSQL(t, path, "UPDATE messages SET mailbox_path_enc = zeroblob(length(mailbox_path_enc)) WHERE id = 'node-z'")
		assertDatabaseRejected(t, path, token, nil)
	})
	t.Run("message content", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "email2api.db")
		seedCompatibilityDatabase(t, "legacy-current", path)
		execFixtureSQL(t, path, "UPDATE messages SET content_enc = zeroblob(length(content_enc)) WHERE id = 'node-z'")
		db, err := store.Open(path, token, 10)
		require(t, err)
		defer db.Close()
		server := httptest.NewServer(httpapi.New(token, db))
		defer server.Close()
		want := map[string]any{"error": map[string]any{"code": "INTERNAL_ERROR", "message": "服务器内部错误"}}
		for _, url := range []string{"/api/v1/messages", "/api/v1/messages/node-z"} {
			assertAPIResponse(t, server, apiResponseFixture{Path: url, Status: 500, Body: want})
		}
		assertAPIResponse(t, server, findAPIResponse(t, "/api/v1/messages/node-old"))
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
		t.Fatal("failed startup changed the legacy database file")
	}
}

type apiResponseFixture struct {
	Method, Path, Payload string
	Status                int
	Body                  any
	ContentType           string
	Headers               map[string]string
	Unauthorized          any
}

func findAPIResponse(t *testing.T, path string) apiResponseFixture {
	t.Helper()
	for _, response := range readAPIResponses(t, "legacy-api") {
		if response.Path == path {
			return response
		}
	}
	t.Fatalf("missing expected API response: %s", path)
	return apiResponseFixture{}
}

func readAPIResponses(t *testing.T, name string, substitutions ...string) []apiResponseFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	require(t, err)
	if len(substitutions) != 0 {
		data = []byte(strings.NewReplacer(substitutions...).Replace(string(data)))
	}
	var responses []apiResponseFixture
	require(t, json.Unmarshal(data, &responses))
	return responses
}

func assertAPIResponse(t *testing.T, server *httptest.Server, want apiResponseFixture) {
	t.Helper()
	status, body := request(t, server, "GET", want.Path, "Bearer "+token)
	var decoded any
	require(t, json.Unmarshal(body, &decoded))
	if status != want.Status || !reflect.DeepEqual(decoded, want.Body) {
		t.Errorf("%s: got %d %s, want %d %+v", want.Path, status, body, want.Status, want.Body)
	}
}

func seedCompatibilityDatabase(t *testing.T, mode, path string) {
	t.Helper()
	if mode != "wal-snapshot" {
		script, err := os.ReadFile(filepath.Join("testdata", mode+".sql"))
		require(t, err)
		execFixtureSQL(t, path, string(script))
		return
	}
	script, err := os.ReadFile(filepath.Join("testdata", "legacy-current.sql"))
	require(t, err)
	source := path + ".source"
	db, err := sql.Open("sqlite", source)
	require(t, err)
	defer db.Close()
	_, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; " + string(script))
	require(t, err)
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(source + suffix)
		require(t, err)
		require(t, os.WriteFile(path+suffix, data, 0600))
	}
}

func execFixtureSQL(t *testing.T, path, script string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require(t, err)
	defer db.Close()
	_, err = db.Exec(script, args...)
	require(t, err)
}

func encryptedCache(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT key || hex(value) FROM meta
		UNION ALL SELECT id || hex(config_enc) || hex(credential_enc) FROM accounts
		UNION ALL SELECT id || hex(mailbox_path_enc) || hex(content_enc) FROM messages ORDER BY 1`)
	require(t, err)
	defer rows.Close()
	var ciphertext []string
	for rows.Next() {
		var row string
		require(t, rows.Scan(&row))
		ciphertext = append(ciphertext, row)
	}
	require(t, rows.Err())
	return ciphertext
}

func pocketBaseEncryptedCache(t *testing.T, db *store.Store) []string {
	t.Helper()
	const email, password = "admin@example.test", "compatibility-test-password"
	require(t, db.CreateAdmin(email, password))
	handler, err := db.AdminHandler()
	require(t, err)
	server := httptest.NewServer(handler)
	defer server.Close()
	login, err := server.Client().Post(server.URL+"/api/collections/_superusers/auth-with-password", "application/json",
		strings.NewReader(`{"identity":"`+email+`","password":"`+password+`"}`))
	require(t, err)
	defer login.Body.Close()
	var auth struct{ Token string }
	require(t, json.NewDecoder(login.Body).Decode(&auth))
	if login.StatusCode != 200 || auth.Token == "" {
		t.Fatal("PocketBase admin sign-in failed")
	}
	var cache []string
	for _, table := range []struct {
		name   string
		fields []string
	}{
		{"email2api_meta", []string{"value"}},
		{"accounts", []string{"config_enc", "credential_enc"}},
		{"messages", []string{"mailbox_path_enc", "content_enc"}},
	} {
		status, body := request(t, server, "GET", "/api/collections/"+table.name+"/records", auth.Token)
		if status != 200 {
			t.Fatalf("read PocketBase %s: HTTP %d", table.name, status)
		}
		var list struct{ Items []map[string]any }
		require(t, json.Unmarshal(body, &list))
		for _, item := range list.Items {
			value := item["id"].(string)
			for _, field := range table.fields {
				encoded, ok := item[field].(string)
				if !ok {
					t.Fatalf("PocketBase %s record omitted %s", table.name, field)
				}
				dec, err := base64.StdEncoding.DecodeString(encoded)
				require(t, err)
				value += fmt.Sprintf("%X", dec)
			}
			cache = append(cache, value)
		}
	}
	slices.Sort(cache)
	return cache
}
