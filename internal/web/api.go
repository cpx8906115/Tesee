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
	"errors"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/subs"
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
	regAdmin("GET /api/pending", d.pending)
	regAdmin("POST /api/logs/clear", d.clearLogs)
	regAdmin("GET /api/scheduler", d.schedulerStatus)
	regAdmin("GET /api/downloads", d.downloads)
	regAdmin("GET /api/files", d.listFiles)
	regAdmin("POST /api/files/{op}", d.fileOp)
	regAdmin("POST /api/downloads/{hash}/dismiss", d.dismissDownload)
	// Discover (TMDB trending + in-library flags) and recognize
	// (name parse + library match) are ordinary media reads with
	// no sensitive payload; non-admin accounts use them normally,
	// so they stay RequireAuth. Subscribing from discover goes
	// through the admin-only subs API.
	reg("GET /api/discover", d.discover)
	reg("GET /api/discover/detail", d.discoverDetail)
	regAdmin("POST /api/discover/favorite", d.discoverFavorite)
	// Douban discover sources (douban.go): public rexxar lists/
	// detail, same-origin poster proxy, TMDB resolve for the
	// manual subscribe button. Same RequireAuth read surface.
	reg("GET /api/discover/douban", d.doubanList)
	reg("GET /api/discover/douban/search", d.doubanSearch)
	reg("GET /api/discover/douban/detail", d.doubanDetail)
	reg("GET /api/discover/douban/resolve", d.doubanResolve)
	reg("GET /api/discover/douban/poster", d.doubanPoster)
	regAdmin("GET /api/archive-tasks", d.archiveTasks)
	// Archive task CRUD (archive_tasks.go); /api/archive-tasks
	// above is the records aggregate, a different surface.
	regAdmin("GET /api/archive/tasks", d.listArchiveTasks)
	regAdmin("POST /api/archive/tasks", d.createArchiveTask)
	regAdmin("PUT /api/archive/tasks/{id}", d.updateArchiveTask)
	regAdmin("DELETE /api/archive/tasks/{id}", d.deleteArchiveTask)
	regAdmin("POST /api/archive/tasks/{id}/run", d.runArchiveTask)
	// /api/subtitles/* and /api/rapid/* are registered by
	// internal/tools (execution backend) from web.Register.
	reg("POST /api/recognize", d.recognize)
	regAdmin("GET /api/playback/cache", d.playbackCache)
	regAdmin("POST /api/playback/acceptance", d.playbackAcceptance)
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
		// Real user id: play count records here, only after the
		// stream actually starts (progress 'start' no longer counts).
		var uid int64
		if u := auth.UserFromContext(r.Context()); u != nil {
			uid = u.ID
		}
		d.Media.StreamItem(w, r, pathID(r), uid)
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

var netPrev struct {
	sync.Mutex
	at       time.Time
	rx, tx   uint64
	up, down float64
}

