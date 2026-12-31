// Package settingsapi is the single settings write surface shared
// by the admin UI (:8220) and the media web UI (:8320). Before the
// 2026-12-16 B-group unification the two ports disagreed: 8220
// accepted any key from any authenticated user, 8320 was
// admin-only with a small whitelist. Now both mount these
// handlers behind RequireAdmin and PUT is whitelist-only — keys
// are exactly the ones code (or the settings UIs) reads, so
// internal state keys (server_id, sched_*, tg_update_offset,
// radar_state, ...) and dead legacy keys are rejected with 400.
// Whether a key is stored encrypted is decided here, not by the
// client: the body's legacy "secret" flag is ignored.
package settingsapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/cronx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/imagex"
	"github.com/cpx8906115/Tesee/internal/store"
)

type spec struct {
	secret bool
	// readonly keys are imported/display state no code path
	// consumes as configuration: GET lists them, PUT (incl.
	// clear) is rejected so the UI cannot pretend editing them
	// does something.
	readonly bool
	// dangerous keys need body.confirm=true when the change
	// goes in the dangerous direction (B2; direction judged in
	// dangerousChange, mirroring the UI dangerMessage).
	dangerous bool
	validate  func(string) error // nil = any value; empty = default
}

func intRange(min, max int) func(string) error {
	return func(v string) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < min || n > max {
			return fmt.Errorf("must be an integer %d-%d", min, max)
		}
		return nil
	}
}

func floatRange(min, max float64) func(string) error {
	return func(v string) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || n < min || n > max {
			return fmt.Errorf("must be a number %g-%g", min, max)
		}
		return nil
	}
}

// bool01 accepts the spellings boolx.Parse understands; the
// handler normalizes the stored value to canonical "1"/"0".
func bool01(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "1", "true", "false", "yes", "no", "on", "off", "y", "n", "t", "f":
		return nil
	}
	return fmt.Errorf("must be 0 or 1")
}

func enumOf(values ...string) func(string) error {
	return func(v string) error {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			return nil
		}
		for _, want := range values {
			if v == want {
				return nil
			}
		}
		return fmt.Errorf("must be one of %s", strings.Join(values, "|"))
	}
}

func jsonArrayOrEmpty(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal([]byte(v), &arr); err != nil {
		return fmt.Errorf("must be a JSON array")
	}
	return nil
}

// jsonObjectOrEmpty: drive API bases are a JSON object
// (mount prefix -> cloud base), archiveexec.apiBases口径.
func jsonObjectOrEmpty(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	var obj map[string]string
	if err := json.Unmarshal([]byte(v), &obj); err != nil {
		return fmt.Errorf("must be a JSON object")
	}
	return nil
}

// csvTokens: comma list of bare tokens (source priority /
// subtitle languages structured editors save this shape;
// legacy spellings with spaces/中文逗号 are normalized by
// the editors before save, readers tolerate both).
func csvTokens(v string) error {
	for _, tok := range strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == '，' || r == ' ' || r == '\t'
	}) {
		if len(tok) > 32 {
			return fmt.Errorf("token too long")
		}
		for _, c := range tok {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
				c >= '0' && c <= '9' || c == '_' || c == '-') {
				return fmt.Errorf("invalid token %q", tok)
			}
		}
	}
	return nil
}

// intIDList: TG numeric ids, comma separated (chat ids may
// be negative for groups).
func intIDList(v string) error {
	for _, tok := range strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == '，' || r == ' ' || r == ';'
	}) {
		if _, err := strconv.ParseInt(strings.TrimSpace(tok), 10, 64); err != nil {
			return fmt.Errorf("must be numeric id(s)")
		}
	}
	return nil
}

func httpURLOrEmpty(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an http(s) URL")
	}
	return nil
}

// cronExpr accepts empty (= default) or a valid 5-field cron.
func cronExpr(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	_, err := cronx.Parse(v)
	return err
}

// minLenOrEmpty: empty clears the value; a set value must be
// at least n characters (Open API key brute-force floor).
func minLenOrEmpty(n int) func(string) error {
	return func(v string) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil
		}
		if len(v) < n {
			return fmt.Errorf("至少 %d 个字符（留空表示关闭）", n)
		}
		return nil
	}
}

func maxLen(n int) func(string) error {
	return func(v string) error {
		if len([]rune(v)) > n {
			return fmt.Errorf("too long (max %d chars)", n)
		}
		return nil
	}
}

var hhmmRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

func timeHHMM(v string) error {
	v = strings.TrimSpace(v)
	if v == "" || hhmmRe.MatchString(v) {
		return nil
	}
	return fmt.Errorf("must be HH:MM")
}

// whitelist: every user-configurable key read by Tesea code or
// written by either settings UI. Imported legacy keys stay
// readable via GET but are not writable. Keep in sync when adding
// a setting (grep the key name across internal/ + cmd/ + core/).
var whitelist = map[string]spec{
	// Media / TMDB / playback.
	"server_name":                        {validate: maxLen(64)},
	"tmdb_api_key":                       {secret: true},
	"tmdb_base_url":                      {validate: httpURLOrEmpty},
	"tmdb_language":                      {validate: maxLen(16)},
	"tmdb_rate_ms":                       {validate: intRange(0, 10000)},
	"media_auto_scan_hours":              {validate: intRange(0, 720)},
	"media_missing_delete_paused":        {validate: bool01, dangerous: true},
	"media_missing_integrity_gate":       {validate: bool01, dangerous: true},
	"media_missing_min_interval_minutes": {validate: intRange(0, 10080), dangerous: true},
	"scan_warm_cache_enabled":            {validate: bool01}, // A5 unified
	"prefetch_next_episode":              {validate: bool01},
	"metadata_auto_backfill_enabled":     {validate: bool01},                  // A4 合集/时长/演员表自动补齐合一
	"emby_hide_music_library":            {validate: bool01},                  // Emby 视图隐藏音乐库（默认开）
	"media_auto_classify_enabled":        {validate: bool01, dangerous: true}, // 自动归类（按元数据分库，默认开）
	// 音乐设置 17 键 (8360 音乐设置页同源，8220 亦可搜可改):
	"media_music_scrape_enabled":       {validate: bool01},
	"music_scrape_batch":               {validate: intRange(10, 200)},
	"music_scrape_domestic_enabled":    {validate: bool01},
	"music_scrape_foreign_enabled":     {validate: bool01},
	"music_lyrics_prefetch_enabled":    {validate: bool01},
	"music_avatar_enabled":             {validate: bool01},
	"music_source_priority":            {validate: enumOf("domestic_first", "foreign_first")},
	"music_lyrics_source":              {validate: enumOf("domestic_first", "lrclib_first", "domestic_only", "lrclib_only")},
	"music_compilation_scrape_enabled": {validate: bool01},
	"music_src_netease_enabled":        {validate: bool01},
	"music_src_qq_enabled":             {validate: bool01},
	"music_src_kugou_enabled":          {validate: bool01},
	"music_src_itunes_enabled":         {validate: bool01},
	"music_src_deezer_enabled":         {validate: bool01},
	"music_src_musicbrainz_enabled":    {validate: bool01},
	"navidrome_enabled":                {validate: bool01, dangerous: true},
	"mappings_json":                    {validate: jsonArrayOrEmpty},
	"ua_strategy":                      {validate: enumOf("client", "fixed")},
	"ua_fixed":                         {validate: maxLen(512)},
	"url_cache_expire":                 {validate: intRange(0, 31536000)},
	"drive_min_interval_sec":           {validate: floatRange(0.3, 5)}, // B6 与 ParseMinInterval 钳制域一致
	"media_p115_mount_prefix":          {validate: maxLen(512)},
	"media_p115_api_bases":             {validate: jsonObjectOrEmpty},
	"media_guangya_mount_prefix":       {validate: maxLen(512)},
	"media_guangya_api_bases":          {validate: jsonObjectOrEmpty},
	// Cloud drives / archive.
	"cloud_write_enabled":          {validate: bool01, dangerous: true},
	"p115_cookie":                  {secret: true},
	"p115_recycle_password":        {secret: true},
	"guangya_session":              {secret: true},
	"guangya_access_token":         {secret: true},
	"guangya_refresh_token":        {secret: true},
	"p115_target_dir":              {validate: maxLen(512)},
	"guangya_target_dir":           {validate: maxLen(512)},
	"archive_api_enabled":          {validate: bool01}, // A5 unified
	"archive_confidence_threshold": {validate: floatRange(0, 1)},
	// 通用配置/搜索设置 (2026-12-20, Sy layout): tokenized
	// library search, similarity matching on/off (off = exact
	// title only), persistent TMDB search cache + its TTL, and
	// the rules-refresh cron expression.
	"search_tokenized":          {validate: bool01},
	"search_similarity_enabled": {validate: bool01},
	"search_tmdb_persist":       {validate: bool01},
	"search_cache_hours":        {validate: intRange(1, 720)},
	"search_rules_cron":         {validate: cronExpr},
	"qb_url":                    {validate: httpURLOrEmpty},
	"qb_username":               {validate: maxLen(128)},
	"qb_password":               {secret: true},
	"qb_archive_enabled":        {validate: bool01, dangerous: true},
	"qb_poll_interval_sec":      {validate: intRange(5, 86400)},
	"qb_archive_retry_max":      {validate: intRange(0, 100)},
	"qb_archive_task_id":        {validate: intRange(0, 1<<31-1)},
	"qb_download_dir":           {validate: maxLen(1024)},
	// Unlock sources / gates. 0 caps mean paused, never unlimited.
	"auto_unlock":                 {validate: bool01, dangerous: true},
	"unlock_daily_max":            {validate: intRange(0, 1000), dangerous: true}, // B3 soft cap 50
	"unlock_max_per_run":          {validate: intRange(0, 100), dangerous: true},
	"unlock_max_points_per_item":  {validate: intRange(0, 10000), dangerous: true}, // B3 soft cap 100; 0=付费暂停
	"unlock_max_points_unlimited": {validate: bool01, dangerous: true},             // B1 explicit unlimited
	"unlock_min_balance_reserve":  {validate: intRange(0, 10000)},
	"hdhaven_direct_max_points":   {validate: intRange(0, 10000), dangerous: true},
	"hdhaven_app_id":              {validate: maxLen(128)},
	"hdhaven_app_key":             {secret: true},
	"hdhaven_access_token":        {secret: true},
	"hdhaven_api_base":            {validate: httpURLOrEmpty},
	"jying_token":                 {secret: true},
	"jying_api_key":               {secret: true},
	"jying_host":                  {validate: httpURLOrEmpty},
	// Subscriptions / radar / candidate scoring.
	"subs_poll_interval_sec":  {validate: intRange(60, 86400)},
	"discover_hot_min_rating": {validate: floatRange(0, 10)}, // A2 renamed
	// 全自动追更 (2026-12-31 用户批准): 热播剧自动订阅 +
	// 库内缺集自动追更。hot_auto_subscribe_min_rating 是
	// A2 改名后复活的新键 (自动订阅门槛 6.5, 与发现页手动
	// 订阅过滤 discover_hot_min_rating 5.5 分开); store v52
	// 迁移已执行, 不会再删它。
	"hot_auto_subscribe_enabled":           {validate: bool01},
	"hot_auto_subscribe_daily_max":         {validate: intRange(0, 20)},
	"hot_auto_subscribe_min_rating":        {validate: floatRange(0, 10)},
	"hot_auto_subscribe_min_votes":         {validate: intRange(0, 100000)},
	"library_auto_follow_enabled":          {validate: bool01},
	"library_auto_follow_daily_max":        {validate: intRange(0, 200)},
	"radar_channels":                       {validate: maxLen(8192)},
	"radar_poll_interval_sec":              {validate: intRange(60, 86400)},
	"candidate_score_weight_resolution":    {validate: floatRange(0, 1000)},
	"candidate_score_weight_size":          {validate: floatRange(0, 1000)},
	"candidate_score_weight_source":        {validate: floatRange(0, 1000)},
	"candidate_score_weight_subtitle":      {validate: floatRange(0, 1000)},
	"candidate_score_weight_release_type":  {validate: floatRange(0, 5)},
	"candidate_score_weight_dolby_vision":  {validate: floatRange(0, 5)},
	"candidate_score_weight_dynamic_range": {validate: floatRange(0, 5)},
	"candidate_score_weight_codec":         {validate: floatRange(0, 5)},
	"candidate_wash_multi_version":         {validate: bool01},
	"candidate_wash_profiles":              {validate: maxLen(16384)},
	"candidate_wash_active":                {validate: maxLen(128)},
	"candidate_source_priority":            {validate: csvTokens},
	// PT.
	"pt_enabled":     {validate: bool01, dangerous: true},
	"pt_free_first":  {validate: bool01},
	"pt_min_seeders": {validate: intRange(0, 100000)},
	// Check-in / briefing.
	"checkin_enabled":      {validate: bool01},
	"p115_checkin_enabled": {validate: bool01},
	"checkin_time":         {validate: timeHHMM},
	"pt_checkin_time":      {validate: timeHHMM},
	"daily_briefing_time":  {validate: timeHHMM},
	// Telegram.
	"tg_bot_token":             {secret: true},
	"tg_admin_id":              {validate: intIDList},
	"tg_chat_id":               {validate: intIDList},
	"tg_allowed_user_ids":      {validate: intIDList},
	"tg_poll_enabled":          {validate: bool01, dangerous: true},
	"tg_notify_enabled":        {validate: bool01},
	"tg_notify_daily_briefing": {validate: bool01},
	// TG 账号监听转发 (tgwatch): api_hash secret, session/groups
	// are internal secret keys written by the service itself.
	"tg_watch_enabled":      {validate: bool01, dangerous: true},
	"tg_watch_api_id":       {validate: intRange(0, 1<<31-1)},
	"tg_watch_api_hash":     {secret: true},
	"tg_watch_rate_per_min": {validate: intRange(1, 60)},
	// Keyword whitelist, one per line; empty = forward all.
	"tg_watch_keywords": {validate: maxLen(8192)},
	// AI / subtitles.
	"ai_base_url":            {validate: httpURLOrEmpty},
	"ai_model":               {validate: maxLen(128)},
	"ai_api_key":             {secret: true},
	"opensubtitles_api_key":  {secret: true},
	"opensubtitles_username": {validate: maxLen(128)},
	"opensubtitles_password": {secret: true},
	"subtitle_provider":      {validate: enumOf("opensubtitles")},
	"subtitle_languages":     {validate: csvTokens},
	"subtitle_daily_max":     {validate: intRange(0, 1000)},
	"subtitle_interval_sec":  {validate: intRange(0, 86400)},
	// A-group parity (2026-12-18): missing settle delay, login
	// alert, notify batching/template, subtitle-only archive,
	// Open API key.
	"media_missing_settle_hours": {validate: intRange(0, 8760), dangerous: true},
	"login_alert_enabled":        {validate: bool01},
	"new_ip_login_alert_enabled": {validate: bool01},
	"notify_batch_enabled":       {validate: bool01},
	"notify_template":            {validate: maxLen(1024)},
	"archive_subtitle_only":      {validate: bool01, dangerous: true},
	"open_api_key":               {secret: true, validate: minLenOrEmpty(32), dangerous: true},
	// System.
	"backup_keep":        {validate: intRange(0, 1000)},
	"log_retention_days": {validate: intRange(0, 3650)},
	// Symedia settings-page parity (2026-12-20 screenshots):
	// 常规设置 / 通知（微信·OnePush）/ 外观主题 / 访客用户.
	"startup_delay_sec":      {validate: intRange(0, 600)},
	"file_manager_root":      {validate: maxLen(1024)},
	"http_proxy_url":         {secret: true},
	"public_url":             {validate: httpURLOrEmpty},
	"tmdb_image_base_url":    {validate: httpURLOrEmpty},
	"wechat_notify_enabled":  {validate: bool01},
	"wechat_webhook_url":     {secret: true},
	"onepush_notify_enabled": {validate: bool01},
	"onepush_provider":       {validate: enumOf("custom", "bark", "serverchan", "pushplus")},
	"onepush_url":            {validate: maxLen(2048)},
	"onepush_token":          {secret: true},
	"notify_event_archive":   {validate: bool01},
	"notify_event_subs":      {validate: bool01},
	"notify_event_sync":      {validate: bool01},
	"ui_theme":               {validate: enumOf("light", "dark", "system")},
	"ui_dark_style":          {validate: enumOf("deepblack", "deepblue")},
	"ui_color_style":         {validate: enumOf("amber", "vivid")},
	"guest_enabled":          {validate: bool01, dangerous: true},
	"guest_username":         {validate: maxLen(64)},
}

