package subs

// 全库缺集扫描 / 剧集补全 (2026-12-16).
//
// items has no total_episodes column, so the old scan page
// (episode_count vs a never-populated total) could never show a
// gap. This file caches TMDB per-season episode counts in
// tmdb_tv_totals (migration v19, refreshed in batches through the
// shared rate-limited TMDB client) and diffs them against the
// distinct episode numbers actually in the library, grouped by
// (tmdb_id, season) so dual-root duplicates count once.
//
// Classification is deliberately conservative — the library has
// absolute-numbered 国漫 (S02 carrying E31-E59), misidentified
// shells (a lone E721) and date-parsed episode numbers, and a
// subscription created for those would search for nonsense:
//   - complete: distinct have-count >= TMDB season total (covers
//     absolute numbering whose count is whole), or every
//     1..total present.
//   - missing: 1..total has holes and max(have) <= total, so
//     the missing numbers are trustworthy. Rows with at least
//     half the season already in the library are eligible for
//     auto-subscription. 整季未入库 (have=0, other seasons of a
//     followed show) is subscribed only on explicit request
//     (2026-12-16「整季未入库也订」); low-coverage
//     shells (a lone misidentified episode against a
//     200-episode total) are reported but never subscribed
//     in bulk.
//   - anomaly: have-count < total but numbers run past the total
//     (absolute numbering partial / misidentification) — reported,
//     never auto-subscribed.
//   - unknown: TMDB total not fetched yet (or 0 upstream).
// Season 0 (specials) is reported in the summary only.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// GapRow is one (series, season) line of the inventory.
type GapRow struct {
	TmdbID       int64  `json:"tmdb_id"`
	Title        string `json:"title"`
	Year         int    `json:"year"`
	Season       int    `json:"season"`
	Status       string `json:"status"` // TMDB series status
	Total        int    `json:"total"`
	HaveCount    int    `json:"have_count"`
	Missing      []int  `json:"missing,omitempty"`
	MissingCount int    `json:"missing_count"`
	Kind         string `json:"kind"` // missing|anomaly|unknown
	Reason       string `json:"reason,omitempty"`
	Subscribed   bool   `json:"subscribed"`
	Eligible     bool   `json:"eligible"` // safe to auto-subscribe
}

// GapSummary aggregates the inventory.
type GapSummary struct {
	Series           int `json:"series"` // distinct TMDB series in library
	Seasons          int `json:"seasons"`
	CompleteSeasons  int `json:"complete_seasons"`
	MissingSeasons   int `json:"missing_seasons"`
	MissingEpisodes  int `json:"missing_episodes"`
	AnomalySeasons   int `json:"anomaly_seasons"`
	UnknownSeasons   int `json:"unknown_seasons"`  // totals not fetched / 0
	StaleSeries      int `json:"stale_series"`     // totals missing or >7d old
	SpecialSeasons   int `json:"special_seasons"`  // season 0, not judged
	Subscribed       int `json:"subscribed"`       // missing seasons already followed
	EligibleSeasons  int `json:"eligible_seasons"` // missing, >=50% in library, not yet followed
	EligibleEpisodes int `json:"eligible_episodes"`
	// WholeSeason*: missing with have=0, not yet followed —
	// subscribed only via include_whole_season.
	WholeSeasonSeasons  int `json:"whole_season_seasons"`
	WholeSeasonEpisodes int `json:"whole_season_episodes"`
	// LowCoverage*: missing, 0<have<50%, not yet followed —
	// 疑误识别/残片, never bulk-subscribed.
	LowCoverageSeasons  int `json:"low_coverage_seasons"`
	LowCoverageEpisodes int `json:"low_coverage_episodes"`
}

// GapReport is the full inventory: summary + non-complete rows.
type GapReport struct {
	Summary GapSummary `json:"summary"`
	Rows    []GapRow   `json:"rows"`
}