// netRates samples /proc/net/dev (all non-loopback interfaces)
// and returns bytes/sec since the previous sample.
func netRates() (up, down float64) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	var rx, tx uint64
	for _, line := range strings.Split(string(b), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
	}
	now := time.Now()
	netPrev.Lock()
	defer netPrev.Unlock()
	if !netPrev.at.IsZero() {
		if dt := now.Sub(netPrev.at).Seconds(); dt > 0.5 {
			if tx >= netPrev.tx {
				netPrev.up = float64(tx-netPrev.tx) / dt
			}
			if rx >= netPrev.rx {
				netPrev.down = float64(rx-netPrev.rx) / dt
			}
		}
	}
	netPrev.at, netPrev.rx, netPrev.tx = now, rx, tx
	return netPrev.up, netPrev.down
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
	statsErr := false
	if d.Media != nil {
		var err error
		counts, err = d.Media.Stats(ctx)
		if err != nil {
			// A5: a failed Stats must not cache an empty
			// map as a silent dashboard 0. Keep the
			// previous counts (marked stale) and skip
			// the cache write so the next poll retries.
			statsErr = true
			slog.Default().Warn("status stats query failed", "err", err)
			counts = nil
			if prev, ok := c.data["items"].(map[string]int); ok {
				counts = prev
			}
		}
	}
	// One round trip for all badge counters; date predicates are
	// ranges (index-friendly) instead of created_at::date casts.
	var subsFollowing, subsTotal, ptSites, unlocksToday, todayPlay, pendingTotal int
	var pendingArchive, pendingSubs, pendingLinks int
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
  + (SELECT count(*) FROM archive_orphans WHERE status='inflight'
      AND updated_at < now() - interval '1 hour')
  + (SELECT count(*) FROM qb_archive_state WHERE status='failed'),
  (SELECT count(*) FROM archive_records WHERE status='failed' AND NOT hidden)
  + (SELECT count(*) FROM archive_orphans WHERE status='open')
  + (SELECT count(*) FROM archive_orphans WHERE status='inflight'
      AND updated_at < now() - interval '1 hour')
  + (SELECT count(*) FROM qb_archive_state WHERE status='failed'),
  (SELECT count(*) FROM unlock_ledger
      WHERE status IN ('pending','charged_no_link') AND NOT hidden),
  (SELECT count(*) FROM transfer_records WHERE status='pending' AND NOT hidden)`).
		Scan(&subsFollowing, &subsTotal, &ptSites, &unlocksToday, &todayPlay, &pendingTotal, &pendingArchive, &pendingSubs, &pendingLinks); err != nil {
		slog.Default().Warn("status counters query failed", "err", err)
		statsErr = true // degraded: do not cache zeroes
	}
	// pending_total is the unified 待处理 count: the ledger rows
	// above plus the attention items (login expiry / 风控冷却 /
	// recycle failure / today's check-in failures) that have no
	// ledger row. Same helper as GET /api/pending so the badge
	// and the list can never disagree on口径.
	attention := d.pendingAttention(ctx)
	pendingTotal += len(attention)
	writeEnabled, _ := d.Settings.Get(ctx, "cloud_write_enabled", "0")
	schema, _ := d.Store.SchemaVersion(ctx)
	data := map[string]any{
		"schema":            schema,
		"items":             counts,
		"items_stale":       statsErr,
		"subs_following":    subsFollowing,
		"subs_total":        subsTotal,
		"pt_sites":          ptSites,
		"unlocks_today":     unlocksToday,
		"today_play":        todayPlay,
		"pending_total":     pendingTotal,
		"pending_archive":   pendingArchive,
		"pending_subs":      pendingSubs,
		"pending_links":     pendingLinks,
		"pending_attention": len(attention),
		"cloud_write":       boolx.Parse(writeEnabled, false),
	}
	if !statsErr {
		c.data = data
		c.at = time.Now()
	}
	return data
}

func (d Deps) systemStatus(w http.ResponseWriter, r *http.Request) {
	memTotal, memAvail := procMem()
	diskTotal, diskFree := diskUsage("/data")
	if diskTotal == 0 {
		diskTotal, diskFree = diskUsage("/")
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	netUp, netDown := netRates()
	out := map[string]any{
		"version":      d.Version,
		"uptime_sec":   int(time.Since(d.Started).Seconds()),
		"load1":        loadAvg(),
		"cpus":         runtime.NumCPU(),
		"mem_total":    memTotal,
		"mem_used":     memTotal - memAvail,
		"disk_total":   diskTotal,
		"disk_used":    diskTotal - diskFree,
		"process_rss":  ms.Sys,
		"net_up_bps":   netUp,
		"net_down_bps": netDown,
		"server_time":  time.Now().Format(time.RFC3339),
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

// Log types mirror the Symedia logs page (全局/订阅/归档/同步/
// 签到/异常), mapped onto Tesea's real log sources. Levels mirror
// its ALL/INFO/DEBUG/ERROR/WARNING filter, mapped from run status.
func logTypeOf(v string) string {
	switch v {
	case "subs", "archive", "sync", "checkin", "error":
		return v
	default:
		return "global"
	}
}

func logLevelOf(v string) string {
	switch strings.ToUpper(v) {
	case "INFO", "DEBUG", "ERROR", "WARNING":
		return strings.ToUpper(v)
	default:
		return "ALL"
	}
}

// logBranchWhere builds one UNION branch's WHERE clause from the
// type/level filters plus the routine-noise guard. All fragments
// are fixed strings chosen by whitelist, never user input.
func logBranchWhere(branch, typ, level string, includeRoutine bool) string {
	conds := []string{}
	add := func(c string) {
		if c != "" {
			conds = append(conds, c)
		}
	}
	switch branch {
	case "job":
		switch typ {
		case "subs":
			add(`job IN ('subs-run','subs-brief','radar','pt-subs')`)
		case "archive":
			add(`job IN ('archive-poll','qb-archive')`)
		case "sync":
			add(`job IN ('media-scan','gap-totals-refresh')`)
		case "checkin":
			add(`job IN ('checkin','checkin-retry','pt-checkin')`)
		case "error":
			add(`status IN ('failed','timeout')`)
		}
		switch level {
		case "INFO":
			// Cancelled = shutdown/deploy interrupt, routine
			// INFO, never WARNING (was a 误报 every deploy).
			add(`status IN ('success','running','cancelled')`)
		case "DEBUG":
			add(`status='skipped'`)
		case "WARNING":
			add("false")
		case "ERROR":
			add(`status IN ('failed','timeout')`)
		}
		if !includeRoutine {
			add(`status <> 'cancelled' AND (status NOT IN ('success','skipped')
  OR (finished_at IS NOT NULL AND finished_at-started_at > interval '60 seconds'))`)
		}
	case "scan":
		if typ != "global" && typ != "sync" && typ != "error" {
			add("false")
		}
		if typ == "error" {
			add(`status IN ('failed','partial')`)
		}
		switch level {
		case "INFO":
			add(`status IN ('done','running','cancelled')`)
		case "DEBUG":
			add("false")
		case "WARNING":
			add(`status='partial'`)
		case "ERROR":
			add(`status='failed'`)
		}
		if !includeRoutine {
			add(`status <> 'cancelled' AND (status <> 'done' OR COALESCE(error,'') <> '')`)
		}
	case "checkin", "pt-checkin":
		// Only live check-in sources render: rows left by a
		// removed source are history and must not nag as
		// ERROR/签到失败 forever. PT rows have no source
		// column; their success flag is c.success.
		success := "success"
		if branch == "pt-checkin" {
			success = "c.success"
		} else {
			add(`source IN ('p115','hdhaven','jying')`)
		}
		if typ != "global" && typ != "checkin" && typ != "error" {
			add("false")
		}
		if typ == "error" || level == "ERROR" {
			add("NOT " + success)
		}
		// Routine guard, same as job/scan successes: on the
		// default global view only check-in failures show.
		// Successful check-ins used to flood the page and
		// survive 清空日志 (which never touched them), so the
		// log looked impossible to clear. The 签到日志 type
		// and 查看全部 (include_routine) still show them.
		if !includeRoutine && typ == "global" && level == "ALL" {
			add("NOT " + success)
		}
		if level == "INFO" {
			add(success)
		}
		if level == "DEBUG" || level == "WARNING" {
			add("false")
		}
	}
	if len(conds) == 0 {
		return ""
	}
	return "WHERE " + strings.Join(conds, " AND ")
}

// logs aggregates job runs, scan runs, check-ins (cloud + PT).
// Routine job completions (qb-archive every minute, archive-poll
// every 5) are hidden by default so they cannot flood the page;
// failures and slow runs (>60s) always show. Pass
// ?include_routine=1 to see everything, ?type=subs|archive|sync|
// checkin|error for one log type, ?level=INFO|DEBUG|ERROR|WARNING
// for one level (the Symedia logs-page filters).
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
	typ := logTypeOf(r.URL.Query().Get("type"))
	level := logLevelOf(r.URL.Query().Get("level"))
	routine := r.URL.Query().Get("include_routine") == "1"
	jobWhere := logBranchWhere("job", typ, level, routine)
	scanWhere := logBranchWhere("scan", typ, level, routine)
	checkinWhere := logBranchWhere("checkin", typ, level, routine)
	ptWhere := logBranchWhere("pt-checkin", typ, level, routine)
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
  ` + checkinWhere + `
  ORDER BY updated_at DESC LIMIT ` + lim + `) b3
UNION ALL
SELECT * FROM (SELECT c.id,'pt-checkin',COALESCE(s.name,''),
  CASE WHEN c.success THEN 'ok' ELSE 'failed' END,
  c.detail,c.created_at FROM pt_checkins c
  LEFT JOIN pt_sites s ON s.id=c.site_id
  ` + ptWhere + `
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

// jobLabel is the plain-Chinese display name for scheduler
// jobs (task bar / logs page; raw names stay in `name`).
func jobLabel(name string) string {
	switch name {
	case "subs-run":
		return "订阅轮询"
	case "radar":
		return "雷达监听"
	case "subs-brief":
		return "订阅简报"
	case "pt-subs":
		return "PT订阅"
	case "checkin":
		return "网盘签到"
	case "checkin-retry":
		return "签到重试"
	case "pt-checkin":
		return "PT签到"
	case "media-scan":
		return "媒体库扫描"
	case "archive-poll":
		return "归档轮询"
	case "qb-archive":
		return "qB归档"
	case "link-sync":
		return "链接同步"
	case "recycle-clean":
		return "回收站清理"
	case "gap-totals-refresh":
		return "剧集总数刷新"
	case "housekeeping":
		return "每日清理"
	case "search-rules-refresh":
		return "搜索规则刷新"
	case "collection-backfill":
		return "合集补齐"
	case "runtime-backfill":
		return "时长回填"
	case "people-backfill":
		return "演员表回填"
	case "auto-classify":
		return "自动归类"
	case "music-scrape":
		return "音乐刮削"
	}
	return name
}

// schedulerStatus lists registered jobs with last-success and
// next-run times for the logs page. Last success is persisted
// (sched_last_success_<job>), so it survives restarts.
func (d Deps) schedulerStatus(w http.ResponseWriter, r *http.Request) {
	type jobRow struct {
		Name        string     `json:"name"`
		Label       string     `json:"label,omitempty"`
		Running     bool       `json:"running"`
		Lane        string     `json:"lane,omitempty"`
		Stage       string     `json:"stage,omitempty"`
		StartedAt   *time.Time `json:"started_at,omitempty"`
		ElapsedSec  int64      `json:"elapsed_sec,omitempty"`
		WaitSec     int64      `json:"wait_sec,omitempty"` // E2 lane wait (live while queued, retained while running)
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
			row := jobRow{Name: js.Name, Label: jobLabel(js.Name),
				Running: js.Running, Lane: js.Lane, Stage: js.Stage,
				DailyAt: js.DailyAt, LastStatus: js.LastStatus,
				LastError: js.LastError}
			if js.Running && !js.StartedAt.IsZero() {
				row.StartedAt = &js.StartedAt
				row.ElapsedSec = int64(time.Since(js.StartedAt).Seconds())
			}
			if js.Wait > 0 {
				row.WaitSec = int64(js.Wait.Seconds())
			}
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

// --- unified pending （待处理） ----------------------------------------
//
// One list for everything that needs the operator, so a yellow dot
// or a log line is never the only signal: drive login expiry,
// source 风控冷却， recycle-bin failure, today's check-in
// failures, archive failures/stuck orphans, qB archive failures,
// pending transfers and pending unlocks. Every item carries a
// direct link to the page that fixes it. Sources are existing
// state only — the login-health tracker snapshot (no upstream
// probe from here), the persisted source_cooldown_until_*
// settings, job_runs, checkin_records/pt_checkins and the
// archive/transfer/unlock ledgers. pending_total in
// system-status uses the same口径 (ledger counts in SQL plus
// pendingAttention), so badge and list agree.

type pendingItem struct {
	Type   string     `json:"type"`
	Title  string     `json:"title"`
	Detail string     `json:"detail,omitempty"`
	Link   string     `json:"link"`
	At     *time.Time `json:"at,omitempty"`
}

func pendingAt(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// pendingLoginItems reads the shared login-health tracker
// snapshot (fed by archive polling and panel probes). Snapshot
// only: this endpoint never probes upstream, so opening the
// pending list cannot trip drive 风控.
func pendingLoginItems() []pendingItem {
	var out []pendingItem
	for _, drive := range []struct{ id, label string }{
		{"p115", "115"}, {"guangya", "光鸭"},
	} {
		snap := drives.LoginHealthSnapshot(drive.id)
		link := "/settings?pan=" + drive.id
		switch {
		case snap.ManualVerification:
			out = append(out, pendingItem{
				Type:  "login_manual",
				Title: drive.label + " 需要安全验证",
				Detail: "网盘要求人机验证，归档轮询已暂停；到网盘网页/App 完成验证后" +
					"在设置页测试连接即可恢复",
				Link: link, At: pendingAt(snap.ManualSince),
			})
		case snap.Expired:
			detail := strings.TrimSpace(snap.LastError)
			if detail == "" {
				detail = "登录已过期，请重新登录"
			}
			out = append(out, pendingItem{
				Type:   "login_expired",
				Title:  drive.label + " 登录已过期",
				Detail: detail,
				Link:   link, At: pendingAt(snap.LastFailure),
			})
		}
	}
	return out
}

// parseCooldownSetting parses a persisted
// source_cooldown_until_<source> value ("RFC3339|fingerprint|
// reason", internal/subs) for the reason text. Whether the row
// is still live is decided by subs.SourceCooldownUntil, which
// validates the fingerprint against current credentials — a
// row bound to a dead token (re-bound since) must not nag
// (2026-12-27: HDHaven re-bind succeeded yet 待处理 kept
// showing 风控冷却 until the stale row expired).
func parseCooldownSetting(v string, now time.Time) (until time.Time, reason string, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(v), "|", 3)
	if len(parts) < 2 {
		return time.Time{}, "", false
	}
	until, err := time.Parse(time.RFC3339, parts[0])
	if err != nil || !until.After(now) {
		return time.Time{}, "", false
	}
	if len(parts) > 2 {
		reason = strings.TrimSpace(parts[2])
	}
	return until, reason, true
}

var pendingCooldownSources = []struct{ id, label, link string }{
	{"hdhaven", "HDHaven", "/settings#settings-group-5"},
	{"jying", "聚影", "/settings#settings-group-5"},
}

// pendingAttention returns the non-ledger pending items: login
// expiry/manual verification, source cooldowns, the latest
// recycle-clean failure (only while it is still the latest
// terminal run) and today's check-in failures (only for sources
// whose auto check-in is still enabled — a deliberately paused
// source must not nag here).
func (d Deps) pendingAttention(ctx context.Context) []pendingItem {
	out := pendingLoginItems()
	if d.Settings != nil {
		keys := []string{"checkin_enabled", "p115_checkin_enabled",
			"pt_enabled"}
		for _, src := range pendingCooldownSources {
			keys = append(keys, "source_cooldown_until_"+src.id)
		}
		vals, _ := d.Settings.GetMany(ctx, keys)
		now := time.Now()
		clients := subs.NewUnlockClients(ctx, d.Settings)
		for _, src := range pendingCooldownSources {
			_, reason, ok := parseCooldownSetting(
				vals["source_cooldown_until_"+src.id], now)
			if !ok {
				continue
			}
			until := subs.SourceCooldownUntil(ctx, d.Settings, clients, src.id, nil)
			if until.IsZero() {
				continue // stale fingerprint (re-bound) or expired
			}
			// A plain 429 / personal-Key cooldown auto-recovers
			// and needs no operator action; only an explicit risk
			// restriction counts as 待处理 (2026-12-23: a single
			// 聚影 429 showed 待处理 1 with nothing to do).
			if isPlainThrottleReason(reason) {
				continue
			}
			detail := "风控冷却至 " + until.Format("01-02 15:04:05") +
				"，期间不搜索/解锁/签到该来源"
			if reason = strings.TrimSpace(strings.ReplaceAll(reason,
				" [cooldown-v2]", "")); reason != "" {
				detail += "；" + reason
			}
			out = append(out, pendingItem{
				Type:   "cooldown",
				Title:  src.label + " 风控冷却中",
				Detail: detail, Link: src.link, At: pendingAt(until),
			})
		}
		out = append(out, d.pendingCheckinItems(ctx, vals)...)
	}
	if item, ok := d.pendingRecycleItem(ctx); ok {
		out = append(out, item)
	}
	return out
}

// pendingRecycleItem reports the 12-hourly recycle-clean job
// only when its latest terminal run failed/timed out; a later
// success clears it. job_runs is the scheduler's own record
// (recycle-clean successes are recorded, not quiet).
func (d Deps) pendingRecycleItem(ctx context.Context) (pendingItem, bool) {
	var status, errText string
	var started time.Time
	err := d.Store.Pool().QueryRow(ctx, `
