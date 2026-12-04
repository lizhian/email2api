package httpapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func TestAccountCreation(t *testing.T) {
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	assertAPIResponse(t, server, apiResponseFixture{Path: "/api/v1/accounts", Status: 200, Body: []any{}})
	created := configRequest(t, server, "POST", "/api/v1/accounts",
		`{"email":"User@GoogleMail.com","password":" private app password ","aliases":[" Billing@Example.com "],"defaultSenderName":" Billing "}`, 201)
	var account struct {
		ID, Email, Provider, DefaultSenderName string
		Aliases                                []string
		HasCredential                          bool
		IMAP, SMTP                             struct {
			Host, Provider string
			Port           int
			Secure         bool
		}
	}
	require(t, json.Unmarshal(created, &account))
	if strings.Contains(string(created), "password") || !account.HasCredential || account.Email != "user@googlemail.com" ||
		account.Provider != "gmail" || strings.Join(account.Aliases, ",") != "billing@example.com" || account.DefaultSenderName != "Billing" ||
		account.IMAP.Host != "imap.gmail.com" || account.IMAP.Provider != "gmail" || account.IMAP.Port != 993 || !account.IMAP.Secure ||
		account.SMTP.Host != "smtp.gmail.com" || account.SMTP.Port != 465 || !account.SMTP.Secure {
		t.Fatalf("unexpected public account: %s", created)
	}
	configRequest(t, server, "POST", "/api/v1/accounts", `{"email":"USER@googlemail.com","password":"other"}`, 409)
}

func TestAccountUpdateKeepsOmittedConfiguration(t *testing.T) {
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	created := configRequest(t, server, "POST", "/api/v1/accounts",
		`{"email":"custom@example.com","password":"secret","imap":{"host":"imap.example.com","port":143,"secure":false},"smtp":{"host":"smtp.example.com","port":587,"secure":false},"defaultSenderName":"Sender"}`, 201)
	var account map[string]any
	require(t, json.Unmarshal(created, &account))
	path := "/api/v1/accounts/" + account["id"].(string)
	configRequest(t, server, "PATCH", path, `{"email":"different@outlook.com","aliases":["different@outlook.com"]}`, 400)
	updated := configRequest(t, server, "PATCH", path, `{"email":"different@outlook.com","defaultSenderName":null}`, 200)
	require(t, json.Unmarshal(updated, &account))
	if account["email"] != "different@outlook.com" || account["provider"] != "custom" || account["defaultSenderName"] != nil ||
		account["imap"].(map[string]any)["port"] != float64(143) || account["imap"].(map[string]any)["secure"] != false ||
		account["smtp"].(map[string]any)["host"] != "smtp.example.com" {
		t.Fatalf("omitted configuration was lost: %s", updated)
	}
	updated = configRequest(t, server, "PATCH", path, `{"smtp":null}`, 200)
	require(t, json.Unmarshal(updated, &account))
	if account["smtp"] != nil {
		t.Fatalf("SMTP was not cleared: %s", updated)
	}
	updated = configRequest(t, server, "PATCH", path, `{"imap":{"provider":"auto"}}`, 200)
	require(t, json.Unmarshal(updated, &account))
	smtp := account["smtp"].(map[string]any)
	if account["provider"] != "outlook" || smtp["host"] != "smtp-mail.outlook.com" || smtp["port"] != float64(587) || smtp["secure"] != false {
		t.Fatalf("SMTP preset did not follow new provider: %s", updated)
	}
	updated = configRequest(t, server, "PATCH", path, `{"smtp":{"host":"override.example.com"},"aliases":[]}`, 200)
	require(t, json.Unmarshal(updated, &account))
	updated = configRequest(t, server, "PATCH", path, `{"smtp":null}`, 200)
	require(t, json.Unmarshal(updated, &account))
	if account["smtp"].(map[string]any)["host"] != "smtp-mail.outlook.com" {
		t.Fatalf("explicit null did not restore preset: %s", updated)
	}
}

func TestAccountOrderAndDeletion(t *testing.T) {
	server := configServer(t, filepath.Join(t.TempDir(), "email2api.db"))
	const path = "/api/v1/accounts"
	create := func(email string) string {
		t.Helper()
		var account struct{ ID string }
		require(t, json.Unmarshal(configRequest(t, server, "POST", path, `{"email":"`+email+`","password":"secret"}`, 201), &account))
		return account.ID
	}
	assertOrder := func(data []byte, want ...string) {
		t.Helper()
		var accounts []struct{ ID string }
		require(t, json.Unmarshal(data, &accounts))
		got := make([]string, 0, len(accounts))
		for _, account := range accounts {
			got = append(got, account.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("account order %v, want %v", got, want)
		}
	}
	first, second := create("first@qq.com"), create("second@qq.com")
	assertOrder(configRequest(t, server, "GET", path, "", 200), first, second)
	for _, invalid := range []string{`[]`, `["` + second + `"]`, `["` + first + `","` + first + `"]`,
		`["` + second + `","00000000-0000-0000-0000-000000000000"]`} {
		configRequest(t, server, "PUT", path+"/order", `{"accountIds":`+invalid+`}`, 400)
		assertOrder(configRequest(t, server, "GET", path, "", 200), first, second)
	}
	assertOrder(configRequest(t, server, "PUT", path+"/order", `{"accountIds":["`+second+`","`+first+`"]}`, 200), second, first)
	third := create("third@qq.com")
	assertOrder(configRequest(t, server, "GET", path, "", 200), second, first, third)
	if body := configRequest(t, server, "DELETE", path+"/"+first, "", 204); len(body) != 0 {
		t.Fatalf("delete response has a body: %s", body)
	}
	configRequest(t, server, "DELETE", path+"/"+first, "", 404)
	configRequest(t, server, "PATCH", path+"/"+first, `{}`, 404)
	assertOrder(configRequest(t, server, "GET", path, "", 200), second, third)
}

func configServer(t *testing.T, path string) *httptest.Server {
	t.Helper()
	db, err := store.Open(path, token, 25)
	require(t, err)
	t.Cleanup(func() { require(t, db.Close()) })
	server := httptest.NewServer(httpapi.New(token, db))
	t.Cleanup(server.Close)
	return server
}

func configRequest(t *testing.T, server *httptest.Server, method, path, payload string, wantStatus int) []byte {
	t.Helper()
	status, body := requestJSON(t, server, method, path, "Bearer "+token, payload)
	if status != wantStatus {
		t.Fatalf("%s %s: got %d %s, want %d", method, path, status, body, wantStatus)
	}
	return body
}
