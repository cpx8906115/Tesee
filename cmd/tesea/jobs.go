package main

// Scheduler job registration, split from run() (stage-3 B).
// Job names/cadences/gates are unchanged; housekeeping is its
// own function below.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/radar"
	"github.com/cpx8906115/Tesee/internal/scheduler"
)

// registerJobs registers every scheduler job on a.sched.
func (a *app) registerJobs() {
	// Scheduler jobs: per-job mutex, timeouts, restart-safe daily
	// marks. Write-gated jobs no-op while cloud_write_enabled=0;
	// TG polling likewise stays off (tg_poll_enabled).
	// Daily times come from settings (checkin_time /
	// pt_checkin_time / daily_briefing_time, Tesee defaults
	// 06:30 / 07:30 / 09:00) and are resolved dynamically, so
	// editing them in the UI takes effect without a restart.
	dailyAt := func(key, def string) func(context.Context) string {
		return func(ctx context.Context) string {
			v, _ := a.settings.Get(ctx, key, def)
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
			return def
		}
	}
	addJob(a.sched, a.log, scheduler.Job{Name: "subs-run", Interval: 30 * time.Minute, Timeout: 10 * time.Minute,
		Run: func(ctx context.Context) error { _, err := a.subs.RunOnce(ctx); return err }})
	// Radar poll (radar_poll_interval_sec, Tesee default 1200s;
	// read at startup like media_auto_scan_hours). Fetching is
	// read-only; candidate execution stays behind the subs
	// engine's cloud_write_enabled + unlock gates, so the job
	// itself is not write-gated — an unavailable channel is
	// skipped for the day inside RunOnce, not retried per poll.
	radarInterval := 1200
	if v, _ := a.settings.Get(context.Background(), radar.KeyInterval, "1200"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 60 {
			radarInterval = n
		}
	}
	addJob(a.sched, a.log, scheduler.Job{Name: "radar",
		Interval: time.Duration(radarInterval) * time.Second, Timeout: 10 * time.Minute,
		Run: func(ctx context.Context) error { _, err := a.radar.RunOnce(ctx, false); return err }})
	addJob(a.sched, a.log, scheduler.Job{Name: "subs-brief", DailyAt: "09:00",
		DailyAtFunc: dailyAt("daily_briefing_time", "09:00"), Timeout: 2 * time.Minute,
		Run: func(ctx context.Context) error { _, _, err := a.subs.SendDailyBrief(ctx, false); return err }})
	addJob(a.sched, a.log, scheduler.Job{Name: "pt-subs", Interval: 30 * time.Minute, Timeout: 10 * time.Minute,
		Run: func(ctx context.Context) error {
			_, err := a.pt.RunDueSubs(ctx, pt.CheckSubOptions{Enabled: a.cloud.WriteEnabled(ctx)})
			return err
		}})
	addJob(a.sched, a.log, scheduler.Job{Name: "checkin", DailyAt: "06:30",
		DailyAtFunc: dailyAt("checkin_time", "06:30"), Timeout: 15 * time.Minute,
		Enabled: a.cloud.WriteEnabled,
		Run:     func(ctx context.Context) error { _, err := a.checkin.Run(ctx); return err }})
	// Non-blocking check-in retries: Run briefs immediately after
	// the first pass; failed sources are retried here every 5m
	// (claim enforces the 30m spacing + ≤3/day cap). PendingRetry
	// keeps it from firing before the daily pass or after every
	// source is terminal. Quiet: routine successes are not logged.
	addJob(a.sched, a.log, scheduler.Job{Name: "checkin-retry", Interval: 5 * time.Minute,
		Timeout: 10 * time.Minute, QuietSuccess: true,
		Enabled: a.cloud.WriteEnabled,
		Run: func(ctx context.Context) error {
			pending, err := a.checkin.PendingRetry(ctx)
			if err != nil || !pending {
				return err
			}
			_, err = a.checkin.RunOnce(ctx, false)
			if errors.Is(err, checkin.ErrRunning) {
				return nil // daily/manual pass in flight; next tick
			}
			return err
		}})
	addJob(a.sched, a.log, scheduler.Job{Name: "pt-checkin", DailyAt: "07:30",
		DailyAtFunc: dailyAt("pt_checkin_time", "07:30"), Timeout: 15 * time.Minute,
		Enabled: a.cloud.WriteEnabled,
		Run: func(ctx context.Context) error {
			_, err := a.pt.CheckinAll(ctx, a.cloud.WriteEnabled(ctx))
			return err
		}})
	// Daily housekeeping: retention for unbounded tables. Local DB
	// only, independent of the cloud write gate.
	// Media auto-scan (Tesee parity: media_auto_scan_hours, default
	// 24h, anti-risk-control cadence). Gated on the write switch so
	// the parallel period does not double-scan; after cutover it
	// keeps libraries fresh. Per-root failures are isolated by the
	// scanner; one library failing does not stop the rest.
	scanHours := 24
	if v, _ := a.settings.Get(context.Background(), "media_auto_scan_hours", "24"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			scanHours = n
		}
	}
	addJob(a.sched, a.log, scheduler.Job{Name: "media-scan",
		Interval: time.Duration(scanHours) * time.Hour, Timeout: 6 * time.Hour,
		Enabled: a.cloud.WriteEnabled,
		Run: func(ctx context.Context) error {
			libs, err := a.media.ListLibraries(ctx)
			if err != nil {
				return err
			}
			var firstErr error
			for _, lib := range libs {
				if _, err := a.media.ScanLibrary(ctx, lib.ID,
					mediaserver.ScanOptions{Scrape: true}); err != nil {
					a.log.Warn("media-scan library", "library", lib.Name, "err", err)
					if firstErr == nil {
						firstErr = err
					}
				}
			}
			return firstErr
		}})
	// Archive polling fallback (5m) + qB 先上云再归档 monitor.
	// Gated on cloud_write_enabled (qB also qb_archive_enabled);
	// executors in internal/archiveexec drive enabled
	// archive_tasks (imported disabled — see archive_jobs.go).
	if err := registerArchiveJobs(a.sched,
		productionArchiveJobs(a.st, a.settings, a.cloud.WriteEnabled, a.log)); err != nil {
		a.log.Warn("archive jobs register", "err", err)
	}
	addJob(a.sched, a.log, scheduler.Job{Name: "housekeeping", DailyAt: "04:30", Timeout: 10 * time.Minute,
		Run: a.housekeeping})
}

