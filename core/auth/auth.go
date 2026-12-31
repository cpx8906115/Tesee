// Package auth handles authentication: bcrypt passwords, opaque
// session cookies (30d remember-me / 7d default, same as Tesee),
// first-run setup and the login rate limiter. One auth service
// serves all four ports of the single binary; the session cookie
// is host-scoped (cookies ignore ports), so the 8220 <-> 8320
// jump needs no token exchange. Persistence is the Store
// interface; the app's store.Store satisfies it and aliases User.
package auth

import (
	"context"
	"errors"
	"net"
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
//
// TOTPSecret/TOTPEnabled carry the RFC 6238 second factor
// (security.go). The secret is populated only by fresh
// UserByName/UserByID lookups — session snapshots, ListUsers and
// admin-edit results strip it exactly like PasswordHash, and it
// must never be logged or serialised. TOTPEnabled is safe to
// expose (HandleMe) and rides along in session snapshots.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	IsAdmin      bool
	CreatedAt    time.Time
	TOTPSecret   string
	TOTPEnabled  bool
	// APIKeyScope is non-persistent: set only when the request
	// authenticated with an API key ("read" or "full"; schema
	// v33). Session-cookie users always carry "" and are never
	// scope-limited. A "read" key may only use safe methods
	// (GET/HEAD/OPTIONS) — enforced in RequireAuth and in the
	// Emby auth entry, which resolves tokens itself.
	APIKeyScope string
}

// ErrNotFound is returned by Store lookups with no row. App stores
// alias it so errors.Is identity holds across the boundary.
var ErrNotFound = errors.New("not found")

// ErrSetupDone reports first-run setup after accounts exist
// (including losing a concurrent-setup race).
var ErrSetupDone = errors.New("setup already done")

// Store is the persistence surface auth needs.
type Store interface {
	CountUsers(ctx context.Context) (int, error)
	CreateUser(ctx context.Context, username, passwordHash string) (*User, error)
	CreateFirstAdmin(ctx context.Context, username, passwordHash string) (*User, error)
	CreateUserWithRole(ctx context.Context, username, passwordHash string, isAdmin bool) (*User, error)
	UserByName(ctx context.Context, username string) (*User, error)
	UserByID(ctx context.Context, id int64) (*User, error)
	UpdateUserCredentials(ctx context.Context, userID int64, username, passwordHash string) error
	CreateSession(ctx context.Context, userID int64, ttl time.Duration, userAgent string) (string, error)
	SessionUser(ctx context.Context, token string) (*User, error)
	DeleteSession(ctx context.Context, token string) error
	DeleteOtherSessions(ctx context.Context, userID int64, keepToken string) error
	DeleteUserSessions(ctx context.Context, userID int64) error
	// DeleteGuestUser deletes the NON-admin account with this
	// username (sessions/API keys cascade). An admin row with
	// the same name is never touched; a missing row is not an
	// error (disable is idempotent).
	DeleteGuestUser(ctx context.Context, username string) error
	// UpdateUserTOTP stores the TOTP secret/enabled pair:
	// pending setup is (secret, false), verified is
	// (secret, true), disabled/cancelled is ("", false).
	// The secret is encrypted at rest by the store; callers
	// always pass/read plaintext.
	UpdateUserTOTP(ctx context.Context, userID int64, secret string, enabled bool) error
	// ClaimTOTPCode atomically records counter as the last
	// accepted TOTP step for the user and reports whether it
	// was fresh (strictly greater than every previously
	// claimed counter). false = replay of an already-used
	// code, refused even inside the ±1 step window.
	ClaimTOTPCode(ctx context.Context, userID, counter int64) (bool, error)
}

type ctxKey struct{}

// Service bundles auth dependencies.
type Service struct {
	store      Store
	secure     bool
	cookieName string
	// guestChecker optionally reports whether a user is the
	// managed guest account (the guest_enabled/guest_username
	// settings live in the app layer, which core must not
	// import). Nil = nobody is a guest (is_guest=false).
	guestChecker func(ctx context.Context, u *User) bool

	// limiter is shared with the Emby AuthenticateByName
	// endpoint (main wires the same instance into the media
	// service): one failure budget per username+IP across
	// both login surfaces.
	limiter *loginlimit.Limiter

	// loginHook, when set, fires after a session is created
	// by HandleLogin/HandleSetup (new-IP TG reminder, app
	// layer). It must not block: the app hook observes
	// asynchronously. Nil = no hook (tests/embeddings).
	loginHook func(r *http.Request, u *User, surface string)
}

