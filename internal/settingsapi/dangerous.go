package settingsapi

// B2/B3 (2026-12-26 设置架构优化): dangerous-direction changes
// and over-soft-cap values require explicit confirm flags in
// the PUT body, enforced server-side so a direct API write
// cannot bypass the UI's 危险开关确认 modal. Direction logic
// mirrors the frontend dangerMessage (app-settings.js): only
// the dangerous direction is gated — turning a gate off or
// tightening a cap never needs confirmation.
//
// Soft caps (B3): unlock_daily_max > 50 or a per-item/direct
// points cap > 100 needs confirm_over_limit=true on top of
// the hard validator ranges. The UI surfaces the same numbers
// in its confirm modal.

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	coreauth "github.com/cpx8906115/Tesee/core/auth"
	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// softCaps: key -> value above which confirm_over_limit is
// required.
var softCaps = map[string]int{
	"unlock_daily_max":           50,
	"unlock_max_points_per_item": 100,
	"hdhaven_direct_max_points":  100,
}

// overSoftCap reports whether newVal exceeds key's soft cap.
func overSoftCap(key, newVal string) bool {
	cap, ok := softCaps[key]
	if !ok {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(newVal))
	return err == nil && n > cap
}

// dangerousChange reports whether changing key from oldVal
// (effective value: stored or registered default) to newVal
// goes in the dangerous direction. Non-dangerous keys and
// safe-direction changes return false. Secret keys: setting a
// new secret is the dangerous act (open_api_key).
func dangerousChange(key, oldVal, newVal string) bool {
	sp, ok := lookup(key)
	if !ok || !sp.dangerous {
		return false
	}
	oldOn := boolx.Parse(oldVal, false)
	newOn := boolx.Parse(newVal, false)
	on := !oldOn && newOn
	off := oldOn && !newOn
	num := func(v string) (float64, bool) {
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return n, err == nil
	}
	o, oOK := num(oldVal)
	n, nOK := num(newVal)
	switch key {
	case "cloud_write_enabled", "auto_unlock", "tg_poll_enabled",
		"tg_watch_enabled", "qb_archive_enabled",
		"media_auto_classify_enabled", "archive_subtitle_only",
		"navidrome_enabled", "pt_enabled", "guest_enabled",
		"unlock_max_points_unlimited":
		return on
	case "media_missing_delete_paused", "media_missing_integrity_gate":
		return off
	case "unlock_daily_max", "unlock_max_per_run",
		"hdhaven_direct_max_points":
		return oOK && nOK && n > o
	case "unlock_max_points_per_item":
		// Raising the cap, or dropping a finite cap to 0
		// (which under B1 pauses paid — safe) — only raising
		// is dangerous; 0 no longer means unlimited.
		return oOK && nOK && n > o
	case "media_missing_settle_hours", "media_missing_min_interval_minutes":
		return oOK && nOK && n < o
	case "open_api_key":
		return strings.TrimSpace(newVal) != ""
	}
	return false
}

// effectiveValue resolves the value a reader would see: the
// stored value when present, else the registered default.
func effectiveValue(stored string, present bool, key string) string {
	if present {
		return stored
	}
	if def, ok := Defaults[key]; ok {
		return def
	}
	return ""
}

// auditSettingChange records one settings write in audit_log
// (B4): actor, key, old/new for plain keys; secret keys record
// only that the secret changed (never the value, old or new).
// Best-effort: an audit failure must not fail the write the
// admin already confirmed, but it is not silently swallowed
// in tests (the row is asserted there).
func auditSettingChange(ctx context.Context, settings *store.Settings,
	r *http.Request, key, oldVal, newVal string, secret, cleared bool) {
	if settings == nil || settings.Pool() == nil {
		return
	}
	actor := ""
	if r != nil {
		if u := coreauth.UserFromContext(r.Context()); u != nil {
			actor = u.Username
		}
	}
	detail := map[string]any{"key": key}
	if secret {
		detail["secret_changed"] = true
		if cleared {
			detail["cleared"] = true
		}
	} else {
		detail["old"] = oldVal
		detail["new"] = newVal
		if cleared {
			detail["cleared"] = true
			detail["new"] = Defaults[key]
		}
	}
	_ = store.WriteAudit(ctx, settings.Pool(), actor,
		"settings.update", "setting", key, detail)
}
