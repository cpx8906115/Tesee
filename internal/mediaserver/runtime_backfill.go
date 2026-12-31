package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/tmdb"
)

// 时长回填 (runtime=0 stock repair): fills episode/movie
// runtime_ticks that stayed 0 because the series detail had an
// empty episode_run_time (the 国漫 norm) or the title was
// ingested before runtime propagation existed (~1459 episodes
// in production). Sources, cheapest first:
//
//  1. local propagation (backfillRuntimes): series <-> episode
//     runtimes already in the library, no network;
//  2. TMDB season payloads (/tv/{id}/season/{n}): exact
//     per-episode runtimes, matched by season/episode number;
//  3. TMDB detail runtime / episode_run_time as the average
//     fallback for episodes the season payload cannot fill,
//     and for movies.
//
// Only runtime_ticks=0 rows are ever written, in small
// autocommit statements (no transaction is held across a TMDB
// fetch), so playback and its progress writes are never queued
// behind this job. Titles are processed in bounded batches
// ordered by runtime_checked_at (never-checked first): a title
// TMDB has no runtime for is marked checked and rotated to the
// back for a week instead of head-of-line blocking the stock.
// Progress is persisted per title as it lands, so a restart or
// a cancelled run simply resumes with the next batch —
// reentrant and idempotent.
//
// Automatic runs are gated by the metadata_auto_backfill_enabled
// setting （设置开关「元数据自动补齐」, default on) and driven by the
// background loop in cmd/tesea plus a small batch after each
// scraping scan; POST /api/media/runtime-backfill is the manual
// trigger （手动触发「时长回填」) and runs regardless of the
// switch. The shared TMDB client rate limiter (tmdb_rate_ms)
// paces every fetch; a per-run request budget bounds the rest.

const (
	// RuntimeBackfillLabel is the Chinese label for the setting
	// switch and the manual trigger.
	RuntimeBackfillLabel = "时长回填"

	runtimeBackfillSetting = "metadata_auto_backfill_enabled"

	runtimeTicksPerMinute = 60 * 10_000_000

	// runtimeRecheckAfter: a title checked with no runtime
	// found (or only partially filled) becomes eligible again
	// after this long — TMDB runtimes do get added upstream.
	runtimeRecheckAfter = 7 * 24 * time.Hour

	// Bounds per title per run: a many-season show must not
	// monopolize one batch; unprocessed seasons stay eligible
	// (the title is not marked checked) for the next batch.
	runtimeMaxSeasonsPerTitle = 24
)

// runtimeBackfillMu serializes runs: the background loop, the
// post-scan batch and a manual trigger must not fetch/write
// concurrently (same pattern as collectionMu).
var runtimeBackfillMu sync.Mutex

// RuntimeBackfillResult is the manual-trigger / status response.
type RuntimeBackfillResult struct {
	Label   string `json:"label"`   // 时长回填
	Enabled bool   `json:"enabled"` // 自动回填开关状态
	// Checked counts titles (merge groups) fully processed and
	// marked runtime_checked_at this run.
	Checked int `json:"checked"`
	// Failed counts titles whose TMDB fetch failed transiently;
	// they stay unmarked and are retried next batch.
	Failed int `json:"failed"`
	// Filled* count rows whose runtime went 0 -> non-zero.
	FilledLocal    int `json:"filled_local"`    // 本地传播（剧/集互填）
	FilledEpisodes int `json:"filled_episodes"` // TMDB 季集/详情
	FilledSeries   int `json:"filled_series"`
	FilledMovies   int `json:"filled_movies"`
	// Remaining is the stock still at runtime=0 (episodes +
	// movies, missing excluded); RemainingTitles the movie/
	// series titles still needing a runtime.
	Remaining       int    `json:"remaining"`
	RemainingTitles int    `json:"remaining_titles"`
	Message         string `json:"message"`
}

