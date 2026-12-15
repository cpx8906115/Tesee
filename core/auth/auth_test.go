package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory Store for auth logic tests. The real
// PG store is covered by each app's store tests (sessions, SSO
// claim) under test-pg.
type fakeStore struct {
	mu       sync.Mutex
	users    map[string]*User
	byID     map[int64]*User
	sessions map[string]*User
	claimed  map[string]bool
	nextID   int64
}

func newFakeStore() *fakeStore {
	return &fakeStore{users: map[string]*User{}, byID: map[int64]*User{},
		sessions: map[string]*User{}, claimed: map[string]bool{}, nextID: 1}
}

func (f *fakeStore) CountUsers(context.Context) (int, error) { return len(f.users), nil }

func (f *fakeStore) CreateUser(ctx context.Context, u, h string) (*User, error) {
	return f.CreateUserWithRole(ctx, u, h, true)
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
		// Session snapshot carries no password hash.
		cp := *u
		cp.PasswordHash = ""
		return &cp, nil
	}
	return nil, ErrNotFound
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

func (f *fakeStore) ClaimSSOToken(_ context.Context, jti string, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimed[jti] {
		return false, nil
	}
	f.claimed[jti] = true
	return true, nil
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
		!strings.Contains(rec.Body.String(), "invalid username or password") {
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

const ssoTestSecret = "test-secret-test-secret-test-secret-0123456789"

func ssoPair() (issuer, verifier *Service, st *fakeStore) {
	st = newFakeStore()
	issuer = New(st, false, "teseo_session").WithSSO(ssoTestSecret, "teseo", "tesea", "/?sso=failed")
	verifier = New(st, false, "tesea_session").WithSSO(ssoTestSecret, "tesea", "teseo", "/login?sso=failed")
	return issuer, verifier, st
}

func consume(a *Service, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/sso?token="+token, nil)
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	a.HandleSSOConsume(rec, req)
	return rec
}

func TestSSOJumpAndReplay(t *testing.T) {
	issuer, verifier, st := ssoPair()
	token, err := issuer.issueSSOToken(&User{Username: "admin", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := consume(verifier, token)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("consume: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(rec.Header().Get("Set-Cookie"), "tesea_session=") {
		t.Fatalf("no session cookie: %q", rec.Header().Get("Set-Cookie"))
	}
	u, err := st.UserByName(context.Background(), "admin")
	if err != nil || !u.IsAdmin {
		t.Fatalf("mapped user: %+v err=%v", u, err)
	}
	rec = consume(verifier, token)
	if loc := rec.Header().Get("Location"); loc != "/login?sso=failed" {
		t.Fatalf("replay location = %q, want login", loc)
	}
	if strings.Contains(rec.Header().Get("Set-Cookie"), "tesea_session=") {
		t.Fatalf("replay set a session cookie: %q", rec.Header().Get("Set-Cookie"))
	}
}

func TestSSOExistingUserKeepsRole(t *testing.T) {
	issuer, verifier, st := ssoPair()
	hash, _ := HashPassword("password-123")
	if _, err := st.CreateUserWithRole(context.Background(), "guest", hash, false); err != nil {
		t.Fatal(err)
	}
	token, err := issuer.issueSSOToken(&User{Username: "guest", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	if rec := consume(verifier, token); rec.Header().Get("Location") != "/" {
		t.Fatalf("consume failed: %d", rec.Code)
	}
	u, err := st.UserByName(context.Background(), "guest")
	if err != nil || u.IsAdmin {
		t.Fatalf("role escalated: %+v err=%v", u, err)
	}
}

func TestSSORejectsBadTokens(t *testing.T) {
	issuer, verifier, _ := ssoPair()
	good, err := issuer.issueSSOToken(&User{Username: "admin", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(good, ".")
	tampered := "v1." + parts[1][:len(parts[1])-2] + "AA." + parts[2]
	if _, err := verifier.verifySSOToken(tampered); err == nil {
		t.Error("tampered token verified")
	}
	if _, err := issuer.verifySSOToken(good); err == nil {
		t.Error("wrong-audience token verified")
	}
	other := New(nil, false, "x_session").WithSSO(strings.Repeat("x", 40), "tesea", "teseo", "/")
	if _, err := other.verifySSOToken(good); err == nil {
		t.Error("wrong-secret token verified")
	}
	expired := signClaims(t, issuer, ssoClaims{
		Iss: "teseo", Aud: "tesea", Sub: "admin", Admin: true,
		Iat: time.Now().Add(-2 * time.Minute).Unix(),
		Exp: time.Now().Add(-time.Minute).Unix(), Jti: "expired-jti",
	})
	if _, err := verifier.verifySSOToken(expired); err == nil {
		t.Error("expired token verified")
	}
	for _, tok := range []string{"", "v1", "v2.a.b", "v1..", "not-a-token"} {
		if _, err := verifier.verifySSOToken(tok); err == nil {
			t.Errorf("garbage token %q verified", tok)
		}
	}
	off := New(nil, false, "x_session").WithSSO("short", "teseo", "tesea", "/")
	if _, err := off.issueSSOToken(&User{Username: "x"}); err == nil {
		t.Error("disabled SSO issued a token")
	}
	if _, err := off.verifySSOToken(good); err == nil {
		t.Error("disabled SSO verified a token")
	}
}

func signClaims(t *testing.T, a *Service, c ssoClaims) string {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return "v1." + body + "." + base64.RawURLEncoding.EncodeToString(a.ssoSign([]byte(body)))
}
