package auth

// Account & security backend (Symedia 账号与安全 parity):
// the guest account and TOTP two-factor. The HTTP endpoints and
// UI live in the app layer (settingsapi/server); this file is
// the service surface they wire to. Settings keys guest_enabled
// / guest_username are owned by the endpoint layer — EnsureGuest
// receives their resolved values.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"
)

// Sentinel errors for the endpoint layer to map to HTTP status
// + a user-facing message. Messages are already user-facing
// Chinese; none of them ever contains a secret or password.
var (
	// ErrGuestNameConflict: the guest username belongs to an
	// administrator account; the guest must use another name.
	ErrGuestNameConflict = errors.New("访客用户名与管理员账号冲突，请换一个访客用户名")
	// ErrInvalidGuestUsername: empty/overlong/whitespace name.
	ErrInvalidGuestUsername = errors.New("访客用户名必填（最多 64 个字符，不能含空格）")
	// ErrGuestPasswordTooShort mirrors the admin password rule.
	ErrGuestPasswordTooShort = errors.New("访客密码至少 8 位")
	// ErrInvalidPassword: current-password check failed.
	ErrInvalidPassword = errors.New("当前密码不正确")
	// ErrTOTPInvalidCode: the supplied code does not verify.
	ErrTOTPInvalidCode = errors.New("二次验证码不正确")
	// ErrTOTPAlreadyEnabled: setup requested while enabled;
	// disable first (password + current code) to re-enrol.
	ErrTOTPAlreadyEnabled = errors.New("二次验证已开启，如需更换请先关闭")
	// ErrTOTPNotEnabled: disable/verify with nothing enrolled
	// (or no pending setup for verify).
	ErrTOTPNotEnabled = errors.New("二次验证未开启")
)

// DefaultGuestUsername applies when guest_username is unset.
const DefaultGuestUsername = "guest"

// EnsureGuest reconciles the guest account with the settings:
//
//   - enabled: create the non-admin account, or update its
//     password when the name already belongs to a non-admin
//     account. An unchanged password is a no-op (settings saves
//     re-submit the form; the guest must not be kicked on every
//     save), a changed password revokes the guest's sessions.
//     A name owned by an administrator is ErrGuestNameConflict
//     — the admin row is never modified or demoted.
//   - disabled: delete the non-admin account with this name
//     and, via cascade, its sessions/API keys. An admin row
//     with the same name is never deleted. Idempotent.
//
// Guest login itself is the ordinary HandleLogin; RequireAdmin
// already keeps the guest out of settings writes.
func (a *Service) EnsureGuest(ctx context.Context, username, password string, enabled bool) error {
	username = strings.TrimSpace(username)
	if username == "" {
		username = DefaultGuestUsername
	}
	if !validGuestUsername(username) {
		return ErrInvalidGuestUsername
	}
	if !enabled {
		return a.store.DeleteGuestUser(ctx, username)
	}
	if len(password) < 8 {
		return ErrGuestPasswordTooShort
	}
	existing, err := a.store.UserByName(ctx, username)
	switch {
	case err == nil:
		if existing.IsAdmin {
			return ErrGuestNameConflict
		}
		if bcrypt.CompareHashAndPassword([]byte(existing.PasswordHash), []byte(password)) == nil {
			return nil // unchanged: keep sessions, touch nothing
		}
		hash, err := HashPassword(password)
		if err != nil {
			return err
		}
		if err := a.store.UpdateUserCredentials(ctx, existing.ID, username, hash); err != nil {
			return err
		}
		// Password rotated: existing guest sessions die.
		return a.store.DeleteUserSessions(ctx, existing.ID)
	case errors.Is(err, ErrNotFound):
		hash, err := HashPassword(password)
		if err != nil {
			return err
		}
		_, err = a.store.CreateUserWithRole(ctx, username, hash, false)
		return err
	default:
		return err
	}
}