// classifySeason is the pure judgement for one season.
func classifySeason(total int, have []int) (kind string, missing []int) {
	if total <= 0 {
		return "unknown", nil
	}
	present := map[int]bool{}
	maxHave, minHave, over := 0, 0, 0
	for _, ep := range have {
		if ep > 0 {
			present[ep] = true
			if ep > maxHave {
				maxHave = ep
			}
			if minHave == 0 || ep < minHave {
				minHave = ep
			}
			if ep > total {
				over++
			}
		}
	}
	for ep := 1; ep <= total; ep++ {
		if !present[ep] {
			missing = append(missing, ep)
		}
	}
	if len(missing) == 0 {
		return "complete", nil
	}
	// Absolute numbering: a contiguous run at least total long
	// starting past 1 (S02 carrying E31-E59 for a 29-ep season)
	// is whole even though 1..total has holes. A run with holes
	// inside it is not: count>=total alone used to call 19
	// holed seasons complete.
	if len(present) >= total && minHave > 1 &&
		maxHave-minHave+1 == len(present) {
		return "complete", nil
	}
	if over > 0 {
		// Small overshoot with solid in-range coverage is a
		// numbering quirk, not misidentification: 斗罗大陆
		// 264 eps against a 240 total still has 25 real holes.
		inRange := total - len(missing)
		if over <= 2 && maxHave-total <= 10 && inRange*2 >= total {
			return "missing", missing
		}
		return "anomaly", nil
	}
	return "missing", missing
}

type gapSeries struct {
	tmdbID  int64
	title   string
	year    int
	status  string
	seasons map[int]int // TMDB season -> episode_count
	fetched *time.Time
	have    map[int][]int // season -> distinct episode numbers
}

