package mediaweb

// FBZ A+B核心 backend foundation on :8320 (2026-12-21):
// home shelves + library stats, per-user prefs, watch
// history, missing-episode巡检， search terms （热搜/最近）,
// and the read-only logs merge. Management routes proper
// (libraries/rules/settings/users) are mounted in server.go
// via mediaserver.RegisterWeb / settingsapi / accountadmin.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// viewerOf resolves the RuleViewer (admin/ordinary/guest) for
// rule-library visibility; guest口径 matches auth.GuestReadOnly.
func (d Deps) viewerOf(r *http.Request) mediaserver.RuleViewer {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		return mediaserver.RuleViewer{IsGuest: true}
	}
	v := mediaserver.RuleViewer{UserID: u.ID, IsAdmin: u.IsAdmin}
	if u.IsAdmin || d.Settings == nil {
		return v
	}
	vals, err := d.Settings.GetMany(r.Context(),
		[]string{"guest_enabled", "guest_username"})
	if err == nil {
		v.IsGuest = auth.IsGuestAccount(u,
			vals["guest_enabled"], vals["guest_username"])
	}
	return v
}

// --- stats -----------------------------------------------------------

type libraryStat struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Type      string  `json:"type"`
	ItemCount int     `json:"item_count"`
	Share     float64 `json:"share"` // 0..1 of total_items
}

type homeStats struct {
	TotalLibraries int           `json:"total_libraries"`
	TotalItems     int           `json:"total_items"`
	Libraries      []libraryStat `json:"libraries"`
}

func statsFromLibraries(libs []mediaserver.Library) homeStats {
	st := homeStats{TotalLibraries: len(libs), Libraries: []libraryStat{}}
	for _, lib := range libs {
		st.TotalItems += lib.ItemCount
	}
	for _, lib := range libs {
		share := 0.0
		if st.TotalItems > 0 {
			share = float64(lib.ItemCount) / float64(st.TotalItems)
		}
		st.Libraries = append(st.Libraries, libraryStat{
			ID: lib.ID, Name: lib.Name, Type: lib.Type,
			ItemCount: lib.ItemCount, Share: share,
		})
	}
	return st
}

// GET /api/stats — same stats block GET /api/home embeds.
func (d Deps) stats(w http.ResponseWriter, r *http.Request) {
	libs, err := d.Media.ListLibraries(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, statsFromLibraries(libs))
}

// --- home shelves ------------------------------------------------------

type homeShelf struct {
	Key       string             `json:"key"`  // lib-{id} / rule-{id}
	Kind      string             `json:"kind"` // library / rule
	Title     string             `json:"title"`
	LibraryID int64              `json:"library_id,omitempty"`
	RuleID    int64              `json:"rule_id,omitempty"`
	ItemCount int                `json:"item_count"`
	Items     []mediaserver.Item `json:"items"`
}

// homeShelves builds one shelf per visible physical library
// (not home_hidden, sort_order/id order — ListLibraries
// already returns that order) then one per show_home rule
// library visible to the viewer (public + own). Each shelf
// carries its newest 14 items.
func (d Deps) homeShelves(ctx context.Context, libs []mediaserver.Library, v mediaserver.RuleViewer) []homeShelf {
	zero := int64(0)
	// Film/TV only: music/audiobook libraries get no home shelf.
	top := []string{
		mediaserver.ItemMovie, mediaserver.ItemSeries, mediaserver.ItemVideo,
	}
	var shelves []homeShelf
	var filters []mediaserver.ItemFilter
	for _, lib := range libs {
		if lib.HomeHidden || lib.Type == mediaserver.LibraryMusic || lib.Type == mediaserver.LibraryAudiobooks {
			continue
		}
		shelves = append(shelves, homeShelf{
			Key: fmt.Sprintf("lib-%d", lib.ID), Kind: "library",
			Title: lib.Name, LibraryID: lib.ID, ItemCount: lib.ItemCount,
			Items: []mediaserver.Item{},
		})
		filters = append(filters, mediaserver.ItemFilter{
			LibraryID: lib.ID, ParentID: &zero, Types: top,
			Sort: "added_desc", Limit: 14, UserID: v.UserID, SkipTotal: true,
			ExcludeBoxSetMembers: mediaserver.CollapseMarked,
			InjectBoxSets:        mediaserver.CollapseMarked,
		})
	}
	if rules, err := d.Media.ListRuleLibrariesVisible(ctx, v, true); err == nil {
		for _, rl := range rules {
			spec := rl.Rules
			shelves = append(shelves, homeShelf{
				Key: fmt.Sprintf("rule-%d", rl.ID), Kind: "rule",
				Title: rl.Name, RuleID: rl.ID, ItemCount: rl.ItemCount,
				Items: []mediaserver.Item{},
			})
			filters = append(filters, mediaserver.ItemFilter{
				Rule: &spec, Sort: "added_desc", Limit: 14,
				UserID: v.UserID, SkipTotal: true,
				ExcludeBoxSetMembers: mediaserver.CollapseMarked,
				InjectBoxSets:        mediaserver.CollapseMarked,
			})
		}
	} else {
		d.Log.Warn("home rule shelves failed", "err", err)
	}
	// Shelf queries are independent; run them concurrently
	// with a small cap so a many-library home page does not
	// serialise (or stampede the pool).
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range shelves {
		wg.Add(1)
		go func(i int) {
			defer logx.Recover(d.Log, "home-shelf")
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			items, _, err := d.Media.ListItems(ctx, filters[i])
			if err != nil {
				d.Log.Warn("home shelf query failed",
					"shelf", shelves[i].Key, "err", err)
				return
			}
			fillURLs(items)
			d.Media.AttachQualityBadges(ctx, items)
			mediaserver.SlimListItems(items, false)
			if items == nil {
				items = []mediaserver.Item{}
			}
			shelves[i].Items = items
		}(i)
	}
	wg.Wait()
	if shelves == nil {
		shelves = []homeShelf{}
	}
	return shelves
}

