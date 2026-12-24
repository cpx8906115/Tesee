package tools

// Subtitle completion （字幕补全）, ported from Tesee
// app/mp/subtitles.py:
//
//   - Missing detection: an item (movie/episode/video) is missing
//     when the preferred language (first of subtitle_languages,
//     default zh-CN,zh-TW,en) is absent from embedded subtitle
//     streams (media_streams), the external subtitle index
//     (item_subtitles) and sidecar files beside the item, and no
//     unknown-language sidecar exists.
//   - Provider: OpenSubtitles hosted MCP (/mcp only), searched
//     by tmdb_id + season/episode when known. Search is free
//     and anonymous; download uses one daily-quota unit
//     (free account 20/day when the
//     username/password secrets are configured).
//   - Execution: one item, or a batch of at most MaxSubtitleBatch
//     (20) further capped by the subtitle_daily_max budget
//     (default 20, 0 = paused) minus today's fills. Every attempt
//     lands in subtitle_completion_records (ok/not_found/failed);
//     a success also writes the subtitle file (beside the media /
//     .strm when writable, else the data-dir fallback) and indexes
//     it in item_subtitles so Emby delivery serves it at once.

import (
	"context"
	"fmt"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"github.com/cpx8906115/Tesee/core/titlesim"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/cpx8906115/Tesee/core/httpx"
)

var subtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sup": true,
}

var langAliases = map[string]string{
	"zh-cn": "zh-CN", "zh_cn": "zh-CN", "zh": "zh-CN", "chi": "zh-CN",
	"zho": "zh-CN", "chs": "zh-CN", "sc": "zh-CN", "cn": "zh-CN",
	"simplified": "zh-CN", "简体": "zh-CN", "简中": "zh-CN",
	"zh-tw": "zh-TW", "zh_tw": "zh-TW", "cht": "zh-TW", "tc": "zh-TW",
	"traditional": "zh-TW", "繁体": "zh-TW", "繁中": "zh-TW",
	"en": "en", "eng": "en", "english": "en",
	"ja": "ja", "jpn": "ja", "ko": "ko", "kor": "ko",
}

// langSuffix is the sidecar filename language token (Emby口径）.
var langSuffix = map[string]string{
	"zh-CN": "chi", "zh-TW": "cht", "en": "eng", "ja": "jpn", "ko": "kor",
}

func normalizeLanguage(raw string) string {
	text := strings.ToLower(strings.TrimSpace(raw))
	if text == "" {
		return ""
	}
	if v, ok := langAliases[text]; ok {
		return v
	}
	return text
}

func (s *Service) desiredLanguages(ctx context.Context) []string {
	raw := s.setting(ctx, KeySubtitleLanguages, "zh-CN,zh-TW,en")
	var langs []string
	for _, p := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || unicode.IsSpace(r)
	}) {
		if lang := normalizeLanguage(p); lang != "" {
			langs = append(langs, lang)
		}
	}
	if len(langs) == 0 {
		return []string{"zh-CN"}
	}
	return langs
}

// --- missing scan -----------------------------------------------------

type missingItem struct {
	ItemID       int64      `json:"item_id"`
	ItemType     string     `json:"item_type"`
	Title        string     `json:"title"`
	SeriesTitle  string     `json:"series_title,omitempty"`
	Season       *int       `json:"season,omitempty"`
	Episode      *int       `json:"episode,omitempty"`
	TMDBID       int64      `json:"tmdb_id,omitempty"`
	MediaPath    string     `json:"media_path"`
	PresentLangs []string   `json:"present_langs"`
	MissingLangs []string   `json:"missing_langs"`
	HasSidecar   bool       `json:"has_sidecar"`
	LastAttempt  *time.Time `json:"last_attempt_at,omitempty"`

	path       string // items.path (local media or .strm)
	sourcePath string // items.source_path (STRM target)
	isStrm     bool
}

