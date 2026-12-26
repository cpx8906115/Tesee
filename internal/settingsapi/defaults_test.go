package settingsapi

import "testing"

// B3 (2026-12-26): defaults ship from the server registry only;
// the frontend must not hard-code conflicting values.
func TestDefaultsRegistry(t *testing.T) {
	for key, want := range map[string]string{
		"unlock_max_per_run":           "1", // 口径 1, not the old frontend 3
		"unlock_daily_max":             "0", // 0 = paused, never unlimited
		"tg_watch_enabled":             "0", // unactivated must not display on
		"pt_enabled":                   "0",
		"cloud_write_enabled":          "0",
		"auto_unlock":                  "0",
		"emby_hide_music_library":      "1",
		"media_missing_integrity_gate": "1",
	} {
		if got, _ := DefaultValue(key); got != want {
			t.Errorf("DefaultValue(%s) = %q, want %q", key, got, want)
		}
	}
	// Every registry key must be writable through the whitelist,
	// otherwise the settings UI would render a dead row.
	for key := range Defaults {
		if _, ok := lookup(key); !ok {
			t.Errorf("Defaults key %s not in whitelist", key)
		}
	}
}
