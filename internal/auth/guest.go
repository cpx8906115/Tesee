package auth

import (
	"context"
	"net/http"
	"strings"

	core "github.com/cpx8906115/Tesee/core/auth"
	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/settingsapi"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Guest account guard (A5/A6), shared by :8220 and :8320: the
// guest account has no flag column — it is the non-admin
// account named by the guest_username setting (default
// "guest") while guest_enabled is on, reconciled by the
// dedicated POST /api/auth/guest endpoint (EnsureGuest). The
// guest renaming itself or rotating its password through the
// self-service credentials endpoint would desync the settings
// page from the account, so both ports mount
// ChangeCredentialsHandler instead of the bare
// HandleChangeCredentials. The generic-settings half of the
// reconciliation lives in settingsapi (guest.go), fed by
// GuestDisabler below.

// IsGuestAccount reports whether u is the managed guest
// account under the given guest_enabled/guest_username values.
func IsGuestAccount(u *store.User, enabledValue, guestUsername string) bool {
	if u == nil || u.IsAdmin || !boolx.Parse(enabledValue, false) {
		return false
	}
	name := strings.TrimSpace(guestUsername)
	if name == "" {
		name = core.DefaultGuestUsername
	}
	return u.Username == name
}

// ChangeCredentialsHandler is POST /api/auth/credentials with
// the guest guard: the guest account may not rename itself or
// rotate its password (403); admins and ordinary accounts go
// through the shared handler unchanged. Mount behind
// RequireAuth on both ports.
func ChangeCredentialsHandler(settings *store.Settings, svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u := UserFromContext(r.Context()); u != nil && !u.IsAdmin && settings != nil {
			vals, err := settings.GetMany(r.Context(),
				[]string{"guest_enabled", "guest_username"})
			if err != nil {
				// Fail closed: without the guest settings we
				// cannot tell whether this is the guest account.
				httpx.WriteJSON(w, http.StatusInternalServerError,
					map[string]string{"error": "internal"})
				return
			}
			if IsGuestAccount(u, vals["guest_enabled"], vals["guest_username"]) {
				httpx.WriteJSON(w, http.StatusForbidden, map[string]string{
					"error": "访客账号不能自助修改用户名或密码，请联系管理员在访客设置中修改"})
				return
			}
		}
		svc.HandleChangeCredentials(w, r)
	}
}

// GuestDisabler adapts EnsureGuest to the callback
// settingsapi.PutHandler injects for generic guest_enabled
// writes: disabling through the generic settings surface
// deletes the guest account first, exactly like the dedicated
// endpoint. A nil service yields a nil callback, which
// settingsapi treats as fail-closed.
func GuestDisabler(svc *Service) settingsapi.GuestDisabler {
	if svc == nil {
		return nil
	}
	return func(ctx context.Context, username string) error {
		return svc.EnsureGuest(ctx, username, "", false)
	}
}

// SettingsGetter is the settings read surface the guest
// helpers need (*store.Settings satisfies it).
type SettingsGetter interface {
	GetMany(ctx context.Context, keys []string) (map[string]string, error)
}

// GuestChecker adapts the guest settings to the checker
// core/auth injects for the is_guest field of /api/auth/me
// (Service.SetGuestChecker). A settings read failure reports
// false: /me must not 500 over the guest flag.
func GuestChecker(settings SettingsGetter) func(ctx context.Context, u *store.User) bool {
	return func(ctx context.Context, u *store.User) bool {
		if u == nil || u.IsAdmin || settings == nil {
			return false
		}
		vals, err := settings.GetMany(ctx,
			[]string{"guest_enabled", "guest_username"})
		if err != nil {
			return false
		}
		return IsGuestAccount(u, vals["guest_enabled"], vals["guest_username"])
	}
}

// GuestReadOnly is the true-read-only guard for write routes
// (8320 B组): the managed guest account gets 403 on every
// request through it, whatever the method — mount it only on
// routes the guest must never use (favourite/progress/played/
// credentials-style writes), not on browse/playback reads.
// Admins and ordinary accounts pass through untouched (admins
// without even a settings read). Mount behind RequireAuth.
// Settings unreadable (or nil) fails closed with 500 for
// non-admins: without them we cannot tell guest from user.
func GuestReadOnly(settings SettingsGetter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := UserFromContext(r.Context())
		if u == nil || u.IsAdmin {
			next.ServeHTTP(w, r)
			return
		}
		if settings == nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "internal"})
			return
		}
		vals, err := settings.GetMany(r.Context(),
			[]string{"guest_enabled", "guest_username"})
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "internal"})
			return
		}
		if IsGuestAccount(u, vals["guest_enabled"], vals["guest_username"]) {
			httpx.WriteJSON(w, http.StatusForbidden,
				map[string]string{"error": "访客账号为只读，不能修改"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