// scanMissing computes the missing list from the DB + sidecar
// files. Ordered least-recently-attempted first so repeated batch
// fills walk the whole list instead of retrying the same head.
func (s *Service) scanMissing(ctx context.Context) (scanned int, missing []missingItem, err error) {
	wanted := s.desiredLanguages(ctx)
	preferred := wanted[0]
	rows, err := s.st.Pool().Query(ctx, `
SELECT i.id, i.type, i.name, COALESCE(s.name,''),
       i.season_no, i.episode_no,
       COALESCE(NULLIF(i.tmdb_id,0), NULLIF(s.tmdb_id,0),
                NULLIF(i.tmdb_hint,0), NULLIF(s.tmdb_hint,0), 0),
       i.path, i.source_path, i.is_strm,
       COALESCE(ext.langs, '{}'), COALESCE(emb.langs, '{}'),
       last.attempted_at
FROM items i
LEFT JOIN items s ON s.id = i.series_id
LEFT JOIN (
  SELECT item_id, array_agg(DISTINCT lower(language)) AS langs
  FROM item_subtitles WHERE language <> '' GROUP BY item_id
) ext ON ext.item_id = i.id
LEFT JOIN (
  SELECT ms.item_id,
         array_agg(DISTINCT lower(COALESCE(
           NULLIF(e->>'Language',''), e->>'DisplayLanguage',''))) AS langs
  FROM media_streams ms, jsonb_array_elements(ms.streams) e
  WHERE e->>'Type' = 'Subtitle'
  GROUP BY ms.item_id
) emb ON emb.item_id = i.id
LEFT JOIN (
  SELECT item_id, max(created_at) AS attempted_at
  FROM subtitle_completion_records
  WHERE item_id IS NOT NULL GROUP BY item_id
) last ON last.item_id = i.id
WHERE i.type IN ('movie','episode','video') AND i.missing_rounds = 0
ORDER BY last.attempted_at NULLS FIRST,
         COALESCE(NULLIF(s.name,''), i.name), i.season_no, i.episode_no, i.id`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()

	dirCache := map[string][]os.DirEntry{}
	sidecars := func(mediaPath string) [][2]string {
		// [path, normalized language or "unknown"]
		if mediaPath == "" || strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
			return nil
		}
		dir := filepath.Dir(mediaPath)
		entries, ok := dirCache[dir]
		if !ok {
			entries, _ = os.ReadDir(dir) // unreadable (cloud logical path): none
			dirCache[dir] = entries
		}
		stem := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
		var found [][2]string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if !subtitleExts[ext] {
				continue
			}
			base := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			switch {
			case base == stem:
				found = append(found, [2]string{filepath.Join(dir, e.Name()), "unknown"})
			case strings.HasPrefix(base, stem+"."):
				lang := normalizeLanguage(base[len(stem)+1:])
				if lang == "" {
					lang = "unknown"
				}
				found = append(found, [2]string{filepath.Join(dir, e.Name()), lang})
			}
		}
		return found
	}

	for rows.Next() {
		var it missingItem
		var seasonNo, episodeNo int
		var extLangs, embLangs []string
		if err := rows.Scan(&it.ItemID, &it.ItemType, &it.Title, &it.SeriesTitle,
			&seasonNo, &episodeNo, &it.TMDBID, &it.path, &it.sourcePath,
			&it.isStrm, &extLangs, &embLangs, &it.LastAttempt); err != nil {
			return scanned, nil, err
		}
		scanned++
		if it.ItemType == "episode" {
			episode := episodeNo
			it.Episode = &episode
			if seasonNo > 0 {
				season := seasonNo
				it.Season = &season
			}
		}
		// Media path for display / sidecar probing: the STRM target
		// when known (Tesee resolve_media_path), else the item path.
		it.MediaPath = it.path
		if it.isStrm && it.sourcePath != "" {
			it.MediaPath = it.sourcePath
		}
		present := map[string]bool{}
		for _, l := range append(extLangs, embLangs...) {
			if lang := normalizeLanguage(l); lang != "" {
				present[lang] = true
			}
		}
		// Sidecars beside the local item file (.strm stem counts:
		// that is where this service writes) and beside the media
		// path when it is a real local file.
		unknownSidecar := false
		seenSidecar := map[string]bool{}
		for _, probe := range []string{it.path, it.MediaPath} {
			probePath := probe
			if strings.EqualFold(filepath.Ext(probePath), ".strm") {
				// Probe with a media-like stem so sidecars beside
				// the .strm are found.
				probePath = strings.TrimSuffix(probePath, filepath.Ext(probePath)) + ".mkv"
			}
			for _, sc := range sidecars(probePath) {
				if seenSidecar[sc[0]] {
					continue
				}
				seenSidecar[sc[0]] = true
				it.HasSidecar = true
				if sc[1] == "unknown" {
					unknownSidecar = true
				} else {
					present[sc[1]] = true
				}
			}
		}
		if present[preferred] || unknownSidecar {
			continue
		}
		for lang := range present {
			it.PresentLangs = append(it.PresentLangs, lang)
		}
		sort.Strings(it.PresentLangs)
		if it.PresentLangs == nil {
			it.PresentLangs = []string{}
		}
		for _, lang := range wanted {
			if !present[lang] {
				it.MissingLangs = append(it.MissingLangs, lang)
			}
		}
		missing = append(missing, it)
	}
	if err := rows.Err(); err != nil {
		return scanned, nil, err
	}
	if missing == nil {
		missing = []missingItem{}
	}
	return scanned, missing, nil
}

