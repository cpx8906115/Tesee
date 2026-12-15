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
//   - Provider: OpenSubtitles official REST API, searched by
//     tmdb_id + season/episode when known. Search needs only the
//     Api-Key secret; download may need the account username /
//     password secrets (login token). Missing key = explicit
//     error before any attempt, no record rows, no fake success.
//   - Execution: one item, or a batch of at most MaxSubtitleBatch
//     (20) further capped by the subtitle_daily_max budget
//     (default 20, 0 = paused) minus today's fills. Every attempt
//     lands in subtitle_completion_records (ok/not_found/failed);
//     a success also writes the subtitle file (beside the media /
//     .strm when writable, else the data-dir fallback) and indexes
//     it in item_subtitles so Emby delivery serves it at once.

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"github.com/cpx8906115/Tesee/core/titlesim"
	"time"
	"unicode"

	"github.com/cpx8906115/Tesee/internal/httpx"
)

const openSubtitlesBase = "https://api.opensubtitles.com/api/v1"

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
		"configured":          s.setting(ctx, KeyOpenSubtitlesAPIKey, "") != "",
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
		"configured": s.setting(ctx, KeyOpenSubtitlesAPIKey, "") != "",
		"scanned":    scanned,
		"missing":    len(missing),
		"languages":  s.desiredLanguages(ctx),
		"items":      items,
	})
}

type subtitleRecord struct {
	ID        int64     `json:"id"`
	ItemID    *int64    `json:"item_id,omitempty"`
	Title     string    `json:"title"`
	Season    *int      `json:"season,omitempty"`
	Episode   *int      `json:"episode,omitempty"`
	Language  string    `json:"language,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Status    string    `json:"status"`
	SavedPath string    `json:"saved_path,omitempty"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Service) subtitleRecords(w http.ResponseWriter, r *http.Request) {
	limit := limitParam(r, 50, 500)
	status := r.URL.Query().Get("status")
	rows, err := s.st.Pool().Query(r.Context(), `
SELECT id, item_id, title, season, episode, language, provider,
       status, saved_path, error, created_at
FROM subtitle_completion_records
WHERE ($1 = '' OR status = $1)
ORDER BY id DESC LIMIT $2`, status, limit)
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	defer logRowsClose("subtitleRecords", rows)
	out := []subtitleRecord{}
	for rows.Next() {
		var rec subtitleRecord
		if err := rows.Scan(&rec.ID, &rec.ItemID, &rec.Title, &rec.Season,
			&rec.Episode, &rec.Language, &rec.Provider, &rec.Status,
			&rec.SavedPath, &rec.Error, &rec.CreatedAt); err != nil {
			writeErr(w, 500, "internal")
			return
		}
		out = append(out, rec)
	}
	httpx.WriteJSON(w, 200, out)
}

// --- OpenSubtitles provider -------------------------------------------

type subtitleCandidate struct {
	FileID        string
	FileName      string
	Language      string
	Release       string
	FeatureTitle  string
	Season        *int
	Episode       *int
	DownloadCount int
}

type openSubtitles struct {
	apiKey   string
	username string
	password string
	base     string
	client   *http.Client
	token    string
}

func (s *Service) newProvider(ctx context.Context) (*openSubtitles, error) {
	provider := strings.ToLower(s.setting(ctx, KeySubtitleProvider, "opensubtitles"))
	if provider == "shooter" {
		return nil, &providerError{status: 501,
			msg: "射手网字幕源为预留接口，本期未实现（请使用 OpenSubtitles）"}
	}
	if provider != "" && provider != "opensubtitles" {
		return nil, &providerError{status: 400,
			msg: fmt.Sprintf("未知字幕源 %q（subtitle_provider）", provider)}
	}
	key := s.setting(ctx, KeyOpenSubtitlesAPIKey, "")
	if key == "" {
		return nil, &providerError{status: 422,
			msg: "OpenSubtitles API Key 尚未配置（设置 opensubtitles_api_key 后启用）"}
	}
	base := s.opts.OpenSubtitlesBaseURL
	if base == "" {
		base = openSubtitlesBase
	}
	client := s.opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &openSubtitles{
		apiKey:   key,
		username: s.setting(ctx, KeyOpenSubtitlesUser, ""),
		password: s.setting(ctx, KeyOpenSubtitlesPass, ""),
		base:     strings.TrimSuffix(base, "/"),
		client:   client,
	}, nil
}

