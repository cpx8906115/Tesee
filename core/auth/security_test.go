package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// RFC 6238 Appendix B SHA-1 vectors: secret is the ASCII string
// "12345678901234567890", codes are 8-digit there; production
// uses the low 6 digits of the same value.
func TestTOTPRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	vectors := []struct {
		unix  int64
		code8 string
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "14050471"},
		{1234567890, "89005924"},
		{2000000000, "69279037"},
		{20000000000, "65353130"},
	}
	for _, v := range vectors {
		counter := uint64(v.unix / totpPeriod)
		if got := hotp(secret, counter, 8); got != v.code8 {
			t.Errorf("t=%d 8-digit = %s, want %s", v.unix, got, v.code8)
		}
		if got := totpCodeAt(secret, time.Unix(v.unix, 0)); got != v.code8[2:] {
			t.Errorf("t=%d 6-digit = %s, want %s", v.unix, got, v.code8[2:])
		}
	}
	// Base32 form of the same secret verifies through the
	// string path used by login.
	const b32 = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if !verifyTOTP(b32, "287082", time.Unix(59, 0)) {
		t.Error("base32 secret did not verify RFC vector code")
	}
	if verifyTOTP(b32, "287083", time.Unix(59, 0)) {
		t.Error("wrong code verified")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", "28 708"} {
		if verifyTOTP(b32, bad, time.Unix(59, 0)) {
			t.Errorf("malformed code %q verified", bad)
		}
	}
	// Spaces as typed from some authenticators are tolerated.
	if !verifyTOTP(b32, "287 082", time.Unix(59, 0)) {
		t.Error("spaced code did not verify")
	}
}

// ±1 step window: previous/next 30s codes pass, ±2 steps fail.
func TestTOTPWindow(t *testing.T) {
	secret, err := generateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if len(secret) != 32 { // 20 bytes base32, no padding
		t.Fatalf("secret length %d, want 32", len(secret))
	}
	raw, err := decodeTOTPSecret(secret)
	if err != nil || len(raw) != totpSecretLn {
		t.Fatalf("decode generated secret: %d bytes, %v", len(raw), err)
	}
	now := time.Unix(30*100000+15, 0) // mid-step
	code := totpCodeAt(raw, now)
	for _, delta := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		if !verifyTOTP(secret, code, now.Add(delta)) {
			t.Errorf("code rejected at %+v", delta)
		}
	}
	for _, delta := range []time.Duration{-60 * time.Second, 60 * time.Second} {
		// Guard against a freak code collision across counters.
		if totpCodeAt(raw, now.Add(delta)) == code {
			continue
		}
		if verifyTOTP(secret, code, now.Add(delta)) {
			t.Errorf("code accepted at %+v, outside ±1 window", delta)
		}
	}
}

func loginReqTOTP(user, pw, code string) *http.Request {
	req := httptest.NewRequest("POST", "/login", strings.NewReader(
		fmt.Sprintf(`{"username":%q,"password":%q,"totp_code":%q}`, user, pw, code)))
	req.RemoteAddr = "192.0.2.1:1234"
	return req
}

