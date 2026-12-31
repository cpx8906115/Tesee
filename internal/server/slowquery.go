package server

// On-demand slow-query sampling (E3): default OFF, no
// background goroutine, no pg_stat_statements dependency and
// no resident dashboard (健康总览/DB 行已按 用户要求删除，
// 不恢复常驻观测面）. An admin explicitly starts a bounded
// sampling window (<=300s); a ticker polls pg_stat_activity
// every 500ms for active queries older than the threshold
// and aggregates them by literal-redacted query shape. The
// window auto-stops; results stay readable until the next
// run. Sampling itself is one cheap indexed catalog query
// per tick and excludes its own backend.

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
)

const (
	slowSampleTick        = 500 * time.Millisecond
	slowSampleMaxSeconds  = 300
	slowSampleDefaultSecs = 60
	slowSampleMinThreshMs = 100
	slowSampleDefaultMs   = 500
	slowSampleMaxShapes   = 100
)

type slowShape struct {
	Query     string    `json:"query"`
	Samples   int       `json:"samples"`
	MaxMs     int64     `json:"max_ms"`
	LastSeen  time.Time `json:"last_seen"`
	WaitEvent string    `json:"wait_event,omitempty"`
}

type slowSampler struct {
	mu        sync.Mutex
	running   bool
	startedAt time.Time
	endsAt    time.Time
	threshMs  int64
	shapes    map[string]*slowShape
	cancel    context.CancelFunc
	err       string
}

var globalSlowSampler = &slowSampler{shapes: map[string]*slowShape{}}

type slowSampleReport struct {
	Running     bool        `json:"running"`
	ThresholdMs int64       `json:"threshold_ms,omitempty"`
	StartedAt   *time.Time  `json:"started_at,omitempty"`
	EndsAt      *time.Time  `json:"ends_at,omitempty"`
	Error       string      `json:"error,omitempty"`
	Shapes      []slowShape `json:"shapes"`
}

func (s *slowSampler) report() slowSampleReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	rep := slowSampleReport{Running: s.running,
		ThresholdMs: s.threshMs, Error: s.err, Shapes: []slowShape{}}
	if !s.startedAt.IsZero() {
		t := s.startedAt
		rep.StartedAt = &t
	}
	if s.running && !s.endsAt.IsZero() {
		t := s.endsAt
		rep.EndsAt = &t
	}
	for _, sh := range s.shapes {
		rep.Shapes = append(rep.Shapes, *sh)
	}
	sort.Slice(rep.Shapes, func(i, j int) bool {
		if rep.Shapes[i].MaxMs != rep.Shapes[j].MaxMs {
			return rep.Shapes[i].MaxMs > rep.Shapes[j].MaxMs
		}
		return rep.Shapes[i].Samples > rep.Shapes[j].Samples
	})
	return rep
}

var (
	slowStringLit = regexp.MustCompile(`'(?:[^']|'')*'`)
	slowNumberLit = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	slowSpace     = regexp.MustCompile(`\s+`)
)

// normalizeSlowQuery redacts literals so shapes aggregate and
// no setting value / token in a WHERE clause is displayed.
func normalizeSlowQuery(q string) string {
	q = slowStringLit.ReplaceAllString(q, "'?'")
	q = slowNumberLit.ReplaceAllString(q, "?")
	q = strings.TrimSpace(slowSpace.ReplaceAllString(q, " "))
	if len(q) > 300 {
		q = q[:300] + "…"
	}
	return q
}

func (s *slowSampler) record(query string, durMs int64, wait string, now time.Time) {
	shape := normalizeSlowQuery(query)
	if shape == "" {
		// pg_stat_activity hides other roles' query text from
		// the app role; still surface that a slow backend
		// exists instead of silently dropping it.
		shape = "<其他数据库用户查询，文本不可见>"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sh, ok := s.shapes[shape]
	if !ok {
		if len(s.shapes) >= slowSampleMaxShapes {
			return
		}
		sh = &slowShape{Query: shape}
		s.shapes[shape] = sh
	}
	sh.Samples++
	if durMs > sh.MaxMs {
		sh.MaxMs = durMs
	}
	sh.LastSeen = now
	if wait != "" {
		sh.WaitEvent = wait
	}
}

// start begins a bounded window; false when already running.
func (d Deps) startSlowSampling(seconds int, threshMs int64) bool {
	s := globalSlowSampler
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return false
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(seconds)*time.Second)
	s.running, s.startedAt = true, now
	s.endsAt = now.Add(time.Duration(seconds) * time.Second)
	s.threshMs, s.err, s.cancel = threshMs, "", cancel
	s.shapes = map[string]*slowShape{}
	s.mu.Unlock()

	logx.Go(d.Log, "slow-query-sampler", func() {
		defer func() {
			cancel()
			s.mu.Lock()
			s.running, s.cancel = false, nil
			s.mu.Unlock()
		}()
		ticker := time.NewTicker(slowSampleTick)
		defer ticker.Stop()
		for {
			d.sampleSlowOnce(ctx, threshMs)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return true
}

func (d Deps) sampleSlowOnce(ctx context.Context, threshMs int64) {
	if d.Store == nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := d.Store.Pool().Query(qctx, `
SELECT query,
       (EXTRACT(EPOCH FROM (now() - query_start)) * 1000)::bigint,
       COALESCE(wait_event_type || ':' || wait_event, '')
FROM pg_stat_activity
WHERE datname = current_database()
  AND state = 'active'
  AND pid <> pg_backend_pid()
  AND query_start IS NOT NULL
  AND now() - query_start > ($1::bigint * interval '1 millisecond')
  AND query NOT LIKE '%pg_stat_activity%'`, threshMs)
	if err != nil {
		globalSlowSampler.mu.Lock()
		globalSlowSampler.err = err.Error()
		globalSlowSampler.mu.Unlock()
		return
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var query, wait string
		var durMs int64
		if err := rows.Scan(&query, &durMs, &wait); err != nil {
			continue
		}
		globalSlowSampler.record(query, durMs, wait, now)
	}
}

func (d Deps) registerSlowQueries(mux *http.ServeMux) {
	mux.Handle("GET /api/system/slow-queries", d.Auth.RequireAdmin(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusOK, globalSlowSampler.report())
		})))
	mux.Handle("POST /api/system/slow-queries/start", d.Auth.RequireAdmin(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Seconds     int   `json:"seconds"`
				ThresholdMs int64 `json:"threshold_ms"`
			}
			if !httpx.DecodeJSONOptional(w, r, &body) {
				return
			}
			seconds := body.Seconds
			if seconds <= 0 {
				seconds = slowSampleDefaultSecs
			}
			if seconds > slowSampleMaxSeconds {
				seconds = slowSampleMaxSeconds
			}
			thresh := body.ThresholdMs
			if thresh < slowSampleMinThreshMs {
				thresh = slowSampleDefaultMs
			}
			if d.Store == nil {
				httpx.WriteJSON(w, http.StatusServiceUnavailable,
					map[string]string{"error": "数据库未配置"})
				return
			}
			if !d.startSlowSampling(seconds, thresh) {
				httpx.WriteJSON(w, http.StatusConflict,
					map[string]string{"error": "采样已在进行中"})
				return
			}
			httpx.WriteJSON(w, http.StatusOK, globalSlowSampler.report())
		})))
	mux.Handle("POST /api/system/slow-queries/stop", d.Auth.RequireAdmin(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			globalSlowSampler.mu.Lock()
			cancel := globalSlowSampler.cancel
			globalSlowSampler.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			httpx.WriteJSON(w, http.StatusOK, globalSlowSampler.report())
		})))
}