// loadGapSeries reads library + cached totals + subscriptions.
func (e *Engine) loadGapSeries(ctx context.Context) (map[int64]*gapSeries, map[[2]int64]bool, error) {
	series := map[int64]*gapSeries{}
	get := func(id int64) *gapSeries {
		s, ok := series[id]
		if !ok {
			s = &gapSeries{tmdbID: id, seasons: map[int]int{}, have: map[int][]int{}}
			series[id] = s
		}
		return s
	}
	rows, err := e.pool.Query(ctx, `
SELECT tmdb_id, max(name), max(year) FROM items
WHERE type='series' AND tmdb_id>0 GROUP BY tmdb_id`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id int64
		var name string
		var year int
		if err := rows.Scan(&id, &name, &year); err != nil {
			rows.Close()
			return nil, nil, err
		}
		s := get(id)
		s.title, s.year = name, year
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = e.pool.Query(ctx, `
SELECT DISTINCT s.tmdb_id, e.season_no, e.episode_no
FROM items e JOIN items s ON s.id=e.series_id AND s.type='series'
WHERE e.type='episode' AND e.missing_rounds=0 AND s.tmdb_id>0 AND e.episode_no>0`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id int64
		var season, ep int
		if err := rows.Scan(&id, &season, &ep); err != nil {
			rows.Close()
			return nil, nil, err
		}
		s := get(id)
		s.have[season] = append(s.have[season], ep)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = e.pool.Query(ctx, `
SELECT tmdb_id, status, seasons, fetched_at FROM tmdb_tv_totals`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id int64
		var status string
		var raw []byte
		var fetched time.Time
		if err := rows.Scan(&id, &status, &raw, &fetched); err != nil {
			rows.Close()
			return nil, nil, err
		}
		s, ok := series[id]
		if !ok {
			continue
		}
		s.status = status
		s.fetched = &fetched
		var m map[string]int
		if json.Unmarshal(raw, &m) == nil {
			for k, v := range m {
				var sn int
				if _, err := fmt.Sscan(k, &sn); err == nil {
					s.seasons[sn] = v
				}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	subscribed := map[[2]int64]bool{}
	rows, err = e.pool.Query(ctx, `
SELECT tmdb_id, season FROM subscriptions
WHERE media_type='tv' AND status='following' AND tmdb_id>0`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id int64
		var season int
		if err := rows.Scan(&id, &season); err != nil {
			rows.Close()
			return nil, nil, err
		}
		subscribed[[2]int64{id, int64(season)}] = true
	}
	rows.Close()
	return series, subscribed, rows.Err()
}

// GapInventory diffs library episodes against cached TMDB totals.
func (e *Engine) GapInventory(ctx context.Context) (GapReport, error) {
	series, subscribed, err := e.loadGapSeries(ctx)
	if err != nil {
		return GapReport{}, err
	}
	rep := GapReport{Rows: []GapRow{}}
	rep.Summary.Series = len(series)
	staleBefore := e.now().Add(-7 * 24 * time.Hour)
	for _, s := range series {
		if s.fetched == nil || s.fetched.Before(staleBefore) {
			rep.Summary.StaleSeries++
		}
		// Judge every season TMDB knows about plus every season
		// present in the library (a season TMDB lacks is unknown).
		seasonSet := map[int]bool{}
		for sn := range s.seasons {
			seasonSet[sn] = true
		}
		for sn := range s.have {
			seasonSet[sn] = true
		}
		for sn := range seasonSet {
			if sn <= 0 {
				rep.Summary.SpecialSeasons++
				continue
			}
			rep.Summary.Seasons++
			total := s.seasons[sn]
			have := s.have[sn]
			kind, missing := classifySeason(total, have)
			switch kind {
			case "complete":
				rep.Summary.CompleteSeasons++
				continue
			case "missing":
				rep.Summary.MissingSeasons++
				rep.Summary.MissingEpisodes += len(missing)
			case "anomaly":
				rep.Summary.AnomalySeasons++
			default:
				rep.Summary.UnknownSeasons++
			}
			row := GapRow{
				TmdbID: s.tmdbID, Title: s.title, Year: s.year,
				Season: sn, Status: s.status, Total: total,
				HaveCount: len(have), Missing: missing,
				MissingCount: len(missing), Kind: kind,
				Subscribed: subscribed[[2]int64{s.tmdbID, int64(sn)}],
			}
			if kind == "anomaly" {
				row.MissingCount = total - len(have)
				if row.MissingCount < 0 {
					row.MissingCount = 0
				}
				row.Reason = "集号超出本季总集数（绝对集号/误识别），不自动订阅"
			}
			if kind == "unknown" {
				switch {
				case s.fetched == nil:
					row.Reason = "TMDB 总集数未刷新"
				case s.status == "NotFound":
					row.Reason = "TMDB 无此条目（id 已失效），刷新无用"
				case len(s.seasons) > 0:
					row.Reason = "TMDB 未收录本季总集数，刷新无用"
				default:
					row.Reason = "TMDB 本季总集数为 0（未播/未定），待上游更新"
				}
			}
			if kind == "missing" {
				// In-range coverage: over-total numbers (small
				// overshoot quirk) must not inflate eligibility.
				row.Eligible = (total-len(missing))*2 >= total
				if !row.Eligible {
					if len(have) == 0 {
						row.Reason = "整季未入库（需手动整季订阅）"
					} else {
						row.Reason = "入库覆盖不足一半（疑误识别/残片），不自动订阅"
					}
				}
			}
			if row.Subscribed && kind == "missing" {
				rep.Summary.Subscribed++
			}
			if row.Eligible && !row.Subscribed {
				rep.Summary.EligibleSeasons++
				rep.Summary.EligibleEpisodes += len(missing)
			}
			if kind == "missing" && !row.Eligible && !row.Subscribed {
				if len(have) == 0 {
					rep.Summary.WholeSeasonSeasons++
					rep.Summary.WholeSeasonEpisodes += len(missing)
				} else {
					rep.Summary.LowCoverageSeasons++
					rep.Summary.LowCoverageEpisodes += len(missing)
				}
			}
			rep.Rows = append(rep.Rows, row)
		}
	}
	sort.Slice(rep.Rows, func(i, j int) bool {
		a, b := rep.Rows[i], rep.Rows[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind // anomaly < missing < unknown
		}
		if a.MissingCount != b.MissingCount {
			return a.MissingCount < b.MissingCount
		}
		if a.Title != b.Title {
			return a.Title < b.Title
		}
		return a.Season < b.Season
	})
	return rep, nil
}

// RefreshGapTotals fetches TMDB details for up to limit stale
// series (in-library plus subscription-only — a search-subscribed
// show not yet入库 used to never get totals, so its total stayed
// 0 and missing judgement nil forever; never fetched first, then
// oldest) and caches their
// per-season totals. Returns fetched / remaining-stale / errors.
// The shared TMDB client rate-limits (tmdb_rate_ms, default
// 250ms), so a 200 batch takes ~1 minute worst case.
func (e *Engine) RefreshGapTotals(ctx context.Context, limit int) (fetched, remaining int, errs []string, err error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	client := tmdb.FromSettings(ctx, e.settings)
	if client == nil {
		return 0, 0, nil, fmt.Errorf("%w: TMDB 未配置：请先在设置里填写 TMDB API Key", ErrInvalid)
	}
	rows, err := e.pool.Query(ctx, `
SELECT s.tmdb_id FROM (SELECT tmdb_id FROM items
  WHERE type='series' AND tmdb_id>0
  UNION SELECT tmdb_id FROM subscriptions
  WHERE media_type='tv' AND tmdb_id>0) s
LEFT JOIN tmdb_tv_totals t ON t.tmdb_id=s.tmdb_id
WHERE t.tmdb_id IS NULL OR t.fetched_at < now()-interval '7 days'
   OR (t.next_air_date <> '' AND t.next_air_date < CURRENT_DATE::text
       AND t.fetched_at < now()-interval '6 hours')
ORDER BY t.fetched_at ASC NULLS FIRST, s.tmdb_id
LIMIT $1`, limit)
	if err != nil {
		return 0, 0, nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, nil, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return fetched, 0, errs, err
		}
		meta, derr := client.Details(ctx, "tv", id)
		if derr != nil {
			if errors.Is(derr, tmdb.ErrNotFound) {
				// Dead TMDB id: cache an empty row so it is not
				// refetched every batch; judged unknown.
				// Clear any previously cached totals too: a
				// dead id must not keep judging gaps from
				// stale season counts.
				_, _ = e.pool.Exec(ctx, `
INSERT INTO tmdb_tv_totals(tmdb_id,status,fetched_at) VALUES($1,'NotFound',now())
ON CONFLICT(tmdb_id) DO UPDATE SET status='NotFound',title='',
  total_episodes=0,seasons='{}'::jsonb,fetched_at=now()`, id)
				fetched++
				continue
			}
			errs = append(errs, fmt.Sprintf("tmdb %d: %v", id, derr))
			continue
		}
		seasons := map[string]int{}
		for _, sn := range meta.Seasons {
			if sn.SeasonNumber > 0 && sn.EpisodeCount > 0 {
				seasons[fmt.Sprint(sn.SeasonNumber)] = sn.EpisodeCount
			}
		}
		raw, _ := json.Marshal(seasons)
		if _, err := e.pool.Exec(ctx, `
INSERT INTO tmdb_tv_totals(tmdb_id,title,status,total_episodes,seasons,fetched_at,
  next_air_date,next_season_no,next_episode_no)
VALUES($1,$2,$3,$4,$5,now(),$6,$7,$8)
ON CONFLICT(tmdb_id) DO UPDATE SET title=EXCLUDED.title,
  status=EXCLUDED.status,total_episodes=EXCLUDED.total_episodes,
  seasons=EXCLUDED.seasons,fetched_at=now(),
  next_air_date=EXCLUDED.next_air_date,
  next_season_no=EXCLUDED.next_season_no,
  next_episode_no=EXCLUDED.next_episode_no`,
			id, meta.Title, meta.Status, meta.TotalEpisodes, raw,
			meta.NextEpisodeAirDate, meta.NextEpisodeSeason, meta.NextEpisodeNumber); err != nil {
			return fetched, 0, errs, err
		}
		fetched++
	}
	err = e.pool.QueryRow(ctx, `
SELECT count(*) FROM (SELECT tmdb_id FROM items
  WHERE type='series' AND tmdb_id>0
  UNION SELECT tmdb_id FROM subscriptions
  WHERE media_type='tv' AND tmdb_id>0) s
LEFT JOIN tmdb_tv_totals t ON t.tmdb_id=s.tmdb_id
WHERE t.tmdb_id IS NULL OR t.fetched_at < now()-interval '7 days'
   OR (t.next_air_date <> '' AND t.next_air_date < CURRENT_DATE::text
       AND t.fetched_at < now()-interval '6 hours')`).Scan(&remaining)
	if err == nil {
		// Totals moved: following subscriptions must not keep
		// a frozen total, and done ones reopen on growth.
		if serr := e.SyncSubscriptionTotals(ctx); serr != nil {
			errs = append(errs, "sync subscription totals: "+serr.Error())
		}
	}
	return fetched, remaining, errs, err
}

// RefreshFollowingTotals (B2) refreshes TMDB totals for
// following subscriptions in small batches every 6h (job
// cadence), so next_episode/total growth is seen the same
// day instead of at the daily gap refresh. Sync wakes subs
// whose total grew.
func (e *Engine) RefreshFollowingTotals(ctx context.Context, limit int) (int, []string, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := e.pool.Query(ctx, `
SELECT DISTINCT s.tmdb_id FROM subscriptions s
LEFT JOIN tmdb_tv_totals t ON t.tmdb_id=s.tmdb_id
WHERE s.status='following' AND s.media_type='tv' AND s.tmdb_id>0
  AND (t.tmdb_id IS NULL OR t.fetched_at < now()-interval '6 hours')
ORDER BY s.tmdb_id LIMIT $1`, limit)
	if err != nil {
		return 0, nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	if len(ids) == 0 {
		// Still reconcile totals (a previous fetch may have
		// landed new totals without a successful sync).
		return 0, nil, e.SyncSubscriptionTotals(ctx)
	}
	client := tmdb.FromSettings(ctx, e.settings)
	if client == nil {
		return 0, nil, fmt.Errorf("%w: TMDB 未配置", ErrInvalid)
	}
	fetched := 0
	var errs []string
	for _, id := range ids {
		var oldNext int
		_ = e.pool.QueryRow(ctx,
			`SELECT next_episode_no FROM tmdb_tv_totals WHERE tmdb_id=$1`, id).Scan(&oldNext)
		meta, derr := client.Details(ctx, "tv", id)
		if derr != nil {
			if errors.Is(derr, tmdb.ErrNotFound) {
				continue
			}
			errs = append(errs, fmt.Sprintf("tmdb %d: %v", id, derr))
			continue
		}
		e.cacheTVTotals(ctx, id, meta)
		// A3: per-episode airdates for the calendar
		// (followed + next season, best effort).
		e.cacheAirdatesForSeries(ctx, client, id, meta.NextEpisodeSeason)
		fetched++
		if meta.NextEpisodeNumber > oldNext && oldNext > 0 {
			_ = e.WakeByTMDB(ctx, id, meta.NextEpisodeSeason)
		}
	}
	if serr := e.SyncSubscriptionTotals(ctx); serr != nil {
		errs = append(errs, "sync subscription totals: "+serr.Error())
	}
	return fetched, errs, nil
}

// SubscribeGapOptions controls a bulk gap subscription.
type SubscribeGapOptions struct {
	Limit              int           // 0 = all selected
	BatchPerWindow     int           // <=0 = 20
	Window             time.Duration // <=0 = 12h
	IncludeWholeSeason bool          // also subscribe have=0 seasons
	Origin             string        // subscription origin marker; "" = manual
}

// selectGapRows picks subscribable rows: eligible (>=50% in
// library) always, whole-season (have=0) only when requested.
// Low-coverage shells (0<have<50%), anomaly and unknown rows
// are never selected. Priority: ended/canceled first, then
// fewest missing (easiest to complete), then title/season.
func selectGapRows(rows []GapRow, includeWhole bool, limit int) []GapRow {
	var sel []GapRow
	for _, r := range rows {
		if r.Kind != "missing" || r.Subscribed {
			continue
		}
		if r.Eligible || (includeWhole && r.HaveCount == 0) {
			sel = append(sel, r)
		}
	}
	ended := func(s string) int {
		if s == "Ended" || s == "Canceled" {
			return 0
		}
		return 1
	}
	sort.Slice(sel, func(i, j int) bool {
		a, b := sel[i], sel[j]
		if ended(a.Status) != ended(b.Status) {
			return ended(a.Status) < ended(b.Status)
		}
		if a.MissingCount != b.MissingCount {
			return a.MissingCount < b.MissingCount
		}
		if a.Title != b.Title {
			return a.Title < b.Title
		}
		return a.Season < b.Season
	})
	if limit > 0 && len(sel) > limit {
		sel = sel[:limit]
	}
	return sel
}

// gapQueueStart finds the first window slot with room for a
// new batch, given already-scheduled future checks. New bulk
// subscriptions queue behind existing batches instead of
// doubling the search rate in the same window (风控).
// Returns the slot start and how many checks already occupy
// that window, so the first new batch only fills the remainder.
func gapQueueStart(now time.Time, future []time.Time, batch int, window time.Duration) (time.Time, int) {
	if batch <= 0 {
		batch = 20
	}
	if window <= 0 {
		window = 12 * time.Hour
	}
	var times []time.Time
	for _, t := range future {
		if t.After(now) {
			times = append(times, t)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	start := now
	for {
		var in []time.Time
		for _, t := range times {
			if !t.Before(start) && t.Before(start.Add(window)) {
				in = append(in, t)
			}
		}
		if len(in) < batch {
			return start, len(in)
		}
		// Slot full: retry one window after the batch-th
		// occupant, which lands just past this batch.
		start = in[batch-1].Add(window)
	}
}

// gapBatchOffset maps a row index to its window offset: the
// first window only takes firstBatch rows (the rest of that
// window is already occupied), later windows take batch each.
func gapBatchOffset(i, firstBatch, batch int) int {
	if i < firstBatch {
		return 0
	}
	return 1 + (i-firstBatch)/batch
}

// SubscribeGapsOpts creates following subscriptions for eligible
// missing seasons, with whole-season opt-in.
// next_check_at is staggered batchPerWindow per window, queued
// behind already-scheduled batches, so the subs poll does not
// search hundreds of titles against HDHaven/聚影 at once
// (风控); unlock execution itself stays behind the existing
// gate (auto_unlock, daily/per-run budgets, direct points
// caps) — subscribing never spends points by itself.
func (e *Engine) SubscribeGapsOpts(ctx context.Context, opts SubscribeGapOptions) (created int, rows []GapRow, err error) {
	batchPerWindow := opts.BatchPerWindow
	if batchPerWindow <= 0 {
		batchPerWindow = 20
	}
	window := opts.Window
	if window <= 0 {
		window = 12 * time.Hour
	}
	rep, err := e.GapInventory(ctx)
	if err != nil {
		return 0, nil, err
	}
	sel := selectGapRows(rep.Rows, opts.IncludeWholeSeason, opts.Limit)
	now := e.now()
	// Serialize bulk subscribes: the NOT EXISTS re-check alone
	// races two concurrent calls into duplicates (no unique
	// index on following subscriptions).
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('subscribe-gaps'))`); err != nil {
		return 0, nil, err
	}
	// Queue behind existing scheduled batches (read inside the
	// lock so a concurrent bulk subscribe cannot take the
	// same slots).
	frows, err := tx.Query(ctx, `
SELECT next_check_at FROM subscriptions
WHERE status='following' AND next_check_at > $1`, now)
	if err != nil {
		return 0, nil, err
	}
	var future []time.Time
	for frows.Next() {
		var t time.Time
		if err := frows.Scan(&t); err != nil {
			frows.Close()
			return 0, nil, err
		}
		future = append(future, t)
	}
	frows.Close()
	if err := frows.Err(); err != nil {
		return 0, nil, err
	}
	start, occupied := gapQueueStart(now, future, batchPerWindow, window)
	firstBatch := batchPerWindow - occupied
	for i, r := range sel {
		next := start.Add(time.Duration(gapBatchOffset(i, firstBatch, batchPerWindow)) * window)
		// Re-check inside the insert: a concurrent manual
		// subscription for the same season must not duplicate.
		// No status filter: a paused/done row for the season
		// must not gain a duplicate following row.
		tag, err := tx.Exec(ctx, `
INSERT INTO subscriptions(title,tmdb_id,media_type,year,season,
  total_episodes,status,next_check_at,origin)
SELECT $1,$2,'tv',$3,$4,$5,'following',$6,$7
WHERE NOT EXISTS (SELECT 1 FROM subscriptions
  WHERE tmdb_id=$2 AND season=$4 AND media_type='tv')`,
			r.Title, r.TmdbID, r.Year, r.Season, r.Total, next, originOrManual(opts.Origin))
		if err != nil {
			return created, rows, err
		}
		if tag.RowsAffected() > 0 {
			created++
			rows = append(rows, r)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	return created, rows, nil
}

// SyncSubscriptionTotals reconciles subscriptions with the
// cached TMDB totals: following TV subs adopt the current
// season total (single-season shows take min(season, overall)
// — 牧神记 season says 125, overall 115, and 115 is the aired
// truth), done subs reopen when the total grew past what they
// completed or holes reappeared, and absurd next_check_at
// values (完美世界 was parked at 2027-01-01) clamp back to a
// near recheck while episodes are still missing.
func (e *Engine) SyncSubscriptionTotals(ctx context.Context) error {
	rows, err := e.pool.Query(ctx, `
SELECT s.id, s.tmdb_id, s.season, s.total_episodes, s.status,
       t.total_episodes, t.seasons, s.episode_from, s.episode_to
FROM subscriptions s JOIN tmdb_tv_totals t ON t.tmdb_id=s.tmdb_id
WHERE s.media_type='tv' AND s.status IN ('following','done')`)
	if err != nil {
		return err
	}
	type row struct {
		id, tmdbID    int64
		season, total int
		status        string
		overall       int
		seasons       map[string]int
		epFrom, epTo  int
	}
	var subs []row
	for rows.Next() {
		var r row
		var raw []byte
		if err := rows.Scan(&r.id, &r.tmdbID, &r.season, &r.total,
			&r.status, &r.overall, &raw, &r.epFrom, &r.epTo); err != nil {
			rows.Close()
			return err
		}
		_ = json.Unmarshal(raw, &r.seasons)
		subs = append(subs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := e.now()
	for _, r := range subs {
		seasonTotal := r.seasons[fmt.Sprint(r.season)]
		if seasonTotal <= 0 {
			continue
		}
		total := seasonTotal
		if len(r.seasons) == 1 && r.overall > 0 && r.overall < total {
			total = r.overall
		}
		switch r.status {
		case StatusFollowing:
			if total != r.total {
				// B2: total growth wakes the subscription now.
				if _, err := e.pool.Exec(ctx, `
UPDATE subscriptions SET total_episodes=$2, updated_at=now(),
  next_check_at=CASE WHEN $2::int>$3::int THEN $4 ELSE next_check_at END,
  wait_streak=CASE WHEN $2::int>$3::int THEN 0 ELSE wait_streak END
WHERE id=$1 AND status='following'`, r.id, total, r.total, now); err != nil {
					return err
				}
			}
			// Parked absurdly far out while still missing:
			// clamp to tomorrow (staggered by id).
			if _, err := e.pool.Exec(ctx, `
UPDATE subscriptions SET next_check_at=$2, updated_at=now()
WHERE id=$1 AND status='following'
  AND next_check_at > $3`, r.id,
				now.Add(24*time.Hour+time.Duration(r.id%12)*time.Hour),
				now.Add(30*24*time.Hour)); err != nil {
				return err
			}
		case StatusDone:
			// Reopen when the total grew OR holes reappeared
			// (episodes deleted after completion). classify
			// keeps absolute-numbered complete seasons done.
			// A ranged subscription only reopens for holes
			// inside its range: growth or deletions outside
			// the chosen range are not its business.
			reopen := total > r.total && r.epTo <= 0
			if !reopen {
				have, herr := e.librarySeasonEpisodes(ctx, r.tmdbID, r.season)
				if herr != nil {
					return herr
				}
				if r.epFrom > 0 || r.epTo > 0 {
					sub := Subscription{MediaType: MediaTV, Season: r.season,
						TotalEpisodes: total, EpisodeFrom: r.epFrom, EpisodeTo: r.epTo}
					reopen = len(MissingEpisodes(sub, have)) > 0
				} else if kind, _ := classifySeason(total, have); kind == "missing" {
					reopen = true
				}
			}
			if reopen {
				if _, err := e.pool.Exec(ctx, `
UPDATE subscriptions SET total_episodes=$2, status='following',
  fail_streak=0, next_check_at=$3, updated_at=now()
WHERE id=$1 AND status='done'`, r.id, total,
					now); err != nil { // B2 reopen wakes now
					return err
				}
			}
		}
	}
	return nil
}

// librarySeasonEpisodes lists distinct in-library episode
// numbers for (tmdb, season), dual-root duplicates folded —
// the same口径 as loadGapSeries / cmd libraryEpisodes.
func (e *Engine) librarySeasonEpisodes(ctx context.Context, tmdbID int64, season int) ([]int, error) {
	rows, err := e.pool.Query(ctx, `
SELECT DISTINCT e.episode_no FROM items e
JOIN items s ON s.id=e.series_id AND s.type='series'
WHERE s.tmdb_id=$1 AND e.season_no=$2 AND e.type='episode'
  AND e.missing_rounds=0 AND e.episode_no>0`, tmdbID, season)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var eps []int
	for rows.Next() {
		var ep int
		if err := rows.Scan(&ep); err != nil {
			return nil, err
		}
		eps = append(eps, ep)
	}
	return eps, rows.Err()
}

func originOrManual(o string) string {
	if o == "" {
		return "manual"
	}
	return o
}