// Full enrolment + login gate: setup is pending (login still
// password-only), verify flips it on, then missing code asks
// (401 totp_required, no failure counted), wrong code counts
// toward the limiter, right code logs in. Disable needs
// password + current code.
func TestTOTPEnrolAndLoginGate(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	a := New(st, false, "tesea_session")
	hash, _ := HashPassword("admin-password")
	admin, _ := st.CreateUserWithRole(ctx, "admin", hash, true)

	if on, err := a.TOTPStatus(ctx, admin.ID); err != nil || on {
		t.Fatalf("initial status = %v, %v", on, err)
	}
	// Setup requires the current password.
	if _, _, err := a.TOTPSetup(ctx, admin.ID, "wrong-password"); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("setup with wrong password: %v", err)
	}
	secret, otpauth, err := a.TOTPSetup(ctx, admin.ID, "admin-password")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(otpauth, "otpauth://totp/Tesea:admin?secret="+secret) ||
		!strings.Contains(otpauth, "issuer=Tesea") {
		t.Fatalf("otpauth URL: %s", otpauth)
	}
	// Pending: status off, password-only login still works.
	if on, _ := a.TOTPStatus(ctx, admin.ID); on {
		t.Fatal("pending setup reads as enabled")
	}
	rec := httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "admin-password"))
	if rec.Code != http.StatusOK {
		t.Fatalf("pending login: %d %s", rec.Code, rec.Body)
	}
	// Wrong verify code does not enable.
	raw, _ := decodeTOTPSecret(secret)
	good := totpCodeAt(raw, time.Now())
	bad := "000000"
	if bad == good {
		bad = "111111"
	}
	if err := a.TOTPVerifySetup(ctx, admin.ID, bad); !errors.Is(err, ErrTOTPInvalidCode) {
		t.Fatalf("verify with bad code: %v", err)
	}
	if on, _ := a.TOTPStatus(ctx, admin.ID); on {
		t.Fatal("bad verify enabled TOTP")
	}
	if err := a.TOTPVerifySetup(ctx, admin.ID, good); err != nil {
		t.Fatal(err)
	}
	if on, _ := a.TOTPStatus(ctx, admin.ID); !on {
		t.Fatal("verified setup not enabled")
	}
	// Re-setup while enabled is refused.
	if _, _, err := a.TOTPSetup(ctx, admin.ID, "admin-password"); !errors.Is(err, ErrTOTPAlreadyEnabled) {
		t.Fatalf("setup while enabled: %v", err)
	}

	// Missing code: 401 + totp_required, and NOT a limiter
	// failure (repeat well past the lockout budget).
	for i := 0; i < 12; i++ {
		rec = httptest.NewRecorder()
		a.HandleLogin(rec, loginReq("admin", "admin-password"))
		if rec.Code != http.StatusUnauthorized ||
			!strings.Contains(rec.Body.String(), `"totp_required":true`) ||
			!strings.Contains(rec.Body.String(), "需要二次验证码") {
			t.Fatalf("missing code %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	// Wrong code: 401 + totp_required.
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReqTOTP("admin", "admin-password", bad))
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), `"totp_required":true`) {
		t.Fatalf("wrong code: %d %s", rec.Code, rec.Body)
	}
	// Replay: the setup code was claimed by TOTPVerifySetup,
	// so presenting it again at login is refused (E2).
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReqTOTP("admin", "admin-password", good))
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "已使用") {
		t.Fatalf("replayed setup code: %d %s", rec.Code, rec.Body)
	}
	// The next step's code (inside the +1 window) is fresh:
	// session issued. Replaying it immediately is refused.
	nextCode := totpCodeAt(raw, time.Now().Add(30*time.Second))
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReqTOTP("admin", "admin-password", nextCode))
	if rec.Code != http.StatusOK ||
		!strings.Contains(rec.Header().Get("Set-Cookie"), "tesea_session=") {
		t.Fatalf("right code: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"totp_enabled":true`) {
		t.Fatalf("login response missing totp_enabled: %s", rec.Body)
	}
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReqTOTP("admin", "admin-password", nextCode))
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "已使用") {
		t.Fatalf("replayed login code: %d %s", rec.Code, rec.Body)
	}
	// Wrong password still generic (no totp_required leak).
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "wrong-password"))
	if rec.Code != http.StatusUnauthorized ||
		strings.Contains(rec.Body.String(), "totp_required") {
		t.Fatalf("wrong password: %d %s", rec.Code, rec.Body)
	}

	// Disable: password and code both required, and the code
	// must be fresh — the just-used login code is a replay.
	if err := a.TOTPDisable(ctx, admin.ID, "wrong-password", nextCode); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("disable wrong password: %v", err)
	}
	if err := a.TOTPDisable(ctx, admin.ID, "admin-password", bad); !errors.Is(err, ErrTOTPInvalidCode) {
		t.Fatalf("disable bad code: %v", err)
	}
	if err := a.TOTPDisable(ctx, admin.ID, "admin-password", nextCode); !errors.Is(err, ErrTOTPInvalidCode) {
		t.Fatalf("disable replayed login code: %v", err)
	}
	// Simulate the next period arriving (claimed counter now
	// behind the current code) and disable with a fresh code.
	st.totpLast[admin.ID] = time.Now().Unix()/totpPeriod - 1
	if err := a.TOTPDisable(ctx, admin.ID, "admin-password", totpCodeAt(raw, time.Now())); err != nil {
		t.Fatal(err)
	}
	if on, _ := a.TOTPStatus(ctx, admin.ID); on {
		t.Fatal("still enabled after disable")
	}
	if u, _ := st.UserByID(ctx, admin.ID); u.TOTPSecret != "" {
		t.Fatal("secret not cleared on disable")
	}
	// Password-only login works again; second disable errors.
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("admin", "admin-password"))
	if rec.Code != http.StatusOK {
		t.Fatalf("login after disable: %d", rec.Code)
	}
	if err := a.TOTPDisable(ctx, admin.ID, "admin-password", "123456"); !errors.Is(err, ErrTOTPNotEnabled) {
		t.Fatalf("double disable: %v", err)
	}
}

