package httpapi

import (
	"crypto/x509"
	"net/http"
	"testing"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func SMTPHandlerWithRoots(t *testing.T, token string, db *store.Store, roots *x509.CertPool) http.Handler {
	t.Helper()
	api := New(token, db)
	t.Cleanup(api.Close)
	mux := http.NewServeMux()
	smtpRoutes{db: db, roots: roots}.register(mux, token)
	mux.Handle("/", api)
	return mux
}
