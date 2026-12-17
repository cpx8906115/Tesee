package web

// Read APIs backing the Web UI pages that had no endpoint yet:
// system status (dashboard compact card), records, global logs,
// downloads, and web-player helpers (versions/next/stream/progress).
// Management reads/writes are admin-only (:8220 surface);
// ordinary media reads and per-user playback state stay behind
// plain cookie auth so non-admin accounts keep browsing/playing.

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// logRowsClose closes rows and logs a mid-iteration error
// (rows.Err) that plain `defer rows.Close()` hid.
func logRowsClose(what string, rows pgx.Rows) {
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Default().Warn("rows iteration incomplete", "what", what, "err", err)
	}
}

func (d Deps) registerAPI(mux *http.ServeMux) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAuth(fn))
	}
	regAdmin := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAdmin(fn))
	}
	// Admin-only: host/system status, cross-user records and
	// logs, downloads, scheduler, archive tasks, playback-cache
	// inspection and unlock-pending recovery.
	regAdmin("GET /api/system-status", d.systemStatus)
	regAdmin("GET /api/records", d.records)
	regAdmin("POST /api/records/clear", d.clearRecords)
	regAdmin("POST /api/playback/cache/clear", d.clearPlaybackCache)
	regAdmin("GET /api/logs", d.logs)
	regAdmin("POST /api/logs/clear", d.clearLogs)
	regAdmin("GET /api/scheduler", d.schedulerStatus)
	regAdmin("GET /api/downloads", d.downloads)
	// Discover (TMDB trending + in-library flags) and recognize
	// (name parse + library match) are ordinary media reads with
	// no sensitive payload; non-admin accounts use them normally,
	// so they stay RequireAuth. Subscribing from discover goes
	// through the admin-only subs API.
	reg("GET /api/discover", d.discover)
	regAdmin("GET /api/archive-tasks", d.archiveTasks)
	// /api/subtitles/* and /api/rapid/* are registered by
	// internal/tools (execution backend) from web.Register.
	reg("POST /api/recognize", d.recognize)
	regAdmin("GET /api/playback/cache", d.playbackCache)
	// Manual unlock-pending recovery (recovery.go); archive
	// orphan endpoints are registered by internal/archiveexec
	// from web.Register.
	regAdmin("GET /api/unlock/pending", d.unlockPending)
	regAdmin("POST /api/unlock/pending/{id}/resolve", d.unlockResolvePending)
	if d.Media == nil {
		return
	}
	// Web player: ordinary media read/playback, per-user state.
	reg("GET /api/media/items/{id}/versions", d.versions)
	reg("GET /api/media/items/{id}/next", d.nextEpisode)
	reg("GET /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		d.Media.StreamItem(w, r, pathID(r), 0)
	})
	reg("HEAD /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		d.Media.StreamItem(w, r, pathID(r), 0)
	})
	reg("POST /api/media/items/{id}/progress", d.progress)
	reg("POST /api/media/items/{id}/played", d.played)
}

func pathID(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

// --- dashboard system card -------------------------------------------

func procMem() (total, avail uint64) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = v * 1024
		case "MemAvailable:":
			avail = v * 1024
		}
	}
	return total, avail
}

func loadAvg() float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

func diskUsage(path string) (total, free uint64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	return st.Blocks * uint64(st.Bsize), st.Bavail * uint64(st.Bsize)
}

// statusCache singleflights the DB-derived part of system-status:
// the dashboard polls every 30s per tab and Stats is a full-table
// GROUP BY; concurrent tabs previously each ran 8 queries. TTL
// 25s aligns with the 30s poll (a 10s TTL meant nearly every
// poll re-ran the queries); volatile fields (load/mem/uptime)
// are never cached.
type statusCache struct {
	mu   sync.Mutex
	at   time.Time
	data map[string]any
}

const statusCacheTTL = 25 * time.Second