// --- prefs -------------------------------------------------------------

var prefKeys = []string{"home", "theme", "recent_searches"}

const prefsMaxBytes = 64 << 10

// validatePrefsBody parses a PUT /api/prefs body: only the
// three known keys, home/theme objects, recent_searches an
// array. Returns the raw per-key values to upsert.
func validatePrefsBody(raw []byte) (map[string]json.RawMessage, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("invalid json: %w", err)
	}
	out := map[string]json.RawMessage{}
	for k, v := range body {
		known := false
		for _, pk := range prefKeys {
			if k == pk {
				known = true
			}
		}
		if !known {
			return nil, fmt.Errorf("unknown prefs key %q", k)
		}
		trimmed := strings.TrimSpace(string(v))
		if k == "recent_searches" {
			if !strings.HasPrefix(trimmed, "[") {
				return nil, fmt.Errorf("recent_searches must be an array")
			}
		} else if !strings.HasPrefix(trimmed, "{") {
			return nil, fmt.Errorf("%s must be an object", k)
		}
		if !json.Valid(v) {
			return nil, fmt.Errorf("%s is not valid json", k)
		}
		out[k] = v
	}
	return out, nil
}

func (d Deps) loadPrefs(ctx context.Context, userID int64) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{
		"home":            json.RawMessage(`{}`),
		"theme":           json.RawMessage(`{}`),
		"recent_searches": json.RawMessage(`[]`),
	}
	rows, err := d.Store.Pool().Query(ctx,
		`SELECT key, value FROM user_prefs WHERE user_id=$1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		if _, ok := out[k]; ok {
			out[k] = json.RawMessage(v)
		}
	}
	return out, rows.Err()
}

// GET /api/prefs — per-user UI prefs with defaults filled.
func (d Deps) getPrefs(w http.ResponseWriter, r *http.Request) {
	prefs, err := d.loadPrefs(r.Context(), uid(r))
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, prefs)
}

// PUT /api/prefs — upserts the provided keys; guest 403
// （访客真只读）, 64KB cap, unknown keys rejected.
func (d Deps) putPrefs(w http.ResponseWriter, r *http.Request) {
	if d.viewerOf(r).IsGuest {
		httpx.WriteJSON(w, 403, map[string]string{
			"error": "访客账号为只读，不能修改"})
		return
	}
	raw, err := readLimitedBody(w, r, prefsMaxBytes)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	vals, err := validatePrefsBody(raw)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	for k, v := range vals {
		if _, err := d.Store.Pool().Exec(r.Context(), `
INSERT INTO user_prefs (user_id, key, value, updated_at)
VALUES ($1, $2, $3::jsonb, now())
ON CONFLICT (user_id, key) DO UPDATE
  SET value=EXCLUDED.value, updated_at=now()`,
			uid(r), k, []byte(v)); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
	}
	prefs, err := d.loadPrefs(r.Context(), uid(r))
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, prefs)
}

func readLimitedBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		return nil, fmt.Errorf("body too large or unreadable (max %d bytes)", max)
	}
	return raw, nil
}

// --- history -----------------------------------------------------------

// historyFilmTV is the 8320 watch-history scope: film/TV
// only. Music/audiobook plays belong to the 8360 music end
// （用户 2026-12-24「音乐库显示，播放器端不显示」; history
// leaked them until 0.10.52). Excluded by item type
// (audio/album/audiobook) or owning library type
// (music/audiobooks), whichever marks it — display filter
// only, play_states rows are untouched.
const historyFilmTV = `
JOIN items i ON i.id=ps.item_id AND i.missing_rounds=0
JOIN libraries l ON l.id=i.library_id
LEFT JOIN items sr ON sr.id=i.series_id
LEFT JOIN items par ON par.id=i.parent_id
WHERE ps.user_id=$1 AND ps.last_played_at IS NOT NULL
  AND i.type NOT IN ('audio','album','audiobook')
  AND l.type NOT IN ('music','audiobooks')`

// historyKey folds plays of the same media into one history
// card (用户 2026-12-25「历史记录同一个媒体显示最后一个
// 记录」): episodes/seasons/the series shell share the
// series key (TMDB-scoped when scraped, so merge shells of
// one show fold too), movie versions share the movie key,
// everything else is its own key. The surviving row is the
// most recently played one, so the card shows that episode /
// version with its own progress and played state.
const historyKey = `CASE
  WHEN i.type='episode' AND sr.tmdb_id > 0
    THEN 'st:' || i.library_id || ':' || sr.tmdb_id
  WHEN i.type='episode' AND i.series_id IS NOT NULL
    THEN 's:' || i.series_id
  WHEN i.type='series' AND i.tmdb_id > 0
    THEN 'st:' || i.library_id || ':' || i.tmdb_id
  WHEN i.type='season' AND par.tmdb_id > 0
    THEN 'st:' || i.library_id || ':' || par.tmdb_id
  WHEN i.type='season' AND i.parent_id IS NOT NULL
    THEN 's:' || i.parent_id
  WHEN i.type='movie' AND i.identity_key <> ''
    THEN 'g:' || i.library_id || ':' || i.identity_key
  WHEN i.type='movie' AND i.tmdb_id > 0
    THEN 'm:' || i.library_id || ':' || i.tmdb_id
  ELSE 'i:' || i.id END`

// GET /api/history?limit&offset — film/TV media the user has
// played, one card per media (latest play wins), most recent
// first. Count and page share the dedupe so total matches.
// Display only: play_states rows are untouched.
func (d Deps) history(w http.ResponseWriter, r *http.Request) {
	limit, offset := pageParams(r, 60, 200)
	ctx := r.Context()
	var total int
	if err := d.Store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM (
		   SELECT DISTINCT `+historyKey+` AS k
		   FROM play_states ps`+historyFilmTV+`) d`,
		uid(r)).Scan(&total); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	rows, err := d.Store.Pool().Query(ctx,
		`SELECT item_id FROM (
		   SELECT DISTINCT ON (`+historyKey+`)
		     ps.item_id, ps.last_played_at
		   FROM play_states ps`+historyFilmTV+`
		   ORDER BY `+historyKey+`,
		     ps.last_played_at DESC, ps.item_id DESC) d
ORDER BY last_played_at DESC, item_id DESC
LIMIT $2 OFFSET $3`, uid(r), limit, offset)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	logRowsClose("history ids", rows)
	items := []mediaserver.Item{}
	if len(ids) > 0 {
		// History deliberately surfaces the most recently
		// played copy (its own progress/state), not the
		// canonical shell; opening it canonicalizes detail.
		items, err = d.Media.GetItemsByIDs(ctx, ids, uid(r))
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		fillURLs(items)
		d.Media.AttachQualityBadges(ctx, items)
		mediaserver.SlimListItems(items, false)
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset,
	})
}

