package mediaweb

// Music-surface credential checks (A组 2026-12-25): the
// Navidrome /auth/login and Subsonic /rest password paths share
// the web/Emby failed-login limiter, refuse TOTP accounts
// (music clients have no code field — same口径 as Emby), spend
// a dummy bcrypt on unknown users, and never persist the
// account password. Subsonic t/s token auth is verified
// against a per-user random music token (revocable, encrypted
// at rest, rotated when the password hash changes) instead of
// the old stored plaintext password (subsonic_pw_*), which is
// deleted at startup by CleanupLegacySubsonicPasswords.
import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cpx8906115/Tesee/core/loginlimit"
	"github.com/cpx8906115/Tesee/internal/store"
)

// dummyBcryptHash: same constant as web/Emby login, spent on
// unknown usernames so timing does not enumerate accounts.
const dummyBcryptHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"

var (
	musicFallbackLimiterOnce sync.Once
	musicFallbackLimiter     *loginlimit.Limiter
)

// musicLimiter returns the shared failed-login limiter: the
// instance wired by main (same budget as web + Emby), else the
// media service's, else a package fallback for tests.
func (d Deps) musicLimiter() *loginlimit.Limiter {
	if d.LoginLimiter != nil {
		return d.LoginLimiter
	}
	if d.Media != nil && d.Media.LoginLimiter != nil {
		return d.Media.LoginLimiter
	}
	musicFallbackLimiterOnce.Do(func() {
		musicFallbackLimiter = loginlimit.New()
	})
	return musicFallbackLimiter
}

type musicAuthResult int

const (
	musicAuthOK musicAuthResult = iota
	musicAuthBad
	musicAuthLocked
	musicAuthTOTP
)

// verifyMusicPassword checks username+password for the music
// surfaces with limiter accounting. The music token is also
// accepted in place of the password (clients configured with
// the token keep working); it is only ever issued after a
// password login that passed the TOTP gate, and TOTP accounts
// are refused on every music path, token included.
func (d Deps) verifyMusicPassword(r *http.Request, username, pw string) (*store.User, musicAuthResult, time.Duration) {
	username = strings.TrimSpace(username)
	if username == "" || pw == "" || d.Store == nil {
		return nil, musicAuthBad, 0
	}
	limiter := d.musicLimiter()
	key := loginlimit.Key(username, r)
	if locked, retryAfter := limiter.Locked(key); locked {
		return nil, musicAuthLocked, retryAfter
	}
	u, err := d.Store.UserByName(r.Context(), username)
	if err != nil {
		_ = bcrypt.CompareHashAndPassword([]byte(dummyBcryptHash), []byte(pw))
		limiter.RecordFailure(key)
		return nil, musicAuthBad, 0
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(pw)) != nil {
		// Token-as-password: 256-bit random, constant-time.
		if tok := d.musicTokenValue(r.Context(), u); tok == "" ||
			subtle.ConstantTimeCompare([]byte(pw), []byte(tok)) != 1 {
			limiter.RecordFailure(key)
			return nil, musicAuthBad, 0
		}
	}
	if u.TOTPEnabled {
		// Correct credential, but no second factor possible
		// here. Not a limiter failure (same口径 as Emby).
		return u, musicAuthTOTP, 0
	}
	limiter.Clear(key)
	return u, musicAuthOK, 0
}

