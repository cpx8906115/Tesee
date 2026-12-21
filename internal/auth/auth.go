// Package auth is the tesea shim over core/auth (shared
// bcrypt/session/limiter implementation). This app's session
// cookie is "tesea_session".
package auth

import (
	core "github.com/cpx8906115/Tesee/core/auth"

	"github.com/cpx8906115/Tesee/internal/store"
)

// Service is the core auth service.
type Service = core.Service

// CookieName is this app's session cookie.
const CookieName = "tesea_session"

// New builds the auth service over this app's store.
func New(s *store.Store, secure bool) *Service {
	return core.New(s, secure, CookieName)
}

var (
	HashPassword    = core.HashPassword
	UserFromContext = core.UserFromContext
	WithUser        = core.WithUser
	// ReadOnlyAPIKey reports a read-scope API key attempting
	// a write method (schema v33).
	ReadOnlyAPIKey = core.ReadOnlyAPIKey
)