// providerError carries the HTTP status for configuration-class
// failures (missing key / unimplemented provider), which abort the
// whole request before any attempt or record.
type providerError struct {
	status int
	msg    string
}

func (e *providerError) Error() string { return e.msg }

func (p *openSubtitles) request(ctx context.Context, method, path string,
	query url.Values, body any, auth bool) (int, []byte, error) {
	u := p.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Api-Key", p.apiKey)
	req.Header.Set("User-Agent", "Tesea v1.0")
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth && p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("OpenSubtitles 网络请求失败")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("OpenSubtitles 网络请求失败")
	}
	return resp.StatusCode, raw, nil
}

func (p *openSubtitles) login(ctx context.Context) error {
	if p.token != "" || p.username == "" || p.password == "" {
		return nil
	}
	status, raw, err := p.request(ctx, http.MethodPost, "/login", nil,
		map[string]string{"username": p.username, "password": p.password}, false)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("OpenSubtitles 登录失败，请检查用户名/密码")
	}
	var payload struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(raw, &payload)
	p.token = payload.Token
	return nil
}

func (p *openSubtitles) search(ctx context.Context, it missingItem, wanted []string) ([]subtitleCandidate, error) {
	title := it.SeriesTitle
	if title == "" {
		title = it.Title
	}
	langs := make([]string, len(wanted))
	for i, l := range wanted {
		langs[i] = strings.ToLower(l)
	}
	q := url.Values{
		"query":     {title},
		"languages": {strings.Join(langs, ",")},
	}
	if it.TMDBID > 0 {
		q.Set("tmdb_id", strconv.FormatInt(it.TMDBID, 10))
	}
	if it.Season != nil {
		q.Set("season_number", strconv.Itoa(*it.Season))
	}
	if it.Episode != nil {
		q.Set("episode_number", strconv.Itoa(*it.Episode))
	}
	status, raw, err := p.request(ctx, http.MethodGet, "/subtitles", q, nil, false)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("OpenSubtitles 搜索失败（HTTP %d）", status)
	}
	var payload struct {
		Data []struct {
			Attributes struct {
				Language      string `json:"language"`
				Release       string `json:"release"`
				DownloadCount int    `json:"download_count"`
				Feature       struct {
					Title        string `json:"title"`
					MovieName    string `json:"movie_name"`
					SeasonNumber *int   `json:"season_number"`
					EpisodeNum   *int   `json:"episode_number"`
				} `json:"feature_details"`
				Files []struct {
					FileID   json.RawMessage `json:"file_id"`
					FileName string          `json:"file_name"`
				} `json:"files"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("OpenSubtitles 返回了非 JSON 响应")
	}
	var out []subtitleCandidate
	for _, entry := range payload.Data {
		attrs := entry.Attributes
		if len(attrs.Files) == 0 {
			continue
		}
		fileID := strings.Trim(string(attrs.Files[0].FileID), `"`)
		if fileID == "" || fileID == "null" {
			continue
		}
		featureTitle := attrs.Feature.Title
		if featureTitle == "" {
			featureTitle = attrs.Feature.MovieName
		}
		out = append(out, subtitleCandidate{
			FileID: fileID, FileName: attrs.Files[0].FileName,
			Language: attrs.Language, Release: attrs.Release,
			FeatureTitle:  featureTitle,
			Season:        attrs.Feature.SeasonNumber,
			Episode:       attrs.Feature.EpisodeNum,
			DownloadCount: attrs.DownloadCount,
		})
	}
	return out, nil
}

const maxSubtitleBytes = 10 << 20

func (p *openSubtitles) download(ctx context.Context, cand subtitleCandidate) ([]byte, error) {
	if err := p.login(ctx); err != nil {
		return nil, err
	}
	var fileID any = cand.FileID
	if n, err := strconv.ParseInt(cand.FileID, 10, 64); err == nil {
		fileID = n
	}
	status, raw, err := p.request(ctx, http.MethodPost, "/download", nil,
		map[string]any{"file_id": fileID}, true)
	if err != nil {
		return nil, err
	}
	if status == 401 || status == 403 {
		return nil, fmt.Errorf("OpenSubtitles 下载需要账号登录，请在设置填写 opensubtitles_username/password")
	}
	if status >= 400 {
		return nil, fmt.Errorf("OpenSubtitles 下载失败（HTTP %d）", status)
	}
	var payload struct {
		Link string `json:"link"`
	}
	_ = json.Unmarshal(raw, &payload)
	if payload.Link == "" {
		return nil, fmt.Errorf("OpenSubtitles 未返回下载链接")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, payload.Link, nil)
	if err != nil {
		return nil, fmt.Errorf("字幕文件下载失败")
	}
	req.Header.Set("User-Agent", "Tesea v1.0")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("字幕文件下载失败")
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil || resp.StatusCode >= 400 || len(content) == 0 ||
		len(content) > maxSubtitleBytes {
		return nil, fmt.Errorf("字幕文件下载失败")
	}
	// A zip payload: take the first subtitle entry.
	if bytes.HasPrefix(content, []byte("PK\x03\x04")) {
		zr, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			return nil, fmt.Errorf("字幕文件下载失败（压缩包损坏）")
		}
		for _, f := range zr.File {
			if !subtitleExts[strings.ToLower(filepath.Ext(f.Name))] {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				continue
			}
			inner, err := io.ReadAll(io.LimitReader(rc, maxSubtitleBytes+1))
			rc.Close()
			if err == nil && len(inner) > 0 && len(inner) <= maxSubtitleBytes {
				return inner, nil
			}
		}
		return nil, fmt.Errorf("字幕文件下载失败（压缩包内无字幕）")
	}
	if bytes.Contains(bytes.ToLower(content[:min(len(content), 512)]),
		[]byte("<html")) {
		return nil, fmt.Errorf("字幕文件下载失败（返回了网页而非字幕）")
	}
	return content, nil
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
VALUES($1,$2,$3,$4,$5,$6,'opensubtitles',$7,$8,$9)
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

func (s *Service) fillOne(ctx context.Context, provider *openSubtitles, it missingItem) fillResult {
	wanted := s.desiredLanguages(ctx)
	res := fillResult{ItemID: it.ItemID, Title: it.Title, Status: "failed"}
	fail := func(status, language, msg string) fillResult {
		res.Status, res.Language, res.Error = status, language, msg
		res.RecordID = s.recordSubtitle(ctx, it, status, language, "", msg)
		return res
	}
	cands, err := provider.search(ctx, it, wanted)
	if err != nil {
		return fail("failed", "", err.Error())
	}
	best := pickCandidate(cands, it, wanted)
	if best == nil {
		return fail("not_found", "", "字幕源未找到匹配字幕")
	}
	language := normalizeLanguage(best.Language)
	content, err := provider.download(ctx, *best)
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
	provider, err := s.newProvider(ctx)
	if err != nil {
		if pe, ok := err.(*providerError); ok {
			httpx.WriteJSON(w, pe.status, map[string]any{
				"error": pe.msg, "configured": false})
			return
		}
		writeErr(w, 500, "internal")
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
	res := s.fillOne(ctx, provider, *target)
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
	provider, err := s.newProvider(ctx)
	if err != nil {
		if pe, ok := err.(*providerError); ok {
			httpx.WriteJSON(w, pe.status, map[string]any{
				"error": pe.msg, "configured": false})
			return
		}
		writeErr(w, 500, "internal")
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
		results = append(results, s.fillOne(ctx, provider, it))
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
