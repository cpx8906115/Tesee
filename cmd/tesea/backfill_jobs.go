package main

// The five former free-running ticker loops (collection /
// runtime / people backfill, auto-classify, music scrape),
//收编 into the scheduler (D2, 2026-12-27): same cadences and
// per-pass timeouts as the old loops, now slow-lane jobs —
// globally concurrency-capped, visible in /api/scheduler and
// the task bar, restart-safe via persisted next-run. First
// ever run is immediate (RunImmediately); after that the
// persisted next survives restarts, so no boot herd. Gates
// (metadata_auto_backfill_enabled etc.) stay inside the
// passes / settings checks, exactly as before.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/scheduler"
)

func (a *app) registerBackfillJobs() {
	slow := func(name string, interval, timeout time.Duration,
		run func(ctx context.Context) error) {
		addJob(a.sched, a.log, scheduler.Job{
			Name: name, Lane: scheduler.LaneSlow,
			Interval: interval, Timeout: timeout,
			QuietSuccess: true, RunImmediately: true, Run: run,
		})
	}
	// 200 movies / 5m; metadata_auto_backfill_enabled=0 disables.
	slow("collection-backfill", 5*time.Minute, 4*time.Minute,
		func(ctx context.Context) error {
			res, ran, err := a.media.TryAutoGenerateCollections(ctx, 200)
			if err != nil {
				if errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
					return nil
				}
				return err
			}
			if ran && res != nil {
				a.log.Info("collection backfill", "checked", res.Checked,
					"created", res.Created, "collections", res.Collections,
					"remaining", res.Remaining)
			}
			return nil
		})
	// 时长回填： 25 titles / 10m, TMDB-paced, single-flight with
	// the manual trigger, cheap skip once drained.
	slow("runtime-backfill", 10*time.Minute, 8*time.Minute,
		func(ctx context.Context) error {
			res, ran, err := a.media.TryBackfillRuntimes(ctx, 25)
			if err != nil {
				if errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
					return nil
				}
				return err
			}
			if ran && res != nil {
				a.log.Info("runtime backfill", "checked", res.Checked,
					"filled_episodes", res.FilledEpisodes,
					"filled_series", res.FilledSeries,
					"filled_movies", res.FilledMovies,
					"filled_local", res.FilledLocal,
					"failed", res.Failed, "remaining", res.Remaining)
			}
			return nil
		})
	// 演员表回填： 200 titles/min, TMDB-paced.
	slow("people-backfill", time.Minute, 3*time.Minute,
		func(ctx context.Context) error {
			res, ran, err := a.media.TryBackfillPeople(ctx, 200)
			if err != nil {
				if errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
					return nil
				}
				return err
			}
			if ran && res != nil {
				a.log.Info("people backfill", "checked", res.Checked,
					"posters", res.Posters, "backdrops", res.Backdrops,
					"people", res.People, "links", res.Links,
					"failed", res.Failed, "remaining", res.Remaining)
			}
			return nil
		})
	// 自动归类 every 5m; media_auto_classify_enabled=0 disables.
	slow("auto-classify", 5*time.Minute, 2*time.Minute,
		func(ctx context.Context) error {
			if v, _ := a.settings.Get(ctx, "media_auto_classify_enabled", "1"); v == "0" {
				return nil
			}
			res, err := a.media.AutoClassifyLibraries(ctx)
			if err != nil {
				return err
			}
			if res.MovedTitles > 0 || res.UpdatedRows > 0 {
				a.log.Info("auto classify", "moved_titles", res.MovedTitles,
					"updated_rows", res.UpdatedRows, "undecided", res.Undecided,
					"moves", res.Moves)
			}
			return nil
		})
	// Music scrape batch/min; media_music_scrape_enabled=0
	// disables. Summary counters ride the closure (one line
	// per 10 rounds, as the old loop did).
	var mu sync.Mutex
	rounds, albumHits := 0, 0
	slow("music-scrape", time.Minute, 5*time.Minute,
		func(ctx context.Context) error {
			if v, _ := a.settings.Get(ctx, "media_music_scrape_enabled", "1"); v == "0" {
				return nil
			}
			batch := a.media.MusicSettings(ctx).BatchPerMinute
			albumHit, _, err := a.media.MusicScrapeBatch(ctx, batch)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			mu.Lock()
			rounds++
			albumHits += albumHit
			if rounds >= 10 {
				cov, total := a.media.MusicScrapeCoverage(ctx)
				a.log.Info("music scrape", "album_hit_10m", albumHits,
					"album_cover", cov, "album_total", total)
				rounds, albumHits = 0, 0
			}
			mu.Unlock()
			return nil
		})
}