// ptSiteCookieRe matches the per-site PT login cookie keys
// (pt.CookieKey); the PT admin API normally writes them, the
// settings surface only needs to not reject the pattern.
var ptSiteCookieRe = regexp.MustCompile(`^pt_site_cookie_\d+$`)

func lookup(key string) (spec, bool) {
	if sp, ok := whitelist[key]; ok {
		return sp, true
	}
	if ptSiteCookieRe.MatchString(key) {
		return spec{secret: true}, true
	}
	return spec{}, false
}

// boolKeys are normalized to canonical "1"/"0" on save so every
// reader (boolx) and both settings UIs agree on the value.
var boolKeys = map[string]bool{
	"cloud_write_enabled": true, "auto_unlock": true,
	"tg_poll_enabled": true, "scan_warm_cache_enabled": true,
	"qb_archive_enabled": true, "checkin_enabled": true,
	"p115_checkin_enabled": true,
	"pt_enabled":           true, "pt_free_first": true, "prefetch_next_episode": true,
	"archive_api_enabled": true,
	"tg_notify_enabled":   true, "tg_notify_daily_briefing": true,
	"tg_watch_enabled":               true,
	"media_missing_delete_paused":    true,
	"media_missing_integrity_gate":   true,
	"metadata_auto_backfill_enabled": true,
	"emby_hide_music_library":        true,
	"media_auto_classify_enabled":    true,
	"media_music_scrape_enabled":     true, "music_scrape_domestic_enabled": true,
	"music_scrape_foreign_enabled": true, "music_lyrics_prefetch_enabled": true,
	"music_avatar_enabled": true, "music_compilation_scrape_enabled": true,
	"music_src_netease_enabled": true, "music_src_qq_enabled": true,
	"music_src_kugou_enabled": true, "music_src_itunes_enabled": true,
	"music_src_deezer_enabled": true, "music_src_musicbrainz_enabled": true,
	"navidrome_enabled":            true,
	"login_alert_enabled":          true,
	"new_ip_login_alert_enabled":   true,
	"notify_batch_enabled":         true,
	"archive_subtitle_only":        true,
	"search_tokenized":             true,
	"search_similarity_enabled":    true,
	"search_tmdb_persist":          true,
	"wechat_notify_enabled":        true,
	"onepush_notify_enabled":       true,
	"notify_event_archive":         true,
	"notify_event_subs":            true,
	"notify_event_sync":            true,
	"guest_enabled":                true,
	"candidate_wash_multi_version": true, // B5 canonical
	"unlock_max_points_unlimited":  true,
	"hot_auto_subscribe_enabled":   true,
	"library_auto_follow_enabled":  true,
}

