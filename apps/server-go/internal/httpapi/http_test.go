package httpapi_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
)

const token = "synthetic-email2api-token-for-tests"

func TestHealthAndBearer(t *testing.T) {
	server := httptest.NewServer(httpapi.New(token, nil))
	defer server.Close()

	for _, tc := range []struct {
		method, path, auth string
		status             int
		body               string
	}{
		{"GET", "/healthz", "", 200, `{"status":"ok"}`},
		{"POST", "/api/v1/auth/verify", "Bearer " + token, 200, `{"ok":true}`},
		{"POST", "/api/v1/auth/verify", "", 401, `{"error":{"code":"UNAUTHORIZED","message":"Bearer Token 无效或缺失"}}`},
		{"POST", "/api/v1/auth/verify", "Bearer " + token + "-wrong", 401, `{"error":{"code":"UNAUTHORIZED","message":"Bearer Token 无效或缺失"}}`},
		{"POST", "/api/v1/auth/verify", "bearer " + token, 401, `{"error":{"code":"UNAUTHORIZED","message":"Bearer Token 无效或缺失"}}`},
	} {
		status, body := request(t, server, tc.method, tc.path, tc.auth)
		if status != tc.status || strings.TrimSpace(string(body)) != tc.body {
			t.Errorf("%s %s: got %d %s, want %d %s", tc.method, tc.path, status, body, tc.status, tc.body)
		}
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "/accounts"}, {"POST", "/accounts"}, {"PUT", "/accounts/order"}, {"PATCH", "/accounts/id"},
		{"DELETE", "/accounts/id"}, {"GET", "/settings"}, {"PATCH", "/settings"},
	} {
		status, body := request(t, server, route.method, "/api/v1"+route.path, "")
		if status != 401 || !strings.Contains(string(body), "UNAUTHORIZED") {
			t.Errorf("%s %s without auth: got %d %s", route.method, route.path, status, body)
		}
	}
}

func request(t *testing.T, server *httptest.Server, method, path, auth string) (int, []byte) {
	t.Helper()
	return requestJSON(t, server, method, path, auth, "")
}

func requestJSON(t *testing.T, server *httptest.Server, method, path, auth, payload string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(payload))
	require(t, err)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := server.Client().Do(req)
	require(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require(t, err)
	return response.StatusCode, body
}

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
