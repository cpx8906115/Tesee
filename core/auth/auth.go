// Package auth handles admin authentication: bcrypt passwords,
// opaque session cookies (30d remember-me / 7d default, same as
// Tesee), first-run setup, SSO one-time tokens and the login rate
// limiter. Shared by Tesea/Teseo (extracted 2026-12-15 stage-3 B;
// differences were the cookie name and Teseo's RequireAdmin, both
// now parameters / included). Persistence is the Store interface;
// each app's store.Store satisfies it and aliases User.
package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cpx8906115/Tesee/core/loginlimit"

	"github.com/cpx8906115/Tesee/core/httpx"
)

const (
	rememberTTL = 30 * 24 * time.Hour
	defaultTTL  = 7 * 24 * time.Hour
)

// User is one account. CreatedAt is populated where the app's
// schema/query provides it (Teseo user management).
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	IsAdmin      bool
	CreatedAt    time.Time
}

// ErrNotFound is returned by Store lookups with no row. App stores
// alias it so errors.Is identity holds across the boundary.
var ErrNotFound = errors.New("not found")

// Store is the persistence surface auth needs.
type Store interface {
	CountUsers(ctx context.Context) (int, error)
	CreateUser(ctx context.Context, username, passwordHash string) (*User, error)
	CreateUserWithRole(ctx context.Context, username, passwordHash string, isAdmin bool) (*User, error)
	UserByName(ctx context.Context, username string) (*User, error)
	UserByID(ctx context.Context, id int64) (*User, error)
	UpdateUserCredentials(ctx context.Context, userID int64, username, passwordHash string) error
	CreateSession(ctx context.Context, userID int64, ttl time.Duration, userAgent string) (string, error)
	SessionUser(ctx context.Context, token string) (*User, error)
	DeleteSession(ctx context.Context, token string) error
	DeleteOtherSessions(ctx context.Context, userID int64, keepToken string) error
	ClaimSSOToken(ctx context.Context, jti string, expiresAt time.Time) (bool, error)
}

type ctxKey struct{}

// Service bundles auth dependencies.
type Service struct {
	store      Store
	secure     bool
	cookieName string

	// SSO one-time tokens (sso.go); empty secret = disabled.
	ssoSecret, ssoSelf, ssoPeer, ssoFailPath string

	// limiter is shared with the Emby AuthenticateByName
	// endpoint (main wires the same instance into the media
	// service): one failure budget per username+IP across
	// both login surfaces.
	limiter *loginlimit.Limiter
}

// New builds the auth service. secure marks cookies Secure (HTTPS
// only); cookieName is per-app ("tesea_session"/"teseo_session") so
// both apps can share a host without clobbering each other.
func New(s Store, secure bool, cookieName string) *Service {
	return &Service{store: s, secure: secure, cookieName: cookieName,
		limiter: loginlimit.New()}
}

// CookieName returns this app's session cookie name.
func (a *Service) CookieName() string { return a.cookieName }

// LoginLimiter exposes the shared failed-login limiter so main
// can wire the same instance into the Emby login endpoint.
func (a *Service) LoginLimiter() *loginlimit.Limiter { return a.limiter }

// HashPassword bcrypt-hashes a password for storage.
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

// UserFromContext returns the authenticated user, if any.
func UserFromContext(ctx context.Context) *User {
	u, _ := ctx.Value(ctxKey{}).(*User)
	return u
}

// RequireAuth rejects unauthenticated requests with 401 JSON.
func (a *Service) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := a.currentUser(r)
		if u == nil {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	})
}

// RequireAdmin is RequireAuth plus an administrator check:
// authenticated normal users get 403 (Teseo library/settings/user
// writes are admin-only; browsing/playback stay open).
func (a *Service) RequireAdmin(next http.Handler) http.Handler {
	return a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := UserFromContext(r.Context())
		if u == nil || !u.IsAdmin {
			httpx.WriteJSON(w, http.StatusForbidden,
				map[string]string{"error": "admin required"})
			return
		}
		next.ServeHTTP(w, r)
	}))
}

func (a *Service) currentUser(r *http.Request) *User {
	c, err := r.Cookie(a.cookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	u, err := a.store.SessionUser(r.Context(), c.Value)
	if err != nil {
		return nil
	}
	return u
}

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Remember bool   `json:"remember"`
}

// HandleSetup creates the first admin account. Only valid while no
// users exist; afterwards it returns 409.
func (a *Service) HandleSetup(w http.ResponseWriter, r *http.Request) {
	n, err := a.store.CountUsers(r.Context())
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	if n > 0 {
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": "already set up"})
		return
	}
	var cred credentials
	if !httpx.DecodeJSON(w, r, &cred) {
		return
	}
	if len(strings.TrimSpace(cred.Username)) < 1 || len(cred.Password) < 8 {
		httpx.WriteJSON(w, http.StatusBadRequest,
			map[string]string{"error": "username required, password at least 8 characters"})
		return
	}
	hash, err := HashPassword(cred.Password)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	u, err := a.store.CreateUser(r.Context(), strings.TrimSpace(cred.Username), hash)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	a.startSession(w, r, u, cred.Remember)
}