// ListHandler serves GET /api/settings: every stored key, secret
// values masked (store.List), plus a readonly flag so the UI can
// render imported snapshot keys as display-only. Defaults are
// issued from the single server registry (defaults.go): stored
// entries carry default_value, and defaulted keys that were
// never stored are synthesized with value=default,
// has_value=false, is_default=true so frontends display the
// effective value without hard-coding their own defaults.
// Mount behind RequireAdmin.
func ListHandler(settings *store.Settings) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		entries, err := settings.List(r.Context())
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		type entry struct {
			store.Entry
			Readonly     bool   `json:"readonly,omitempty"`
			DefaultValue string `json:"default_value,omitempty"`
			IsDefault    bool   `json:"is_default,omitempty"`
		}
		out := make([]entry, 0, len(entries)+len(Defaults))
		seen := make(map[string]bool, len(entries))
		for _, e := range entries {
			sp, _ := lookup(e.Key)
			seen[e.Key] = true
			out = append(out, entry{Entry: e, Readonly: sp.readonly,
				DefaultValue: Defaults[e.Key]})
		}
		for key, def := range Defaults {
			if seen[key] {
				continue
			}
			out = append(out, entry{
				Entry:        store.Entry{Key: key, Value: def},
				DefaultValue: def, IsDefault: true})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
		httpx.WriteJSON(w, http.StatusOK, out)
	}
}

