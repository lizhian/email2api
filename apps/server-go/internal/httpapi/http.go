package httpapi

import (
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

type API struct {
	http.Handler
	events     *events
	supervisor *accountSupervisor
}

type Options struct {
	WebRoot        *os.Root
	IMAPTLSConfig  *tls.Config
	EventHeartbeat time.Duration
}

func New(token string, db *store.Store) *API {
	return NewWithOptions(token, db, Options{})
}

func NewWithOptions(token string, db *store.Store, options Options) *API {
	mux := http.NewServeMux()
	events := newEvents(options.EventHeartbeat)
	imapOptions := imapclient.Options{TLSConfig: options.IMAPTLSConfig}
	supervisor := newAccountSupervisor(db, events, imapOptions)
	imap := &imapRoutes{db: db, events: events, supervisor: supervisor, options: imapOptions}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /api/v1/auth/verify", bearer(token, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	smtpRoutes{db: db}.register(mux, token)
	accounts := accountRoutes{db: db, events: events, supervisor: supervisor}
	mux.HandleFunc("GET /api/v1/accounts", bearer(token, accounts.list))
	mux.HandleFunc("POST /api/v1/accounts", bearer(token, accounts.create))
	mux.HandleFunc("PATCH /api/v1/accounts/{id}", bearer(token, accounts.update))
	mux.HandleFunc("PUT /api/v1/accounts/order", bearer(token, accounts.reorder))
	mux.HandleFunc("DELETE /api/v1/accounts/{id}", bearer(token, accounts.delete))
	mux.HandleFunc("POST /api/v1/accounts/{id}/test", bearer(token, imap.test))
	mux.HandleFunc("GET /api/v1/accounts/{id}/mailboxes", bearer(token, imap.mailboxes))
	mux.HandleFunc("PUT /api/v1/accounts/{id}/sync-folders", bearer(token, imap.updateFolders))
	mux.HandleFunc("POST /api/v1/accounts/{id}/sync", bearer(token, imap.sync))
	downloads := &downloadLimiter{db: db}
	actions := &mailActionRoutes{imapRoutes: imap, downloads: downloads}
	mux.HandleFunc("PATCH /api/v1/messages/{id}/read", bearer(token, actions.markRead))
	mux.HandleFunc("POST /api/v1/accounts/{id}/messages/read-all", bearer(token, actions.markAllRead))
	mux.HandleFunc("GET /api/v1/messages/{id}/attachments/{attachmentId}", bearer(token, actions.downloadAttachment))
	mux.HandleFunc("GET /api/v1/events", bearer(token, events.stream))
	settings := settingsRoutes{db: db, events: events, supervisor: supervisor, downloadLimiter: downloads}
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
	web := webHandler(options.WebRoot)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "接口不存在")
			return
		}
		if web != nil {
			web(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "NOT_FOUND", "资源不存在")
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escaped := r.URL.EscapedPath()
		if strings.HasPrefix(r.URL.Path, "/api/") && path.Clean(escaped) != escaped {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "接口不存在")
			return
		}
		mux.ServeHTTP(w, r)
	})
	return &API{Handler: handler, events: events, supervisor: supervisor}
}

// Start begins background synchronization for saved and newly created accounts.
func (a *API) Start() {
	a.supervisor.start()
}

func (a *API) Close() {
	a.events.close()
	a.supervisor.close()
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
