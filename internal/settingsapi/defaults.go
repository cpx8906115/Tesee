package settingsapi

// Defaults is the single server-side registry of effective
// setting defaults (2026-12-26 配置导航优化 B3). GET
// /api/settings attaches default_value to every entry and
// synthesizes entries (has_value=false, is_default=true) for
// defaulted keys that were never stored, so the 8220/8320/8360
// frontends render the server's default instead of hard-coding
// their own copy (which drifted: unlock_max_per_run showed 3
// while the gate caliber is 1, tg_watch_enabled showed ON
// before activation).
//
// Values mirror the readers' fallbacks. Changing a default
// here must be paired with the reader that consumes it:
//   - unlock_max_per_run=1: unlock.DefaultGateConfig /
//     cloudsvc.Gates (per-run caliber 1, 0 = paused).
//   - tg_watch_enabled=0: tgwatch.loadConfig (off until the
//     admin activates; login flow turns it on explicitly).
//     Installs that already configured/logged in are seeded
//     '1' by the store v50 migration so they keep watching.
var Defaults = map[string]string{
	// Bool switches (canonical "1"/"0").
	"cloud_write_enabled":              "0",
	"auto_unlock":                      "0",
	"tg_poll_enabled":                  "0",
	"tg_watch_enabled":                 "0",
	"scan_warm_cache_enabled":          "1",
	"qb_archive_enabled":               "0",
	"checkin_enabled":                  "0",
	"p115_checkin_enabled":             "0",
	"pt_enabled":                       "0",
	"pt_free_first":                    "1",
	"prefetch_next_episode":            "1",
	"archive_api_enabled":              "1",
	"tg_notify_enabled":                "1",
	"tg_notify_daily_briefing":         "1",
	"wechat_notify_enabled":            "0",
	"onepush_notify_enabled":           "0",
	"notify_event_archive":             "1",
	"notify_event_subs":                "1",
	"notify_event_sync":                "0",
	"guest_enabled":                    "0",
	"media_missing_delete_paused":      "0",
	"media_missing_integrity_gate":     "1",
	"metadata_auto_backfill_enabled":   "1",
	"emby_hide_music_library":          "1",
	"candidate_wash_multi_version":     "1",
	"login_alert_enabled":              "1",
	"new_ip_login_alert_enabled":       "1",
	"notify_batch_enabled":             "1",
	"archive_subtitle_only":            "0",
	"media_auto_classify_enabled":      "1",
	"media_music_scrape_enabled":       "1",
	"music_scrape_domestic_enabled":    "1",
	"music_scrape_foreign_enabled":     "1",
	"music_lyrics_prefetch_enabled":    "1",
	"music_avatar_enabled":             "1",
	"music_compilation_scrape_enabled": "1",
	"music_src_netease_enabled":        "1",
	"music_src_qq_enabled":             "1",
	"music_src_kugou_enabled":          "1",
	"music_src_itunes_enabled":         "1",
	"music_src_deezer_enabled":         "1",
	"music_src_musicbrainz_enabled":    "1",
	"navidrome_enabled":                "1",
	"search_tokenized":                 "0",
	"search_similarity_enabled":        "1",
	"search_tmdb_persist":              "0",

	// Unlock gates (0 caps = paused, never unlimited).
	"unlock_daily_max":            "0",
	"unlock_max_per_run":          "1",
	"unlock_max_points_per_item":  "0", // B1: 0 = paid paused
	"unlock_max_points_unlimited": "0",
	"unlock_min_balance_reserve":  "0",
	"hdhaven_direct_max_points":   "0",

	// Candidate scoring / 权重洗版 (subs.defaultScoreWeights).
	"candidate_score_weight_resolution":    "40",
	"candidate_score_weight_subtitle":      "20",
	"candidate_score_weight_size":          "15",
	"candidate_score_weight_source":        "25",
	"candidate_score_weight_release_type":  "1",
	"candidate_score_weight_dolby_vision":  "1",
	"candidate_score_weight_dynamic_range": "1",
	"candidate_score_weight_codec":         "1",
	"candidate_source_priority":            "hdhaven,jying,radar",
	"candidate_wash_active":                "默认配置",

	// Schedule / check-in / briefing times (cmd/tesea jobs).
	"checkin_time":            "06:30",
	"pt_checkin_time":         "07:30",
	"daily_briefing_time":     "09:00",
	"subs_poll_interval_sec":  "1800",
	"radar_poll_interval_sec": "1200",
	"startup_delay_sec":       "0",

	// Transfer targets / drive pacing.
	"p115_target_dir":    "最近接收",
	"guangya_target_dir": "来自：分享",
	// drive_min_interval_sec: no registry default (B6) — unset
	// means provider defaults (115 0.8s / 光鸭 0.35s); a stored
	// value is clamped [0.3,5] by ParseMinInterval and the
	// validator now matches that domain.
	"tg_watch_rate_per_min": "10",

	// Media server / missing-deletion guard.
	"server_name":                        "Tesea",
	"media_auto_scan_hours":              "24",
	"media_missing_min_interval_minutes": "60",
	"media_missing_settle_hours":         "24",
	"url_cache_expire":                   "259200",
	"ua_strategy":                        "client",
	"discover_hot_min_rating":            "5.5",
	// 全自动追更 (2026-12-31 用户批准全自动, 默认开)。
	"hot_auto_subscribe_enabled":    "1",
	"hot_auto_subscribe_daily_max":  "3",
	"hot_auto_subscribe_min_rating": "6.5",
	"hot_auto_subscribe_min_votes":  "30",
	"library_auto_follow_enabled":   "1",
	"library_auto_follow_daily_max": "20",
	"archive_confidence_threshold":  "0.75", // B6
	"search_cache_hours":            "24",
	"search_rules_cron":             "30 2 * * *",
	"media_p115_mount_prefix":       "/media/115open",
	"media_guangya_mount_prefix":    "/media/光鸭云盘",

	// TMDB / subtitles / PT / qB.
	"tmdb_language":         "zh-CN",
	"tmdb_rate_ms":          "250",
	"subtitle_provider":     "opensubtitles",
	"subtitle_languages":    "zh-CN,zh-TW,en",
	"subtitle_daily_max":    "15", // B6
	"subtitle_interval_sec": "3",
	"pt_min_seeders":        "1",
	"qb_poll_interval_sec":  "60",
	"qb_archive_retry_max":  "5",
	"qb_archive_task_id":    "0",

	// Music (mediaserver.DefaultMusicSettings).
	"music_scrape_batch":    "90",
	"music_source_priority": "domestic_first",
	"music_lyrics_source":   "domestic_first",

	// System / guest / appearance.
	"backup_keep":        "7",
	"log_retention_days": "90",
	"guest_username":     "guest",
	"ui_theme":           "dark",
	"ui_dark_style":      "deepblack",
	"ui_color_style":     "amber",
	// B4 自动发现：解锁源基址/OnePush 渠道的内置默认下发，
	// 前端显示生效值，未手填不物化落库（读者空值同口径）。
	"hdhaven_api_base": "https://hdhaven.com/api/openapi/v1",
	"jying_host":       "https://www.jying.top",
	"onepush_provider": "custom",
}

// DefaultValue returns the registered default for key, if any.
func DefaultValue(key string) (string, bool) {
	v, ok := Defaults[key]
	return v, ok
}
