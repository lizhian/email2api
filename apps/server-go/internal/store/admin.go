package store

import (
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/ui"
)

func (s *Store) AdminHandler() (http.Handler, error) {
	router, err := apis.NewRouter(s.app)
	if err != nil {
		return nil, err
	}
	router.BindFunc(func(e *core.RequestEvent) error {
		switch e.Request.Method {
		case http.MethodGet, http.MethodHead:
			return e.Next()
		case http.MethodPost:
			switch e.Request.URL.Path {
			case "/api/collections/_superusers/auth-with-password", "/api/collections/_superusers/auth-refresh", "/api/realtime":
				return e.Next()
			}
		}
		return e.ForbiddenError("The email2api data dashboard is read-only.", nil)
	})
	router.GET("/_/{path...}", apis.Static(ui.DistDirFS, false)).BindFunc(func(e *core.RequestEvent) error {
		e.Response.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; frame-ancestors 'none'")
		return e.Next()
	}).Bind(apis.Gzip())
	return router.BuildMux()
}

func (s *Store) CreateAdmin(email, password string) error {
	collection, err := s.app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		return err
	}
	admin := core.NewRecord(collection)
	admin.SetEmail(email)
	admin.SetPassword(password)
	return s.app.Save(admin)
}
