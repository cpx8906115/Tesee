// Package accountadmin is the account-management surface
// (users + API keys) on the admin port (:8220, 账号与安全).
// It lived on the media web (:8320) until the 2026-12-20 B组
// split made :8320 a pure watch surface; handlers, behaviour
// and error codes moved unchanged. All routes are admin-only:
// the caller supplies the admin middleware.
package accountadmin

import (
	"net/http"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Deps are the account-admin dependencies.
type Deps struct {
	Store *store.Store
}

// Register mounts the user/API-key management routes behind
// adminAuth (RequireAdmin).
func (d Deps) Register(mux *http.ServeMux, adminAuth func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, adminAuth(fn))
	}
	reg("GET /api/users", d.listUsers)
	reg("POST /api/users", d.createUser)
	reg("PUT /api/users/{id}", d.updateUser)
	reg("DELETE /api/users/{id}", d.deleteUser)
	reg("GET /api/api-keys", d.listAPIKeys)
	reg("POST /api/api-keys", d.createAPIKey)
	reg("DELETE /api/api-keys/{id}", d.deleteAPIKey)
}

func uid(r *http.Request) int64 {
	if u := auth.UserFromContext(r.Context()); u != nil {
		return u.ID
	}
	return 0
}