SELECT status, error, started_at FROM job_runs
WHERE job='recycle-clean' AND status <> 'running'
ORDER BY started_at DESC, id DESC LIMIT 1`).Scan(&status, &errText, &started)
	if err != nil || (status != "failed" && status != "timeout") {
		return pendingItem{}, false
	}
	detail := strings.TrimSpace(errText)
	if detail == "" {
		detail = "最近一次清空回收站失败，下轮（12 小时）自动重试"
	}
	return pendingItem{
		Type: "recycle_failed", Title: "清空回收站失败",
		Detail: detail, Link: "/settings?pan=p115",
		At: pendingAt(started),
	}, true
}

var pendingCheckinLabels = map[string]string{
	"p115": "115", "hdhaven": "HDHaven", "jying": "聚影",
}

// pendingCheckinItems lists today's (Asia/Shanghai) failed
// check-ins. Yesterday's failures are history, not pending:
// today's daily pass is the retry. Sources toggled off are
// skipped (paused on purpose).
func (d Deps) pendingCheckinItems(ctx context.Context, vals map[string]string) []pendingItem {
	on := func(key string) bool {
		v, ok := vals[key]
		if !ok || strings.TrimSpace(v) == "" {
			return false // PT/check-in default off (new installs)
		}
		return boolx.Parse(v, false)
	}
	var out []pendingItem
	if on("checkin_enabled") {
		rows, err := d.Store.Pool().Query(ctx, `