// housekeeping is the daily retention/zombie sweep (04:30).
func (a *app) housekeeping(ctx context.Context) error {
	cutoff := time.Now().AddDate(0, 0, -90)
	if _, err := a.sched.PruneRuns(ctx, cutoff); err != nil {
		a.log.Warn("housekeeping job_runs", "err", err)
	}
	if _, err := a.radar.CleanupLegacyKeys(ctx); err != nil {
		a.log.Warn("housekeeping radar legacy keys", "err", err)
	}
	// Legacy job naming (pre-rename rows no code writes
	// anymore) only pollutes the logs page.
	if n, err := a.sched.PruneOldJobNames(ctx); err != nil {
		a.log.Warn("housekeeping job_runs old names", "err", err)
	} else if n > 0 {
		a.log.Info("housekeeping: 清理旧命名 job_runs", "rows", n)
	}
	// Routine job completions (qb-archive/archive-poll)
	// only need a week; failures keep the 90 days above.
	if _, err := a.st.Pool().Exec(ctx, `
DELETE FROM job_runs WHERE started_at < $1
  AND status IN ('success','skipped')`,
		time.Now().AddDate(0, 0, -7)); err != nil {
		a.log.Warn("housekeeping job_runs routine", "err", err)
	}
	// Routine run logs only: play_records / check-in /
	// ledger history is never retention-deleted here
	// (play history also syncs bidirectionally with
	// Teseo, so a local age-delete would fight the sync).
	for _, q := range []string{
		`DELETE FROM scan_runs WHERE started_at < $1 AND status <> 'running'`,
		`DELETE FROM rapid_runs WHERE started_at < $1 AND status <> 'running'`,
	} {
		if _, err := a.st.Pool().Exec(ctx, q, cutoff); err != nil {
			a.log.Warn("housekeeping", "err", err)
		}
	}
	for _, q := range []string{
		`DELETE FROM sessions WHERE expires_at < now()`,
		`DELETE FROM direct_url_cache WHERE expires_at < now()`,
		`DELETE FROM guangya_path_cache WHERE expires_at <= now()`,
		// Retention: vetoed/rejected candidates are
		// dead weight after 90d (accepted/done are kept:
		// they suppress re-offering covered episodes);
		// failed PT ledger rows after 180d (successful
		// rows are the anti-duplicate anchor, kept).
		`DELETE FROM sub_candidates
		  WHERE (vetoed OR status='rejected')
		    AND updated_at < now() - interval '90 days'`,
		`DELETE FROM pt_download_ledger
		  WHERE status='failed'
		    AND updated_at < now() - interval '180 days'`,
	} {
		if _, err := a.st.Pool().Exec(ctx, q); err != nil {
			a.log.Warn("housekeeping", "err", err)
		}
	}
	// Zombie 'running' rows: every job/scan timeout is
	// <=6h, so a row still running after 24h belongs to
	// a crashed process. Mark failed (never delete the
	// evidence, never touch anything younger).
	for _, q := range []string{
		`UPDATE job_runs SET status='failed', finished_at=now(),
		   error='housekeeping: running 超过 24h，判定僵尸回收'
		  WHERE status='running'
		    AND started_at < now() - interval '24 hours'`,
		`UPDATE scan_runs SET status='failed', finished_at=now(),
		   error='housekeeping: running 超过 24h，判定僵尸回收'
		  WHERE status='running'
		    AND started_at < now() - interval '24 hours'`,
		`UPDATE rapid_runs SET status='failed', finished_at=now(),
		   message='housekeeping: running 超过 24h，判定僵尸回收'
		  WHERE status='running'
		    AND started_at < now() - interval '24 hours'`,
	} {
		if tag, err := a.st.Pool().Exec(ctx, q); err != nil {
			a.log.Warn("housekeeping zombie", "err", err)
		} else if tag.RowsAffected() > 0 {
			a.log.Warn("housekeeping: 回收僵尸 running 行",
				"rows", tag.RowsAffected())
		}
	}
	// Stuck unlock pending rows are observable only:
	// auto-reclaiming could double-spend points, so a
	// human decides. Surface the count daily.
	var stuckPending int
	if err := a.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM unlock_ledger
WHERE status IN ('pending','charged_no_link') AND updated_at < now() - interval '24 hours'`,
	).Scan(&stuckPending); err == nil && stuckPending > 0 {
		a.log.Warn("housekeeping: unlock 台账有超过 24h 的 pending/charged_no_link，请在解锁记录页人工回收（不自动重claim防双扣）",
			"count", stuckPending)
	}
	return nil
}
