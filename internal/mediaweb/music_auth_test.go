package mediaweb

// A组 regression: music password paths share the login
// limiter, refuse TOTP accounts, and t/s verifies against a
// random music token (never a stored account password).
import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/cpx8906115/Tesee/core/loginlimit"
	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func musicAuthDeps(t *testing.T) Deps {
	t.Helper()
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	return Deps{Store: st, Settings: settings, LoginLimiter: loginlimit.New()}
}

func makeMusicUser(t *testing.T, d Deps, name, pw string) *store.User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	u, err := d.Store.CreateUser(context.Background(), name, string(hash))
	if err != nil {
		t.Fatal(err)
	}
	u.PasswordHash = string(hash)
	return u
}

func TestMusicPasswordLimiterAndTOTP(t *testing.T) {
	d := musicAuthDeps(t)
	ctx := context.Background()
	makeMusicUser(t, d, "alice", "correct-horse")
	req := httptest.NewRequest("POST", "/auth/login", nil)
	req.RemoteAddr = "192.0.2.1:1234"

	// Unknown user: bad (dummy-hash path), counts toward lock.
	if _, res, _ := d.verifyMusicPassword(req, "nobody", "x"); res != musicAuthBad {
		t.Fatalf("unknown user res=%v", res)
	}
	// 10 wrong passwords lock the pair; even the correct
	// password is then refused until the window passes.
	for i := 0; i < loginlimit.MaxFails; i++ {
		if _, res, _ := d.verifyMusicPassword(req, "alice", "wrong"); res != musicAuthBad {
			t.Fatalf("wrong %d res=%v", i, res)
		}
	}
	if _, res, retry := d.verifyMusicPassword(req, "alice", "correct-horse"); res != musicAuthLocked || retry <= 0 {
		t.Fatalf("locked res=%v retry=%v", res, retry)
	}
	// A different source IP is a different budget.
	req2 := httptest.NewRequest("POST", "/auth/login", nil)
	req2.RemoteAddr = "192.0.2.2:1234"
	u, res, _ := d.verifyMusicPassword(req2, "alice", "correct-horse")
	if res != musicAuthOK || u == nil {
		t.Fatalf("ok res=%v", res)
	}
	// TOTP account: correct password still refused, not counted.
	if _, err := d.Store.Pool().Exec(ctx,
		`UPDATE users SET totp_enabled=true WHERE username='alice'`); err != nil {
		t.Fatal(err)
	}
	if _, res, _ := d.verifyMusicPassword(req2, "alice", "correct-horse"); res != musicAuthTOTP {
		t.Fatalf("totp res=%v", res)
	}
}

func TestMusicTokenLifecycle(t *testing.T) {
	d := musicAuthDeps(t)
	ctx := context.Background()
	u := makeMusicUser(t, d, "bob", "pw-bob-123")

	tok, err := d.musicToken(ctx, u)
	if err != nil || len(tok) != 64 {
		t.Fatalf("token=%q err=%v", tok, err)
	}
	// Stable across logins.
	tok2, err := d.musicToken(ctx, u)
	if err != nil || tok2 != tok {
		t.Fatalf("token not stable: %q vs %q err=%v", tok, tok2, err)
	}
	// t/s = md5(token+salt) verifies; md5(password+salt) does not.
	salt := "abc123"
	sum := md5.Sum([]byte(tok + salt))
	if !d.verifyMusicTokenTS(ctx, u, hex.EncodeToString(sum[:]), salt) {
		t.Fatal("t/s with music token should verify")
	}
	pwSum := md5.Sum([]byte("pw-bob-123" + salt))
	if d.verifyMusicTokenTS(ctx, u, hex.EncodeToString(pwSum[:]), salt) {
		t.Fatal("t/s with account password must not verify")
	}
	// No plaintext-password secret is stored anywhere.
	var n int
	if err := d.Store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM settings WHERE key LIKE 'subsonic\_pw\_%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("subsonic_pw rows=%d err=%v", n, err)
	}
	// Password change rotates the token on next issue.
	hash, _ := bcrypt.GenerateFromPassword([]byte("new-pw"), bcrypt.MinCost)
	u2 := *u
	u2.PasswordHash = string(hash)
	if got := d.musicTokenValue(ctx, &u2); got != "" {
		t.Fatalf("stale token should not resolve after pw change, got %q", got)
	}
	tok3, err := d.musicToken(ctx, &u2)
	if err != nil || tok3 == tok {
		t.Fatalf("rotated token=%q err=%v", tok3, err)
	}
	// Legacy cleanup removes subsonic_pw_* only.
	if err := d.Settings.SetSecret(ctx, "subsonic_pw_99", "legacy"); err != nil {
		t.Fatal(err)
	}
	removed, err := CleanupLegacySubsonicPasswords(ctx, d.Settings)
	if err != nil || removed != 1 {
		t.Fatalf("cleanup removed=%d err=%v", removed, err)
	}
	if v, _ := d.Settings.Get(ctx, musicTokenKey(u.ID), ""); v == "" {
		t.Fatal("cleanup must not remove music tokens")
	}
}

func TestNavidromeKeyAtomicCreate(t *testing.T) {
	d := musicAuthDeps(t)
	req := httptest.NewRequest("POST", "/auth/login", nil)
	k1, err := d.navidromeKey(req)
	if err != nil || len(k1) != 64 {
		t.Fatalf("key len=%d err=%v", len(k1), err)
	}
	k2, err := d.navidromeKey(req)
	if err != nil || string(k1) != string(k2) {
		t.Fatalf("key not stable err=%v", err)
	}
	// No settings store: error, never a hardcoded fallback.
	if _, err := (Deps{}).navidromeKey(req); err == nil {
		t.Fatal("missing settings must error, not fall back")
	}
}