SELECT source, detail, updated_at FROM checkin_records
WHERE date = (now() AT TIME ZONE 'Asia/Shanghai')::date
  AND source IN ('p115','hdhaven','jying')
  AND NOT success AND attempts > 0
ORDER BY source`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var source, detail string
				var at time.Time
				if rows.Scan(&source, &detail, &at) != nil {
					continue
				}
				if source == "p115" && !on("p115_checkin_enabled") {
					continue
				}
				label := pendingCheckinLabels[source]
				if label == "" {
					label = source
				}
				out = append(out, pendingItem{
					Type: "checkin_failed", Title: label + " 今日签到失败",
					Detail: strings.TrimSpace(detail), Link: "/checkin",
					At: pendingAt(at),
				})
			}
		}
	}
	if on("pt_enabled") {
		rows, err := d.Store.Pool().Query(ctx, `
SELECT COALESCE(s.name,''), c.detail, c.created_at
FROM pt_checkins c LEFT JOIN pt_sites s ON s.id = c.site_id
WHERE c.date = (now() AT TIME ZONE 'Asia/Shanghai')::date
  AND NOT c.success
ORDER BY c.id`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var name, detail string
				var at time.Time
				if rows.Scan(&name, &detail, &at) != nil {
					continue
				}
				// pt detail is JSON ({message,attempts,...});
				// surface the message, never the raw blob.
				var parsed struct {
					Message string `json:"message"`
				}
				if json.Unmarshal([]byte(detail), &parsed) == nil &&
					parsed.Message != "" {
					detail = parsed.Message
				}
				if name == "" {
					name = "PT 站点"
				}
				out = append(out, pendingItem{
					Type: "checkin_failed", Title: name + " 今日签到失败",
					Detail: strings.TrimSpace(detail), Link: "/checkin",
					At: pendingAt(at),
				})
			}
		}
	}
	return out
}

// pendingLedgerItems returns the ledger-backed items (archive
// failed/stuck, qB failed, transfer pending, unlock pending),
// newest first, capped per category; counts carry the true
// totals so a capped list still reports the full denominator.
func (d Deps) pendingLedgerItems(ctx context.Context) ([]pendingItem, map[string]int, error) {
	const perCategory = 50
	branch := func(typ, title, detail, link, at, from string) string {
		return `SELECT * FROM (SELECT '` + typ + `' AS typ, ` + title +
			` AS title, ` + detail + ` AS detail, '` + link + `' AS link, ` +
			at + ` AS at, count(*) OVER () AS total FROM ` + from +
			` ORDER BY ` + at + ` DESC LIMIT ` + strconv.Itoa(perCategory) + `) b`
	}
	q := strings.Join([]string{
		branch("archive_failed", "title",
			`COALESCE(NULLIF(detail->>'detail',''), target_path)`,
			"/records?kind=archive", "created_at",
			`archive_records WHERE status='failed' AND NOT hidden`),
		branch("archive_orphan",
			`COALESCE(NULLIF(target_path,''), source_path)`,
			`kind || ' · ' || drive`,
			"/records?kind=archive", "updated_at",
			`archive_orphans WHERE status='open'`),
		branch("archive_stuck",
			`COALESCE(NULLIF(target_path,''), source_path)`,
			`'归档意图超过 1 小时未完成（' || kind || ' · ' || drive || '）'`,
			"/records?kind=archive", "updated_at",
			`archive_orphans WHERE status='inflight'
			   AND updated_at < now() - interval '1 hour'`),
		branch("qb_failed", "name",
			`'qB 归档失败，已尝试 ' || attempts || ' 次'`,
			"/downloads", "updated_at",
			`qb_archive_state WHERE status='failed'`),
		branch("transfer_pending", "title",
			`drive || ' ' || target_path`,
			"/records?kind=transfer", "created_at",
			`transfer_records WHERE status='pending' AND NOT hidden`),
		branch("unlock_pending", "title",
			`CASE source WHEN 'hdhaven' THEN 'HDHaven'
			   WHEN 'jying' THEN '聚影' ELSE '其他来源' END
			 || ' ' || points || '分 · '
			 || CASE status WHEN 'charged_no_link'
			      THEN '已扣分待回收链接' ELSE '待确认是否扣分' END`,
			"/records?kind=unlock", "updated_at",
			`unlock_ledger WHERE status IN ('pending','charged_no_link')
			   AND NOT hidden`),
	}, " UNION ALL ") + " ORDER BY at DESC"
	rows, err := d.Store.Pool().Query(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	defer logRowsClose("pending", rows)
	items := []pendingItem{}
	counts := map[string]int{}
	for rows.Next() {
		var it pendingItem
		var at time.Time
		var total int
		if err := rows.Scan(&it.Type, &it.Title, &it.Detail,
			&it.Link, &at, &total); err != nil {
			return nil, nil, err
		}
		it.At = pendingAt(at)
		if strings.TrimSpace(it.Title) == "" {
			it.Title = "（无标题）"
		}
		items = append(items, it)
		counts[it.Type] = total
	}
	return items, counts, rows.Err()
}

// pending serves GET /api/pending: attention items first
// (login/cooldown/check-in/recycle), then ledger items newest
// first. total counts every category in full, not just the
// capped rows returned.
func (d Deps) pending(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	attention := d.pendingAttention(ctx)
	ledger, counts, err := d.pendingLedgerItems(ctx)
	if err != nil {
		slog.Default().Warn("pending query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "待处理查询失败"})
		return
	}
	for _, it := range attention {
		counts[it.Type]++
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	items := append(attention, ledger...)
	if items == nil {
		items = []pendingItem{}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"items": items, "total": total, "counts": counts,
	})
}

// clearLogTables lists, per log type, the tables 清空日志 deletes
// from and the fixed WHERE fragment for each. Check-in rows are
// part of the displayed log, so they clear too — except today's
// (Asia/Shanghai), which are the check-in idempotency guard and
// today's status source; deleting them could re-trigger today's
// check-ins. Play records are never touched here.
func clearLogTables(typ string) []struct{ name, cond string } {
	// Zombie running rows (>7h; longest job timeout is 6h) clear too;
	// a genuinely running job is never touched.
	jobCond, scanCond := "(status <> 'running' OR started_at < now() - interval '7 hours')",
		"(status <> 'running' OR started_at < now() - interval '7 hours')"
	// Before today, local date: today's rows always survive.
	checkinCond := `date < (now() AT TIME ZONE 'Asia/Shanghai')::date`
	switch typ {
	case "subs":
		jobCond += ` AND job IN ('subs-run','subs-brief','radar','pt-subs')`
		scanCond, checkinCond = "false", "false"
	case "archive":
		jobCond += ` AND job IN ('archive-poll','qb-archive')`
		scanCond, checkinCond = "false", "false"
	case "sync":
		jobCond += ` AND job IN ('media-scan','gap-totals-refresh')`
		checkinCond = "false"
	case "checkin":
		jobCond += ` AND job IN ('checkin','checkin-retry','pt-checkin')`
		scanCond = "false"
	case "error":
		jobCond += ` AND status IN ('failed','timeout')`
		scanCond += ` AND status IN ('failed','partial')`
		checkinCond += ` AND NOT success`
	}
	return []struct{ name, cond string }{
		{"job_runs", jobCond},
		{"scan_runs", scanCond},
		{"checkin_records", checkinCond},
		{"pt_checkins", checkinCond},
	}
}

// clearLogs clears the current log type's rows (no ?type= means
// global). ?dry_run=1 only reports the counts so the UI can
// confirm with the exact number.
func (d Deps) clearLogs(w http.ResponseWriter, r *http.Request) {
	typ := logTypeOf(r.URL.Query().Get("type"))
	var tables []struct{ name, countQ, clearQ string }
	for _, tb := range clearLogTables(typ) {
		tables = append(tables, struct{ name, countQ, clearQ string }{
			tb.name,
			`SELECT count(*) FROM ` + tb.name + ` WHERE ` + tb.cond,
			`DELETE FROM ` + tb.name + ` WHERE ` + tb.cond,
		})
	}
	out := map[string]any{"type": typ}
	var total int64
	if r.URL.Query().Get("dry_run") == "1" {
		for _, tb := range tables {
			var n int64
			if err := d.Store.Pool().QueryRow(r.Context(), tb.countQ).Scan(&n); err != nil {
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
		tag, err := tx.Exec(r.Context(), tb.clearQ)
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

// dismissDownload closes a terminally failed qB archive state:
// the operator has confirmed the content needs no archive (already
// in the library via another channel, duplicate version, …).
// The monitor skips dismissed rows forever and the pending badge
// no longer counts them. Only failed rows can be dismissed —
// archived/partial/dry-run states keep their meaning.
func (d Deps) dismissDownload(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if hash == "" {
		httpx.WriteJSON(w, 400, map[string]string{"error": "缺少任务标识"})
		return
	}
	tag, err := d.Store.Pool().Exec(r.Context(), `
