package settingsapi

import (
	"strconv"
	"strings"
	"testing"
)

// B5 (2026-12-26): full-key consistency across the whitelist,
// the defaults registry and the bool canonicalization set.
// candidate_wash_multi_version was the motivating gap (default
// registered, bool normalization missing). Every default must
// be writable, pass its own validator, and bool defaults must
// be canonical "1"/"0" with boolKeys membership so a save
// round-trips the displayed value.
func TestFullKeyConsistency(t *testing.T) {
	for key, def := range Defaults {
		sp, ok := lookup(key)
		if !ok {
			t.Errorf("Defaults key %s not in whitelist", key)
			continue
		}
		if sp.validate != nil {
			if err := sp.validate(def); err != nil {
				t.Errorf("default %s=%q fails validator: %v", key, def, err)
			}
		}
		if def == "0" || def == "1" {
			// Could be a numeric 0/1 (caps) or a bool; bool
			// keys are the ones whose validator is bool01 —
			// detect via a probe value only bool01 accepts.
			if sp.validate != nil && sp.validate("yes") == nil &&
				sp.validate("2") != nil {
				if !boolKeys[key] {
					t.Errorf("bool key %s missing from boolKeys", key)
				}
			}
		}
	}
	for key := range boolKeys {
		sp, ok := lookup(key)
		if !ok {
			t.Errorf("boolKeys key %s not in whitelist", key)
			continue
		}
		if sp.secret {
			t.Errorf("bool key %s must not be secret", key)
		}
		if def, has := Defaults[key]; has && def != "0" && def != "1" {
			t.Errorf("bool key %s default %q not canonical", key, def)
		}
	}
	// candidate_wash_multi_version canonical end to end.
	if !boolKeys["candidate_wash_multi_version"] {
		t.Error("candidate_wash_multi_version must be in boolKeys")
	}
	if def, _ := DefaultValue("candidate_wash_multi_version"); def != "1" {
		t.Errorf("candidate_wash_multi_version default = %q, want 1", def)
	}
	// Numeric defaults parse as numbers.
	for key, def := range Defaults {
		if strings.Contains(key, "_max") || strings.HasSuffix(key, "_sec") ||
			strings.HasSuffix(key, "_hours") || strings.HasSuffix(key, "_days") {
			if _, err := strconv.ParseFloat(def, 64); err != nil {
				t.Errorf("numeric default %s=%q does not parse", key, def)
			}
		}
	}
}

// B2/B3: dangerous direction + soft caps.
func TestDangerousChange(t *testing.T) {
	cases := []struct {
		key, old, new string
		want          bool
	}{
		{"auto_unlock", "0", "1", true},
		{"auto_unlock", "1", "0", false},
		{"cloud_write_enabled", "0", "1", true},
		{"unlock_max_points_unlimited", "0", "1", true},
		{"unlock_daily_max", "2", "3", true},
		{"unlock_daily_max", "3", "2", false},
		{"unlock_max_points_per_item", "0", "10", true},
		{"unlock_max_points_per_item", "10", "0", false}, // B1: 0 pauses
		{"media_missing_delete_paused", "1", "0", true},
		{"media_missing_delete_paused", "0", "1", false},
		{"media_missing_settle_hours", "24", "12", true},
		{"media_missing_settle_hours", "12", "24", false},
		{"open_api_key", "", strings.Repeat("x", 32), true},
		{"server_name", "a", "b", false},
		{"tg_notify_enabled", "0", "1", false},
	}
	for _, c := range cases {
		if got := dangerousChange(c.key, c.old, c.new); got != c.want {
			t.Errorf("dangerousChange(%s,%q,%q)=%v want %v",
				c.key, c.old, c.new, got, c.want)
		}
	}
	if !overSoftCap("unlock_daily_max", "51") || overSoftCap("unlock_daily_max", "50") {
		t.Error("daily soft cap must be 50")
	}
	if !overSoftCap("unlock_max_points_per_item", "101") ||
		overSoftCap("unlock_max_points_per_item", "100") {
		t.Error("per-item soft cap must be 100")
	}
	if overSoftCap("server_name", "999") {
		t.Error("non-cap key must not be over soft cap")
	}
}
