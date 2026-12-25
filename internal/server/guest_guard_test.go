package server_test

// A5/A6 on :8220: the guest guard and guest-pair
// reconciliation used to exist only on :8320 (mediaweb), so
// the guest could change its own credentials here and a
// generic guest_enabled=0 stranded the account able to log
// in. Both surfaces now share auth.ChangeCredentialsHandler
// and settingsapi.PutHandler with the injected disabler.
// DB-backed (test-pg).

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
)

func TestGuestGuardsAdminPort(t *testing.T) {
	srv, st, settings := newTestServer(t)
	ctx := context.Background()

	hash, err := auth.HashPassword("password-123")
	if err != nil {
		t.Fatal(err)
	}
	mkToken := func(name string, admin bool) string {
		t.Helper()
		u, err := st.CreateUserWithRole(ctx, name, hash, admin)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	adminTok := mkToken("admin", true)
	userTok := mkToken("someone", false)
	guestTok := mkToken("guest", false)
	if err := settings.Set(ctx, "guest_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "guest_username", "guest"); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, token, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path,
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Tesea-Request", "1")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: token})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}

	// Guest self-service credential change: 403 (was allowed
	// on :8220 before the guard was shared).
	if code := do("POST", "/api/auth/credentials", guestTok,
		`{"current_password":"password-123","new_password":"new-password-1","confirm_password":"new-password-1"}`); code != 403 {
		t.Fatalf("guest credentials = %d, want 403", code)
	}
	// Ordinary account passes the guard (wrong current
	// password is the shared handler's 401, not 403).
	if code := do("POST", "/api/auth/credentials", userTok,
		`{"current_password":"wrong-password","new_password":"new-password-1","confirm_password":"new-password-1"}`); code != 401 {
		t.Fatalf("user credentials = %d, want 401 from shared handler", code)
	}

	// Generic enable / rename-while-enabled are refused.
	if code := do("PUT", "/api/settings/guest_enabled", adminTok,
		`{"value":"1"}`); code != 400 {
		t.Fatalf("generic guest enable = %d, want 400", code)
	}
	if code := do("PUT", "/api/settings/guest_username", adminTok,
		`{"value":"visitor"}`); code != 400 {
		t.Fatalf("generic guest rename = %d, want 400", code)
	}

	// Generic disable reconciles: account deleted, flag off,
	// guest session dead.
	if code := do("PUT", "/api/settings/guest_enabled", adminTok,
		`{"value":"0"}`); code != 200 {
		t.Fatalf("generic guest disable = %d, want 200", code)
	}
	if _, err := st.UserByName(ctx, "guest"); err == nil {
		t.Fatal("guest account still exists after generic disable on :8220")
	}
	if v, _ := settings.Get(ctx, "guest_enabled", ""); v != "0" {
		t.Fatalf("guest_enabled = %q, want 0", v)
	}
	if code := do("GET", "/api/auth/me", guestTok, ""); code != 401 {
		t.Fatalf("guest session after disable = %d, want 401", code)
	}
}
