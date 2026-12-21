package mediaserver_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/auth"
)

// AuthenticateByName refuses password login for TOTP-enabled
// accounts (Emby clients cannot enter a code; silently skipping
// the second factor would void it), explains why, and does not
// burn the shared limiter budget for the correct password — a
// player auto-retrying must not lock the web login. Accounts
// without 2FA (the guest) still log in.
func TestEmbyAuthenticateTOTPRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.store.UpdateUserTOTP(ctx, f.userID, "JBSWY3DPEHPK3PXP", true); err != nil {
		t.Fatal(err)
	}
	post := func(user, pw string) (int, string) {
		resp, err := http.Post(f.admin.URL+"/Users/AuthenticateByName",
			"application/json",
			strings.NewReader(fmt.Sprintf(`{"Username":%q,"Pw":%q}`, user, pw)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	// Correct password + 2FA: refused with the reason, and
	// repeatable past the lockout budget (no failure counted).
	for i := 0; i < 12; i++ {
		code, body := post("admin", "correct horse")
		if code != 401 || !strings.Contains(body, "二次验证") ||
			!strings.Contains(body, "访客") {
			t.Fatalf("2FA emby login %d = %d %s", i, code, body)
		}
	}
	// Wrong password stays generic (no 2FA disclosure).
	if code, body := post("admin", "wrong"); code != 401 ||
		strings.Contains(body, "二次验证") {
		t.Fatalf("wrong password = %d %s", code, body)
	}
	// Guest (no 2FA) logs in fine — the intended player path.
	hash, _ := auth.HashPassword("guest-password")
	if _, err := f.store.CreateUserWithRole(ctx, "guest", hash, false); err != nil {
		t.Fatal(err)
	}
	if code, body := post("guest", "guest-password"); code != 200 ||
		!strings.Contains(body, "AccessToken") {
		t.Fatalf("guest emby login = %d %s", code, body)
	}
}
