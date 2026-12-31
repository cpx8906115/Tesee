package main

// Scheduler job registration, split from run() (stage-3 B).
// Job names/cadences/gates are unchanged; housekeeping is its
// own function below.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/archiveexec"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/radar"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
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
	// Bool setting gate helpers.
	settingOn := func(key string) func(context.Context) bool {
		return func(ctx context.Context) bool {
			v, _ := a.settings.Get(ctx, key, "1")
			return boolx.Parse(v, true)
		}
	}
	// Default-off toggles (new installs: PT/check-in stay off
	// until explicitly enabled; v44 migration seeds '1' for
	// existing installs that relied on the old default-on).
	settingOff := func(key string) func(context.Context) bool {
		return func(ctx context.Context) bool {
			v, _ := a.settings.Get(ctx, key, "0")
			return boolx.Parse(v, false)
		}
	}
	// Subs poll interval (subs_poll_interval_sec, Tesee default
	// 1800s; read at startup like radar/media-scan intervals).
	subsInterval := 1800
	if v, _ := a.settings.Get(context.Background(), "subs_poll_interval_sec", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 60 {
			subsInterval = n
		}
	}
	addJob(a.sched, a.log, scheduler.Job{Name: "subs-run", Lane: scheduler.LaneSlow,
		Interval: time.Duration(subsInterval) * time.Second, Timeout: 10 * time.Minute,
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
	// 全自动追更 (2026-12-31 用户批准，推翻旧手动订阅):
	// 热播剧每日自动订阅 (08:10, 默认≤3部/天) + 库内缺集/
	// 未完结剧每日补建追更 (08:20, 默认≤20部/天错峰)。
	// 只建订阅只追缺集；解锁仍走预算门控 (单条≤5分)。
	addJob(a.sched, a.log, scheduler.Job{Name: "hot-auto-subscribe", Lane: scheduler.LaneSlow,
		DailyAt: "08:10", Timeout: 10 * time.Minute,
		Enabled: settingOn("hot_auto_subscribe_enabled"),
		Run: func(ctx context.Context) error {
			_, err := a.subs.HotAutoSubscribe(ctx)
			return err
		}})
	addJob(a.sched, a.log, scheduler.Job{Name: "library-auto-follow", Lane: scheduler.LaneSlow,
		DailyAt: "08:20", Timeout: 10 * time.Minute,
		Enabled: settingOn("library_auto_follow_enabled"),
		Run: func(ctx context.Context) error {
			_, err := a.subs.LibraryAutoFollow(ctx)
			return err
		}})
	addJob(a.sched, a.log, scheduler.Job{Name: "subs-brief", DailyAt: "09:00",
		DailyAtFunc: dailyAt("daily_briefing_time", "09:00"), Timeout: 2 * time.Minute,
		Enabled: settingOn("tg_notify_daily_briefing"),
		Run:     func(ctx context.Context) error { _, _, err := a.subs.SendDailyBrief(ctx, false); return err }})
	addJob(a.sched, a.log, scheduler.Job{Name: "pt-subs", Interval: 30 * time.Minute, Timeout: 10 * time.Minute,
		Enabled: a.pt.Enabled,
		Run: func(ctx context.Context) error {
			_, err := a.pt.RunDueSubs(ctx, pt.CheckSubOptions{Enabled: a.cloud.WriteEnabled(ctx)})
			return err
		}})
	checkinEnabled := func(ctx context.Context) bool {
		return a.cloud.WriteEnabled(ctx) && settingOff("checkin_enabled")(ctx)
	}
	addJob(a.sched, a.log, scheduler.Job{Name: "checkin", Lane: scheduler.LaneSlow, DailyAt: "06:30",
		DailyAtFunc: dailyAt("checkin_time", "06:30"), Timeout: 15 * time.Minute,
		Enabled: checkinEnabled,
		Run:     func(ctx context.Context) error { _, err := a.checkin.Run(ctx); return err }})
	// Non-blocking check-in retries: Run briefs immediately after
	// the first pass; failed sources are retried here every 5m
	// (claim enforces the 30m spacing + ≤3/day cap). PendingRetry
	// keeps it from firing before the daily pass or after every
	// source is terminal. Quiet: routine successes are not logged.
	addJob(a.sched, a.log, scheduler.Job{Name: "checkin-retry", Interval: 5 * time.Minute,
		Timeout: 10 * time.Minute, QuietSuccess: true,
		Enabled: checkinEnabled,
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
	addJob(a.sched, a.log, scheduler.Job{Name: "pt-checkin", Lane: scheduler.LaneSlow, DailyAt: "07:30",
		DailyAtFunc: dailyAt("pt_checkin_time", "07:30"), Timeout: 15 * time.Minute,
		Enabled: func(ctx context.Context) bool {
			return a.cloud.WriteEnabled(ctx) && a.pt.Enabled(ctx)
		},
		Run: func(ctx context.Context) error {
			_, err := a.pt.CheckinAll(ctx, a.cloud.WriteEnabled(ctx))
			return err
		}})
	// A-round reliability reconciler (5m): pending transfers
	// are checked against target dir + archive records and
	// marked ok when landed (never whole-pack re-transfer),
	// and archive orphans older than 30m are auto-repaired.
	// Login loss fails the job explicitly (A6).
	addJob(a.sched, a.log, scheduler.Job{Name: "transfer-reconcile", Lane: scheduler.LaneSlow,
		Interval: 5 * time.Minute, Timeout: 10 * time.Minute, QuietSuccess: true,
		FailureInterval: 15 * time.Minute,
		Enabled:         a.cloud.WriteEnabled,
		Run: func(ctx context.Context) error {
			var firstErr error
			if a.bot != nil {
				if _, err := a.bot.LinkService().ReconcilePendingTransfers(ctx); err != nil {
					firstErr = err
				}
			}
			if _, err := archiveexec.ReconcileOrphans(ctx, a.st, a.settings); err != nil && firstErr == nil {
				firstErr = err
			}
			return firstErr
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
	addJob(a.sched, a.log, scheduler.Job{Name: "media-scan", Lane: scheduler.LaneSlow,
		Interval: time.Duration(scanHours) * time.Hour, Timeout: 6 * time.Hour,
		// 0 = off (UI label), checked per tick so toggling the
		// setting works without a restart; the old code read
		// 0 as "unset" and scanned every 24h anyway.
		Enabled: func(ctx context.Context) bool {
			if !a.cloud.WriteEnabled(ctx) {
				return false
			}
			v, _ := a.settings.Get(ctx, "media_auto_scan_hours", "24")
			n, err := strconv.Atoi(strings.TrimSpace(v))
			return err != nil || n > 0
		},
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
	// Fast archive trigger: a staging move （最近接收/来自：分享
	// -> sylink) schedules an archive-poll 30-60s later
	// (archiveexec passes 45s), debounced across a burst. If a
	// poll is already running, retry briefly instead of
	// dropping the trigger.
	var trigMu sync.Mutex
	var trigTimer *time.Timer
	archiveexec.SetArchiveTrigger(func(delay time.Duration) {
		trigMu.Lock()
		defer trigMu.Unlock()
		if trigTimer != nil {
			trigTimer.Stop()
		}
		trigTimer = time.AfterFunc(delay, func() {
			defer logx.Recover(a.log, "archive-trigger")
			for attempt := 0; attempt < 12; attempt++ {
				err := a.sched.Trigger(context.Background(), jobArchivePoll)
				if err == nil {
					return
				}
				if !errors.Is(err, scheduler.ErrAlreadyRunning) {
					a.log.Debug("fast archive trigger", "err", err)
					return
				}
				time.Sleep(10 * time.Second)
			}
		})
	})
	// Daily TMDB totals refresh + subscription total sync:
	// without it 连载 totals froze at subscribe time and done
	// subs never reopened when a show grew. Batches of 200
	// stale series, at most 3 rounds (rate-limited client).
	addJob(a.sched, a.log, scheduler.Job{Name: "gap-totals-refresh",
		DailyAt: "05:10", Timeout: 30 * time.Minute,
		Run: func(ctx context.Context) error {
			fetchedTotal, remaining := 0, 0
			var lastErrs []string
			for round := 0; round < 3; round++ {
				fetched, rem, errs, err := a.subs.RefreshGapTotals(ctx, 200)
				if err != nil {
					return err
				}
				fetchedTotal += fetched
				remaining = rem
				lastErrs = errs
				if len(errs) > 0 {
					a.log.Warn("gap-totals-refresh partial", "errs", errs)
				}
				if remaining == 0 {
					break
				}
			}
			if fetchedTotal == 0 && remaining > 0 && len(lastErrs) > 0 {
				return fmt.Errorf("gap-totals-refresh 全部失败（剩 %d）：%s",
					remaining, strings.Join(lastErrs, "；"))
			}
			return a.subs.SyncSubscriptionTotals(ctx)
		}})
	// B2: following-subscription TMDB totals every 6h, small
	// batch; total growth wakes the subscription immediately.
	addJob(a.sched, a.log, scheduler.Job{Name: "subs-tmdb-following",
		Interval: 6 * time.Hour, Timeout: 5 * time.Minute,
		Run: func(ctx context.Context) error {
			_, errs, err := a.subs.RefreshFollowingTotals(ctx, 20)
			if len(errs) > 0 {
				a.log.Warn("subs-tmdb-following partial", "errs", errs)
			}
			return err
		}})
	addJob(a.sched, a.log, scheduler.Job{Name: "housekeeping", DailyAt: "04:30", Timeout: 10 * time.Minute,
		Run: a.housekeeping})
	// 通用配置「规则自动更新 Cron」(search_rules_cron, default
	// 30 2 * * *): purge expired persistent TMDB search-cache
	// rows so stale recognition candidates never linger past
	// 缓存有效期. Local DB only, no cloud writes.
	addJob(a.sched, a.log, scheduler.Job{Name: "search-rules-refresh",
		Cron: "30 2 * * *",
		CronFunc: func(ctx context.Context) string {
			v, _ := a.settings.Get(ctx, "search_rules_cron", "30 2 * * *")
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
			return "30 2 * * *"
		},
		Timeout: 5 * time.Minute,
		Run: func(ctx context.Context) error {
			n, err := archiveexec.PurgeExpiredSearchCache(ctx, a.st.Pool())
			if err == nil && n > 0 {
				a.log.Info("search-rules-refresh purged expired TMDB search cache", "rows", n)
			}
			return err
		}})
	// D2: former free-running loops, now slow-lane jobs.
	a.registerBackfillJobs()
}

// housekeeping is the daily retention/zombie sweep (04:30).
func (a *app) housekeeping(ctx context.Context) error {
	// Aggregate every step's error (2026-12-15 A组): previously
	// failures only logged and the job reported success, so a
	// broken retention sweep looked healthy in the scheduler.
	var errs []error
	fail := func(what string, err error) {
		a.log.Warn("housekeeping "+what, "err", err)
		errs = append(errs, fmt.Errorf("%s: %w", what, err))
	}
	// Run-log retention (log_retention_days, default 90, clamped
	// so a stray small value cannot wipe history wholesale).
	retentionDays := 90
	if v, _ := a.settings.Get(ctx, "log_retention_days", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			retentionDays = min(max(n, 7), 3650)
		}
	}
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	if _, err := a.sched.PruneRuns(ctx, cutoff); err != nil {
		fail("job_runs", err)
	}
	if _, err := a.radar.CleanupLegacyKeys(ctx); err != nil {
		fail("radar legacy keys", err)
	}
	// Legacy job naming (pre-rename rows no code writes
	// anymore) only pollutes the logs page.
	if n, err := a.sched.PruneOldJobNames(ctx); err != nil {
		fail("job_runs old names", err)
	} else if n > 0 {
		a.log.Info("housekeeping: 清理旧命名 job_runs", "rows", n)
	}
	// Routine job completions (qb-archive/archive-poll)
	// only need a week; failures keep the 90 days above.
	if _, err := a.st.Pool().Exec(ctx, `
DELETE FROM job_runs WHERE started_at < $1
  AND status IN ('success','skipped')`,
		time.Now().AddDate(0, 0, -7)); err != nil {
		fail("job_runs routine", err)
	}
	// Append-only tables with no prior retention (C组):
	// audit_log / search_terms / subtitle_completion_records
	// keep 90 days. Counts logged only when something went.
	if counts, err := store.PruneRetentionTables(ctx, a.st.Pool(),
		time.Now().AddDate(0, 0, -90)); err != nil {
		fail("retention tables", err)
	} else {
		for table, n := range counts {
			if n > 0 {
				a.log.Info("housekeeping: 保留清理", "table", table, "rows", n)
			}
		}
	}
	// 全自动清理: zombie paid-confirmations + failure-inbox
	// noise hide themselves (records only, files untouched).
	if n, err := a.subs.CleanupZombiePaid(ctx); err != nil {
		fail("zombie paid cleanup", err)
	} else if n > 0 {
		a.log.Info("housekeeping: 僵尸待确认已作废", "count", n)
	}
	if counts, err := archiveexec.CleanupInboxNoise(ctx, a.st.Pool()); err != nil {
		fail("inbox noise cleanup", err)
	} else {
		for kind, n := range counts {
			if n > 0 {
				a.log.Info("housekeeping: 收件箱噪声已隐藏", "kind", kind, "rows", n)
			}
		}
	}
	// Routine run logs only: play_records / check-in /
	// ledger history is never retention-deleted here.
	for _, q := range []string{
		`DELETE FROM scan_runs WHERE started_at < $1 AND status <> 'running'`,
		`DELETE FROM rapid_runs WHERE started_at < $1 AND status <> 'running'`,
	} {
		if _, err := a.st.Pool().Exec(ctx, q, cutoff); err != nil {
			fail("retention", err)
		}
	}
	for _, q := range []string{
		`DELETE FROM sessions WHERE expires_at < now()`,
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
			fail("retention", err)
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
			fail("zombie", err)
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
	).Scan(&stuckPending); err != nil {
		fail("unlock pending count", err)
	} else if stuckPending > 0 {
		a.log.Warn("housekeeping: unlock 台账有超过 24h 的 pending/charged_no_link，请在解锁记录页人工回收（不自动重claim防双扣）",
			"count", stuckPending)
	}
	return errors.Join(errs...)
}
