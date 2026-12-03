package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func New(token string, db *store.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /api/v1/auth/verify", bearer(token, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	smtpRoutes{db: db}.register(mux, token)
	accounts := accountRoutes{db}
	mux.HandleFunc("GET /api/v1/accounts", bearer(token, accounts.list))
	mux.HandleFunc("POST /api/v1/accounts", bearer(token, accounts.create))
	mux.HandleFunc("PATCH /api/v1/accounts/{id}", bearer(token, accounts.update))
	mux.HandleFunc("PUT /api/v1/accounts/order", bearer(token, accounts.reorder))
	mux.HandleFunc("DELETE /api/v1/accounts/{id}", bearer(token, accounts.delete))
	settings := settingsRoutes{db}
	mux.HandleFunc("GET /api/v1/settings", bearer(token, settings.get))
	mux.HandleFunc("PATCH /api/v1/settings", bearer(token, settings.update))
	mux.HandleFunc("GET /api/v1/messages", bearer(token, func(w http.ResponseWriter, r *http.Request) {
		query, details := parseMessageQuery(r.URL.RawQuery)
		if len(details) != 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
				"code": "VALIDATION_ERROR", "message": "请求参数无效",
				"details": map[string]any{"formErrors": []string{}, "fieldErrors": details},
			}})
			return
		}
		page, err := db.ListMessages(r.Context(), query)
		if errors.Is(err, store.ErrCursor) {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		if err != nil {
			writeInternalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	}))
	mux.HandleFunc("GET /api/v1/messages/{id}", bearer(token, func(w http.ResponseWriter, r *http.Request) {
		message, err := db.GetMessage(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrMessageNotFound) {
			writeError(w, http.StatusNotFound, "MESSAGE_NOT_FOUND", err.Error())
			return
		}
		if err != nil {
			writeInternalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, message)
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		message := "资源不存在"
		if strings.HasPrefix(r.URL.Path, "/api/") {
			message = "接口不存在"
		}
		writeError(w, http.StatusNotFound, "NOT_FOUND", message)
	})
	return mux
}

func writeInternalError(w http.ResponseWriter, err error) {
	slog.Error("handle email2api request", "error", err)
	writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "服务器内部错误")
}

func bearer(token string, next http.HandlerFunc) http.HandlerFunc {
	expected := []byte(token)
	return func(w http.ResponseWriter, r *http.Request) {
		supplied, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(supplied), expected) != 1 {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Bearer Token 无效或缺失")
			return
		}
		next(w, r)
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