func (s *Service) runtimeBackfillEnabled(ctx context.Context) bool {
	if s.settings == nil {
		return false
	}
	v, _ := s.settings.Get(ctx, runtimeBackfillSetting, "1")
	return v != "0"
}

// BackfillRuntimes is the manual trigger: one bounded batch
// (limit titles, default 100, max 500), regardless of the
// auto-backfill switch. Synchronous; the TMDB rate limiter
// paces it (100 single-season titles at the 250ms default
// ≈ half a minute).
func (s *Service) BackfillRuntimes(ctx context.Context, limit int) (*RuntimeBackfillResult, error) {
	runtimeBackfillMu.Lock()
	defer runtimeBackfillMu.Unlock()
	return s.backfillRuntimesBatch(ctx, limit)
}

// TryBackfillRuntimes is the automatic entry (background loop /
// post-scan): it skips (ran=false) when the 时长回填 switch is
// off, when a run is already in progress, or when nothing was
// left to do — so callers can tick cheaply forever.
func (s *Service) TryBackfillRuntimes(ctx context.Context, limit int) (res *RuntimeBackfillResult, ran bool, err error) {
	if !s.runtimeBackfillEnabled(ctx) {
		return nil, false, nil
	}
	if !runtimeBackfillMu.TryLock() {
		return nil, false, nil
	}
	defer runtimeBackfillMu.Unlock()
	res, err = s.backfillRuntimesBatch(ctx, limit)
	if err != nil {
		return res, true, err
	}
	return res, res.Checked > 0 || res.FilledLocal > 0 || res.Failed > 0, nil
}

// RuntimeBackfillStatus reports the switch state and remaining
// stock without writing anything.
func (s *Service) RuntimeBackfillStatus(ctx context.Context) (*RuntimeBackfillResult, error) {
	res := &RuntimeBackfillResult{
		Label:   RuntimeBackfillLabel,
		Enabled: s.runtimeBackfillEnabled(ctx),
	}
	if err := s.runtimeRemaining(ctx, res); err != nil {
		return nil, err
	}
	res.Message = runtimeBackfillMessage(res, false)
	return res, nil
}

func runtimeBackfillMessage(res *RuntimeBackfillResult, ran bool) string {
	if !ran {
		if res.Remaining == 0 {
			return "时长回填：已无 runtime=0 的集/电影"
		}
		return fmt.Sprintf("时长回填：还剩 %d 集/部（%d 个标题）时长为 0",
			res.Remaining, res.RemainingTitles)
	}
	return fmt.Sprintf("时长回填：本轮检查 %d 个标题，补齐集 %d、剧 %d、电影 %d（本地传播 %d），失败 %d，还剩 %d 集/部",
		res.Checked, res.FilledEpisodes, res.FilledSeries,
		res.FilledMovies, res.FilledLocal, res.Failed, res.Remaining)
}