func validGuestUsername(name string) bool {
	if name == "" || len([]rune(name)) > 64 {
		return false
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// TOTPStatus reports whether two-factor is enabled (verified)
// for the user. A pending, unverified setup reads as disabled.
func (a *Service) TOTPStatus(ctx context.Context, userID int64) (bool, error) {
	u, err := a.store.UserByID(ctx, userID)
	if err != nil {
		return false, err
	}
	return u.TOTPEnabled, nil
}

// TOTPSetup starts enrolment: verifies the current password,
// generates a fresh secret and stores it PENDING
// (totp_enabled stays false, so login is unaffected until
// TOTPVerifySetup proves the authenticator works). Returns the
// secret and the otpauth:// URL for QR/manual entry — this is
// the one place the secret leaves the server, to the
// authenticated account owner behind RequireAdmin; it is never
// logged. Re-running setup replaces a pending secret; running
// it while enabled is ErrTOTPAlreadyEnabled (disable first, so
// enrolment can never silently downgrade a live second factor).
func (a *Service) TOTPSetup(ctx context.Context, userID int64, currentPassword string) (secret, otpauthURL string, err error) {
	u, err := a.verifyCurrentPassword(ctx, userID, currentPassword)
	if err != nil {
		return "", "", err
	}
	if u.TOTPEnabled {
		return "", "", ErrTOTPAlreadyEnabled
	}
	secret, err = generateTOTPSecret()
	if err != nil {
		return "", "", err
	}
	if err := a.store.UpdateUserTOTP(ctx, userID, secret, false); err != nil {
		return "", "", err
	}
	label := url.PathEscape("Tesea:" + u.Username)
	otpauthURL = fmt.Sprintf(
		"otpauth://totp/%s?secret=%s&issuer=Tesea&algorithm=SHA1&digits=6&period=30",
		label, secret)
	return secret, otpauthURL, nil
}

// TOTPVerifySetup completes enrolment: a valid code against
// the pending secret flips totp_enabled on. From the next login
// the code is required (HandleLogin; Emby password login is
// refused — see mediaserver).
func (a *Service) TOTPVerifySetup(ctx context.Context, userID int64, code string) error {
	u, err := a.store.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if u.TOTPEnabled {
		return ErrTOTPAlreadyEnabled
	}
	if u.TOTPSecret == "" {
		return ErrTOTPNotEnabled
	}
	counter, ok := verifyTOTPCounter(u.TOTPSecret, code, time.Now())
	if !ok {
		return ErrTOTPInvalidCode
	}
	// Claim before enabling so the setup code cannot be
	// replayed as the first login code; UpdateUserTOTP with
	// enabled=true keeps the claimed counter.
	fresh, err := a.store.ClaimTOTPCode(ctx, userID, counter)
	if err != nil {
		return err
	}
	if !fresh {
		return ErrTOTPInvalidCode
	}
	return a.store.UpdateUserTOTP(ctx, userID, u.TOTPSecret, true)
}

// TOTPDisable turns two-factor off (or cancels a pending
// setup): requires BOTH the current password and a currently
// valid code, then clears the secret. Existing sessions are
// left alone — the caller is mid-session in the settings page.
func (a *Service) TOTPDisable(ctx context.Context, userID int64, currentPassword, code string) error {
	u, err := a.verifyCurrentPassword(ctx, userID, currentPassword)
	if err != nil {
		return err
	}
	if u.TOTPSecret == "" {
		return ErrTOTPNotEnabled
	}
	counter, ok := verifyTOTPCounter(u.TOTPSecret, code, time.Now())
	if !ok {
		return ErrTOTPInvalidCode
	}
	// Single-use here too: a code that just logged in must
	// not also disable the second factor.
	fresh, err := a.store.ClaimTOTPCode(ctx, userID, counter)
	if err != nil {
		return err
	}
	if !fresh {
		return ErrTOTPInvalidCode
	}
	return a.store.UpdateUserTOTP(ctx, userID, "", false)
}

// verifyCurrentPassword re-fetches the user row (session
// snapshots carry no hash/secret) and checks the password.
func (a *Service) verifyCurrentPassword(ctx context.Context, userID int64, password string) (*User, error) {
	u, err := a.store.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		return nil, ErrInvalidPassword
	}
	return u, nil
}