UPDATE qb_archive_state SET status='dismissed', updated_at=now()
WHERE hash=$1 AND status='failed'`, hash)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.WriteJSON(w, 404, map[string]string{"error": "没有可关闭的失败任务"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"status": "dismissed"})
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
		DurationTicks int64  `json:"duration_ticks"`
		Event         string `json:"event"`
	}
	// Playable() is the item-type口径 (movie/episode/video/
	// audio), same as :8320; movie/episode-only rejected
	// every audio/video progress report with 400.
	if !it.Playable() {
		httpx.WriteJSON(w, 400, map[string]string{"error": "该类型不可播放"})
		return
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		// Malformed JSON must not fall through with zero values
		// and clear the resume point.
		httpx.WriteJSON(w, 400, map[string]string{"error": "请求无效"})
		return
	}
	if body.Event == "" {
		body.Event = "progress"
	}
	// No RecordPlayStart here: play count is recorded by the
	// stream endpoint only after playback actually starts
	// (302/local serve success), matching Emby. A 'start'
	// progress report for a stream that then fails must not
	// count as a play.
	if err := d.Media.UpdateProgressWithDuration(r.Context(), u.ID, it, body.PositionTicks, body.DurationTicks, body.Event, r.UserAgent()); err != nil {
		if errors.Is(err, mediaserver.ErrInvalidProgress) {
			httpx.WriteJSON(w, 400, map[string]string{"error": "播放进度无效"})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
}

func (d Deps) played(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	var body struct {
		Played bool `json:"played"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	if err := d.Media.SetPlayed(r.Context(), u.ID, pathID(r), body.Played); err != nil {
		if errors.Is(err, mediaserver.ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
}

// --- nav parity pages: discover / tasks / subtitles / recognize / cache --

// TMDB 榜单 (2026-12-18, 用户: tmdb榜单热播等接入): the TMDB
// source tab is no longer just weekly trending. Lists:
//
//	hot            热播 — recent CN-origin titles by popularity
//	               (the old 热播 merge's domestic half), topped up
//	               from weekly trending when CN data is sparse
//	trending-day   今日趋势      trending-week 本周趋势
//	popular        热门          top-rated     高分榜
//	now            正在上映/热播中   upcoming  即将上映/今日播出
//
// Manual subscribe only, as before: cards open the detail page,
// subscribing stays an explicit tap through the gated pipeline.
type tmdbListSpec struct {
	path  string
	query url.Values
	title string
}

func tmdbList(mediaType, list string, page int, now time.Time) (tmdbListSpec, bool) {
	q := url.Values{"page": {strconv.Itoa(page)}, "include_adult": {"false"}}
	movie := mediaType == "movie"
	kind := "电视剧"
	if movie {
		kind = "电影"
	}
	switch list {
	case "hot":
		days := 180
		dateKey := "first_air_date"
		if movie {
			days, dateKey = 365, "primary_release_date"
		}
		q.Set("with_origin_country", "CN")
		q.Set("sort_by", "popularity.desc")
		q.Set(dateKey+".gte", now.AddDate(0, 0, -days).Format("2006-01-02"))
		q.Set(dateKey+".lte", now.Format("2006-01-02"))
		return tmdbListSpec{"/discover/" + mediaType, q, "热播" + kind}, true
	case "trending-day":
		return tmdbListSpec{"/trending/" + mediaType + "/day", q, "今日趋势" + kind}, true
	case "trending-week":
		return tmdbListSpec{"/trending/" + mediaType + "/week", q, "本周趋势" + kind}, true
	case "popular":
		return tmdbListSpec{"/" + mediaType + "/popular", q, "热门" + kind}, true
	case "top-rated":
		return tmdbListSpec{"/" + mediaType + "/top_rated", q, "高分" + kind}, true
	case "now":
		if movie {
			q.Set("region", "CN")
			return tmdbListSpec{"/movie/now_playing", q, "正在上映"}, true
		}
		return tmdbListSpec{"/tv/on_the_air", q, "热播中"}, true
	case "upcoming":
		if movie {
			q.Set("region", "CN")
			return tmdbListSpec{"/movie/upcoming", q, "即将上映"}, true
		}
		return tmdbListSpec{"/tv/airing_today", q, "今日播出"}, true
	}
	return tmdbListSpec{}, false
}

// discoverCache caches TMDB list results per type+list+page for
// 30 minutes (榜单 barely move; every discover page open
// previously hit TMDB). In-library/subscribed flags are still
// computed fresh per request. Stale results are served (and
// flagged) when TMDB is unreachable.
type discoverCache struct {
	mu sync.Mutex
	by map[string]discoverEntry
}

type discoverEntry struct {
	at      time.Time
	results []tmdb.SearchResult
	total   int
}

const discoverCacheTTL = 30 * time.Minute

func (d Deps) discoverCached(key string, fresh bool) (discoverEntry, bool) {
	if d.disc == nil {
		return discoverEntry{}, false
	}
	d.disc.mu.Lock()
	defer d.disc.mu.Unlock()
	e, ok := d.disc.by[key]
	if !ok || (fresh && time.Since(e.at) >= discoverCacheTTL) {
		return discoverEntry{}, false
	}
	return e, true
}

var errDiscoverUpstream = &discoverError{"TMDB 返回异常"}

type discoverError struct{ msg string }

func (e *discoverError) Error() string { return e.msg }

// discoverResults fetches one 榜单 page. configured=false means
// no TMDB key; stale=true means TMDB failed and cached data is
// being served instead of an error.
func (d Deps) discoverResults(ctx context.Context, mediaType, list string, page int, refresh bool) (results []tmdb.SearchResult, total int, title string, configured, stale bool, err error) {
	spec, ok := tmdbList(mediaType, list, page, time.Now())
	if !ok {
		return nil, 0, "", true, false, errDiscoverUpstream
	}
	title = spec.title
	client := tmdb.FromSettings(ctx, d.Settings)
	if client == nil {
		return nil, 0, title, false, false, nil
	}
	key := mediaType + "/" + list + "/" + strconv.Itoa(page)
	if !refresh {
		if e, hit := d.discoverCached(key, true); hit {
			return e.results, e.total, title, true, false, nil
		}
	}
	results, _, total, err = client.ListPage(ctx, spec.path, spec.query)
	if err == nil && list == "hot" && page == 1 && len(results) < 5 {
		// Sparse CN data must not leave 热播 near-empty: top up
		// with weekly trending, CN titles keeping their rank.
		if extra, _, _, e2 := client.ListPage(ctx,
			"/trending/"+mediaType+"/week",
			url.Values{"page": {"1"}}); e2 == nil {
			seen := map[int64]bool{}
			for _, r := range results {
				seen[r.ID] = true
			}
			for _, r := range extra {
				if !seen[r.ID] {
					results = append(results, r)
				}
			}
			if total < len(results) {
				total = len(results)
			}
		}
	}
	if err != nil {
		if e, hit := d.discoverCached(key, false); hit {
			return e.results, e.total, title, true, true, nil
		}
		return nil, 0, title, true, false, err
	}
	results = filterDiscoverResults(results, list, d.hotMinRating(ctx))
	if d.disc != nil {
		d.disc.mu.Lock()
		if d.disc.by == nil {
			d.disc.by = map[string]discoverEntry{}
		}
		d.disc.by[key] = discoverEntry{at: time.Now(), results: results, total: total}
		d.disc.mu.Unlock()
	}
	return results, total, title, true, false, nil
}

func (d Deps) hotMinRating(ctx context.Context) float64 {
	v, _ := d.Settings.Get(ctx, "discover_hot_min_rating", "5.5")
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 5.5
	}
	return f
}

