package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Guest identification口径 shared by :8220/:8320 (A5/A6):
// guest_enabled on + non-admin + username equals
// guest_username (default "guest").
func TestIsGuestAccount(t *testing.T) {
	cases := []struct {
		user              *store.User
		enabled, guestNam string
		want              bool
	}{
		{&store.User{Username: "guest"}, "1", "guest", true},
		{&store.User{Username: "guest"}, "1", "", true}, // default name
		{&store.User{Username: "visitor"}, "true", "visitor", true},
		{&store.User{Username: "guest"}, "0", "guest", false},
		{&store.User{Username: "guest"}, "", "guest", false},
		{&store.User{Username: "someone"}, "1", "guest", false},
		{&store.User{Username: "guest", IsAdmin: true}, "1", "guest", false},
		{nil, "1", "guest", false},
	}
	for _, c := range cases {
		if got := auth.IsGuestAccount(c.user, c.enabled, c.guestNam); got != c.want {
			t.Errorf("IsGuestAccount(%+v,%q,%q)=%v want %v",
				c.user, c.enabled, c.guestNam, got, c.want)
		}
	}
}

// A nil service must yield a nil disabler so settingsapi
// fails closed instead of flipping guest_enabled alone.
func TestGuestDisablerNilService(t *testing.T) {
	if auth.GuestDisabler(nil) != nil {
		t.Fatal("GuestDisabler(nil) must be nil")
	}
}

type fakeGuestSettings struct {
	vals map[string]string
	err  error
}

func (f fakeGuestSettings) GetMany(_ context.Context, _ []string) (map[string]string, error) {
	return f.vals, f.err
}

// GuestReadOnly （真只读）: guest 403 with the exact message on
// any method, ordinary user and admin pass, settings failure
// (or nil settings) fails closed 500 for non-admins, admin
// passes even then.
func TestGuestReadOnly(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	guest := &store.User{ID: 2, Username: "guest"}
	user := &store.User{ID: 3, Username: "someone"}
	admin := &store.User{ID: 1, Username: "guest", IsAdmin: true}
	on := fakeGuestSettings{vals: map[string]string{
		"guest_enabled": "1", "guest_username": "guest"}}
	off := fakeGuestSettings{vals: map[string]string{
		"guest_enabled": "0", "guest_username": "guest"}}
	broken := fakeGuestSettings{err: errors.New("db down")}

	run := func(settings auth.SettingsGetter, u *store.User, method string) (int, string) {
		req := httptest.NewRequest(method, "/write", nil)
		if u != nil {
			req = req.WithContext(auth.WithUser(req.Context(), u))
		}
		rec := httptest.NewRecorder()
		auth.GuestReadOnly(settings, next).ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	for _, method := range []string{"POST", "PUT", "DELETE", "GET"} {
		code, body := run(on, guest, method)
		if code != http.StatusForbidden ||
			!strings.Contains(body, "访客账号为只读，不能修改") {
			t.Errorf("guest %s: %d %s, want 403 只读", method, code, body)
		}
	}
	if code, _ := run(on, user, "POST"); code != http.StatusTeapot {
		t.Errorf("ordinary user: %d, want pass", code)
	}
	if code, _ := run(off, guest, "POST"); code != http.StatusTeapot {
		t.Errorf("guest disabled: %d, want pass", code)
	}
	if code, _ := run(on, admin, "POST"); code != http.StatusTeapot {
		t.Errorf("admin: %d, want pass", code)
	}
	if code, _ := run(broken, guest, "POST"); code != http.StatusInternalServerError {
		t.Errorf("settings error guest: %d, want 500 fail-closed", code)
	}
	if code, _ := run(broken, user, "POST"); code != http.StatusInternalServerError {
		t.Errorf("settings error user: %d, want 500 fail-closed", code)
	}
	if code, _ := run(nil, guest, "POST"); code != http.StatusInternalServerError {
		t.Errorf("nil settings guest: %d, want 500 fail-closed", code)
	}
	if code, _ := run(broken, admin, "POST"); code != http.StatusTeapot {
		t.Errorf("settings error admin: %d, want pass", code)
	}
	if code, _ := run(on, nil, "POST"); code != http.StatusTeapot {
		t.Errorf("no user (RequireAuth upstream): %d, want pass", code)
	}
}

// GuestChecker feeds is_guest; a settings failure is false,
// never an error path.
func TestGuestChecker(t *testing.T) {
	on := fakeGuestSettings{vals: map[string]string{
		"guest_enabled": "1", "guest_username": "guest"}}
	check := auth.GuestChecker(on)
	ctx := context.Background()
	if !check(ctx, &store.User{Username: "guest"}) {
		t.Error("guest must check true")
	}
	if check(ctx, &store.User{Username: "guest", IsAdmin: true}) {
		t.Error("admin must check false")
	}
	if check(ctx, nil) {
		t.Error("nil must check false")
	}
	broken := auth.GuestChecker(fakeGuestSettings{err: errors.New("db down")})
	if broken(ctx, &store.User{Username: "guest"}) {
		t.Error("settings failure must check false")
	}
	if auth.GuestChecker(nil)(ctx, &store.User{Username: "guest"}) {
		t.Error("nil settings must check false")
	}
}
