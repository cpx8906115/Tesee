package auth

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory Store for auth logic tests. The real
// PG store is covered by the store tests under test-pg.
type fakeStore struct {
	mu       sync.Mutex
	users    map[string]*User
	byID     map[int64]*User
	sessions map[string]*User
	// totpLast mirrors users.totp_last_counter (replay guard);
	// absent = -1 (nothing claimed).
	totpLast map[int64]int64
	nextID   int64
}

func newFakeStore() *fakeStore {
	return &fakeStore{users: map[string]*User{}, byID: map[int64]*User{},
		sessions: map[string]*User{}, totpLast: map[int64]int64{}, nextID: 1}
}

func (f *fakeStore) CountUsers(context.Context) (int, error) { return len(f.users), nil }

func (f *fakeStore) CreateUser(ctx context.Context, u, h string) (*User, error) {
	return f.CreateUserWithRole(ctx, u, h, true)
}

func (f *fakeStore) CreateFirstAdmin(_ context.Context, name, hash string) (*User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.users) > 0 {
		return nil, ErrSetupDone
	}
	u := &User{ID: f.nextID, Username: name, PasswordHash: hash, IsAdmin: true}
	f.nextID++
	f.users[name] = u
	f.byID[u.ID] = u
	return u, nil
}

func (f *fakeStore) CreateUserWithRole(_ context.Context, name, hash string, admin bool) (*User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[name]; ok {
		return nil, fmt.Errorf("username taken")
	}
	u := &User{ID: f.nextID, Username: name, PasswordHash: hash, IsAdmin: admin}
	f.nextID++
	f.users[name] = u
	f.byID[u.ID] = u
	return u, nil
}

func (f *fakeStore) UserByName(_ context.Context, name string) (*User, error) {
	if u, ok := f.users[name]; ok {
		return u, nil
	}
	return nil, ErrNotFound
}

func (f *fakeStore) UserByID(_ context.Context, id int64) (*User, error) {
	if u, ok := f.byID[id]; ok {
		return u, nil
	}
	return nil, ErrNotFound
}

func (f *fakeStore) UpdateUserCredentials(_ context.Context, id int64, name, hash string) error {
	u := f.byID[id]
	delete(f.users, u.Username)
	u.Username, u.PasswordHash = name, hash
	f.users[name] = u
	return nil
}

func (f *fakeStore) CreateSession(_ context.Context, userID int64, _ time.Duration, _ string) (string, error) {
	tok := fmt.Sprintf("tok-%d-%d", userID, len(f.sessions))
	f.sessions[tok] = f.byID[userID]
	return tok, nil
}

func (f *fakeStore) SessionUser(_ context.Context, tok string) (*User, error) {
	if u, ok := f.sessions[tok]; ok {
		// Session snapshot carries no password hash/TOTP secret.
		cp := *u
		cp.PasswordHash = ""
		cp.TOTPSecret = ""
		return &cp, nil
	}
	return nil, ErrNotFound
}

func (f *fakeStore) DeleteUserSessions(_ context.Context, userID int64) error {
	for tok, u := range f.sessions {
		if u.ID == userID {
			delete(f.sessions, tok)
		}
	}
	return nil
}

func (f *fakeStore) DeleteGuestUser(_ context.Context, username string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[username]
	if !ok || u.IsAdmin {
		return nil // idempotent; never delete an admin
	}
	delete(f.users, username)
	delete(f.byID, u.ID)
	for tok, su := range f.sessions {
		if su.ID == u.ID {
			delete(f.sessions, tok)
		}
	}
	return nil
}

func (f *fakeStore) UpdateUserTOTP(_ context.Context, userID int64, secret string, enabled bool) error {
	u, ok := f.byID[userID]
	if !ok {
		return ErrNotFound
	}
	u.TOTPSecret, u.TOTPEnabled = secret, enabled
	// Mirror the PG store: pending/disable resets the replay
	// counter, enabling keeps the claimed setup counter.
	if !enabled {
		delete(f.totpLast, userID)
	}
	return nil
}

func (f *fakeStore) ClaimTOTPCode(_ context.Context, userID, counter int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.byID[userID]; !ok {
		return false, ErrNotFound
	}
	if last, claimed := f.totpLast[userID]; claimed && counter <= last {
		return false, nil
	}
	f.totpLast[userID] = counter
	return true, nil
}

func (f *fakeStore) DeleteSession(_ context.Context, tok string) error {
	delete(f.sessions, tok)
	return nil
}