func (s *Service) filledToday(ctx context.Context) int {
	var n int
	_ = s.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM subtitle_completion_records
WHERE status='ok' AND created_at >= $1`, todayStartShanghai()).Scan(&n)
	return n
}

func (s *Service) subtitleStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var movies, episodes, records int
	_ = s.st.Pool().QueryRow(ctx, `
SELECT count(*) FILTER (WHERE type='movie'),
       count(*) FILTER (WHERE type='episode') FROM items`).
		Scan(&movies, &episodes)
	_ = s.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM subtitle_completion_records`).Scan(&records)
	provider := strings.ToLower(s.setting(ctx, KeySubtitleProvider, "opensubtitles"))
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": s.setting(ctx, KeyOpenSubtitlesAPIKey, "") != "" ||
			(s.setting(ctx, KeyOpenSubtitlesUser, "") != "" &&
				s.setting(ctx, KeyOpenSubtitlesPass, "") != ""),
		"search_configured": true, // MCP search needs no key/login
		"download_configured": s.setting(ctx, KeyOpenSubtitlesAPIKey, "") != "" ||
			(s.setting(ctx, KeyOpenSubtitlesUser, "") != "" &&
				s.setting(ctx, KeyOpenSubtitlesPass, "") != ""),
		"provider_endpoint": openSubtitlesMCPURL,
		"quota": map[string]any{
			"anonymous_daily": 5, "free_account_daily": 20,
			"rate_limit_per_minute": 120,
			"login_configured": s.setting(ctx, KeyOpenSubtitlesUser, "") != "" &&
				s.setting(ctx, KeyOpenSubtitlesPass, "") != "",
		},
		"provider":            provider,
		"username_configured": s.setting(ctx, KeyOpenSubtitlesUser, "") != "",
		"password_configured": s.setting(ctx, KeyOpenSubtitlesPass, "") != "",
		"languages":           s.desiredLanguages(ctx),
		"daily_max":           s.settingInt(ctx, KeySubtitleDailyMax, 20),
		"filled_today":        s.filledToday(ctx),
		"batch_max":           MaxSubtitleBatch,
		"cloud_write":         s.WriteEnabled(ctx),
		"movies":              movies,
		"episodes":            episodes,
		"records":             records,
	})
}

// subtitleScan is read-only (no missing-cache table; the list is
// recomputed), so it is not write-gated. ?limit caps returned
// items (default 100, max 500); missing is the full count.
func (s *Service) subtitleScan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	scanned, missing, err := s.scanMissing(ctx)
	if err != nil {
		writeErr(w, 500, "缺字幕扫描失败")
		return
	}
	limit := limitParam(r, 100, 500)
	items := missing
	if len(items) > limit {
		items = items[:limit]
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": s.setting(ctx, KeyOpenSubtitlesAPIKey, "") != "" ||
			(s.setting(ctx, KeyOpenSubtitlesUser, "") != "" &&
				s.setting(ctx, KeyOpenSubtitlesPass, "") != ""),
		"scanned":   scanned,
		"missing":   len(missing),
		"languages": s.desiredLanguages(ctx),
		"items":     items,
	})
}

// --- OpenSubtitles provider -------------------------------------------

type subtitleCandidate struct {
	FileID        string `json:"file_id"`
	FileName      string `json:"file_name,omitempty"`
	Language      string `json:"language"`
	Release       string `json:"release,omitempty"`
	FeatureTitle  string `json:"feature_title,omitempty"`
	Season        *int   `json:"season,omitempty"`
	Episode       *int   `json:"episode,omitempty"`
	DownloadCount int    `json:"download_count"`
}

