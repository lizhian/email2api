package httpapi

import (
	"crypto/x509"
	"net/http"

	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func SMTPHandlerWithRoots(token string, db *store.Store, roots *x509.CertPool) http.Handler {
	mux := http.NewServeMux()
	smtpRoutes{db: db, roots: roots}.register(mux, token)
	mux.Handle("/", New(token, db))
	return mux
}
