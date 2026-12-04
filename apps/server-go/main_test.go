package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPocketBaseAdminHTTP(t *testing.T) {
	public := availableAddress(t)
	admin := availableAddress(t)
	_, port, err := net.SplitHostPort(public)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("PORT", port)
	t.Setenv("EMAIL2API_ADMIN_ADDR", admin)
	dataDir := filepath.Join(t.TempDir(), "existing ?#% data")
	if err := os.Mkdir(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EMAIL2API_DATA_DIR", dataDir)
	t.Setenv("EMAIL2API_TOKEN", "synthetic-email2api-token-for-tests")
	t.Setenv("EMAIL2API_WEB_DIST", t.TempDir())
	seedRuntimeDatabase(t, dataDir)

	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	stop := startTestServer(t, client, public)
	for _, check := range []struct {
		address, path string
		status        int
	}{
		{admin, "/_/", http.StatusOK},
		{admin, "/api/collections/settings/records", http.StatusForbidden},
		{public, "/_/", http.StatusNotFound},
		{public, "/api/collections/settings/records", http.StatusNotFound},
	} {
		response, err := client.Get("http://" + check.address + check.path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != check.status {
			t.Errorf("%s%s: got %d, want %d", check.address, check.path, response.StatusCode, check.status)
		}
	}
	stop()

	const email, password = "admin@example.test", "admin-test-password"
	if err := createAdmin([]string{"create", email}, strings.NewReader(password+"\n")); err != nil {
		t.Fatal(err)
	}
	startTestServer(t, client, public)

	credentials := `{"identity":"` + email + `","password":"` + password + `"}`
	response, err := client.Post("http://"+admin+"/api/collections/_superusers/auth-with-password", "application/json", strings.NewReader(credentials))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var auth struct{ Token string }
	if err := json.NewDecoder(response.Body).Decode(&auth); err != nil || response.StatusCode != http.StatusOK || auth.Token == "" {
		t.Fatalf("admin authentication: %s (%v)", response.Status, err)
	}
	adminRequest := func(method, path, body string, status int, result any) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, "http://"+admin+"/api/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", auth.Token)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != status {
			t.Fatalf("%s %s: %s, want %d", method, path, response.Status, status)
		}
		if result != nil {
			if err := json.NewDecoder(response.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, check := range []struct {
		collection, field string
		count             int
		value             any
	}{
		{"accounts", "id", 2, "6cc878b4-7a55-468a-bebb-b442613133ef"},
		{"folders", "kind", 1, "custom"},
		{"messages", "id", 4, "node-z"},
		{"settings", "page_size", 1, float64(20)},
	} {
		var records struct{ Items []map[string]any }
		adminRequest(http.MethodGet, "collections/"+check.collection+"/records", "", http.StatusOK, &records)
		var present bool
		for _, item := range records.Items {
			present = present || item[check.field] == check.value
		}
		if len(records.Items) != check.count || !present {
			t.Errorf("expected migrated %s records after restart", check.collection)
		}
	}
	adminRequest(http.MethodPatch, "collections/messages/records/node-z", `{"is_read":true}`, http.StatusForbidden, nil)
	adminRequest(http.MethodPost, "sql", `{"query":"SELECT 1"}`, http.StatusForbidden, nil)
}

func startTestServer(t *testing.T, client *http.Client, public string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(6 * time.Second):
			t.Error("server did not shut down")
		}
	})
	t.Cleanup(stop)
	deadline := time.Now().Add(4 * time.Second)
	for {
		response, err := client.Get("http://" + public + "/healthz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("email2api health: %s", response.Status)
			}
			return stop
		}
		if time.Now().After(deadline) {
			t.Fatalf("email2api did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seedRuntimeDatabase(t *testing.T, dir string) {
	t.Helper()
	script, err := os.ReadFile("internal/httpapi/testdata/runtime.sql")
	if err != nil {
		t.Fatal(err)
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(dir, "email2api.db"))}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(string(script)); err != nil {
		t.Fatal(err)
	}
}

func availableAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}
