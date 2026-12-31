package auth

// RFC 6238 TOTP, stdlib only: HMAC-SHA1, 6 digits, 30s step,
// ±1 step acceptance window (clock skew between server and the
// authenticator app). Secrets are 20 random bytes, base32
// (RFC 4648, no padding) — the format every authenticator app
// accepts via otpauth:// URLs and manual entry.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"time"
)

const (
	totpDigits   = 6
	totpPeriod   = 30 // seconds
	totpSecretLn = 20 // bytes (160-bit, RFC 4226 recommendation)
)

var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// generateTOTPSecret returns a fresh base32 secret. The caller
// stores it as pending (enabled=false) until the user proves
// possession with a valid code (TOTPVerifySetup).
func generateTOTPSecret() (string, error) {
	raw := make([]byte, totpSecretLn)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return totpBase32.EncodeToString(raw), nil
}

// decodeTOTPSecret accepts the stored form plus the spellings
// users paste back (lowercase, spaces/hyphens, padding).
func decodeTOTPSecret(secret string) ([]byte, error) {
	s := strings.ToUpper(strings.TrimSpace(secret))
	s = strings.NewReplacer(" ", "", "-", "", "=", "").Replace(s)
	return totpBase32.DecodeString(s)
}

// hotp computes the RFC 4226 counter-based code (digits=6 in
// production; the parameter exists for the RFC 6238 Appendix B
// 8-digit test vectors).
func hotp(secret []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	// Dynamic truncation (RFC 4226 §5.3).
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 |
		uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])
	mod := uint32(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, code%mod)
}

// totpCodeAt is the 6-digit code for time t.
func totpCodeAt(secret []byte, t time.Time) string {
	return hotp(secret, uint64(t.Unix()/totpPeriod), totpDigits)
}

// verifyTOTP reports whether code is valid for the base32
// secret at time now, accepting the previous/next 30s step for
// clock skew. Comparison is constant-time; malformed codes and
// undecodable secrets simply fail.
func verifyTOTP(secretB32, code string, now time.Time) bool {
	_, ok := verifyTOTPCounter(secretB32, code, now)
	return ok
}

// verifyTOTPCounter is verifyTOTP plus the matched 30s counter.
// The counter is the replay key: a code is single-use, so the
// caller atomically claims the counter (Store.ClaimTOTPCode)
// and a second presentation of the same code — same counter —
// is refused even inside the ±1 step acceptance window.
func verifyTOTPCounter(secretB32, code string, now time.Time) (int64, bool) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(code) != totpDigits {
		return 0, false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	secret, err := decodeTOTPSecret(secretB32)
	if err != nil || len(secret) == 0 {
		return 0, false
	}
	counter := now.Unix() / totpPeriod
	for _, delta := range []int64{-1, 0, 1} {
		if counter+delta < 0 {
			continue
		}
		want := hotp(secret, uint64(counter+delta), totpDigits)
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return counter + delta, true
		}
	}
	return 0, false
}
