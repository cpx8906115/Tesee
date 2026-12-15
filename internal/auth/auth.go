// Package auth is the tesea shim over teseecore/auth (shared
// bcrypt/session/SSO/limiter implementation). This app's session
// cookie is "tesea_session".
package auth

import (
	core "github.com/cpx8906115/teseecore/auth"

	"tesea/internal/store"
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
)