// New builds the auth service. secure marks cookies Secure
// (HTTPS only); cookieName is "tesea_session".
func New(s Store, secure bool, cookieName string) *Service {
	return &Service{store: s, secure: secure, cookieName: cookieName,
		limiter: loginlimit.New()}
}

// SetGuestChecker injects the app layer's guest-account test
// for the is_guest field of HandleMe / login responses. Call
// once at wiring time, before serving.
func (a *Service) SetGuestChecker(fn func(ctx context.Context, u *User) bool) {
	a.guestChecker = fn
}

// SetLoginHook injects the login-success observer (surface
// names the entry point for the alert text). Call once at
// wiring time, before serving.
func (a *Service) SetLoginHook(fn func(r *http.Request, u *User, surface string)) {
	a.loginHook = fn
}

func (a *Service) isGuest(ctx context.Context, u *User) bool {
	return u != nil && a.guestChecker != nil && a.guestChecker(ctx, u)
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

// WithUser returns ctx carrying u as the authenticated user.
// RequireAuth uses it; app-layer middleware/tests that resolve
// the user themselves may too.
func WithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

// ReadOnlyAPIKey reports whether u authenticated with a
// read-only API key and the method is a write. Session users
// (APIKeyScope="") and full keys are never restricted.
func ReadOnlyAPIKey(u *User, method string) bool {
	if u == nil || u.APIKeyScope != "read" {
		return false
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// RequireAuth rejects unauthenticated requests with 401 JSON.
func (a *Service) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := a.currentUser(r)
		if u == nil {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录或登录已失效"})
			return
		}
		// Cookie sessions never carry a scope, so this only
		// bites if a read-only API key ever reaches this
		// surface; the Emby entry checks the same rule.
		if ReadOnlyAPIKey(u, r.Method) {
			httpx.WriteJSON(w, http.StatusForbidden,
				map[string]string{"error": "只读 API 密钥不能执行写操作"})
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), u)))
	})
}

// RequireAdmin is RequireAuth plus an administrator check:
// authenticated normal users get 403 (settings/library/user
// writes are admin-only on both web surfaces; browsing/playback
// stay open).
func (a *Service) RequireAdmin(next http.Handler) http.Handler {
	return a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := UserFromContext(r.Context())
		if u == nil || !u.IsAdmin {
			httpx.WriteJSON(w, http.StatusForbidden,
				map[string]string{"error": "需要管理员权限"})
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
	// TOTPCode is the RFC 6238 second factor, required only
	// when the account has it enabled (see HandleLogin).
	TOTPCode string `json:"totp_code"`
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
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": "已完成初始化"})
		return
	}
	var cred credentials
	if !httpx.DecodeJSON(w, r, &cred) {
		return
	}
	if len(strings.TrimSpace(cred.Username)) < 1 || len(cred.Password) < 8 {
		httpx.WriteJSON(w, http.StatusBadRequest,
			map[string]string{"error": "用户名必填，密码至少 8 位"})
		return
	}
	hash, err := HashPassword(cred.Password)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	// Atomic first-admin creation: concurrent setups serialize
	// on the store advisory lock; the loser gets 409, never a
	// second admin.
	u, err := a.store.CreateFirstAdmin(r.Context(), strings.TrimSpace(cred.Username), hash)
	if errors.Is(err, ErrSetupDone) {
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": "已完成初始化"})
		return
	}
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
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "尝试次数过多，请稍后再试"})
		return
	}
	u, err := a.store.UserByName(r.Context(), strings.TrimSpace(cred.Username))
	if err != nil {
		// Spend comparable time to avoid user-enumeration timing.
		_ = bcrypt.CompareHashAndPassword(
			[]byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"),
			[]byte(cred.Password))
		a.limiter.RecordFailure(key)
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "用户名或密码错误"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(cred.Password)); err != nil {
		a.limiter.RecordFailure(key)
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "用户名或密码错误"})
		return
	}
	// Second factor (RFC 6238 TOTP, security.go). The password
	// is already proven here, so a MISSING code is the normal
	// first step of the two-step login form and is not counted
	// as a failure; a WRONG code is a guess and goes through
	// the same limiter budget as a wrong password.
	if u.TOTPEnabled {
		if strings.TrimSpace(cred.TOTPCode) == "" {
			httpx.WriteJSON(w, http.StatusUnauthorized, totpRequiredResponse{
				Error: "需要二次验证码", TOTPRequired: true})
			return
		}
		counter, ok := verifyTOTPCounter(u.TOTPSecret, cred.TOTPCode, time.Now())
		if !ok {
			a.limiter.RecordFailure(key)
			httpx.WriteJSON(w, http.StatusUnauthorized, totpRequiredResponse{
				Error: "二次验证码不正确", TOTPRequired: true})
			return
		}
		// Single-use: the same code must not log in twice
		// inside its acceptance window (shoulder-surfed /
		// logged code replay). Claim failure (DB) fails
		// closed as a wrong code, never silently accepts.
		fresh, err := a.store.ClaimTOTPCode(r.Context(), u.ID, counter)
		if err != nil || !fresh {
			a.limiter.RecordFailure(key)
			httpx.WriteJSON(w, http.StatusUnauthorized, totpRequiredResponse{
				Error: "二次验证码已使用，请等新验证码", TOTPRequired: true})
			return
		}
	}
	a.limiter.Clear(key)
	a.startSession(w, r, u, cred.Remember)
}