// getOrCreateSecret returns the stored secret for key,
// atomically creating it with candidate when absent
// (INSERT ... ON CONFLICT DO NOTHING, then read back) so
// concurrent first logins converge on one value instead of
// last-writer-wins. No hardcoded fallback: errors propagate.
func (d Deps) getOrCreateSecret(ctx context.Context, key, candidate string) (string, error) {
	if d.Settings == nil {
		return "", errNoSettings
	}
	if v, err := d.Settings.Get(ctx, key, ""); err == nil && v != "" {
		return v, nil
	}
	pool := d.Settings.Pool()
	if pool == nil {
		if err := d.Settings.SetSecret(ctx, key, candidate); err != nil {
			return "", err
		}
		return d.Settings.Get(ctx, key, "")
	}
	enc, err := d.Settings.EncryptValue(candidate)
	if err != nil {
		return "", err
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO settings(key, value, secret, updated_at)
		 VALUES($1, $2, true, now()) ON CONFLICT(key) DO NOTHING`,
		key, enc); err != nil {
		return "", err
	}
	d.Settings.Invalidate(key)
	v, err := d.Settings.Get(ctx, key, "")
	if err != nil {
		return "", err
	}
	if v == "" {
		return "", errNoSettings
	}
	return v, nil
}

var errNoSettings = &musicAuthError{"settings store unavailable"}

type musicAuthError struct{ s string }

func (e *musicAuthError) Error() string { return e.s }

// musicTokenKey / value format: "v1.<64-hex token>.<pwfp>"
// where pwfp fingerprints the password hash at issue time; a
// password change rotates the token on next login.
func musicTokenKey(userID int64) string {
	return "music_token_" + strconv.FormatInt(userID, 10)
}

func passwordFingerprint(hash string) string {
	sum := sha256.Sum256([]byte(hash))
	return hex.EncodeToString(sum[:8])
}

// musicToken returns the user's stable music token, creating
// it on first password login and rotating it after a password
// change. Stored encrypted (SetSecret); the plaintext account
// password is never stored.
func (d Deps) musicToken(ctx context.Context, u *store.User) (string, error) {
	if tok := d.musicTokenValue(ctx, u); tok != "" {
		return tok, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	candidate := "v1." + hex.EncodeToString(b) + "." + passwordFingerprint(u.PasswordHash)
	v, err := d.getOrCreateSecret(ctx, musicTokenKey(u.ID), candidate)
	if err != nil {
		return "", err
	}
	if tok, ok := parseMusicToken(v, u); ok {
		return tok, nil
	}
	// Stored token predates a password change: rotate.
	if err := d.Settings.SetSecret(ctx, musicTokenKey(u.ID), candidate); err != nil {
		return "", err
	}
	return parseMusicTokenMust(candidate), nil
}

// musicTokenValue returns the current token without creating
// one ("" when none issued or the password changed since).
func (d Deps) musicTokenValue(ctx context.Context, u *store.User) string {
	if d.Settings == nil || u == nil {
		return ""
	}
	v, err := d.Settings.Get(ctx, musicTokenKey(u.ID), "")
	if err != nil || v == "" {
		return ""
	}
	tok, ok := parseMusicToken(v, u)
	if !ok {
		return ""
	}
	return tok
}

func parseMusicToken(v string, u *store.User) (string, bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 3 || parts[0] != "v1" || len(parts[1]) != 64 {
		return "", false
	}
	if parts[2] != passwordFingerprint(u.PasswordHash) {
		return "", false
	}
	return parts[1], true
}

func parseMusicTokenMust(v string) string {
	parts := strings.Split(v, ".")
	if len(parts) == 3 {
		return parts[1]
	}
	return ""
}

// verifyMusicTokenTS checks a Subsonic t/s pair against the
// music token: t == md5(token + s). Failures are not recorded
// in the shared login limiter: the token is 256-bit random
// (not guessable), and a client retrying a stale token after
// rotation must not lock the account out of web login.
func (d Deps) verifyMusicTokenTS(ctx context.Context, u *store.User, t, s string) bool {
	if u == nil || u.TOTPEnabled {
		return false
	}
	tok := d.musicTokenValue(ctx, u)
	if tok == "" {
		return false
	}
	sum := md5.Sum([]byte(tok + s))
	want := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(t)), []byte(want)) == 1
}

// CleanupLegacySubsonicPasswords deletes the pre-tokenization
// stored account passwords (subsonic_pw_<uid>, AES-GCM
// encrypted but reversible). Called once at startup; returns
// how many rows were removed. Clients must log in once more
// to receive a token-based subsonicToken.
func CleanupLegacySubsonicPasswords(ctx context.Context, settings *store.Settings) (int64, error) {
	if settings == nil || settings.Pool() == nil {
		return 0, nil
	}
	tag, err := settings.Pool().Exec(ctx,
		`DELETE FROM settings WHERE key LIKE 'subsonic\_pw\_%'`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
