package server

// Open API (Symedia parity, A-group 2026-12-18): a small
// key-authenticated surface for external tools/scripts —
// summary, library search, link feed (same gated transfer
// chain as TG/manual), subscribe, and diagnose. Disabled
// until the operator sets open_api_key in settings; the key
// is sent as X-API-Key and compared in constant time.
// Unlock gates are unchanged: feed goes through
// tgbot.LinkService exactly like a TG forward, above-cap
// prices return needs_confirm and spend nothing.

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/loginlimit"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pinyin"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

func (d Deps) registerOpenAPI(mux *http.ServeMux) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.openAPIKey(fn))
	}
	reg("GET /api/open/v1/health", d.openHealth)
	reg("GET /api/open/v1/tasks/status", d.openTasksStatus)
	reg("GET /api/open/v1/summary", d.openSummary)
	reg("GET /api/open/v1/search", d.openSearch)
	reg("POST /api/open/v1/feed", d.openFeed)
	reg("POST /api/open/v1/subscribe", d.openSubscribe)
	reg("GET /api/open/v1/diagnose", d.openDiagnose)
}

// openAPILimiter throttles wrong-key guessing per source IP
// (same 10-failures/15min policy as login, separate budget so
// API probing cannot lock out web login and vice versa).
var openAPILimiter = loginlimit.New()

func (d Deps) openAPIKey(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if d.Settings != nil {
			want, _ = d.Settings.Get(r.Context(), "open_api_key", "")
		}
		want = strings.TrimSpace(want)
		if want == "" {
			httpx.WriteJSON(w, http.StatusForbidden,
				map[string]string{"error": "Open API 未开启（设置 open_api_key 后启用）"})
			return
		}
		got := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if got == "" {
			if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
				got = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			}
		}
		key := "openapi|" + loginlimit.ClientIP(r)
		if locked, retryAfter := openAPILimiter.Locked(key); locked {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
			httpx.WriteJSON(w, http.StatusTooManyRequests,
				map[string]string{"error": "尝试过多，请稍后再试"})
			return
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			openAPILimiter.RecordFailure(key)
			httpx.WriteJSON(w, http.StatusUnauthorized,
				map[string]string{"error": "API 密钥无效"})
			return
		}
		openAPILimiter.Clear(key)
		next(w, r)
	})
}

func (d Deps) openSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	out := map[string]any{"name": "Tesea", "version": Version}
	if d.Store != nil {
		if v, err := d.Store.SchemaVersion(ctx); err == nil {
			out["schema"] = v
		}
		var items, movies, series, episodes, subsFollowing, subsTotal, pending int
		err := d.Store.Pool().QueryRow(ctx, `SELECT
  (SELECT count(*) FROM items WHERE missing_rounds=0),
  (SELECT count(*) FROM items WHERE type='movie' AND missing_rounds=0),
  (SELECT count(*) FROM items WHERE type='series' AND missing_rounds=0),
  (SELECT count(*) FROM items WHERE type='episode' AND missing_rounds=0),
  (SELECT count(*) FROM subscriptions WHERE status='following'),
  (SELECT count(*) FROM subscriptions),
  (SELECT count(*) FROM archive_records WHERE status='failed' AND NOT hidden)
  + (SELECT count(*) FROM transfer_records WHERE status='pending' AND NOT hidden)
  + (SELECT count(*) FROM unlock_ledger WHERE status IN ('pending','charged_no_link') AND NOT hidden)`).
			Scan(&items, &movies, &series, &episodes, &subsFollowing, &subsTotal, &pending)
		if err == nil {
			out["items"] = items
			out["movies"] = movies
			out["series"] = series
			out["episodes"] = episodes
			out["subs_following"] = subsFollowing
			out["subs_total"] = subsTotal
			out["pending"] = pending
		}
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (d Deps) openSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 q"})
		return
	}
	limit := 50
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 200 {
		limit = n
	}
	// Escaped ILIKE + name_chars pre-filter:
	// raw ILIKE made q=% return the whole library page and
	// CJK substrings seq-scanned (same guards as 8360 search).
	cond, condArgs := mediaserver.SearchCond(q, 1)
	args := append(condArgs, limit)
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT i.id,i.name,i.type,i.year,i.tmdb_id FROM items i
WHERE i.missing_rounds=0`+cond+`
ORDER BY i.type, i.year DESC, i.name LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	defer rows.Close()
	type hit struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		Type   string `json:"type"`
		Year   int    `json:"year"`
		TMDBID int64  `json:"tmdb_id"`
	}
	out := []hit{}
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.ID, &h.Name, &h.Type, &h.Year, &h.TMDBID); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		out = append(out, h)
	}
	if isASCIIletters(q) && len(out) < limit {
		// Pinyin initials (zjl -> 周杰伦): sort_name is a name
		// copy, not pinyin, so SQL cannot match; scan the
		// cached top-level title initials like 8320 search.
		seen := map[int64]bool{}
		for _, h := range out {
			seen[h.ID] = true
		}
		for _, h := range d.openPinyinHits(r, strings.ToLower(q), limit) {
			if !seen[h.ID] && len(out) < limit {
				out = append(out, hit(h))
			}
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"q": q, "items": out})
}