func pageParams(r *http.Request, def, max int) (limit, offset int) {
	limit, offset = def, 0
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, max)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
		offset = n
	}
	return limit, offset
}

// --- missing episodes ----------------------------------------------------

type missingSeason struct {
	Season  int   `json:"season"`
	Missing []int `json:"missing"`
}

type missingSeries struct {
	ID           int64           `json:"id"`
	Name         string          `json:"name"`
	PosterURL    string          `json:"poster_url,omitempty"`
	Year         int             `json:"year,omitempty"`
	MissingCount int             `json:"missing_count"`
	Seasons      []missingSeason `json:"seasons"`
}

// missingEpisodes returns the gaps in 1..max(present).
func missingEpisodes(present []int) []int {
	if len(present) == 0 {
		return nil
	}
	seen := map[int]bool{}
	maxEp := 0
	for _, ep := range present {
		if ep > 0 {
			seen[ep] = true
			if ep > maxEp {
				maxEp = ep
			}
		}
	}
	if maxEp > 5000 {
		// Absurd numbering (absolute-episode anime packs):
		// gaps would be noise, not a巡检 signal.
		return nil
	}
	var missing []int
	for ep := 1; ep <= maxEp; ep++ {
		if !seen[ep] {
			missing = append(missing, ep)
		}
	}
	return missing
}

