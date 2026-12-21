package settingsapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Guest pair reconciliation (A5/A6): the guest account has no
// flag column — it is the non-admin account named by the
// guest_username setting (default "guest") while guest_enabled
// is on, reconciled by the dedicated POST /api/auth/guest
// endpoint on :8220 (auth.EnsureGuest). A generic
// PUT /api/settings/guest_enabled=0 used to flip the flag
// without deleting the account, leaving it able to log in, and
// a generic guest_username rename while enabled stranded the
// old account the same way. PutHandler therefore intercepts
// the pair on BOTH ports (:8220 and :8320 share this handler);
// the account deletion itself is injected as a GuestDisabler
// so this package does not import the auth service.

// GuestDisabler deletes the managed guest account with the
// given username (auth.Service.EnsureGuest with enabled=false,
// adapted by auth.GuestDisabler). It must be idempotent and
// must never delete an administrator row. A nil GuestDisabler
// fails closed: a generic disable is refused with 500 rather
// than flipping the flag and stranding the account.
type GuestDisabler func(ctx context.Context, username string) error

type guestSettingAction int

const (
	guestSettingInvalid guestSettingAction = iota
	guestSettingEnable
	guestSettingDisable
)

// classifyGuestSetting maps a generic PUT body for
// guest_enabled to an action. Clearing the key or saving an
// empty value deletes it (shared handler semantics), which
// reads back as disabled — so it reconciles as a disable.
func classifyGuestSetting(value string, clear bool) guestSettingAction {
	if clear {
		return guestSettingDisable
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return guestSettingDisable
	case "1", "true", "yes", "y", "on", "t":
		return guestSettingEnable
	case "0", "false", "no", "n", "off", "f":
		return guestSettingDisable
	}
	return guestSettingInvalid
}

// reconcileGuestSetting gates a generic write of the guest
// pair before PutHandler stores it. proceed=true lets the
// normal write continue (validation included, so an invalid
// guest_enabled value still gets the shared 400); otherwise
// the returned status/message is the response and nothing is
// stored. Disabling deletes the guest account first (the
// dedicated endpoint's order), enabling is refused here
// because it needs a password, and renaming the guest while
// it is enabled would strand the old account still able to
// log in. Settings read failures fail closed (500): without
// the current pair we cannot tell whether the write strands
// the account.
func reconcileGuestSetting(ctx context.Context, settings *store.Settings,
	disableGuest GuestDisabler, key, value string, clear bool,
) (status int, message string, proceed bool) {
	if key == "guest_username" {
		enabled, err := settings.Get(ctx, "guest_enabled", "")
		if err != nil {
			return http.StatusInternalServerError, "internal", false
		}
		current, err := settings.Get(ctx, "guest_username", "")
		if err != nil {
			return http.StatusInternalServerError, "internal", false
		}
		if strings.TrimSpace(current) == "" {
			current = "guest"
		}
		next := strings.TrimSpace(value)
		if boolx.Parse(enabled, false) && (clear || next != current) {
			return http.StatusBadRequest,
				"访客用户启用期间不能通过通用设置改名，请在访客设置中修改", false
		}
		return 0, "", true
	}
	switch classifyGuestSetting(value, clear) {
	case guestSettingEnable:
		return http.StatusBadRequest,
			"访客用户需在访客设置中启用并设置密码，不能通过通用设置直接开启", false
	case guestSettingDisable:
		if disableGuest == nil {
			return http.StatusInternalServerError, "internal", false
		}
		username, err := settings.Get(ctx, "guest_username", "")
		if err != nil {
			return http.StatusInternalServerError, "internal", false
		}
		if err := disableGuest(ctx, username); err != nil {
			return http.StatusInternalServerError, "internal", false
		}
		return 0, "", true
	default:
		// Let the shared validation produce its error.
		return 0, "", true
	}
}