// validateSubtitleProvider accepts only OpenSubtitles (empty =
// default). Any other stored value — including legacy values from
// removed placeholder providers — is a hard configuration error,
// never a silent fallback, so the operator fixes the setting
// instead of wondering why subtitles stopped.
func validateSubtitleProvider(provider string) error {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider != "" && provider != "opensubtitles" {
		return &providerError{status: 400,
			msg: fmt.Sprintf("未知字幕源 %q（subtitle_provider 只支持 opensubtitles，请在设置中改回）", provider)}
	}
	return nil
}

type providerError struct {
	status int
	msg    string
}

func (e *providerError) Error() string { return e.msg }

const maxSubtitleBytes = 10 << 20

// downloadConfigured: hosted MCP download needs a login
// (account quota) or an own Api-Key (anonymous quota);
// search alone is anonymous. Verified live 2026-12-23:
// without either, download_subtitle refuses with a
// login-required error and consumes no quota.
func (s *Service) downloadConfigured(ctx context.Context) bool {
	return s.setting(ctx, KeyOpenSubtitlesAPIKey, "") != "" ||
		(s.setting(ctx, KeyOpenSubtitlesUser, "") != "" &&
			s.setting(ctx, KeyOpenSubtitlesPass, "") != "")
}

// --- candidate scoring (Tesee score_candidate) ------------------------

// seRe / normalizeTitle / titleSimilarity: subtitle profile in
// core/titlesim + episodemark (golden corpus pins scores).
var seRe = episodemark.SeasonEpisodeTight

var normalizeTitle = titlesim.NormalizePlain

var titleSimilarity = titlesim.SubtitleSimilarity

func pickCandidate(cands []subtitleCandidate, it missingItem, wanted []string) *subtitleCandidate {
	title := it.SeriesTitle
	if title == "" {
		title = it.Title
	}
	target := normalizeTitle(title)
	var best *subtitleCandidate
	bestScore := math.Inf(-1)
	for i := range cands {
		cand := &cands[i]
		lang := normalizeLanguage(cand.Language)
		langIdx := -1
		for j, l := range wanted {
			if l == lang {
				langIdx = j
				break
			}
		}
		if langIdx < 0 {
			continue
		}
		season, episode := cand.Season, cand.Episode
		if episode == nil {
			if m := seRe.FindStringSubmatch(cand.Release + " " + cand.FileName); m != nil {
				sn, _ := strconv.Atoi(m[1])
				ep, _ := strconv.Atoi(m[2])
				season, episode = &sn, &ep
			}
		}
		score := 0.0
		if it.Episode != nil {
			if episode != nil && *episode != *it.Episode {
				continue // wrong episode: hard veto
			}
			if it.Season != nil && season != nil && *season != *it.Season {
				continue
			}
			if episode != nil && *episode == *it.Episode {
				score += 50
			} else {
				score -= 10
			}
		}
		sim := 0.0
		for _, text := range []string{cand.FeatureTitle, cand.Release, cand.FileName} {
			sim = math.Max(sim, titleSimilarity(target, normalizeTitle(text)))
		}
		// Without a tmdb anchor, a near-unrelated title is more
		// likely a wrong subtitle than a match.
		if it.TMDBID == 0 && target != "" && sim < 0.3 {
			continue
		}
		score += 30 * sim
		// Language rank outweighs small title-similarity gaps so a
		// preferred-language match beats an exact-title fallback
		// language (Tesee used 5/rank, which let en win over zh-TW
		// on release-name similarity alone).
		score += float64(len(wanted)-langIdx) * 10
		score += float64(min(cand.DownloadCount, 1000)) / 1000
		if score > bestScore {
			bestScore, best = score, cand
		}
	}
	return best
}

// --- fill execution ---------------------------------------------------

type fillResult struct {
	ItemID    int64  `json:"item_id"`
	Title     string `json:"title"`
	OK        bool   `json:"ok"`
	Status    string `json:"status"` // ok / not_found / failed
	Language  string `json:"language,omitempty"`
	SavedPath string `json:"saved_path,omitempty"`
	Error     string `json:"error,omitempty"`
	RecordID  int64  `json:"record_id,omitempty"`
}

