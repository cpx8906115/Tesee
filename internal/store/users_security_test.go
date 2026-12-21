package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/store"
)

// v30 account-security columns + guest/TOTP store methods
// against real PostgreSQL (skips without TESEA_TEST_DATABASE_URL).
func TestGuestAndTOTPStore(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()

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
