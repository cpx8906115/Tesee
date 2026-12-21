package mediaserver

// Chart memberships （榜单馆藏， schema v35): materialised
// douban_top250 / netflix / cn_now_playing membership matched
// onto local items, so a rule library with chart= filters by
// a plain EXISTS (buildListQueries) instead of calling out to
// TMDB/Douban per list request. Refresh replaces a chart
// wholesale in one transaction; a failed source keeps the old
// rows (a TMDB/Douban outage must not empty the shelf).
//
// Sources:
//   - netflix: TMDB discover/tv with_networks=213 (Netflix),
//     popularity order, matched by tmdb_id on series rows.
//   - cn_now_playing: TMDB discover/movie
//     with_origin_country=CN, primary release within the last
//     90 days, popularity order, matched by tmdb_id on movies.
//   - douban_top250: Douban's mobile rexxar collection API
//     (no key; iPhone UA), matched by title+year on movies.
//
// Trigger: POST /api/media/charts/refresh (admin), plus a
// background refresh when GET /api/media/rule-templates finds
// any chart empty or older than 24h (maybeRefreshCharts,
// re-entry guarded, never blocks the response).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
)

const (
	chartStaleAfter    = 24 * time.Hour
	chartCheckInterval = 10 * time.Minute
	// Page caps: 20 titles/page. Netflix热播 200 部、国内热映
	// 100 部足够成馆藏，又不把刷新拖成长任务（TMDB 限速器
	// 250ms/req 默认）。
	chartNetflixPages = 10
	chartCNNnowPages  = 5
	doubanTop250URL   = "https://m.douban.com/rexxar/api/v2/subject_collection/movie_top250/items"
	doubanUA          = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) " +
		"AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"
)

// chartEntry is one ranked source entry before local matching:
// either a TMDB id (netflix/cn_now) or title+year (douban).
type chartEntry struct {
	tmdbID int64
	title  string
	year   int
	rank   int
}

// RefreshCharts refreshes every chart and returns matched
// item counts per chart plus per-chart errors (a chart that
// fails keeps its previous rows; the others still update).
func (s *Service) RefreshCharts(ctx context.Context) (map[string]int, map[string]string) {
	counts := map[string]int{}
	errs := map[string]string{}
	for _, chart := range []string{ChartNetflix, ChartCNNnowPlaying, ChartDoubanTop250} {
		n, err := s.refreshChart(ctx, chart)
		if err != nil {
			errs[chart] = err.Error()
			s.log.Warn("chart refresh failed", "chart", chart, "err", err)
			continue
		}
		counts[chart] = n
		s.log.Info("chart refreshed", "chart", chart, "items", n)
	}
	return counts, errs
}

func (s *Service) refreshChart(ctx context.Context, chart string) (int, error) {
	var entries []chartEntry
	var err error
	switch chart {
	case ChartNetflix:
		entries, err = s.fetchTMDBChart(ctx, "/discover/tv", url.Values{
			"with_networks": {"213"},
			"sort_by":       {"popularity.desc"},
		}, chartNetflixPages)
	case ChartCNNnowPlaying:
		now := time.Now()
		entries, err = s.fetchTMDBChart(ctx, "/discover/movie", url.Values{
			"with_origin_country":      {"CN"},
			"primary_release_date.gte": {now.AddDate(0, 0, -90).Format("2006-01-02")},
			"primary_release_date.lte": {now.Format("2006-01-02")},
			"sort_by":                  {"popularity.desc"},
		}, chartCNNnowPages)
	case ChartDoubanTop250:
		entries, err = s.fetchDoubanTop250(ctx)
	default:
		return 0, fmt.Errorf("unknown chart %q", chart)
	}
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		// An empty source list is an upstream anomaly, not a
		// truth worth wiping the shelf for.
		return 0, fmt.Errorf("chart source returned no entries")
	}
	return s.replaceChartMemberships(ctx, chart, entries)
}

// fetchTMDBChart pages a discover endpoint through the shared
// rate-limited TMDB client.
func (s *Service) fetchTMDBChart(ctx context.Context, path string, query url.Values, maxPages int) ([]chartEntry, error) {
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return nil, fmt.Errorf("tmdb api key not configured")
	}
	var entries []chartEntry
	seen := map[int64]bool{}
	for page := 1; page <= maxPages; page++ {
		q := url.Values{}
		for k, vs := range query {
			q[k] = append([]string{}, vs...)
		}
		q.Set("page", strconv.Itoa(page))
		results, totalPages, _, err := client.ListPage(ctx, path, q)
		if err != nil {
			return nil, err
		}
		for _, r := range results {
			if r.ID <= 0 || seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			entries = append(entries, chartEntry{
				tmdbID: r.ID, rank: len(entries) + 1,
			})
		}
		if page >= totalPages || len(results) == 0 {
			break
		}
	}
	return entries, nil
}

type doubanItem struct {
	Title string          `json:"title"`
	Year  json.RawMessage `json:"year"`
}

func (d doubanItem) yearInt() int {
	var n int
	if err := json.Unmarshal(d.Year, &n); err == nil {
		return n
	}
	var str string
	if err := json.Unmarshal(d.Year, &str); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(str))
	}
	return n
}