// PutHandler serves PUT /api/settings/{key} for whitelisted keys
// only. Secret keys: an empty value leaves the stored secret
// unchanged (masked-form resubmit); {"clear":true} deletes.
// Plain keys: an empty value deletes the key so the built-in
// default applies again (storing "" broke e.g. tmdb_base_url,
// whose default only applies when unset). The guest pair
// (guest_enabled/guest_username) is reconciled before the
// write via disableGuest (see guest.go) so neither port can
// strand the guest account. Mount behind RequireAdmin.
func PutHandler(settings *store.Settings, disableGuest GuestDisabler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		sp, ok := lookup(key)
		if !ok {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": "unknown setting key: " + key})
			return
		}
		var body struct {
			Value            string `json:"value"`
			Secret           bool   `json:"secret"` // legacy, ignored: whitelist decides
			Clear            bool   `json:"clear"`
			Confirm          bool   `json:"confirm"`            // B2 dangerous-direction confirm
			ConfirmOverLimit bool   `json:"confirm_over_limit"` // B3 soft-cap confirm
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if sp.readonly {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": key + " 为只读导入状态，不能修改"})
			return
		}
		ctx := r.Context()
		if key == "guest_enabled" || key == "guest_username" {
			if status, message, proceed := reconcileGuestSetting(
				ctx, settings, disableGuest, key, body.Value, body.Clear); !proceed {
				httpx.WriteJSON(w, status, map[string]string{"error": message})
				return
			}
		}
		if body.Clear {
			oldVal, _ := settings.Get(ctx, key, "")
			if err := settings.Delete(ctx, key); err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
				return
			}
			auditSettingChange(ctx, settings, r, key, oldVal, "", sp.secret, true)
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": true})
			return
		}
		if sp.validate != nil {
			if err := sp.validate(body.Value); err != nil {
				httpx.WriteJSON(w, http.StatusBadRequest,
					map[string]string{"error": key + " " + err.Error()})
				return
			}
		}
		value := strings.TrimSpace(body.Value)
		// B2/B3 server-side confirm gates + B4 audit old value.
		// Secret old values are never read into the audit detail.
		oldStored, _ := settings.Get(ctx, key, "")
		oldPresent := oldStored != ""
		if sp.secret {
			if present, _ := settings.PresentMany(ctx, []string{key}); present[key] {
				oldPresent = true
			}
		}
		oldEffective := effectiveValue(oldStored, oldPresent, key)
		if !(sp.secret && value == "") {
			newEffective := value
			if newEffective == "" && !sp.secret {
				newEffective = Defaults[key] // empty = back to default
			}
			if dangerousChange(key, oldEffective, newEffective) && !body.Confirm {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
					"error": key + " 为危险变更，需二次确认（confirm=true）",
					"code":  "confirm_required"})
				return
			}
			if overSoftCap(key, value) && !body.ConfirmOverLimit {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
					"error": key + " 超过软上限，需二次确认（confirm_over_limit=true）",
					"code":  "confirm_over_limit_required"})
				return
			}
		}
		var err error
		switch {
		case sp.secret && value == "":
			// Never wipe a token because a form was saved untouched.
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "unchanged": true})
			return
		case sp.secret:
			err = settings.SetSecret(ctx, key, value)
		case value == "":
			err = settings.Delete(ctx, key)
		default:
			if boolKeys[key] {
				if boolx.Parse(value, false) {
					value = "1"
				} else {
					value = "0"
				}
			}
			err = settings.Set(ctx, key, value)
		}
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		auditSettingChange(ctx, settings, r, key, oldEffective, value, sp.secret, value == "" && !sp.secret)
		if key == "http_proxy_url" {
			// Web-set proxy applies without restart (empty =
			// fall back to HTTP_PROXY env). A bad value is
			// stored but traffic falls back to env (setter
			// warns without echoing the value).
			_ = httpx.SetProxyOverride(value)
		}
		if key == "tmdb_image_base_url" {
			_ = imagex.SetTMDBImageBaseURL(value)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// legacyKeys are pre-unification spellings still possibly present
// in imported databases. Readers only consult the canonical key;
// UnifyLegacyKeys (startup, idempotent) adopts a legacy value
// when the canonical key is unset, then deletes the legacy row,
// so the two spellings cannot drift apart and no login state is
// lost by dropping the old read fallbacks.
var legacyKeys = []struct {
	legacy, canonical string
	secret            bool
}{
	{"hdhaven_token", "hdhaven_access_token", true},
	{"juying_cookie", "jying_token", true},
	{"tg_admin_ids", "tg_admin_id", false},
	{"subs_interval_sec", "subs_poll_interval_sec", false},
}

// UnifyLegacyKeys folds legacyKeys into their canonical spellings
// (canonical always wins). Returns how many legacy rows were
// removed.
func UnifyLegacyKeys(ctx context.Context, settings *store.Settings) (int, error) {
	removed := 0
	for _, lk := range legacyKeys {
		legacy, _ := settings.Get(ctx, lk.legacy, "")
		if strings.TrimSpace(legacy) == "" {
			continue
		}
		if cur, _ := settings.Get(ctx, lk.canonical, ""); strings.TrimSpace(cur) == "" {
			var err error
			if lk.secret {
				err = settings.SetSecret(ctx, lk.canonical, legacy)
			} else {
				err = settings.Set(ctx, lk.canonical, legacy)
			}
			if err != nil {
				return removed, err
			}
		}
		if err := settings.Delete(ctx, lk.legacy); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