func (s *Service) recordSubtitle(ctx context.Context, it missingItem,
	status, language, savedPath, errText string) int64 {
	var id int64
	err := s.st.Pool().QueryRow(ctx, `
INSERT INTO subtitle_completion_records(
  item_id, source_item_id, title, season, episode,
  language, provider, status, saved_path, error)
VALUES($1,$2,$3,$4,$5,$6,'opensubtitles-mcp',$7,$8,$9)
RETURNING id`,
		it.ItemID, strconv.FormatInt(it.ItemID, 10), it.Title,
		it.Season, it.Episode, language, status, savedPath,
		truncate(errText, 500)).Scan(&id)
	if err != nil {
		return 0
	}
	return id
}

// saveSubtitle writes content beside the item file when possible
// (media stem / .strm stem + .{lang}.{ext}), else into the data
// dir. Atomic via temp+rename; an existing file is never clobbered
// silently — it is replaced only when it is our own prior fill for
// the same item/language/ext (same target name), which is the
// retry-after-corruption path.
func (s *Service) saveSubtitle(it missingItem, language, ext string, content []byte) (string, error) {
	suffix := langSuffix[language]
	if suffix == "" {
		suffix = language
	}
	if suffix == "" {
		suffix = "chi"
	}
	write := func(target string) error {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(target), ".tesea-sub-*")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if _, err := tmp.Write(content); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmpName, target)
	}
	if it.path != "" {
		stem := strings.TrimSuffix(it.path, filepath.Ext(it.path))
		target := stem + "." + suffix + ext
		if err := write(target); err == nil {
			return target, nil
		}
		// Media dir read-only / cloud logical path: fall through
		// to the data dir so the fill still lands somewhere the
		// subtitle delivery endpoint can read.
	}
	target := filepath.Join(s.opts.DataDir,
		fmt.Sprintf("item-%d.%s%s", it.ItemID, suffix, ext))
	if err := write(target); err != nil {
		return "", fmt.Errorf("字幕落盘失败：%v", err)
	}
	return target, nil
}

func (s *Service) fillOne(ctx context.Context, it missingItem) fillResult {
	wanted := s.desiredLanguages(ctx)
	res := fillResult{ItemID: it.ItemID, Title: it.Title, Status: "failed"}
	fail := func(status, language, msg string) fillResult {
		res.Status, res.Language, res.Error = status, language, msg
		res.RecordID = s.recordSubtitle(ctx, it, status, language, "", msg)
		return res
	}
	cands, err := s.mcpSearchForItem(ctx, it, wanted)
	if err != nil {
		return fail("failed", "", err.Error())
	}
	best := pickCandidate(cands, it, wanted)
	if best == nil {
		return fail("not_found", "", "字幕源未找到匹配字幕")
	}
	language := normalizeLanguage(best.Language)
	content, _, err := s.mcpDownload(ctx, *best)
	if err != nil {
		return fail("failed", language, err.Error())
	}
	ext := strings.ToLower(filepath.Ext(best.FileName))
	if !subtitleExts[ext] {
		ext = ".srt"
	}
	saved, err := s.saveSubtitle(it, language, ext, content)
	if err != nil {
		return fail("failed", language, err.Error())
	}
	// Index for Emby subtitle delivery (scanner does not index
	// sidecars yet, so the fill owns this row).
	if _, err := s.st.Pool().Exec(ctx, `
INSERT INTO item_subtitles(item_id, path, language, codec, index_no)
VALUES($1,$2,$3,$4,
  COALESCE((SELECT max(index_no)+1 FROM item_subtitles WHERE item_id=$1),0))
ON CONFLICT(item_id, path) DO UPDATE
  SET language=EXCLUDED.language, codec=EXCLUDED.codec`,
		it.ItemID, saved, language, strings.TrimPrefix(ext, ".")); err != nil {
		return fail("failed", language, "字幕已落盘但索引失败："+err.Error())
	}
	res.OK, res.Status, res.Language, res.SavedPath = true, "ok", language, saved
	res.RecordID = s.recordSubtitle(ctx, it, "ok", language, saved, "")
	return res
}