// fetchDoubanTop250 pages the rexxar collection API
// (50/page, 250 total). doubanBaseURL is a test override.
func (s *Service) fetchDoubanTop250(ctx context.Context) ([]chartEntry, error) {
	base := s.doubanBaseURL
	if base == "" {
		base = doubanTop250URL
	}
	client := s.chartHTTP
	if client == nil {
		client = httpx.NewClient(20 * time.Second)
	}
	var entries []chartEntry
	for start := 0; start < 250; start += 50 {
		u := fmt.Sprintf("%s?start=%d&count=50", base, start)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", doubanUA)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Referer", "https://m.douban.com/")
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("douban request failed: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("douban request failed: status %d", resp.StatusCode)
		}
		var payload struct {
			Items []doubanItem `json:"subject_collection_items"`
			Alt   []doubanItem `json:"items"`
			Total int          `json:"total"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("douban response parse failed: %w", err)
		}
		items := payload.Items
		if len(items) == 0 {
			items = payload.Alt
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			title := strings.TrimSpace(it.Title)
			if title == "" {
				continue
			}
			entries = append(entries, chartEntry{
				title: title, year: it.yearInt(),
				rank: len(entries) + 1,
			})
		}
		if payload.Total > 0 && len(entries) >= payload.Total {
			break
		}
	}
	return entries, nil
}

// replaceChartMemberships matches entries onto local items
// and swaps the chart's rows in one transaction. TMDB charts
// match by tmdb_id within the right item type (movie/tv id
// namespaces overlap numerically); douban matches movie
// title+year. Every matching shell row gets a membership so
// the presented copy always matches.
func (s *Service) replaceChartMemberships(ctx context.Context, chart string, entries []chartEntry) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`DELETE FROM chart_memberships WHERE chart=$1`, chart); err != nil {
		return 0, err
	}
	matched := 0
	for _, e := range entries {
		var tag interface{ RowsAffected() int64 }
		var err error
		if e.tmdbID > 0 {
			itemType := ItemSeries
			if chart == ChartCNNnowPlaying {
				itemType = ItemMovie
			}
			tag, err = tx.Exec(ctx, `
INSERT INTO chart_memberships (chart, item_id, rank, updated_at)
SELECT $1, i.id, $3, now() FROM items i
WHERE i.type=$4 AND i.tmdb_id=$2 AND i.missing_rounds=0
ON CONFLICT (chart, item_id) DO UPDATE
  SET rank=EXCLUDED.rank, updated_at=now()`,
				chart, e.tmdbID, e.rank, itemType)
		} else {
			tag, err = tx.Exec(ctx, `
INSERT INTO chart_memberships (chart, item_id, rank, updated_at)
SELECT $1, i.id, $4, now() FROM items i
WHERE i.type='movie' AND i.missing_rounds=0
  AND (lower(btrim(i.name))=lower($2)
       OR lower(btrim(i.sort_name))=lower($2))
  AND ($3=0 OR i.year=$3)
ON CONFLICT (chart, item_id) DO UPDATE
  SET rank=EXCLUDED.rank, updated_at=now()`,
				chart, e.title, e.year, e.rank)
		}
		if err != nil {
			return 0, err
		}
		matched += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return matched, nil
}

// --- background refresh ----------------------------------------------

// SetChartAutoRefreshEnabled toggles the background chart
// refresh maybeRefreshCharts kicks from the templates
// endpoint (tests disable it so no real TMDB/Douban traffic
// leaves the test process).
func (s *Service) SetChartAutoRefreshEnabled(on bool) {
	s.disableChartAutoRefresh = !on
}

var (
	chartRefreshMu   sync.Mutex
	chartRefreshing  bool
	chartLastChecked time.Time
)

// maybeRefreshCharts kicks a background refresh when any
// chart is empty or stale (>24h). Non-blocking and
// re-entry/throttle guarded; failures only log.
func (s *Service) maybeRefreshCharts() {
	if s.pool == nil || s.disableChartAutoRefresh {
		return
	}
	chartRefreshMu.Lock()
	if chartRefreshing || time.Since(chartLastChecked) < chartCheckInterval {
		chartRefreshMu.Unlock()
		return
	}
	chartLastChecked = time.Now()
	chartRefreshMu.Unlock()
	go func() {
		defer logx.Recover(s.log, "chart-refresh-check")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		stale, err := s.chartsStale(ctx)
		if err != nil {
			s.log.Warn("chart staleness check failed", "err", err)
			return
		}
		if !stale {
			return
		}
		chartRefreshMu.Lock()
		if chartRefreshing {
			chartRefreshMu.Unlock()
			return
		}
		chartRefreshing = true
		chartRefreshMu.Unlock()
		defer func() {
			chartRefreshMu.Lock()
			chartRefreshing = false
			chartRefreshMu.Unlock()
		}()
		rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer rcancel()
		s.RefreshCharts(rctx)
	}()
}

func (s *Service) chartsStale(ctx context.Context) (bool, error) {
	rows, err := s.pool.Query(ctx, `
SELECT chart, max(updated_at) FROM chart_memberships
WHERE chart IN ($1,$2,$3) GROUP BY chart`,
		ChartDoubanTop250, ChartNetflix, ChartCNNnowPlaying)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	fresh := map[string]bool{}
	for rows.Next() {
		var chart string
		var updated *time.Time
		if err := rows.Scan(&chart, &updated); err != nil {
			return false, err
		}
		if updated != nil && time.Since(*updated) < chartStaleAfter {
			fresh[chart] = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return len(fresh) < 3, nil
}