func (d Deps) statusData(ctx context.Context) map[string]any {
	c := d.status
	if c == nil {
		c = &statusCache{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data != nil && time.Since(c.at) < statusCacheTTL {
		return c.data
	}
	counts := map[string]int{}
	if d.Media != nil {
		counts, _ = d.Media.Stats(ctx)
	}
	// One round trip for all badge counters; date predicates are
	// ranges (index-friendly) instead of created_at::date casts.
	var subsFollowing, subsTotal, ptSites, unlocksToday, todayPlay, pendingTotal int
	if err := d.Store.Pool().QueryRow(ctx, `
WITH day AS (
  SELECT (date_trunc('day', now() AT TIME ZONE 'Asia/Shanghai')
          AT TIME ZONE 'Asia/Shanghai') AS lo)
SELECT
  (SELECT count(*) FROM subscriptions WHERE status='following'),
  (SELECT count(*) FROM subscriptions),
  (SELECT count(*) FROM pt_sites WHERE enabled),
  (SELECT count(*) FROM unlock_ledger, day
    WHERE updated_at >= day.lo AND updated_at < day.lo + interval '1 day'
      AND points > 0
      AND status IN ('pending','unlocked','charged_no_link')),
  (SELECT count(*) FROM play_records, day
    WHERE event='start'
      AND created_at >= day.lo AND created_at < day.lo + interval '1 day'),
  (SELECT count(*) FROM archive_records WHERE status='failed' AND NOT hidden)
  + (SELECT count(*) FROM transfer_records WHERE status='pending' AND NOT hidden)
  + (SELECT count(*) FROM unlock_ledger
      WHERE status IN ('pending','charged_no_link') AND NOT hidden)
  + (SELECT count(*) FROM archive_orphans WHERE status='open')
  + (SELECT count(*) FROM qb_archive_state WHERE status='failed')`).
		Scan(&subsFollowing, &subsTotal, &ptSites, &unlocksToday, &todayPlay, &pendingTotal); err != nil {
		slog.Default().Warn("status counters query failed", "err", err)
	}
	writeEnabled, _ := d.Settings.Get(ctx, "cloud_write_enabled", "0")
	schema, _ := d.Store.SchemaVersion(ctx)
	c.data = map[string]any{
		"schema":         schema,
		"items":          counts,
		"subs_following": subsFollowing,
		"subs_total":     subsTotal,
		"pt_sites":       ptSites,
		"unlocks_today":  unlocksToday,
		"today_play":     todayPlay,
		"pending_total":  pendingTotal,
		"cloud_write":    boolx.Parse(writeEnabled, false),
	}
	c.at = time.Now()
	return c.data
}

func (d Deps) systemStatus(w http.ResponseWriter, r *http.Request) {
	memTotal, memAvail := procMem()
	diskTotal, diskFree := diskUsage("/data")
	if diskTotal == 0 {
		diskTotal, diskFree = diskUsage("/")
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out := map[string]any{
		"version":     d.Version,
		"uptime_sec":  int(time.Since(d.Started).Seconds()),
		"load1":       loadAvg(),
		"cpus":        runtime.NumCPU(),
		"mem_total":   memTotal,
		"mem_used":    memTotal - memAvail,
		"disk_total":  diskTotal,
		"disk_used":   diskTotal - diskFree,
		"process_rss": ms.Sys,
		"server_time": time.Now().Format(time.RFC3339),
	}
	for k, v := range d.statusData(r.Context()) {
		out[k] = v
	}
	httpx.WriteJSON(w, 200, out)
}

// --- records / logs / downloads ---------------------------------------

type recordRow struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Detail    string    `json:"detail,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// records aggregates transfer/unlock/archive/play rows. ?kind=
// transfer|unlock|archive|play (default all), newest first.
func (d Deps) records(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	limit := 100
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	queries := map[string]string{
		"transfer": `SELECT id,'transfer',title,status,
			drive || ' ' || target_path, created_at
			FROM transfer_records WHERE NOT hidden`,
		"unlock": `SELECT id,'unlock',title,status,
			source || ' ' || points || '分', created_at
			FROM unlock_ledger WHERE NOT hidden`,
		"archive": `SELECT id,'archive',title,status,
			drive || ' ' || target_path, created_at
			FROM archive_records WHERE NOT hidden`,
		"play": `SELECT p.id,'play',COALESCE(i.name,''),p.event,
			p.client, p.created_at
			FROM play_records p LEFT JOIN items i ON i.id=p.item_id`,
	}
	var parts []string
	if q, ok := queries[kind]; ok {
		parts = []string{q}
	} else {
		for _, k := range []string{"transfer", "unlock", "archive", "play"} {
			parts = append(parts, queries[k])
		}
	}
	// Inner LIMIT per branch: without it every UNION branch scans
	// its whole table before the outer sort/limit.
	for i, part := range parts {
		parts[i] = "SELECT * FROM (" + part +
			" ORDER BY 6 DESC LIMIT " + strconv.Itoa(limit) + ") b"
	}
	q := strings.Join(parts, " UNION ALL ") +
		" ORDER BY created_at DESC LIMIT " + strconv.Itoa(limit)
	rows, err := d.Store.Pool().Query(r.Context(), q)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer logRowsClose("records", rows)
	out := []recordRow{}
	for rows.Next() {
		var rec recordRow
		if err := rows.Scan(&rec.ID, &rec.Kind, &rec.Title, &rec.Status,
			&rec.Detail, &rec.CreatedAt); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		out = append(out, rec)
	}
	httpx.WriteJSON(w, 200, out)
}

// clearRecords one-click clears play or archive records.
// ?kind=play|archive; ?dry_run=1 only reports the count so the UI
// can confirm with the exact number first. Play records are pure
// history (progress lives in play_states) and are deleted, matching
// Tesee; archive records are soft-hidden so the archive ledger
// (anti-duplicate / conflict checks) is retained. This is a local
// records operation, not a cloud write, so it is not gated on
// cloud_write_enabled.
func (d Deps) clearRecords(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	var countQ, clearQ string
	switch kind {
	case "play":
		countQ = `SELECT count(*) FROM play_records`
		clearQ = `DELETE FROM play_records`
	case "archive":
		countQ = `SELECT count(*) FROM archive_records WHERE NOT hidden`
		clearQ = `UPDATE archive_records SET hidden=TRUE WHERE NOT hidden`
	default:
		httpx.WriteJSON(w, 400, map[string]string{"error": "kind must be play or archive"})
		return
	}
	if r.URL.Query().Get("dry_run") == "1" {
		var n int64
		if err := d.Store.Pool().QueryRow(r.Context(), countQ).Scan(&n); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]any{"kind": kind, "count": n, "dry_run": true})
		return
	}
	tag, err := d.Store.Pool().Exec(r.Context(), clearQ)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"kind": kind, "cleared": tag.RowsAffected()})
}

// clearPlaybackCache empties the in-memory direct-URL cache
// (Resolver.ClearCache).
func (d Deps) clearPlaybackCache(w http.ResponseWriter, r *http.Request) {
	cleared := 0
	if d.Media != nil && d.Media.PlaybackResolver() != nil {
		cleared = d.Media.PlaybackResolver().ClearCache()
	}
	httpx.WriteJSON(w, 200, map[string]any{"cleared": cleared})
}

// logs aggregates job runs, scan runs, check-ins (cloud + PT).
// Routine job completions (qb-archive every minute, archive-poll
// every 5) are hidden by default so they cannot flood the page;
// failures and slow runs (>60s) always show. Pass
// ?include_routine=1 to see everything.
func (d Deps) logs(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	// Fetch deeper than the page size so same-cause merging below
	// still fills the page (one fault repeating every minute used
	// to occupy the whole 100-row window).
	fetch := limit * 5
	if fetch > 500 {
		fetch = 500
	}
	lim := strconv.Itoa(fetch)
	jobWhere := `WHERE status NOT IN ('success','skipped')
  OR (finished_at IS NOT NULL AND finished_at-started_at > interval '60 seconds')`
	scanWhere := `WHERE status <> 'done' OR COALESCE(error,'') <> ''`
	if r.URL.Query().Get("include_routine") == "1" {
		jobWhere = ""
		scanWhere = ""
	}
	q := `
SELECT * FROM (SELECT id,'job',job,status,error,started_at FROM job_runs
  ` + jobWhere + `
  ORDER BY started_at DESC LIMIT ` + lim + `) b1
UNION ALL
SELECT * FROM (SELECT id,'scan','库 '||library_id,status,
  '发现 '||seen||' · 新增 '||added||' · 移除 '||removed||' · 缺失 '||missing||' '||COALESCE(error,''),started_at FROM scan_runs
  ` + scanWhere + `
  ORDER BY started_at DESC LIMIT ` + lim + `) b2
UNION ALL
SELECT * FROM (SELECT id,'checkin',source,CASE WHEN success THEN 'ok' ELSE 'failed' END,
  detail,updated_at FROM checkin_records
  ORDER BY updated_at DESC LIMIT ` + lim + `) b3
UNION ALL
SELECT * FROM (SELECT c.id,'pt-checkin',COALESCE(s.name,''),
  CASE WHEN c.success THEN 'ok' ELSE 'failed' END,
  c.detail,c.created_at FROM pt_checkins c
  LEFT JOIN pt_sites s ON s.id=c.site_id
  ORDER BY c.created_at DESC LIMIT ` + lim + `) b4
ORDER BY 6 DESC LIMIT ` + lim
	rows, err := d.Store.Pool().Query(r.Context(), q)
	if err != nil {
		slog.Default().Warn("logs query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "日志查询失败"})
		return
	}
	defer rows.Close()
	out := []recordRow{}
	for rows.Next() {
		var rec recordRow
		if err := rows.Scan(&rec.ID, &rec.Kind, &rec.Title, &rec.Status,
			&rec.Detail, &rec.CreatedAt); err != nil {
			slog.Default().Warn("record scan failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "日志查询失败"})
			return
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		slog.Default().Warn("logs rows incomplete", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "日志查询失败"})
		return
	}
	httpx.WriteJSON(w, 200, mergeLogRows(out, limit))
}

// mergeLogRows collapses same-cause rows (kind+title+status+detail)
// into the newest one with a ×N suffix, preserving order, then
// truncates to limit.
func mergeLogRows(rows []recordRow, limit int) []recordRow {
	type key struct{ kind, title, status, detail string }
	counts := map[key]int{}
	order := []recordRow{}
	seen := map[key]int{}
	for _, r := range rows {
		k := key{r.Kind, r.Title, r.Status, r.Detail}
		counts[k]++
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = len(order)
		order = append(order, r)
	}
	for k, n := range counts {
		if n > 1 {
			i := seen[k]
			if order[i].Detail != "" {
				order[i].Detail += " "
			}
			order[i].Detail += "（×" + strconv.Itoa(n) + "）"
		}
	}
	if len(order) > limit {
		order = order[:limit]
	}
	return order
}

// schedulerStatus lists registered jobs with last-success and
// next-run times for the logs page. Last success is persisted
// (sched_last_success_<job>), so it survives restarts.
func (d Deps) schedulerStatus(w http.ResponseWriter, r *http.Request) {
	type jobRow struct {
		Name        string     `json:"name"`
		Running     bool       `json:"running"`
		DailyAt     string     `json:"daily_at,omitempty"`
		IntervalSec int64      `json:"interval_sec,omitempty"`
		LastStatus  string     `json:"last_status,omitempty"`
		LastError   string     `json:"last_error,omitempty"`
		LastSuccess *time.Time `json:"last_success,omitempty"`
		NextRun     *time.Time `json:"next_run,omitempty"`
	}
	out := []jobRow{}
	if d.Scheduler != nil {
		for _, js := range d.Scheduler.Status() {
			row := jobRow{Name: js.Name, Running: js.Running,
				DailyAt: js.DailyAt, LastStatus: js.LastStatus,
				LastError: js.LastError}
			if js.Interval > 0 {
				row.IntervalSec = int64(js.Interval.Seconds())
			}
			if !js.LastSuccess.IsZero() {
				row.LastSuccess = &js.LastSuccess
			}
			if !js.NextRun.IsZero() {
				row.NextRun = &js.NextRun
			}
			out = append(out, row)
		}
	}
	httpx.WriteJSON(w, 200, out)
}

// clearLogs one-click clears the global-log sources that are pure
// operational noise: finished job_runs and scan_runs. Check-in and
// play records are real history and are never touched here.
func (d Deps) clearLogs(w http.ResponseWriter, r *http.Request) {
	out := map[string]int64{}
	for name, q := range map[string]string{
		"job_runs":  `DELETE FROM job_runs WHERE status <> 'running'`,
		"scan_runs": `DELETE FROM scan_runs WHERE status <> 'running'`,
	} {
		tag, err := d.Store.Pool().Exec(r.Context(), q)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		out[name] = tag.RowsAffected()
	}
	httpx.WriteJSON(w, 200, out)
}

// downloads lists qB archive state rows (write path gated; read-only).
func (d Deps) downloads(w http.ResponseWriter, r *http.Request) {
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT hash,name,status,attempts,last_attempt,updated_at
FROM qb_archive_state ORDER BY updated_at DESC LIMIT 200`)
	if err != nil {
		httpx.WriteJSON(w, 200, []any{})
		return
	}
	defer logRowsClose("downloads", rows)
	type dl struct {
		Hash        string     `json:"hash"`
		Name        string     `json:"name"`
		Status      string     `json:"status"`
		Attempts    int        `json:"attempts"`
		LastAttempt *time.Time `json:"last_attempt,omitempty"`
		UpdatedAt   time.Time  `json:"updated_at"`
	}
	out := []dl{}
	for rows.Next() {
		var v dl
		if err := rows.Scan(&v.Hash, &v.Name, &v.Status, &v.Attempts,
			&v.LastAttempt, &v.UpdatedAt); err != nil {
			slog.Default().Warn("download scan failed", "err", err)
			break
		}
		out = append(out, v)
	}
	httpx.WriteJSON(w, 200, out)
}

// --- web player --------------------------------------------------------

func (d Deps) versions(w http.ResponseWriter, r *http.Request) {
	it, err := d.Media.GetItem(r.Context(), pathID(r), 0)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	vs, err := d.Media.Versions(r.Context(), it)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, vs)
}

