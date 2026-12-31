package settingsapi

// SettingGroups mirrors the 8220 settings page groups
// (app-settings.js SETTING_GROUPS slugs) for D3 group
// reset/export. A web-package test asserts the two lists name
// the same keys so they cannot drift silently. Keys rendered
// specially on the page (pan blocks, theme, guest) are
// included under their group; candidate_* wash keys live on
// the 权重洗版 page (group "wash").
var SettingGroups = map[string][]string{
	"general": {
		"startup_delay_sec", "file_manager_root", "http_proxy_url",
		"public_url", "tmdb_base_url", "tmdb_image_base_url",
		"open_api_key", "p115_cookie", "p115_recycle_password",
		"guangya_session", "guangya_access_token",
		"guangya_refresh_token", "server_name",
		"media_auto_scan_hours", "media_missing_min_interval_minutes",
		"media_missing_delete_paused", "media_missing_integrity_gate",
		"media_missing_settle_hours", "scan_warm_cache_enabled",
		"metadata_auto_backfill_enabled", "media_auto_classify_enabled",
		"mappings_json",
	},
	"notify": {
		"tg_notify_enabled", "tg_bot_token", "tg_chat_id",
		"tg_allowed_user_ids", "tg_poll_enabled", "tg_admin_id",
		"tg_watch_enabled", "tg_watch_api_id", "tg_watch_api_hash",
		"tg_watch_rate_per_min", "tg_watch_keywords",
		"tg_notify_daily_briefing",
		"daily_briefing_time", "wechat_notify_enabled",
		"wechat_webhook_url", "onepush_notify_enabled",
		"onepush_provider", "onepush_url", "onepush_token",
		"notify_event_archive", "notify_event_subs",
		"notify_event_sync", "login_alert_enabled", "new_ip_login_alert_enabled",
		"notify_batch_enabled", "notify_template",
	},
	"appearance": {"ui_theme", "ui_dark_style", "ui_color_style"},
	"media": {
		"tmdb_api_key", "tmdb_language", "tmdb_rate_ms",
		"ai_base_url", "ai_model", "ai_api_key",
		"opensubtitles_api_key", "opensubtitles_username",
		"opensubtitles_password", "subtitle_provider",
		"subtitle_languages", "subtitle_daily_max",
		"subtitle_interval_sec", "media_music_scrape_enabled",
		"music_scrape_batch", "music_scrape_domestic_enabled",
		"music_scrape_foreign_enabled", "music_lyrics_prefetch_enabled",
		"music_avatar_enabled", "music_source_priority",
		"music_lyrics_source", "music_compilation_scrape_enabled",
		"music_src_netease_enabled", "music_src_qq_enabled",
		"music_src_kugou_enabled", "music_src_itunes_enabled",
		"music_src_deezer_enabled", "music_src_musicbrainz_enabled",
		"navidrome_enabled", "emby_hide_music_library",
		"ua_strategy", "ua_fixed", "url_cache_expire",
		"drive_min_interval_sec", "prefetch_next_episode",
		"media_p115_mount_prefix", "media_p115_api_bases",
		"media_guangya_mount_prefix", "media_guangya_api_bases",
	},
	"cloud": {
		"cloud_write_enabled", "archive_api_enabled",
		"archive_subtitle_only", "qb_url", "qb_username",
		"qb_password", "qb_archive_enabled", "qb_poll_interval_sec",
		"qb_archive_retry_max", "qb_archive_task_id", "qb_download_dir",
	},
	"sources": {
		"hdhaven_app_id", "hdhaven_app_key", "hdhaven_access_token", "hdhaven_api_base",
		"jying_api_key", "jying_token", "jying_host",
		"radar_channels", "radar_poll_interval_sec",
		"pt_free_first", "pt_min_seeders",
	},
	"subs": {
		"auto_unlock", "unlock_daily_max", "unlock_max_per_run",
		"unlock_max_points_per_item", "unlock_max_points_unlimited",
		"unlock_min_balance_reserve", "hdhaven_direct_max_points",
		"subs_poll_interval_sec", "guangya_target_dir",
		"p115_target_dir", "discover_hot_min_rating",
		"hot_auto_subscribe_enabled", "hot_auto_subscribe_daily_max",
		"hot_auto_subscribe_min_rating", "hot_auto_subscribe_min_votes",
		"library_auto_follow_enabled", "library_auto_follow_daily_max",
	},
	"wash": {
		"candidate_score_weight_resolution",
		"candidate_score_weight_subtitle",
		"candidate_score_weight_size",
		"candidate_score_weight_source",
		"candidate_score_weight_release_type",
		"candidate_score_weight_dolby_vision",
		"candidate_score_weight_dynamic_range",
		"candidate_score_weight_codec",
		"candidate_wash_multi_version", "candidate_wash_profiles",
		"candidate_wash_active", "candidate_source_priority",
	},
	"general-config": {
		"search_tokenized", "search_similarity_enabled",
		"archive_confidence_threshold", "search_tmdb_persist",
		"search_cache_hours", "search_rules_cron",
	},
	"checkin-pt": {
		"checkin_enabled", "p115_checkin_enabled", "checkin_time",
		"pt_enabled", "pt_checkin_time",
	},
	"system": {
		"guest_enabled", "guest_username", "backup_keep",
		"log_retention_days",
	},
}
