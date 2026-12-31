package settingsapi

import "testing"

// B3 (2026-12-26): defaults ship from the server registry only;
// the frontend must not hard-code conflicting values.
func TestDefaultsRegistry(t *testing.T) {
	for key, want := range map[string]string{
		"unlock_max_per_run":             "1", // 口径 1, not the old frontend 3
		"unlock_daily_max":               "0", // 0 = paused, never unlimited
		"tg_watch_enabled":               "0", // unactivated must not display on
		"pt_enabled":                     "0",
		"cloud_write_enabled":            "0",
		"auto_unlock":                    "0",
		"emby_hide_music_library":        "1",
		"media_missing_integrity_gate":   "1",
		"candidate_wash_multi_version":   "1", // B5 canonical
		"unlock_max_points_per_item":     "0", // B1 paid paused
		"unlock_max_points_unlimited":    "0",
		"archive_confidence_threshold":   "0.75", // B6
		"subtitle_daily_max":             "15",   // B6
		"discover_hot_min_rating":        "5.5",
		"scan_warm_cache_enabled":        "1",
		"archive_api_enabled":            "1",
		"metadata_auto_backfill_enabled": "1",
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