func (d Deps) nextEpisode(w http.ResponseWriter, r *http.Request) {
	it, err := d.Media.GetItem(r.Context(), pathID(r), 0)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	next, err := d.Media.NextEpisode(r.Context(), it)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "no next episode"})
		return
	}
	httpx.WriteJSON(w, 200, next)
}

func (d Deps) progress(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	it, err := d.Media.GetItem(r.Context(), pathID(r), u.ID)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	var body struct {
		PositionTicks int64  `json:"position_ticks"`
		Event         string `json:"event"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	if body.Event == "" {
		body.Event = "progress"
	}
	if body.Event == "start" {
		d.Media.RecordPlayStart(r.Context(), u.ID, it.ID, r.UserAgent())
	}
	_ = d.Media.UpdateProgress(r.Context(), u.ID, it, body.PositionTicks, body.Event, r.UserAgent())
	httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
}

func (d Deps) played(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	var body struct {
		Played bool `json:"played"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	if err := d.Media.SetPlayed(r.Context(), u.ID, pathID(r), body.Played); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
}

// --- nav parity pages: discover / tasks / subtitles / recognize / cache --

type discoverResult struct {
	ID           int64   `json:"id"`
	Title        string  `json:"title"`
	Name         string  `json:"name"`
	ReleaseDate  string  `json:"release_date"`
	FirstAirDate string  `json:"first_air_date"`
	VoteAverage  float64 `json:"vote_average"`
	Overview     string  `json:"overview"`
	PosterPath   string  `json:"poster_path"`
}

// discoverCache caches TMDB trending results per media type for
// 30 minutes (weekly trending barely moves; every discover page
// open previously hit TMDB). In-library/subscribed flags are
// still computed fresh per request. Stale results are served
// when TMDB is unreachable.
type discoverCache struct {
	mu sync.Mutex
	by map[string]discoverEntry
}

type discoverEntry struct {
	at      time.Time
	results []discoverResult
}

const discoverCacheTTL = 30 * time.Minute

func (d Deps) discoverResults(ctx context.Context, mediaType string) ([]discoverResult, bool, error) {
	key, _ := d.Settings.Get(ctx, "tmdb_api_key", "")
	if key == "" {
		return nil, false, nil
	}
	cache := d.disc
	if cache != nil {
		cache.mu.Lock()
		if e, ok := cache.by[mediaType]; ok && time.Since(e.at) < discoverCacheTTL {
			results := e.results
			cache.mu.Unlock()
			return results, true, nil
		}
		cache.mu.Unlock()
	}
	base, _ := d.Settings.Get(ctx, "tmdb_base_url", "https://api.themoviedb.org/3")
	lang, _ := d.Settings.Get(ctx, "tmdb_language", "zh-CN")
	url := strings.TrimSuffix(base, "/") + "/trending/" + mediaType +
		"/week?language=" + lang + "&api_key=" + key
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, true, err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		if stale := d.discoverStale(mediaType); stale != nil {
			return stale, true, nil
		}
		return nil, true, err
	}
	defer resp.Body.Close()
	var payload struct {
		Results []discoverResult `json:"results"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&payload) != nil {
		if stale := d.discoverStale(mediaType); stale != nil {
			return stale, true, nil
		}
		return nil, true, errDiscoverUpstream
	}
	if cache != nil {
		cache.mu.Lock()
		if cache.by == nil {
			cache.by = map[string]discoverEntry{}
		}
		cache.by[mediaType] = discoverEntry{at: time.Now(), results: payload.Results}
		cache.mu.Unlock()
	}
	return payload.Results, true, nil
}

var errDiscoverUpstream = &discoverError{"TMDB 返回异常"}

type discoverError struct{ msg string }

func (e *discoverError) Error() string { return e.msg }

func (d Deps) discoverStale(mediaType string) []discoverResult {
	if d.disc == nil {
		return nil
	}
	d.disc.mu.Lock()
	defer d.disc.mu.Unlock()
	if e, ok := d.disc.by[mediaType]; ok {
		return e.results
	}
	return nil
}

func (d Deps) discover(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	mediaType := r.URL.Query().Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	results, configured, err := d.discoverResults(ctx, mediaType)
	if !configured {
		httpx.WriteJSON(w, 200, map[string]any{"configured": false, "items": []any{}})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]string{"error": "TMDB 不可达"})
		return
	}
	payload := struct{ Results []discoverResult }{Results: results}
	type item struct {
		TMDBID   int64   `json:"tmdb_id"`
		Title    string  `json:"title"`
		Year     int     `json:"year"`
		Rating   float64 `json:"rating"`
		Overview string  `json:"overview,omitempty"`
		Poster   string  `json:"poster,omitempty"`
		InLib    bool    `json:"in_library"`
		Subbed   bool    `json:"subscribed"`
	}
	// Batch in-library/subscribed checks: one query for all ids
	// instead of an EXISTS pair per result.
	ids := make([]int64, 0, len(payload.Results))
	for _, it := range payload.Results {
		ids = append(ids, it.ID)
	}
	inLibSet, subSet := map[int64]bool{}, map[int64]bool{}
	if len(ids) > 0 {
		// Match by media_type+tmdb_id: TMDB movie/tv id spaces
		// overlap, an id-only match flagged the wrong work.
		itemType := "series"
		if mediaType == "movie" {
			itemType = "movie"
		}
		if rows, err := d.Store.Pool().Query(ctx, `
SELECT tmdb_id, TRUE, FALSE FROM items
WHERE tmdb_id = ANY($1) AND type = $2 AND missing_rounds = 0
UNION
SELECT tmdb_id, FALSE, TRUE FROM subscriptions
WHERE tmdb_id = ANY($1) AND media_type = $3`, ids, itemType, mediaType); err == nil {
			for rows.Next() {
				var id int64
				var inLib, subbed bool
				if err := rows.Scan(&id, &inLib, &subbed); err != nil {
					slog.Default().Warn("discover scan failed", "err", err)
				} else {
					if inLib {
						inLibSet[id] = true
					}
					if subbed {
						subSet[id] = true
					}
				}
			}
			logRowsClose("discover", rows)
		}
	}
	out := []item{}
	for _, it := range payload.Results {
		title := it.Title
		if title == "" {
			title = it.Name
		}
		date := it.ReleaseDate
		if date == "" {
			date = it.FirstAirDate
		}
		year := 0
		if len(date) >= 4 {
			year, _ = strconv.Atoi(date[:4])
		}
		inLib, subbed := inLibSet[it.ID], subSet[it.ID]
		poster := ""
		if it.PosterPath != "" {
			poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(it.PosterPath)
		}
		out = append(out, item{it.ID, title, year, it.VoteAverage,
			it.Overview, poster, inLib, subbed})
	}
	httpx.WriteJSON(w, 200, map[string]any{"configured": true, "items": out})
}

func (d Deps) archiveTasks(w http.ResponseWriter, r *http.Request) {
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT * FROM (SELECT id,'archive',title,status,drive || ' ' || target_path,created_at
  FROM archive_records WHERE NOT hidden ORDER BY created_at DESC LIMIT 200) b1
UNION ALL
SELECT * FROM (SELECT 0,'qb',name,status,'尝试 ' || attempts,updated_at
  FROM qb_archive_state ORDER BY updated_at DESC LIMIT 200) b2
UNION ALL
SELECT * FROM (SELECT id,'transfer',title,status,drive || ' ' || target_path,created_at
  FROM transfer_records WHERE NOT hidden AND status='pending'
  ORDER BY created_at DESC LIMIT 200) b3
ORDER BY 6 DESC LIMIT 200`)
	if err != nil {
		slog.Default().Warn("archive tasks query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
		return
	}
	defer rows.Close()
	out := []recordRow{}
	for rows.Next() {
		var rec recordRow
		if err := rows.Scan(&rec.ID, &rec.Kind, &rec.Title, &rec.Status,
			&rec.Detail, &rec.CreatedAt); err != nil {
			slog.Default().Warn("record scan failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
			return
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		slog.Default().Warn("archive tasks rows incomplete", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
		return
	}
	httpx.WriteJSON(w, 200, out)
}

func (d Deps) recognize(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	name := strings.TrimSpace(body.Name)
	if name == "" {
		httpx.WriteJSON(w, 400, map[string]string{"error": "name required"})
		return
	}
	parsed := mediaserver.ParseName(name)
	type match struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		Type   string `json:"type"`
		Year   int    `json:"year"`
		TMDBID int64  `json:"tmdb_id"`
	}
	matches := []match{}
	// UNION of two indexed branches instead of one OR predicate.
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT id,name,type,year,tmdb_id FROM (
  SELECT id,name,type,year,tmdb_id FROM items
   WHERE $1 > 0 AND tmdb_id=$1
  UNION
  SELECT id,name,type,year,tmdb_id FROM items
   WHERE $2 <> '' AND lower(name)=lower($2)
) m ORDER BY type, year DESC LIMIT 20`, parsed.TmdbID, parsed.Title)
	if err == nil {
		defer logRowsClose("recognize", rows)
		for rows.Next() {
			var m match
			if err := rows.Scan(&m.ID, &m.Name, &m.Type, &m.Year, &m.TMDBID); err != nil {
				slog.Default().Warn("recognize scan failed", "err", err)
			} else {
				matches = append(matches, m)
			}
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"parsed": map[string]any{
			"title": parsed.Title, "year": parsed.Year,
			"season": parsed.Season, "episode": parsed.Episode,
			"tmdb_id": parsed.TmdbID, "is_episode": parsed.IsEpisode,
		},
		"matches": matches,
	})
}

func (d Deps) playbackCache(w http.ResponseWriter, r *http.Request) {
	// Live in-memory resolver cache (CacheLen/CacheEntries).
	// Signed URLs are never exposed; keys + expiry only.
	type row struct {
		Key        string    `json:"key"`
		ExpiresAt  time.Time `json:"expires_at"`
		Prefetched bool      `json:"prefetched,omitempty"`
		Negative   bool      `json:"negative,omitempty"`
		Stale      bool      `json:"stale,omitempty"` // SWR refresh window
		Valid      bool      `json:"valid"`
	}
	out := []row{}
	total := 0
	if d.Media != nil && d.Media.PlaybackResolver() != nil {
		res := d.Media.PlaybackResolver()
		total = res.CacheLen()
		for _, e := range res.CacheEntries() {
			out = append(out, row{Key: e.Key, ExpiresAt: e.ExpiresAt,
				Prefetched: e.Prefetched, Negative: e.Negative,
				Stale: e.Stale, Valid: !e.Negative})
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"total": total, "valid": total, "rows": out,
	})
}
