package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/store"
)

// v30 account-security columns + guest/TOTP store methods
// against real PostgreSQL (skips without TESEA_TEST_DATABASE_URL).
func TestGuestAndTOTPStore(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	// E2: TOTP writes need the settings cipher attached.
	if _, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key")); err != nil {
		t.Fatal(err)
	}

	admin, err := st.CreateUserWithRole(ctx, "admin", "hash-admin", true)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := st.CreateUserWithRole(ctx, "guest", "hash-guest", false)
	if err != nil {
		t.Fatal(err)
	}

	// Fresh lookups carry the TOTP pair; defaults are off/empty.
	u, err := st.UserByName(ctx, "admin")
	if err != nil || u.TOTPEnabled || u.TOTPSecret != "" {
		t.Fatalf("default TOTP state: %+v, %v", u, err)
	}
	// Pending -> enabled -> cleared roundtrip.
	if err := st.UpdateUserTOTP(ctx, admin.ID, "JBSWY3DPEHPK3PXP", false); err != nil {
		t.Fatal(err)
	}
	if u, _ = st.UserByID(ctx, admin.ID); u.TOTPEnabled || u.TOTPSecret == "" {
		t.Fatalf("pending state: %+v", u)
	}
	if err := st.UpdateUserTOTP(ctx, admin.ID, "JBSWY3DPEHPK3PXP", true); err != nil {
		t.Fatal(err)
	}
	if u, _ = st.UserByID(ctx, admin.ID); !u.TOTPEnabled {
		t.Fatalf("enabled state: %+v", u)
	}
	// ListUsers exposes the flag but never the secret/hash.
	users, err := st.ListUsers(ctx)
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsers: %d, %v", len(users), err)
	}
	for _, lu := range users {
		if lu.TOTPSecret != "" || lu.PasswordHash != "" {
			t.Fatalf("ListUsers leaked credential material for %s", lu.Username)
		}
	}
	// Session snapshot: flag rides along, secret stripped.
	tok, err := st.CreateSession(ctx, admin.ID, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	su, err := st.SessionUser(ctx, tok)
	if err != nil || !su.TOTPEnabled || su.TOTPSecret != "" || su.PasswordHash != "" {
		t.Fatalf("session snapshot: %+v, %v", su, err)
	}
	if err := st.UpdateUserTOTP(ctx, admin.ID, "", false); err != nil {
		t.Fatal(err)
	}
	if u, _ = st.UserByID(ctx, admin.ID); u.TOTPEnabled || u.TOTPSecret != "" {
		t.Fatalf("cleared state: %+v", u)
	}
	if err := st.UpdateUserTOTP(ctx, 999999, "x", true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UpdateUserTOTP missing user: %v", err)
	}

	// DeleteGuestUser: removes the non-admin + its sessions,
	// never the admin, idempotent on a missing name.
	gtok, err := st.CreateSession(ctx, guest.ID, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, gtok); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteGuestUser(ctx, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserByName(ctx, "admin"); err != nil {
		t.Fatalf("admin deleted by DeleteGuestUser: %v", err)
	}
	if err := st.DeleteGuestUser(ctx, "guest"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserByName(ctx, "guest"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("guest after delete: %v", err)
	}
	if _, err := st.SessionUser(ctx, gtok); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("guest session after delete: %v", err)
	}
	if err := st.DeleteGuestUser(ctx, "guest"); err != nil {
		t.Fatalf("second DeleteGuestUser: %v", err)
	}
}

// E2 (2026-12-27): TOTP secret encrypted at rest (settings
// AES-GCM), plaintext rows migrated/compat-read, code replay
// claim is monotonic. Real PostgreSQL (skips without DSN).
func TestTOTPSecretEncryptionAndReplay(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	const secret = "JBSWY3DPEHPK3PXP"
	admin, err := st.CreateUserWithRole(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	rawStored := func() string {
		var v string
		if err := st.Pool().QueryRow(ctx,
			"SELECT totp_secret FROM users WHERE id=$1", admin.ID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// No cipher attached yet: writes fail closed, never plaintext.
	if err := st.UpdateUserTOTP(ctx, admin.ID, secret, false); !errors.Is(err, store.ErrTOTPCipherUnavailable) {
		t.Fatalf("write without cipher: %v", err)
	}
	if rawStored() != "" {
		t.Fatal("plaintext secret landed without cipher")
	}

	// Legacy plaintext row (pre-E2 / restored old dump):
	// compat read returns it usable and re-encrypts in place
	// once the cipher is attached.
	if _, err := st.Pool().Exec(ctx,
		"UPDATE users SET totp_secret=$2, totp_enabled=true WHERE id=$1",
		admin.ID, secret); err != nil {
		t.Fatal(err)
	}
	if u, err := st.UserByID(ctx, admin.ID); err != nil || u.TOTPSecret != secret {
		t.Fatalf("plaintext compat read: %+v, %v", u, err)
	}
	keyPath := filepath.Join(t.TempDir(), "secret.key")
	if _, err := store.NewSettings(st, "", keyPath); err != nil {
		t.Fatal(err)
	}
	if got := rawStored(); !strings.HasPrefix(got, "enc:v1:") || strings.Contains(got, secret) {
		t.Fatalf("stored secret not encrypted after migration: %q", got)
	}
	// Encrypted row reads back as the original plaintext.
	if u, err := st.UserByName(ctx, "admin"); err != nil || u.TOTPSecret != secret || !u.TOTPEnabled {
		t.Fatalf("encrypted read-back: %+v, %v", u, err)
	}

	// Fresh enrolment writes encrypted; enabling keeps the
	// claimed counter, pending/disable resets it.
	if err := st.UpdateUserTOTP(ctx, admin.ID, secret, false); err != nil {
		t.Fatal(err)
	}
	if got := rawStored(); !strings.HasPrefix(got, "enc:v1:") {
		t.Fatalf("pending secret stored plaintext: %q", got)
	}
	fresh, err := st.ClaimTOTPCode(ctx, admin.ID, 100)
	if err != nil || !fresh {
		t.Fatalf("first claim: %v, %v", fresh, err)
	}
	if err := st.UpdateUserTOTP(ctx, admin.ID, secret, true); err != nil {
		t.Fatal(err)
	}
	if fresh, err = st.ClaimTOTPCode(ctx, admin.ID, 100); err != nil || fresh {
		t.Fatalf("replay same counter after enable: %v, %v", fresh, err)
	}
	if fresh, err = st.ClaimTOTPCode(ctx, admin.ID, 99); err != nil || fresh {
		t.Fatalf("older counter after newer: %v, %v", fresh, err)
	}
	if fresh, err = st.ClaimTOTPCode(ctx, admin.ID, 101); err != nil || !fresh {
		t.Fatalf("next counter: %v, %v", fresh, err)
	}
	if _, err = st.ClaimTOTPCode(ctx, 999999, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim missing user: %v", err)
	}
	// Disable clears secret and resets the counter for the
	// next enrolment.
	if err := st.UpdateUserTOTP(ctx, admin.ID, "", false); err != nil {
		t.Fatal(err)
	}
	if rawStored() != "" {
		t.Fatal("secret not cleared on disable")
	}
	if fresh, err = st.ClaimTOTPCode(ctx, admin.ID, 50); err != nil || !fresh {
		t.Fatalf("claim after reset: %v, %v", fresh, err)
	}
}