func (f *fakeStore) DeleteOtherSessions(_ context.Context, userID int64, keep string) error {
	for tok, u := range f.sessions {
		if u.ID == userID && tok != keep {
			delete(f.sessions, tok)
		}
	}
	return nil
}

func loginReq(user, pw string) *http.Request {
	req := httptest.NewRequest("POST", "/login",
		strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, user, pw)))
	req.RemoteAddr = "192.0.2.1:1234"
	return req
}

// Auth lockout (stage-3 B test补强): 10 failures lock the
// username+IP pair (429 + Retry-After, correct password included),
// a success before the cap clears the budget, and another
// username from the same IP is unaffected.
func TestLoginLockout(t *testing.T) {
	st := newFakeStore()
	hash, _ := HashPassword("correct-password")
	_, _ = st.CreateUserWithRole(context.Background(), "admin", hash, true)
	_, _ = st.CreateUserWithRole(context.Background(), "guest", hash, false)
	a := New(st, false, "tesea_session")

	for i := 0; i < 9; i++ {
		rec := httptest.NewRecorder()
		a.HandleLogin(rec, loginReq("admin", "wrong-password"))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i, rec.Code)
		}
	}
	// Success clears: next failures start from zero.
	rec := httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "correct-password"))
	if rec.Code != http.StatusOK {
		t.Fatalf("login after 9 failures: %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Set-Cookie"), "tesea_session=") {
		t.Fatalf("no session cookie: %q", rec.Header().Get("Set-Cookie"))
	}
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		a.HandleLogin(rec, loginReq("admin", "wrong-password"))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("post-clear failure %d: %d", i, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "correct-password"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked login: %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("locked login without Retry-After")
	}
	// Same IP, other username: not locked.
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("guest", "correct-password"))
	if rec.Code != http.StatusOK {
		t.Fatalf("guest login while admin locked: %d", rec.Code)
	}
	// Unknown user: generic 401 (no enumeration).
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("nobody", "whatever123"))
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "用户名或密码错误") {
		t.Fatalf("unknown user: %d %s", rec.Code, rec.Body)
	}
}

func TestSetupOnceAndRequireAdmin(t *testing.T) {
	st := newFakeStore()
	a := New(st, false, "teseo_session")
	setup := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/setup",
			strings.NewReader(`{"username":"admin","password":"password-123"}`))
		req.RemoteAddr = "192.0.2.1:1234"
		rec := httptest.NewRecorder()
		a.HandleSetup(rec, req)
		return rec
	}
	if rec := setup(); rec.Code != http.StatusOK {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body)
	}
	if rec := setup(); rec.Code != http.StatusConflict {
		t.Fatalf("second setup: %d, want 409", rec.Code)
	}

	// RequireAdmin: normal user 403, admin passes, anon 401.
	hash, _ := HashPassword("password-123")
	guest, _ := st.CreateUserWithRole(context.Background(), "guest", hash, false)
	adminTok, _ := st.CreateSession(context.Background(), 1, time.Hour, "")
	guestTok, _ := st.CreateSession(context.Background(), guest.ID, time.Hour, "")
	handler := a.RequireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	for tok, want := range map[string]int{"": 401, guestTok: 403, adminTok: 418} {
		req := httptest.NewRequest("GET", "/admin", nil)
		if tok != "" {
			req.AddCookie(&http.Cookie{Name: "teseo_session", Value: tok})
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("RequireAdmin tok=%q: %d want %d", tok, rec.Code, want)
		}
	}
}

func TestLoginLimiterSharedInstance(t *testing.T) {
	a := New(nil, false, "x_session")
	if a.LoginLimiter() == nil || a.LoginLimiter() != a.limiter {
		t.Fatal("LoginLimiter must return the service's own limiter")
	}
}