// Wrong TOTP codes burn the shared login-limiter budget:
// 10 wrong codes lock even the correct password+code.
func TestTOTPWrongCodeLockout(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	a := New(st, false, "tesea_session")
	hash, _ := HashPassword("admin-password")
	admin, _ := st.CreateUserWithRole(ctx, "admin", hash, true)
	secret, _, err := a.TOTPSetup(ctx, admin.ID, "admin-password")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := decodeTOTPSecret(secret)
	if err := a.TOTPVerifySetup(ctx, admin.ID, totpCodeAt(raw, time.Now())); err != nil {
		t.Fatal(err)
	}
	bad := "000000"
	if bad == totpCodeAt(raw, time.Now()) {
		bad = "111111"
	}
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		a.HandleLogin(rec, loginReqTOTP("admin", "admin-password", bad))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong code %d: %d", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	a.HandleLogin(rec, loginReqTOTP("admin", "admin-password", totpCodeAt(raw, time.Now())))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after 10 wrong codes: %d, want 429", rec.Code)
	}
}

// Guest lifecycle: create (non-admin, can log in), unchanged
// re-ensure keeps sessions, password rotation kicks sessions,
// admin-name conflict, disable deletes guest+sessions and is
// idempotent, disable never touches an admin of the same name.
func TestEnsureGuest(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	a := New(st, false, "tesea_session")
	hash, _ := HashPassword("admin-password")
	admin, _ := st.CreateUserWithRole(ctx, "admin", hash, true)
	_ = admin

	// Short password / bad name rejected before any write.
	if err := a.EnsureGuest(ctx, "guest", "short", true); !errors.Is(err, ErrGuestPasswordTooShort) {
		t.Fatalf("short guest password: %v", err)
	}
	if err := a.EnsureGuest(ctx, "two words", "guest-password", true); !errors.Is(err, ErrInvalidGuestUsername) {
		t.Fatalf("spaced guest name: %v", err)
	}
	// Name owned by the admin: clear conflict, admin untouched.
	if err := a.EnsureGuest(ctx, "admin", "guest-password", true); !errors.Is(err, ErrGuestNameConflict) {
		t.Fatalf("admin-name guest: %v", err)
	}
	if u, _ := st.UserByName(ctx, "admin"); !u.IsAdmin {
		t.Fatal("admin demoted by guest conflict")
	}

	// Create with default name (empty -> guest).
	if err := a.EnsureGuest(ctx, "", "guest-password", true); err != nil {
		t.Fatal(err)
	}
	g, err := st.UserByName(ctx, "guest")
	if err != nil || g.IsAdmin {
		t.Fatalf("guest row: %+v, %v", g, err)
	}
	// Guest logs in through the ordinary path as non-admin.
	rec := httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("guest", "guest-password"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"is_admin":false`) {
		t.Fatalf("guest login: %d %s", rec.Code, rec.Body)
	}
	if len(st.sessions) != 1 {
		t.Fatalf("guest sessions = %d, want 1", len(st.sessions))
	}
	// Re-ensure unchanged: no-op, session survives.
	if err := a.EnsureGuest(ctx, "guest", "guest-password", true); err != nil {
		t.Fatal(err)
	}
	if len(st.sessions) != 1 {
		t.Fatal("unchanged EnsureGuest kicked guest sessions")
	}
	// Rotate password: old dies, sessions kicked, new works.
	if err := a.EnsureGuest(ctx, "guest", "guest-password-2", true); err != nil {
		t.Fatal(err)
	}
	if len(st.sessions) != 0 {
		t.Fatal("password rotation kept guest sessions")
	}
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("guest", "guest-password"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old guest password: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	a.HandleLogin(rec, loginReq("guest", "guest-password-2"))
	if rec.Code != http.StatusOK {
		t.Fatalf("new guest password: %d", rec.Code)
	}

	// Disable: guest + sessions gone, login fails, idempotent.
	if err := a.EnsureGuest(ctx, "guest", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserByName(ctx, "guest"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("guest after disable: %v", err)
	}
	if len(st.sessions) != 0 {
		t.Fatal("guest sessions survived disable")
	}
	if err := a.EnsureGuest(ctx, "guest", "", false); err != nil {
		t.Fatalf("second disable: %v", err)
	}
	// Disable with the admin's name must not delete the admin.
	if err := a.EnsureGuest(ctx, "admin", "", false); err != nil {
		t.Fatal(err)
	}
	if u, err := st.UserByName(ctx, "admin"); err != nil || !u.IsAdmin {
		t.Fatalf("admin after guest-disable by same name: %+v, %v", u, err)
	}
}