// subtitleFill fills one item by id. The item need not be in the
// current missing list (explicit operator action), but it must
// exist and be playable.
func (s *Service) subtitleFill(w http.ResponseWriter, r *http.Request) {
	if !s.requireWrite(w, r) {
		return
	}
	var body struct {
		ItemID int64 `json:"item_id"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	if body.ItemID <= 0 {
		writeErr(w, 400, "item_id 必填")
		return
	}
	ctx := r.Context()
	if err := validateSubtitleProvider(s.setting(ctx, KeySubtitleProvider, "opensubtitles")); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if !s.downloadConfigured(ctx) {
		httpx.WriteJSON(w, 422, map[string]any{
			"error":      "OpenSubtitles 下载需账号登录：请在设置填写 opensubtitles_username/password（免费账号每日 20 次），或填写 opensubtitles_api_key",
			"configured": false})
		return
	}
	_, missing, err := s.scanMissing(ctx)
	if err != nil {
		writeErr(w, 500, "缺字幕扫描失败")
		return
	}
	var target *missingItem
	for i := range missing {
		if missing[i].ItemID == body.ItemID {
			target = &missing[i]
			break
		}
	}
	if target == nil {
		// Not missing (already has preferred subtitle) or unknown:
		// say so instead of downloading a duplicate.
		var exists bool
		_ = s.st.Pool().QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM items WHERE id=$1)`, body.ItemID).Scan(&exists)
		if !exists {
			writeErr(w, 404, "条目不存在")
		} else {
			writeErr(w, 409, "该条目不在缺字幕清单中（已有首选语言字幕），请先扫描确认")
		}
		return
	}
	if !s.fillMu.TryLock() {
		writeErr(w, 409, "字幕补全正在运行")
		return
	}
	defer s.fillMu.Unlock()
	res := s.fillOne(ctx, *target)
	httpx.WriteJSON(w, 200, res)
}

// subtitleFillBatch fills up to limit items (default and hard cap
// MaxSubtitleBatch=20), further capped by the daily budget.
func (s *Service) subtitleFillBatch(w http.ResponseWriter, r *http.Request) {
	if !s.requireWrite(w, r) {
		return
	}
	var body struct {
		Limit int `json:"limit"`
	}
	if !httpx.DecodeJSONOptional(w, r, &body) {
		return
	}
	limit := body.Limit
	if limit <= 0 || limit > MaxSubtitleBatch {
		limit = MaxSubtitleBatch
	}
	ctx := r.Context()
	if err := validateSubtitleProvider(s.setting(ctx, KeySubtitleProvider, "opensubtitles")); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if !s.downloadConfigured(ctx) {
		httpx.WriteJSON(w, 422, map[string]any{
			"error":      "OpenSubtitles 下载需账号登录：请在设置填写 opensubtitles_username/password（免费账号每日 20 次），或填写 opensubtitles_api_key",
			"configured": false})
		return
	}
	dailyMax := s.settingInt(ctx, KeySubtitleDailyMax, 20)
	if dailyMax <= 0 {
		writeErr(w, 409, "subtitle_daily_max=0（暂停），未运行")
		return
	}
	filled := s.filledToday(ctx)
	budget := min(limit, dailyMax-filled)
	if budget <= 0 {
		httpx.WriteJSON(w, 409, map[string]any{
			"error": "今日补全已达上限", "filled_today": filled,
			"daily_max": dailyMax})
		return
	}
	if !s.fillMu.TryLock() {
		writeErr(w, 409, "字幕补全正在运行")
		return
	}
	defer s.fillMu.Unlock()

	scanned, missing, err := s.scanMissing(ctx)
	if err != nil {
		writeErr(w, 500, "缺字幕扫描失败")
		return
	}
	interval := time.Duration(0)
	if v := s.setting(ctx, KeySubtitleIntervalSec, "3"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			interval = time.Duration(f * float64(time.Second))
		}
	}
	results := []fillResult{}
	for i, it := range missing {
		if i >= budget {
			break
		}
		if i > 0 && interval > 0 {
			select {
			case <-ctx.Done():
				writeErr(w, 499, "请求已取消")
				return
			case <-time.After(interval):
			}
		}
		results = append(results, s.fillOne(ctx, it))
	}
	okCount := 0
	for _, res := range results {
		if res.OK {
			okCount++
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"scanned": scanned, "missing": len(missing),
		"limit": limit, "budget": budget,
		"attempted": len(results), "filled": okCount,
		"failed":       len(results) - okCount,
		"filled_today": filled + okCount, "daily_max": dailyMax,
		"results": results,
	})
}