type openHit struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Year   int    `json:"year"`
	TMDBID int64  `json:"tmdb_id"`
}

func isASCIIletters(s string) bool {
	if len(s) < 2 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

var openPinyinCache struct {
	sync.Mutex
	at   time.Time
	hits []openHit
	pos  [][]string
}

func (d Deps) openPinyinHits(r *http.Request, q string, limit int) []openHit {
	openPinyinCache.Lock()
	if openPinyinCache.hits == nil || time.Since(openPinyinCache.at) > 5*time.Minute {
		rows, err := d.Store.Pool().Query(r.Context(), `
			SELECT id,name,type,year,tmdb_id FROM items
			WHERE missing_rounds=0 AND parent_id IS NULL
			  AND type IN ('movie','series','video','album','audiobook')`)
		if err == nil {
			openPinyinCache.hits, openPinyinCache.pos = nil, nil
			for rows.Next() {
				var h openHit
				if rows.Scan(&h.ID, &h.Name, &h.Type, &h.Year, &h.TMDBID) == nil {
					openPinyinCache.hits = append(openPinyinCache.hits, h)
					openPinyinCache.pos = append(openPinyinCache.pos, pinyin.Positions(h.Name))
				}
			}
			rows.Close()
			openPinyinCache.at = time.Now()
		}
	}
	hits, pos := openPinyinCache.hits, openPinyinCache.pos
	openPinyinCache.Unlock()
	var prefix, substr []openHit
	for i, p := range pos {
		switch pinyin.MatchPositions(p, q) {
		case 2:
			prefix = append(prefix, hits[i])
		case 1:
			substr = append(substr, hits[i])
		}
		if len(prefix) >= limit {
			break
		}
	}
	out := append(prefix, substr...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// openFeed feeds one link/text into the same gated transfer
// chain as TG forwards. confirm=true is the explicit paid
// confirmation, same semantics as POST /api/cloud/transfer.
func (d Deps) openFeed(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Link    string `json:"link"`
		URL     string `json:"url"`
		Text    string `json:"text"`
		Confirm bool   `json:"confirm"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	raw := strings.TrimSpace(body.Link)
	if raw == "" {
		raw = strings.TrimSpace(body.URL)
	}
	if raw == "" {
		raw = strings.TrimSpace(body.Text)
	}
	links := tgbot.DetectLinks(raw)
	if len(links) == 0 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error": "未识别到链接（支持 HDHaven/聚影/115/光鸭分享链接）"})
		return
	}
	if d.writeGateClosed(w, r) {
		return
	}
	if d.Links == nil {
		httpx.WriteJSON(w, http.StatusNotImplemented,
			map[string]string{"error": "转存链未配置"})
		return
	}
	res, err := d.Links.Handle(r.Context(), links[0], body.Confirm)
	if err != nil {
		msg := res.Message
		if msg == "" {
			msg = "转存处理失败"
		}
		httpx.WriteJSON(w, http.StatusBadGateway, transferResponse(res, len(links), msg))
		return
	}
	status := http.StatusOK
	switch res.Status {
	case tgbot.StatusTransferred, tgbot.StatusUnlocked, tgbot.StatusNeedsConfirm:
	case tgbot.StatusGateClosed:
		status = http.StatusLocked
	case tgbot.StatusPending:
		status = http.StatusConflict
	default:
		status = http.StatusBadGateway
	}
	errMsg := ""
	if status != http.StatusOK {
		errMsg = res.Message
	}
	httpx.WriteJSON(w, status, transferResponse(res, len(links), errMsg))
}

func (d Deps) openSubscribe(w http.ResponseWriter, r *http.Request) {
	if d.Subs == nil {
		httpx.WriteJSON(w, http.StatusNotImplemented,
			map[string]string{"error": "订阅引擎未配置"})
		return
	}
	var body subs.Subscription
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	body.ID = 0
	sub, err := d.Subs.Create(r.Context(), body)
	if err != nil {
		httpx.WriteJSON(w, http.StatusUnprocessableEntity,
			map[string]string{"error": err.Error()})
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, sub)
}

// openDiagnose reports coarse health without secrets: DB ping,
// schema, cloud-write gate, pending counts, scheduler jobs.
func (d Deps) openDiagnose(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	out := map[string]any{"version": Version}
	if d.Store != nil {
		out["db_ok"] = d.Store.Ping(ctx) == nil
		if v, err := d.Store.SchemaVersion(ctx); err == nil {
			out["schema"] = v
		}
	}
	if d.Settings != nil {
		v, _ := d.Settings.Get(ctx, "cloud_write_enabled", "0")
		out["cloud_write"] = v == "1" || strings.EqualFold(v, "true")
	}
	if d.Scheduler != nil {
		jobs := []map[string]any{}
		for _, js := range d.Scheduler.Status() {
			jobs = append(jobs, map[string]any{
				"name": js.Name, "running": js.Running,
				"last_status": js.LastStatus,
			})
		}
		out["jobs"] = jobs
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// openHealth is the read-only health alias for external
// monitors (Uptime Kuma etc.): version, DB reachability,
// schema, uptime, and a coarse task summary. Same data as
// diagnose/summary, no new queries beyond a ping.
func (d Deps) openHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	dbOK := false
	schema := 0
	if d.Store != nil {
		dbOK = d.Store.Ping(ctx) == nil
		if v, err := d.Store.SchemaVersion(ctx); err == nil {
			schema = v
		}
	}
	running, failed := 0, 0
	if d.Scheduler != nil {
		for _, js := range d.Scheduler.Status() {
			if js.Running {
				running++
			}
			if js.LastStatus == "failed" || js.LastStatus == "timeout" {
				failed++
			}
		}
	}
	status := "ok"
	if !dbOK {
		status = "error"
	} else if failed > 0 {
		status = "degraded"
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"name": "Tesea", "version": Version, "status": status,
		"ok": dbOK, "db_ok": dbOK, "schema": schema,
		"uptime_sec":    int64(time.Since(startedAt).Seconds()),
		"tasks_running": running, "tasks_failed": failed,
	})
}

// openTasksStatus lists every scheduler job's latest state
// (same snapshot as the admin logs page / diagnose, with
// last/next run times for external monitoring).
func (d Deps) openTasksStatus(w http.ResponseWriter, r *http.Request) {
	type taskRow struct {
		Name        string     `json:"name"`
		Running     bool       `json:"running"`
		LastStatus  string     `json:"last_status,omitempty"`
		LastError   string     `json:"last_error,omitempty"`
		LastRun     *time.Time `json:"last_run,omitempty"`
		LastSuccess *time.Time `json:"last_success,omitempty"`
		NextRun     *time.Time `json:"next_run,omitempty"`
		IntervalSec int64      `json:"interval_sec,omitempty"`
		DailyAt     string     `json:"daily_at,omitempty"`
	}
	tasks := []taskRow{}
	running, failed := 0, 0
	if d.Scheduler != nil {
		for _, js := range d.Scheduler.Status() {
			row := taskRow{Name: js.Name, Running: js.Running,
				LastStatus: js.LastStatus, LastError: js.LastError,
				DailyAt: js.DailyAt}
			if js.Interval > 0 {
				row.IntervalSec = int64(js.Interval.Seconds())
			}
			if !js.LastRun.IsZero() {
				row.LastRun = &js.LastRun
			}
			if !js.LastSuccess.IsZero() {
				row.LastSuccess = &js.LastSuccess
			}
			if !js.NextRun.IsZero() {
				row.NextRun = &js.NextRun
			}
			if js.Running {
				running++
			}
			if js.LastStatus == "failed" || js.LastStatus == "timeout" {
				failed++
			}
			tasks = append(tasks, row)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"version": Version, "tasks": tasks,
		"total": len(tasks), "running": running, "failed": failed,
	})
}