// filterDiscoverResults drops adult titles everywhere; 热播 also
// drops news/reality/talk and applies the rating floor once a
// title has enough votes (same rule the old 热播 merge used).
func filterDiscoverResults(in []tmdb.SearchResult, list string, minRating float64) []tmdb.SearchResult {
	out := in[:0]
	for _, r := range in {
		if r.ID <= 0 || r.TitleText() == "" || r.Adult {
			continue
		}
		if list == "hot" {
			skip := minRating > 0 && r.VoteCount >= 20 && r.VoteAverage < minRating
			for _, g := range r.GenreIDs {
				if g == 10763 || g == 10764 || g == 10767 {
					skip = true
				}
			}
			if skip {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

func (d Deps) discover(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	mediaType := r.URL.Query().Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	list := r.URL.Query().Get("list")
	if list == "" {
		list = "hot"
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	if page > 500 {
		page = 500
	}
	results, total, title, configured, stale, err := d.discoverResults(
		ctx, mediaType, list, page, r.URL.Query().Get("refresh") == "1")
	if !configured {
		httpx.WriteJSON(w, 200, map[string]any{"configured": false, "items": []any{}})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]string{"error": "TMDB 不可达"})
		return
	}
	type item struct {
		TMDBID    int64   `json:"tmdb_id"`
		Title     string  `json:"title"`
		MediaType string  `json:"media_type"`
		Year      int     `json:"year"`
		Rating    float64 `json:"rating"`
		VoteCount int     `json:"vote_count"`
		Rank      int     `json:"rank"`
		Overview  string  `json:"overview,omitempty"`
		Poster    string  `json:"poster,omitempty"`
		InLib     bool    `json:"in_library"`
		Subbed    bool    `json:"subscribed"`
		Favorite  bool    `json:"favorite"`
	}
	// Batch in-library/subscribed checks: one query for all ids
	// instead of an EXISTS pair per result.
	ids := make([]int64, 0, len(results))
	for _, it := range results {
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
		rows, err := d.Store.Pool().Query(ctx, `
SELECT tmdb_id, TRUE, FALSE FROM items
WHERE tmdb_id = ANY($1) AND type = $2 AND missing_rounds = 0
UNION
SELECT tmdb_id, FALSE, TRUE FROM subscriptions
WHERE tmdb_id = ANY($1) AND media_type = $3`, ids, itemType, mediaType)
		if err != nil {
			// Never fake in_library/subscribed=false on query failure.
			slog.Default().Warn("discover flags query failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
			return
		}
		for rows.Next() {
			var id int64
			var inLib, subbed bool
			if err := rows.Scan(&id, &inLib, &subbed); err != nil {
				rows.Close()
				httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
				return
			}
			if inLib {
				inLibSet[id] = true
			}
			if subbed {
				subSet[id] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
			return
		}
	}
	favSet := d.discoverFavoriteKeys(ctx)
	out := []item{}
	for i, it := range results {
		poster := ""
		if it.PosterPath != "" {
			poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(it.PosterPath)
		}
		out = append(out, item{it.ID, it.TitleText(), mediaType, it.Year(),
			it.VoteAverage, it.VoteCount, (page-1)*20 + i + 1,
			it.Overview, poster, inLibSet[it.ID], subSet[it.ID], favSet[discFavKey(mediaType, it.ID, "")]})
	}
	if total < len(out) {
		total = len(out)
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": true, "items": out, "list": list,
		"list_title": title, "page": page, "total": total, "stale": stale,
	})
}

// --- discover favorites (manual 收藏 on poster cards) ---
// Stored as one JSON list in settings KV; key is
// tmdb:<type>:<id> or douban:<type>:<id>. Manual only.
type discFav struct {
	Key       string `json:"key"`
	Title     string `json:"title"`
	Year      int    `json:"year,omitempty"`
	MediaType string `json:"media_type"`
	Poster    string `json:"poster,omitempty"`
}

func discFavKey(mediaType string, tmdbID int64, doubanID string) string {
	if doubanID != "" {
		return "douban:" + mediaType + ":" + doubanID
	}
	return "tmdb:" + mediaType + ":" + strconv.FormatInt(tmdbID, 10)
}
func (d Deps) discoverFavorites(ctx context.Context) []discFav {
	if d.Settings == nil {
		return nil
	}
	v, err := d.Settings.Get(ctx, "discover_favorites", "[]")
	if err != nil {
		return nil
	}
	var out []discFav
	if json.Unmarshal([]byte(v), &out) != nil {
		return nil
	}
	return out
}
func (d Deps) discoverFavoriteKeys(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	for _, f := range d.discoverFavorites(ctx) {
		out[f.Key] = true
	}
	return out
}
func (d Deps) discoverFavorite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TMDBID    int64  `json:"tmdb_id"`
		DoubanID  string `json:"douban_id"`
		Title     string `json:"title"`
		Year      int    `json:"year"`
		MediaType string `json:"media_type"`
		Poster    string `json:"poster"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in) != nil || in.Title == "" ||
		(in.MediaType != "movie" && in.MediaType != "tv") ||
		(in.TMDBID <= 0 && in.DoubanID == "") {
		httpx.WriteJSON(w, 400, map[string]string{"error": "收藏参数不完整"})
		return
	}
	key := discFavKey(in.MediaType, in.TMDBID, in.DoubanID)
	favs := d.discoverFavorites(r.Context())
	kept := favs[:0]
	found := false
	for _, f := range favs {
		if f.Key == key {
			found = true
			continue
		}
		kept = append(kept, f)
	}
	if !found {
		kept = append(kept, discFav{key, in.Title, in.Year, in.MediaType, in.Poster})
	}
	b, _ := json.Marshal(kept)
	if err := d.Settings.Set(r.Context(), "discover_favorites", string(b)); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "收藏保存失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"favorite": !found, "count": len(kept)})
}

// discoverDetail backs the Sy-style 发现详情 page: one TMDB
// title's backdrop/poster/rating/runtime/genres/tagline/overview
// plus in-library/subscribed flags. Read-only; subscribing stays
// on the admin subs API (manual only, never auto).
func (d Deps) discoverDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	mediaType := r.URL.Query().Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "缺少 TMDB 编号"})
		return
	}
	client := tmdb.FromSettings(ctx, d.Settings)
	if client == nil {
		httpx.WriteJSON(w, 200, map[string]any{"configured": false})
		return
	}
	m, err := client.Details(ctx, mediaType, id)
	if err != nil {
		httpx.WriteJSON(w, 502, map[string]string{"error": "TMDB 详情不可达"})
		return
	}
	poster, backdrop := "", ""
	if m.PosterPath != "" {
		poster = "/api/subs/hot/poster?w=500&path=" + url.QueryEscape(m.PosterPath)
	}
	if m.BackdropPath != "" {
		backdrop = "/api/subs/hot/poster?w=780&path=" + url.QueryEscape(m.BackdropPath)
	}
	itemType := "series"
	if mediaType == "movie" {
		itemType = "movie"
	}
	var inLib, subbed bool
	if err := d.Store.Pool().QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM items WHERE tmdb_id=$1 AND type=$2 AND missing_rounds=0),
       EXISTS(SELECT 1 FROM subscriptions WHERE tmdb_id=$1 AND media_type=$3)`,
		id, itemType, mediaType).Scan(&inLib, &subbed); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": true, "tmdb_id": m.TmdbID, "media_type": mediaType,
		"title": m.Title, "original_title": m.OriginalName, "year": m.Year,
		"rating": m.Rating, "overview": m.Overview, "tagline": m.Tagline,
		"genres": m.Genres, "runtime_min": m.RuntimeMin,
		"poster": poster, "backdrop": backdrop,
		"status": m.Status, "total_seasons": m.TotalSeasons,
		"total_episodes": m.TotalEpisodes,
		"in_library":     inLib, "subscribed": subbed,
	})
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

// recognizeCandidate is one TMDB candidate for the 识别测试 page.
type recognizeCandidate struct {
	TMDBID     int64   `json:"tmdb_id"`
	Title      string  `json:"title"`
	MediaType  string  `json:"media_type"`
	Year       int     `json:"year"`
	Rating     float64 `json:"rating"`
	Confidence float64 `json:"confidence"`
	Poster     string  `json:"poster,omitempty"`
	Overview   string  `json:"overview,omitempty"`
}

// buildRecognizeCandidates scores raw TMDB results with the same
// ConfidenceFor the scraper uses, best first, capped at 10. Pure.
func buildRecognizeCandidates(mediaType, title string, year, season int, results []tmdb.SearchResult) []recognizeCandidate {
	out := []recognizeCandidate{}
	for _, r := range results {
		if r.ID <= 0 || r.TitleText() == "" {
			continue
		}
		poster := ""
		if r.PosterPath != "" {
			poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(r.PosterPath)
		}
		out = append(out, recognizeCandidate{
			TMDBID: r.ID, Title: r.TitleText(), MediaType: mediaType,
			Year: r.Year(), Rating: r.VoteAverage,
			Confidence: tmdb.ConfidenceFor(mediaType, season, title, year, r),
			Poster:     poster, Overview: r.Overview,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Confidence > out[j].Confidence
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func (d Deps) recognize(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		MediaType string `json:"media_type"`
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
	// TMDB candidates (A组 2026-12-20): real search results scored
	// like the scraper; no key / TMDB failure degrades to an empty
	// list plus a note, never fabricated candidates.
	candidates := []recognizeCandidate{}
	tmdbConfigured := false
	candidatesNote := ""
	mediaType := strings.ToLower(strings.TrimSpace(body.MediaType))
	if mediaType != "movie" && mediaType != "tv" {
		mediaType = ""
	}
	if client := tmdb.FromSettings(r.Context(), d.Settings); client != nil {
		tmdbConfigured = true
		types := []string{mediaType}
		if mediaType == "" {
			types = []string{"tv", "movie"}
			if !parsed.IsEpisode {
				types = []string{"movie", "tv"}
			}
		}
		season := -1
		if parsed.SeasonSet || parsed.IsEpisode {
			season = parsed.Season
		}
		var searchErr error
		for _, mt := range types {
			results, err := client.Search(r.Context(), mt, parsed.Title, parsed.Year)
			if err != nil {
				searchErr = err
				continue
			}
			candidates = append(candidates,
				buildRecognizeCandidates(mt, parsed.Title, parsed.Year, season, results)...)
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i].Confidence > candidates[j].Confidence
		})
		if len(candidates) > 10 {
			candidates = candidates[:10]
		}
		if len(candidates) == 0 && searchErr != nil {
			candidatesNote = "TMDB 查询失败"
			slog.Default().Warn("recognize tmdb search failed", "err", searchErr)
		}
	} else {
		candidatesNote = "未配置 TMDB API Key"
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"parsed": map[string]any{
			"title": parsed.Title, "year": parsed.Year,
			"season": parsed.Season, "episode": parsed.Episode,
			"tmdb_id": parsed.TmdbID, "is_episode": parsed.IsEpisode,
		},
		"matches":         matches,
		"candidates":      candidates,
		"tmdb_configured": tmdbConfigured,
		"candidates_note": candidatesNote,
	})
}

// playbackAcceptance is the C2 probe endpoint: {item_id} from
// the detail page or {cache_key} from the cache page, exactly
// one. It resolves + Range-probes ≤1KB and records no play
// state; the signed URL never appears in the response (the
// resolver result has no URL field by construction).
func (d Deps) playbackAcceptance(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ItemID   int64  `json:"item_id"`
		CacheKey string `json:"cache_key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请求无效"})
		return
	}
	if (body.ItemID > 0) == (strings.TrimSpace(body.CacheKey) != "") {
		httpx.WriteJSON(w, 400, map[string]string{"error": "item_id 与 cache_key 须二选一"})
		return
	}
	if d.Media == nil {
		httpx.WriteJSON(w, 503, map[string]string{"error": "媒体服务未就绪"})
		return
	}
	if body.ItemID > 0 {
		res, err := d.Media.PlaybackAcceptance(r.Context(), body.ItemID, r.UserAgent())
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		httpx.WriteJSON(w, 200, res)
		return
	}
	resolver := d.Media.PlaybackResolver()
	if resolver == nil {
		httpx.WriteJSON(w, 503, map[string]string{"error": "播放解析器未就绪"})
		return
	}
	httpx.WriteJSON(w, 200,
		resolver.AcceptanceCached(r.Context(), strings.TrimSpace(body.CacheKey), r.UserAgent()))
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

// isPlainThrottleReason reports an auto-recovering throttle /
// personal-Key cooldown (no operator action): plain
// 429/请求过于频繁 and declared 冷静期/请求过于密集/异常调用，
// without explicit risk-restriction wording.
func isPlainThrottleReason(reason string) bool {
	for _, kw := range []string{"操作行为异常", "暂时限制", "账号受限", "风控限制"} {
		if strings.Contains(reason, kw) {
			return false
		}
	}
	for _, kw := range []string{
		"429", "请求过于频繁", "冷静期", "请求过于密集",
		"异常调用", "暂时暂停",
	} {
		if strings.Contains(reason, kw) {
			return true
		}
	}
	return false
}