// totpRequiredResponse tells the login form to ask for the
// second-factor code and resubmit username+password+totp_code.
type totpRequiredResponse struct {
	Error        string `json:"error"`
	TOTPRequired bool   `json:"totp_required"`
}

// cookieSecure decides the Secure attribute per request: the
// configured flag always wins, and an HTTPS request (direct TLS
// or a proxy's X-Forwarded-Proto) gets Secure even when the
// config left it off. Plain-HTTP LAN access keeps Secure=false
// so login does not break there.
func (a *Service) cookieSecure(r *http.Request) bool {
	if a.secure || r.TLS != nil {
		return true
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// HandleLogout revokes the current session.
func (a *Service) HandleLogout(w http.ResponseWriter, r *http.Request) {
	var revokeErr error
	if c, err := r.Cookie(a.cookieName); err == nil && c.Value != "" {
		revokeErr = a.store.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: a.cookieSecure(r),
	})
	if revokeErr != nil {
		// Cookie cleared locally, but the server session may
		// still be valid — say so instead of a clean logout.
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "本地登录已清除，但服务端会话吊销失败，请稍后重试退出"})
		return
	}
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
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录或登录已失效"})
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
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录或登录已失效"})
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
	if err := a.store.DeleteOtherSessions(r.Context(), u.ID, keep); err != nil {
		// A3: never report a clean password change while
		// other sessions may still be valid.
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "密码已修改，但吊销其他登录会话失败，旧会话可能仍有效，请重试"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, changeCredentialsResponse{OK: true, Username: username})
}

// HandleMe returns the current user (behind RequireAuth).
func (a *Service) HandleMe(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	httpx.WriteJSON(w, http.StatusOK, meResponse{
		ID: u.ID, Username: u.Username, IsAdmin: u.IsAdmin, TOTPEnabled: u.TOTPEnabled,
		IsGuest: a.isGuest(r.Context(), u),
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
	if a.loginHook != nil {
		a.loginHook(r, u, webSurface(r))
	}
	httpx.WriteJSON(w, http.StatusOK, meResponse{
		ID: u.ID, Username: u.Username, IsAdmin: u.IsAdmin, TOTPEnabled: u.TOTPEnabled,
		IsGuest: a.isGuest(r.Context(), u),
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
		SameSite: http.SameSiteLaxMode, Secure: a.cookieSecure(r),
	})
	return true
}

// Response DTOs (were map[string]any; field names/order in JSON
// are unchanged).
type okResponse struct {
	OK bool `json:"ok"`
}

type meResponse struct {
	ID          int64  `json:"id"`
	Username    string `json:"username"`
	IsAdmin     bool   `json:"is_admin"`
	TOTPEnabled bool   `json:"totp_enabled"`
	IsGuest     bool   `json:"is_guest"`
}

type statusResponse struct {
	SetupRequired bool `json:"setup_required"`
	Authenticated bool `json:"authenticated"`
}

type changeCredentialsResponse struct {
	OK       bool   `json:"ok"`
	Username string `json:"username"`
}

// webSurface names the web entry point by the port the
// connection actually landed on (LocalAddr, set by
// http.Server — never the spoofable Host header). Unknown
// ports (custom config, tests) stay generic.
func webSurface(r *http.Request) string {
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && addr != nil {
		if _, port, err := net.SplitHostPort(addr.String()); err == nil {
			switch port {
			case "8220":
				return "网页端（8220 管理）"
			case "8320":
				return "网页端（8320 媒体）"
			case "8360":
				return "网页端（8360 音乐）"
			}
		}
	}
	return "网页端"
}
