package settingsapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The whitelist is the contract both web surfaces share: every
// key either settings UI writes must be present, internal state
// and dead legacy spellings must not be.
func TestWhitelistCoverage(t *testing.T) {
	for _, key := range []string{
		// :8320 media settings UI
		"tmdb_api_key", "tmdb_base_url", "tmdb_language", "tmdb_rate_ms",
		"media_auto_scan_hours", "media_missing_delete_paused",
		"server_name", "p115_cookie", "guangya_access_token",
		"guangya_refresh_token", "guangya_session", "mappings_json",
		"ua_strategy", "ua_fixed", "url_cache_expire",
		"prefetch_next_episode", "scan_warm_cache_enabled",
		"metadata_auto_backfill_enabled",
		// :8220 settings UI groups + subs keys
		"cloud_write_enabled", "auto_unlock", "unlock_daily_max",
		"unlock_max_per_run", "hdhaven_direct_max_points",
		"checkin_time", "pt_checkin_time",
		"tg_bot_token", "tg_admin_id", "tg_chat_id",
		"tg_allowed_user_ids", "tg_poll_enabled", "tg_notify_enabled",
		"tg_notify_daily_briefing", "ai_base_url", "ai_model",
		"ai_api_key",
		"opensubtitles_api_key", "qb_url", "qb_username", "qb_password",
		"qb_archive_enabled", "backup_keep",
		"checkin_enabled", "p115_checkin_enabled",
		"pt_enabled", "pt_free_first", "archive_api_enabled",
		"discover_hot_min_rating", "unlock_max_points_unlimited",
		// 全自动追更 (2026-12-31): hot_auto_subscribe_min_rating
		// 复活为自动订阅门槛键, 不再是死键。
		"hot_auto_subscribe_enabled", "hot_auto_subscribe_daily_max",
		"hot_auto_subscribe_min_rating", "hot_auto_subscribe_min_votes",
		"library_auto_follow_enabled", "library_auto_follow_daily_max",
		"candidate_wash_multi_version",
		"candidate_score_weight_resolution", "candidate_source_priority",
		"subs_poll_interval_sec", "radar_channels",
		"radar_poll_interval_sec", "unlock_max_points_per_item",
		"unlock_min_balance_reserve", "daily_briefing_time",
		"drive_min_interval_sec", "p115_target_dir", "guangya_target_dir",
		"hdhaven_api_base", "jying_host",
		"log_retention_days",
		"media_missing_min_interval_minutes", "media_missing_integrity_gate",
		"hdhaven_app_key",
		"hdhaven_access_token", "jying_token", "pt_site_cookie_3",
		// 音乐设置 17 键 + 自动归类 (B组8, 8220 可搜可改)
		"media_music_scrape_enabled", "music_scrape_batch",
		"music_scrape_domestic_enabled", "music_scrape_foreign_enabled",
		"music_lyrics_prefetch_enabled", "music_avatar_enabled",
		"music_source_priority", "music_lyrics_source",
		"music_compilation_scrape_enabled", "music_src_netease_enabled",
		"music_src_qq_enabled", "music_src_kugou_enabled",
		"music_src_itunes_enabled", "music_src_deezer_enabled",
		"music_src_musicbrainz_enabled", "navidrome_enabled",
		"emby_hide_music_library", "media_auto_classify_enabled",
	} {
		if _, ok := lookup(key); !ok {
			t.Errorf("whitelist missing %s", key)
		}
	}
	for _, key := range []string{
		"server_id", "sched_last_subs-run", "tg_update_offset",
		"tg_poll_heartbeat", "tg_pending_unlock", "radar_state",
		"checkin_brief_sent_date", "subs_brief_sent_date",
		// dead legacy spellings (folded by UnifyLegacyKeys)
		"hdhaven_token", "juying_cookie", "hdhaven_cookie",
		"tg_admin_ids", "subs_interval_sec", "radar_channel_names",
		"pt_cookie_1", "",
		// A1/A2/A4/A5 deleted/renamed/merged (2026-12-26)
		"media_url",
		"scan_warm_guangya_cache", "scan_warm_115_cache",
		"archive_api_115", "archive_api_guangya",
		"collection_auto_backfill", "media_runtime_backfill_enabled",
		"media_people_backfill_enabled",
	} {
		if _, ok := lookup(key); ok {
			t.Errorf("whitelist must not contain %q", key)
		}
	}
	// Secret classification is server-side.
	for _, key := range []string{"tmdb_api_key", "tg_bot_token", "p115_cookie", "pt_site_cookie_3"} {
		if sp, _ := lookup(key); !sp.secret {
			t.Errorf("%s must be secret", key)
		}
	}
	if sp, _ := lookup("server_name"); sp.secret {
		t.Error("server_name must not be secret")
	}
}

func TestValidators(t *testing.T) {
	cases := []struct {
		key, value string
		ok         bool
	}{
		{"unlock_daily_max", "2", true},
		{"unlock_daily_max", "0", true}, // 0 = paused, valid
		{"unlock_daily_max", "-1", false},
		{"unlock_daily_max", "x", false},
		{"cloud_write_enabled", "1", true},
		{"cloud_write_enabled", "true", true},
		{"cloud_write_enabled", "maybe", false},
		{"checkin_time", "06:30", true},
		{"checkin_time", "25:00", false},
		{"tmdb_base_url", "https://api.themoviedb.org/3", true},
		{"tmdb_base_url", "ftp://x", false},
		{"drive_min_interval_sec", "0.35", true},
		{"drive_min_interval_sec", "0.1", false}, // B6 below clamp floor
		{"drive_min_interval_sec", "6", false},   // B6 above clamp ceiling
		{"drive_min_interval_sec", "", true},     // unset = provider defaults
		{"unlock_daily_max", "1001", false},      // B3 hard cap
		{"unlock_max_points_per_item", "10001", false},
		{"mappings_json", `[{"a":1}]`, true},
		{"mappings_json", `{"a":1}`, false},
		{"ua_strategy", "fixed", true},
		{"ua_strategy", "random", false},
		{"server_name", "", true}, // empty = back to default
	}
	for _, c := range cases {
		sp, _ := lookup(c.key)
		err := sp.validate(c.value)
		if (err == nil) != c.ok {
			t.Errorf("%s=%q: err=%v want ok=%v", c.key, c.value, err, c.ok)
		}
	}
}

// Unknown keys are rejected before the store is touched.
func TestPutUnknownKey(t *testing.T) {
	h := PutHandler(nil, nil)
	req := httptest.NewRequest("PUT", "/api/settings/server_id",
		strings.NewReader(`{"value":"x"}`))
	req.SetPathValue("key", "server_id")
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown key: %d, want 400", rec.Code)
	}
}