// HandleLogin verifies credentials and starts a session.
// Failures are rate-limited per username+IP; the error is generic
// so it does not reveal whether the account exists.
func (a *Service) HandleLogin(w http.ResponseWriter, r *http.Request) {
	var cred credentials
	if !httpx.DecodeJSON(w, r, &cred) {
		return
	}
	key := loginlimit.Key(cred.Username, r)
	if locked, retryAfter := a.limiter.Locked(key); locked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts, try later"})
		return
	}
	u, err := a.store.UserByName(r.Context(), strings.TrimSpace(cred.Username))
	if err != nil {
		// Spend comparable time to avoid user-enumeration timing.
		_ = bcrypt.CompareHashAndPassword(
			[]byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"),
			[]byte(cred.Password))
		a.limiter.RecordFailure(key)
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(cred.Password)); err != nil {
		a.limiter.RecordFailure(key)
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	a.limiter.Clear(key)
	a.startSession(w, r, u, cred.Remember)
}

// HandleLogout revokes the current session.
func (a *Service) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(a.cookieName); err == nil && c.Value != "" {
		_ = a.store.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: a.secure,
	})
	httpx.WriteJSON(w, http.StatusOK, okResponse{OK: true})
}

type credentialChange struct {
	Username        string `json:"username"`
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
	ConfirmPassword string `json:"confirm_password"`
}

// HandleChangeCredentials changes username and/or password after
// verifying the current password; other sessions are revoked,
// the current session stays (Tesee parity).
func (a *Service) HandleChangeCredentials(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req credentialChange
	if !httpx.DecodeJSON(w, r, &req) {
		return
	}
	// The session snapshot deliberately carries no password hash
	// (session cache); verify against the fresh user row.
	fresh, err := a.store.UserByID(r.Context(), u.ID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	u = fresh
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.CurrentPassword)); err != nil {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "当前密码不正确"})
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		username = u.Username
	}
	hash := u.PasswordHash
	if req.NewPassword != "" {
		if len(req.NewPassword) < 8 {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "新密码至少 8 位"})
			return
		}
		if req.NewPassword != req.ConfirmPassword {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "两次新密码不一致"})
			return
		}
		h, err := HashPassword(req.NewPassword)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		hash = h
	}
	if username != u.Username {
		if other, err := a.store.UserByName(r.Context(), username); err == nil && other.ID != u.ID {
			httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": "用户名已被占用"})
			return
		}
	}
	if err := a.store.UpdateUserCredentials(r.Context(), u.ID, username, hash); err != nil {
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": "用户名已被占用"})
		return
	}
	keep := ""
	if c, err := r.Cookie(a.cookieName); err == nil {
		keep = c.Value
	}
	_ = a.store.DeleteOtherSessions(r.Context(), u.ID, keep)
	httpx.WriteJSON(w, http.StatusOK, changeCredentialsResponse{OK: true, Username: username})
}

// HandleMe returns the current user (behind RequireAuth).
func (a *Service) HandleMe(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	httpx.WriteJSON(w, http.StatusOK, meResponse{
		ID: u.ID, Username: u.Username, IsAdmin: u.IsAdmin,
	})
}

// HandleStatus reports whether first-run setup is still needed.
func (a *Service) HandleStatus(w http.ResponseWriter, r *http.Request) {
	n, err := a.store.CountUsers(r.Context())
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, statusResponse{
		SetupRequired: n == 0,
		Authenticated: a.currentUser(r) != nil,
	})
}

func (a *Service) startSession(w http.ResponseWriter, r *http.Request, u *User, remember bool) {
	if !a.startSessionCookie(w, r, u, remember) {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, meResponse{
		ID: u.ID, Username: u.Username, IsAdmin: u.IsAdmin,
	})
}

// startSessionCookie creates the session row and sets the cookie;
// false means the store failed and no cookie was set.
func (a *Service) startSessionCookie(w http.ResponseWriter, r *http.Request, u *User, remember bool) bool {
	ttl := defaultTTL
	if remember {
		ttl = rememberTTL
	}
	token, err := a.store.CreateSession(r.Context(), u.ID, ttl, r.UserAgent())
	if err != nil {
		return false
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName, Value: token, Path: "/",
		MaxAge: int(ttl.Seconds()), HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.secure,
	})
	return true
}

// Response DTOs (were map[string]any; field names/order in JSON
// are unchanged).
type okResponse struct {
	OK bool `json:"ok"`
}

type meResponse struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	IsAdmin  bool   `json:"is_admin"`
}

type statusResponse struct {
	SetupRequired bool `json:"setup_required"`
	Authenticated bool `json:"authenticated"`
}

type changeCredentialsResponse struct {
	OK       bool   `json:"ok"`
	Username string `json:"username"`
}