type missingRow struct {
	seriesID  int64
	name      string
	year      int
	hasPoster bool
	season    int
	episodes  []int
}

// groupMissing folds per-season rows into series entries with
// gaps, worst first, capped at limit series. total counts
// every series with a gap (before the cap).
func groupMissing(rows []missingRow, limit int) ([]missingSeries, int) {
	byID := map[int64]*missingSeries{}
	var order []int64
	for _, row := range rows {
		missing := missingEpisodes(row.episodes)
		if len(missing) == 0 {
			continue
		}
		ms, ok := byID[row.seriesID]
		if !ok {
			ms = &missingSeries{
				ID: row.seriesID, Name: row.name, Year: row.year,
			}
			if row.hasPoster {
				ms.PosterURL = fmt.Sprintf(
					"/api/media/items/%d/poster?w=342", row.seriesID)
			}
			byID[row.seriesID] = ms
			order = append(order, row.seriesID)
		}
		ms.Seasons = append(ms.Seasons, missingSeason{
			Season: row.season, Missing: missing,
		})
		ms.MissingCount += len(missing)
	}
	out := make([]missingSeries, 0, len(order))
	for _, id := range order {
		ms := byID[id]
		sort.Slice(ms.Seasons, func(i, j int) bool {
			return ms.Seasons[i].Season < ms.Seasons[j].Season
		})
		out = append(out, *ms)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MissingCount != out[j].MissingCount {
			return out[i].MissingCount > out[j].MissingCount
		}
		return out[i].Name < out[j].Name
	})
	total := len(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []missingSeries{}
	}
	return out, total
}