func (s *Service) runtimeRemaining(ctx context.Context, res *RuntimeBackfillResult) error {
	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM items
WHERE type IN ('episode','movie') AND runtime_ticks=0 AND missing_rounds=0`).
		Scan(&res.Remaining); err != nil {
		return err
	}
	return s.pool.QueryRow(ctx, `
SELECT count(*) FROM items i
WHERE i.missing_rounds=0 AND (
  (i.type='movie' AND i.runtime_ticks=0)
  OR (i.type='series' AND (i.runtime_ticks=0 OR EXISTS (
    SELECT 1 FROM items e
    WHERE e.series_id=i.id AND e.type='episode'
      AND e.runtime_ticks=0 AND e.missing_rounds=0))))`).
		Scan(&res.RemainingTitles)
}

// runtimeCandidate is one merge group: all shells of one TMDB
// title in one library share a single fetch and one apply.
type runtimeCandidate struct {
	libraryID int64
	typ       string // movie | series
	tmdbID    int64
}

func (s *Service) backfillRuntimesBatch(ctx context.Context, limit int) (*RuntimeBackfillResult, error) {
	started := time.Now()
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	res := &RuntimeBackfillResult{
		Label:   RuntimeBackfillLabel,
		Enabled: s.runtimeBackfillEnabled(ctx),
	}
	if err := s.runtimeRemaining(ctx, res); err != nil {
		return nil, err
	}
	if res.Remaining == 0 && res.RemainingTitles == 0 {
		res.Message = runtimeBackfillMessage(res, true)
		return res, nil
	}

	// 1. Episodes inherit a known series runtime for free.
	// The reverse direction (series from episodes, then
	// cascading back down) deliberately waits until after the
	// TMDB pass: one known episode must not stamp its runtime
	// over a whole series ahead of exact season data.
	before := res.Remaining
	s.episodesFromSeriesRuntime(ctx, 0)
	if err := s.runtimeRemaining(ctx, res); err != nil {
		return nil, err
	}
	if before > res.Remaining {
		res.FilledLocal = before - res.Remaining
	}

	// 2. Eligible titles: TMDB id known (identity is certain;
	// tmdb_id=0 titles stay with the scrape backlog's search
	// rules), runtime still needed, not checked within the
	// recheck window. Never-checked first, then oldest check.
	rows, err := s.pool.Query(ctx, `
SELECT i.library_id, i.type, i.tmdb_id FROM items i
WHERE i.tmdb_id>0 AND i.missing_rounds=0
  AND (i.runtime_checked_at IS NULL
    OR i.runtime_checked_at < now() - $2 * interval '1 second')
  AND ((i.type='movie' AND i.runtime_ticks=0)
    OR (i.type='series' AND (i.runtime_ticks=0 OR EXISTS (
      SELECT 1 FROM items e
      WHERE e.series_id=i.id AND e.type='episode'
        AND e.runtime_ticks=0 AND e.missing_rounds=0))))
ORDER BY i.runtime_checked_at NULLS FIRST, i.id
LIMIT $1`, limit*8, int64(runtimeRecheckAfter/time.Second))
	if err != nil {
		return nil, err
	}
	var cands []runtimeCandidate
	seen := map[runtimeCandidate]bool{}
	for rows.Next() {
		var c runtimeCandidate
		if err := rows.Scan(&c.libraryID, &c.typ, &c.tmdbID); err != nil {
			rows.Close()
			return nil, err
		}
		if seen[c] {
			continue
		}
		seen[c] = true
		cands = append(cands, c)
		if len(cands) >= limit {
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		s.finishRuntimeLocal(ctx, res)
		res.Message = runtimeBackfillMessage(res, true)
		return res, nil
	}
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		s.finishRuntimeLocal(ctx, res)
		res.Message = runtimeBackfillMessage(res, true)
		return res, ErrTMDBNotConfigured
	}

	// Per-run TMDB request budget: titles are the primary
	// bound, this caps many-season outliers. Exhaustion stops
	// the batch cleanly; unprocessed titles stay eligible.
	budget := limit*4 + 20
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			break
		}
		if budget <= 0 {
			break
		}
		checked, err := s.backfillRuntimeTitle(ctx, client, c, &budget, res)
		if err != nil {
			res.Failed++
			s.log.Warn("runtime backfill title failed",
				"type", c.typ, "tmdb_id", c.tmdbID, "err", err)
			continue
		}
		if checked {
			res.Checked++
		}
	}

	s.finishRuntimeLocal(ctx, res)
	res.Message = runtimeBackfillMessage(res, true)
	s.log.Info("runtime backfill done",
		"duration", time.Since(started).Round(time.Millisecond).String(),
		"checked", res.Checked, "failed", res.Failed,
		"filled_local", res.FilledLocal,
		"filled_episodes", res.FilledEpisodes,
		"filled_series", res.FilledSeries,
		"filled_movies", res.FilledMovies,
		"remaining", res.Remaining,
		"remaining_titles", res.RemainingTitles)
	return res, nil
}

// finishRuntimeLocal runs the full local propagation (series
// from median episode runtime, then episodes from series) as
// the batch tail and folds its fills into the result. This is
// what converges titles TMDB cannot help (no id, no runtime
// upstream) whenever the library itself knows an episode.
func (s *Service) finishRuntimeLocal(ctx context.Context, res *RuntimeBackfillResult) {
	if err := s.runtimeRemaining(ctx, res); err != nil {
		s.log.Warn("runtime backfill remaining count failed", "err", err)
		return
	}
	before := res.Remaining
	s.backfillRuntimes(ctx, 0)
	if err := s.runtimeRemaining(ctx, res); err != nil {
		s.log.Warn("runtime backfill remaining count failed", "err", err)
		return
	}
	if before > res.Remaining {
		res.FilledLocal += before - res.Remaining
	}
}

// backfillRuntimeTitle processes one merge group. checked=true
// means the title was fully examined and marked
// runtime_checked_at (filled or definitively no data); a
// transient error returns err and leaves it unmarked for the
// next batch, with any partial fills kept.
func (s *Service) backfillRuntimeTitle(ctx context.Context, client *TMDBClient, c runtimeCandidate, budget *int, res *RuntimeBackfillResult) (bool, error) {
	if c.typ == ItemMovie {
		if *budget <= 0 {
			return false, nil
		}
		*budget--
		meta, err := client.Details(ctx, "movie", c.tmdbID)
		if err != nil && !errors.Is(err, tmdb.ErrNotFound) {
			return false, err
		}
		if err == nil && meta.RuntimeMin > 0 {
			tag, uerr := s.pool.Exec(ctx, `
UPDATE items SET runtime_ticks=$3
WHERE type='movie' AND library_id=$1 AND tmdb_id=$2
  AND runtime_ticks=0 AND missing_rounds=0`,
				c.libraryID, c.tmdbID,
				int64(meta.RuntimeMin)*runtimeTicksPerMinute)
			if uerr != nil {
				return false, uerr
			}
			res.FilledMovies += int(tag.RowsAffected())
		}
		return true, s.markRuntimeChecked(ctx, c)
	}

	// Series: exact per-episode runtimes from season payloads.
	seasons, err := s.runtimeNeededSeasons(ctx, c)
	if err != nil {
		return false, err
	}
	truncated := false
	if len(seasons) > runtimeMaxSeasonsPerTitle {
		seasons = seasons[:runtimeMaxSeasonsPerTitle]
		truncated = true
	}
	var fetched []int // episode runtimes (minutes) TMDB knew
	for _, season := range seasons {
		if *budget <= 0 {
			truncated = true
			break
		}
		*budget--
		eps, err := client.SeasonEpisodes(ctx, c.tmdbID, season)
		if errors.Is(err, tmdb.ErrNotFound) {
			continue // season numbering TMDB does not have
		}
		if err != nil {
			return false, err
		}
		n, mins, err := s.applyEpisodeRuntimes(ctx, c, eps)
		if err != nil {
			return false, err
		}
		res.FilledEpisodes += n
		fetched = append(fetched, mins...)
	}

	// Series runtime from the median fetched episode runtime;
	// the detail average below is the fallback when the season
	// payloads knew nothing.
	seriesMin := medianMinutes(fetched)
	zeroEps, err := s.runtimeZeroEpisodes(ctx, c)
	if err != nil {
		return false, err
	}
	seriesZero, err := s.runtimeSeriesZero(ctx, c)
	if err != nil {
		return false, err
	}
	if (zeroEps > 0 || (seriesZero && seriesMin == 0)) && *budget > 0 {
		*budget--
		meta, err := client.Details(ctx, "tv", c.tmdbID)
		if err != nil && !errors.Is(err, tmdb.ErrNotFound) {
			return false, err
		}
		if err == nil && meta.RuntimeMin > 0 {
			if seriesMin == 0 {
				seriesMin = meta.RuntimeMin
			}
			if zeroEps > 0 {
				// Average fallback for episodes the season
				// payload could not fill (same rule as
				// applyMeta's episode backfill).
				tag, uerr := s.pool.Exec(ctx, `
UPDATE items e SET runtime_ticks=$3
WHERE e.type='episode' AND e.runtime_ticks=0 AND e.missing_rounds=0
  AND e.series_id IN (SELECT id FROM items
    WHERE type='series' AND library_id=$1 AND tmdb_id=$2)`,
					c.libraryID, c.tmdbID,
					int64(meta.RuntimeMin)*runtimeTicksPerMinute)
				if uerr != nil {
					return false, uerr
				}
				res.FilledEpisodes += int(tag.RowsAffected())
				zeroEps -= int(tag.RowsAffected())
			}
		}
	}
	if seriesMin > 0 {
		tag, uerr := s.pool.Exec(ctx, `
UPDATE items SET runtime_ticks=$3
WHERE type='series' AND library_id=$1 AND tmdb_id=$2
  AND runtime_ticks=0 AND missing_rounds=0`,
			c.libraryID, c.tmdbID,
			int64(seriesMin)*runtimeTicksPerMinute)
		if uerr != nil {
			return false, uerr
		}
		res.FilledSeries += int(tag.RowsAffected())
		if zeroEps > 0 {
			// Remaining zero episodes inherit the series
			// runtime now rather than waiting for the next
			// scan's local propagation.
			tag, uerr := s.pool.Exec(ctx, `
UPDATE items e SET runtime_ticks=$3
WHERE e.type='episode' AND e.runtime_ticks=0 AND e.missing_rounds=0
  AND e.series_id IN (SELECT id FROM items
    WHERE type='series' AND library_id=$1 AND tmdb_id=$2)`,
				c.libraryID, c.tmdbID,
				int64(seriesMin)*runtimeTicksPerMinute)
			if uerr != nil {
				return false, uerr
			}
			res.FilledEpisodes += int(tag.RowsAffected())
		}
	}
	if truncated {
		// More seasons than this run may fetch: progress is
		// kept, the title stays eligible for the next batch.
		return false, nil
	}
	return true, s.markRuntimeChecked(ctx, c)
}

func (s *Service) markRuntimeChecked(ctx context.Context, c runtimeCandidate) error {
	_, err := s.pool.Exec(ctx, `
UPDATE items SET runtime_checked_at=now()
WHERE type=$3 AND library_id=$1 AND tmdb_id=$2`,
		c.libraryID, c.tmdbID, c.typ)
	return err
}

func (s *Service) runtimeNeededSeasons(ctx context.Context, c runtimeCandidate) ([]int, error) {
	rows, err := s.pool.Query(ctx, `
SELECT DISTINCT e.season_no FROM items e
JOIN items sr ON sr.id=e.series_id
WHERE sr.type='series' AND sr.library_id=$1 AND sr.tmdb_id=$2
  AND e.type='episode' AND e.runtime_ticks=0 AND e.missing_rounds=0
ORDER BY 1`, c.libraryID, c.tmdbID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seasons []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		seasons = append(seasons, n)
	}
	return seasons, rows.Err()
}

func (s *Service) runtimeZeroEpisodes(ctx context.Context, c runtimeCandidate) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM items e
JOIN items sr ON sr.id=e.series_id
WHERE sr.type='series' AND sr.library_id=$1 AND sr.tmdb_id=$2
  AND e.type='episode' AND e.runtime_ticks=0 AND e.missing_rounds=0`,
		c.libraryID, c.tmdbID).Scan(&n)
	return n, err
}