// Cookie Secure is adaptive (8320 B组): configured secure or an
// HTTPS request (TLS / X-Forwarded-Proto) sets Secure; plain
// HTTP LAN keeps it off so login does not break. Login and
// logout agree.
func TestCookieSecureAdaptive(t *testing.T) {
	st := newFakeStore()
	hash, _ := HashPassword("correct-password")
	_, _ = st.CreateUserWithRole(context.Background(), "admin", hash, true)
	cases := []struct {
		name       string
		configured bool
		https      bool
		xfp        string
		wantSecure bool
	}{
		{"plain http lan", false, false, "", false},
		{"xfp http", false, false, "http", false},
		{"xfp https", false, false, "https", true},
		{"xfp https chain", false, false, "https, http", true},
		{"direct tls", false, true, "", true},
		{"configured", true, false, "", true},
	}
	for _, c := range cases {
		a := New(st, c.configured, "tesea_session")
		mk := func(method, path string, body *strings.Reader) *http.Request {
			var req *http.Request
			if body != nil {
				req = httptest.NewRequest(method, path, body)
			} else {
				req = httptest.NewRequest(method, path, nil)
			}
			req.RemoteAddr = "192.0.2.1:1234"
			if c.https {
				req.TLS = &tls.ConnectionState{}
			}
			if c.xfp != "" {
				req.Header.Set("X-Forwarded-Proto", c.xfp)
			}
			return req
		}
		rec := httptest.NewRecorder()
		a.HandleLogin(rec, mk("POST", "/login",
			strings.NewReader(`{"username":"admin","password":"correct-password"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s login: %d %s", c.name, rec.Code, rec.Body)
		}
		if got := strings.Contains(rec.Header().Get("Set-Cookie"), "; Secure"); got != c.wantSecure {
			t.Errorf("%s login cookie Secure=%v want %v (%q)",
				c.name, got, c.wantSecure, rec.Header().Get("Set-Cookie"))
		}
		rec = httptest.NewRecorder()
		a.HandleLogout(rec, mk("POST", "/logout", nil))
		if got := strings.Contains(rec.Header().Get("Set-Cookie"), "; Secure"); got != c.wantSecure {
			t.Errorf("%s logout cookie Secure=%v want %v (%q)",
				c.name, got, c.wantSecure, rec.Header().Get("Set-Cookie"))
		}
	}
}

// /api/auth/me carries is_guest via the injected checker;
// without one it is false.
func TestHandleMeIsGuest(t *testing.T) {
	st := newFakeStore()
	a := New(st, false, "tesea_session")
	me := func(u *User) string {
		req := httptest.NewRequest("GET", "/api/auth/me", nil)
		req = req.WithContext(WithUser(req.Context(), u))
		rec := httptest.NewRecorder()
		a.HandleMe(rec, req)
		return rec.Body.String()
	}
	guest := &User{ID: 2, Username: "guest"}
	admin := &User{ID: 1, Username: "admin", IsAdmin: true}
	if body := me(guest); !strings.Contains(body, `"is_guest":false`) {
		t.Fatalf("no checker: %s", body)
	}
	a.SetGuestChecker(func(_ context.Context, u *User) bool {
		return u.Username == "guest" && !u.IsAdmin
	})
	if body := me(guest); !strings.Contains(body, `"is_guest":true`) {
		t.Fatalf("guest: %s", body)
	}
	if body := me(admin); !strings.Contains(body, `"is_guest":false`) {
		t.Fatalf("admin: %s", body)
	}
}

// Read-only API keys may only use safe methods; session users
// (no scope) and full keys are unrestricted.
func TestReadOnlyAPIKey(t *testing.T) {
	read := &User{APIKeyScope: "read"}
	for _, m := range []string{"GET", "HEAD", "OPTIONS"} {
		if ReadOnlyAPIKey(read, m) {
			t.Errorf("read key %s must pass", m)
		}
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if !ReadOnlyAPIKey(read, m) {
			t.Errorf("read key %s must be blocked", m)
		}
	}
	for _, u := range []*User{nil, {}, {APIKeyScope: "full"}} {
		if ReadOnlyAPIKey(u, "POST") {
			t.Errorf("user %+v must not be restricted", u)
		}
	}
}

// Login-success hook (G new-IP reminder): fires on setup and
// successful login only, never on failure.
func TestLoginHookFiresOnSuccessOnly(t *testing.T) {
	st := newFakeStore()
	a := New(st, false, "tesea_session")
	var surfaces []string
	a.SetLoginHook(func(_ *http.Request, u *User, surface string) {
		surfaces = append(surfaces, u.Username+"|"+surface)
	})
	rec := httptest.NewRecorder()
	a.HandleSetup(rec, loginReq("admin", "correct-password"))
	if rec.Code != http.StatusOK {
		t.Fatalf("setup: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "wrong-password"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "correct-password"))
	if rec.Code != http.StatusOK {
		t.Fatalf("login: %d", rec.Code)
	}
	if len(surfaces) != 2 || surfaces[0] != "admin|网页端" || surfaces[1] != "admin|网页端" {
		t.Fatalf("hook calls = %v, want setup+login only", surfaces)
	}
}