// GET /api/missing — 集号缺口巡检： per series/season, episode
// numbers missing below the season's max (merge-group union,
// so duplicate shells do not fabricate gaps).
func (d Deps) missing(w http.ResponseWriter, r *http.Request) {
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT rep.id, rep.name, rep.year, rep.poster_path <> '',
       g.season_no, g.episodes
FROM (
  SELECT CASE WHEN s.tmdb_id>0 THEN s.library_id ELSE 0 END AS lib,
         CASE WHEN s.tmdb_id>0 THEN s.tmdb_id ELSE s.id END AS grp,
         e.season_no,
         array_agg(DISTINCT e.episode_no) AS episodes,
         min(s.id) AS rep_id
  FROM items e
  JOIN items s ON s.id=e.series_id AND s.type='series'
  WHERE e.type='episode' AND e.missing_rounds=0 AND e.episode_no>0
    AND e.season_no>0
    AND s.missing_rounds=0
  GROUP BY lib, grp, e.season_no
) g
JOIN items rep ON rep.id=g.rep_id
ORDER BY rep.name, g.season_no`)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer logRowsClose("missing", rows)
	var mrows []missingRow
	for rows.Next() {
		var row missingRow
		var eps []int32
		if err := rows.Scan(&row.seriesID, &row.name, &row.year,
			&row.hasPoster, &row.season, &eps); err != nil {
			continue
		}
		for _, ep := range eps {
			row.episodes = append(row.episodes, int(ep))
		}
		mrows = append(mrows, row)
	}
	items, total := groupMissing(mrows, 100)
	httpx.WriteJSON(w, 200, map[string]any{
		"items": items, "total": total,
	})
}

// --- search terms --------------------------------------------------------

// recordSearchTerm persists one search asynchronously (never
// blocks or fails the search response).
func (d Deps) recordSearchTerm(userID int64, term string) {
	if userID <= 0 || term == "" || d.Store == nil {
		return
	}
	if len([]rune(term)) > 128 {
		term = string([]rune(term)[:128])
	}
	go func() {
		defer logx.Recover(d.Log, "record-search-term")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.Store.Pool().Exec(ctx,
			`INSERT INTO search_terms (user_id, term) VALUES ($1,$2)`,
			userID, term); err != nil {
			d.Log.Warn("record search term failed", "err", err)
		}
	}()
}

// GET /api/search/hot — {hot:[近30天top10], recent:[我的最近10]}.
func (d Deps) searchHot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hot := []string{}
	rows, err := d.Store.Pool().Query(ctx, `
SELECT term FROM search_terms
WHERE created_at > now() - interval '30 days'
GROUP BY term
ORDER BY count(*) DESC, max(created_at) DESC
LIMIT 10`)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err == nil {
			hot = append(hot, term)
		}
	}
	logRowsClose("search hot", rows)
	recent := []string{}
	rows, err = d.Store.Pool().Query(ctx, `
SELECT term FROM search_terms
WHERE user_id=$1
GROUP BY term
ORDER BY max(created_at) DESC
LIMIT 10`, uid(r))
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err == nil {
			recent = append(recent, term)
		}
	}
	logRowsClose("search recent", rows)
	httpx.WriteJSON(w, 200, map[string]any{"hot": hot, "recent": recent})
}

// --- logs ----------------------------------------------------------------

type logEntry struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // job / scan / checkin
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// GET /api/logs (admin) — merge of job_runs / scan_runs /
// checkin_records, newest 100. Routine successes are hidden
// (same口径 as :8220 global logs): radar/subs-run success rows
// every few minutes flooded the page and made it look
// impossible to clear (2026-12-28 screenshot).
func (d Deps) logs(w http.ResponseWriter, r *http.Request) {
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT id, kind, name, status, error, started_at FROM (
  SELECT id, 'job' AS kind, job AS name, status, error, started_at
  FROM job_runs
  WHERE status <> 'cancelled' AND (status NOT IN ('success','skipped')
    OR (finished_at IS NOT NULL AND finished_at-started_at > interval '60 seconds'))
  UNION ALL
  SELECT id, 'scan', '媒体库扫描 #' || library_id, status, error, started_at
  FROM scan_runs
  WHERE status <> 'cancelled' AND (status <> 'done' OR COALESCE(error,'') <> '')
  UNION ALL
  SELECT id, 'checkin', source,
         CASE WHEN success THEN 'success' ELSE 'failed' END,
         detail, updated_at
  FROM checkin_records
  WHERE NOT success AND source IN ('p115','hdhaven','jying')
) merged
ORDER BY started_at DESC, id DESC
LIMIT 100`)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer logRowsClose("logs", rows)
	items := []logEntry{}
	for rows.Next() {
		var e logEntry
		if err := rows.Scan(&e.ID, &e.Kind, &e.Name, &e.Status,
			&e.Error, &e.StartedAt); err != nil {
			continue
		}
		items = append(items, e)
	}
	httpx.WriteJSON(w, 200, map[string]any{"items": items})
}

// POST /api/logs/clear (admin) — same semantics as :8220
// 清空日志 global: job/scan rows except running, check-in
// rows before today (Asia/Shanghai; today's are the
// idempotency guard). ?dry_run=1 only counts. Play records
// are never touched.
func (d Deps) clearLogs(w http.ResponseWriter, r *http.Request) {
	tables := []struct{ name, cond string }{
		{"job_runs", "(status <> 'running' OR started_at < now() - interval '7 hours')"},
		{"scan_runs", "(status <> 'running' OR started_at < now() - interval '7 hours')"},
		{"checkin_records", "date < (now() AT TIME ZONE 'Asia/Shanghai')::date"},
		{"pt_checkins", "date < (now() AT TIME ZONE 'Asia/Shanghai')::date"},
	}
	out := map[string]any{}
	var total int64
	if r.URL.Query().Get("dry_run") == "1" {
		for _, tb := range tables {
			var n int64
			if err := d.Store.Pool().QueryRow(r.Context(),
				`SELECT count(*) FROM `+tb.name+` WHERE `+tb.cond).Scan(&n); err != nil {
				httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
				return
			}
			out[tb.name] = n
			total += n
		}
		out["total"] = total
		httpx.WriteJSON(w, 200, out)
		return
	}
	tx, err := d.Store.Pool().Begin(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer tx.Rollback(r.Context())
	for _, tb := range tables {
		tag, err := tx.Exec(r.Context(), `DELETE FROM `+tb.name+` WHERE `+tb.cond)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		out[tb.name] = tag.RowsAffected()
		total += tag.RowsAffected()
	}
	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	out["total"] = total
	httpx.WriteJSON(w, 200, out)
}