func (s *Service) runtimeSeriesZero(ctx context.Context, c runtimeCandidate) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM items
WHERE type='series' AND library_id=$1 AND tmdb_id=$2
  AND runtime_ticks=0 AND missing_rounds=0`,
		c.libraryID, c.tmdbID).Scan(&n)
	return n > 0, err
}

// applyEpisodeRuntimes writes exact season-payload runtimes to
// matching runtime=0 episodes of the merge group, in chunked
// VALUES joins (one small statement per chunk, never a
// transaction across the fetch). Returns rows filled and the
// runtimes TMDB knew, for the series median.
func (s *Service) applyEpisodeRuntimes(ctx context.Context, c runtimeCandidate, eps []tmdb.EpisodeMeta) (int, []int, error) {
	type key struct{ season, episode int }
	byKey := map[key]int{}
	var mins []int
	for _, ep := range eps {
		if ep.RuntimeMin <= 0 || ep.EpisodeNumber <= 0 {
			continue
		}
		byKey[key{ep.SeasonNumber, ep.EpisodeNumber}] = ep.RuntimeMin
		mins = append(mins, ep.RuntimeMin)
	}
	if len(byKey) == 0 {
		return 0, nil, nil
	}
	keys := make([]key, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].season != keys[j].season {
			return keys[i].season < keys[j].season
		}
		return keys[i].episode < keys[j].episode
	})
	filled := 0
	const chunk = 500
	for start := 0; start < len(keys); start += chunk {
		end := start + chunk
		if end > len(keys) {
			end = len(keys)
		}
		var sb strings.Builder
		args := []any{c.libraryID, c.tmdbID}
		for i, k := range keys[start:end] {
			if i > 0 {
				sb.WriteByte(',')
			}
			// Explicit casts: bare params in VALUES get no
			// type inference and arrive as text.
			fmt.Fprintf(&sb, "($%d::int,$%d::int,$%d::bigint)",
				len(args)+1, len(args)+2, len(args)+3)
			args = append(args, k.season, k.episode,
				int64(byKey[k])*runtimeTicksPerMinute)
		}
		tag, err := s.pool.Exec(ctx, `
UPDATE items e SET runtime_ticks=v.ticks
FROM (VALUES `+sb.String()+`) AS v(season_no, episode_no, ticks)
WHERE e.type='episode' AND e.runtime_ticks=0 AND e.missing_rounds=0
  AND e.season_no=v.season_no AND e.episode_no=v.episode_no
  AND e.series_id IN (SELECT id FROM items
    WHERE type='series' AND library_id=$1 AND tmdb_id=$2)`, args...)
		if err != nil {
			return filled, mins, err
		}
		filled += int(tag.RowsAffected())
	}
	return filled, mins, nil
}

// medianMinutes is the series runtime estimate from fetched
// episode runtimes (median, so a double-length special does
// not skew it); 0 when TMDB knew none.
func medianMinutes(mins []int) int {
	if len(mins) == 0 {
		return 0
	}
	sorted := append([]int(nil), mins...)
	sort.Ints(sorted)
	return sorted[len(sorted)/2]
}

// registerRuntimeBackfillAdmin mounts the 手动触发「时长回填」
// endpoint and its status read (admin only, like scan/scrape).
func (s *Service) registerRuntimeBackfillAdmin(regAdmin routeReg) {
	regAdmin("GET /api/media/runtime-backfill", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.RuntimeBackfillStatus(r.Context())
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, res)
	})
	regAdmin("POST /api/media/runtime-backfill", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Limit int `json:"limit"`
		}
		if !httpx.DecodeJSONOptional(w, r, &body) {
			return
		}
		res, err := s.BackfillRuntimes(r.Context(), body.Limit)
		if errors.Is(err, ErrTMDBNotConfigured) {
			httpx.WriteJSON(w, 400, map[string]any{
				"label":     RuntimeBackfillLabel,
				"error":     "未配置 TMDB API Key，时长回填无法进行",
				"remaining": res.Remaining,
				"message":   res.Message,
			})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, res)
	})
}
