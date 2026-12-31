package main

// Archive scheduler wiring: the 5-minute archive polling fallback
// and the qBittorrent 先上云再归档 monitor, registered with the
// scheduler (per-job mutex, persisted next-run, job_runs history).
//
// Gates, all consulted before every run:
//   - archive-poll: cloud_write_enabled AND an executor configured.
//   - qb-archive:   cloud_write_enabled AND qb_archive_enabled AND
//     qb_url set AND an executor configured.
//
// The executors are internal/archiveexec: archive_tasks rows
// (schema v10, imported from Tesee tasks — imported disabled, so
// nothing archives until the operator enables a task after a
// dry-run rehearsal) become watch sources (115 sylink / 光鸭
// 来自：分享 / local listings, recognize + cloud move + STRM per
// file), and qB files go through CloudFirst (115 rapid-upload +
// verify + STRM, local fallback). With no enabled task the poll
// run is an empty no-op; the gates above still apply. Post-archive
// follow-up (debounced library scan + rich TG notice) is wired in
// main.go via archiveexec.SetPostArchiveHook.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/archiveexec"
	"github.com/cpx8906115/Tesee/internal/notifyx"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Job names (job_runs / sched_next_* settings keys).
const (
	jobArchivePoll  = "archive-poll"
	jobQBArchive    = "qb-archive"
	jobRecycleClean = "recycle-clean"
	jobLinkSync     = "link-sync"
)

// archivePollInterval is the polling fallback cadence (Tesee task
// interval_minutes default 5; immediate triggers, when they exist,
// are the fast path — this only catches what they missed).
const archivePollInterval = 5 * time.Minute

type archiveJobDeps struct {
	writeEnabled func(ctx context.Context) bool
	// qbEnabled: qb_archive_enabled && qb_url configured.
	qbEnabled func(ctx context.Context) bool
	// pollConfigured/qbConfigured: an executor is wired (see file doc).
	pollConfigured func(ctx context.Context) bool
	qbConfigured   func(ctx context.Context) bool
	pollRun        func(ctx context.Context) error
	qbRun          func(ctx context.Context) error
	recycleRun     func(ctx context.Context) error
	linkSyncRun    func(ctx context.Context) error
	// qbInterval is read once at startup from qb_poll_interval_sec
	// (Tesee default 60s, floor 30s); changing it needs a restart,
	// unlike the gates which are re-read every run.
	qbInterval time.Duration
}

func registerArchiveJobs(sched *scheduler.Scheduler, deps archiveJobDeps) error {
	if err := sched.Add(scheduler.Job{
		Name: jobArchivePoll, Interval: archivePollInterval, Lane: scheduler.LaneSlow,
		QuietSuccess: true,
		Timeout:      30 * time.Minute, RunImmediately: true,
		FailureInterval: 15 * time.Minute,
		Enabled: func(ctx context.Context) bool {
			return deps.writeEnabled(ctx) && deps.pollConfigured(ctx)
		},
		Run: deps.pollRun,
	}); err != nil {
		return err
	}
	interval := deps.qbInterval
	if interval < 30*time.Second {
		interval = time.Minute
	}
	if err := sched.Add(scheduler.Job{
		// Fast lane despite the 2h timeout: the monitor is a
		// 60s poll that usually no-ops; it must not hold a
		// slow slot (D2).
		Name: jobQBArchive, Interval: interval, Lane: scheduler.LaneFast,
		QuietSuccess: true,
		// Cloud-first upload of a large file can take a while; the
		// monitor is idempotent, so a timeout mid-upload just
		// re-verifies next round.
		Timeout:         2 * time.Hour,
		FailureInterval: 5 * time.Minute,
		Enabled: func(ctx context.Context) bool {
			return deps.writeEnabled(ctx) && deps.qbEnabled(ctx) && deps.qbConfigured(ctx)
		},
		Run: deps.qbRun,
	}); err != nil {
		return err
	}
	if deps.linkSyncRun != nil {
		if err := sched.Add(scheduler.Job{
			// Incremental slices (manifest + rotation, bounded
			// directory budget per run): 15 minutes keeps new
			// top-level packs fresh without re-listing the
			// whole tree (2026-12-22 用户: 不要全数重扫）.
			Name: jobLinkSync, Interval: 15 * time.Minute, Lane: scheduler.LaneSlow,
			QuietSuccess:    true,
			Timeout:         30 * time.Minute,
			RunImmediately:  true,
			FailureInterval: 15 * time.Minute,
			Enabled: func(ctx context.Context) bool {
				return deps.writeEnabled(ctx) && deps.pollConfigured(ctx)
			},
			Run: deps.linkSyncRun,
		}); err != nil {
			return err
		}
	}
	// 清空回收站 every 12h (115 + 光鸭）, write-gated like the
	// other cloud jobs. Not RunImmediately: first empty is 12h
	// after registration (persisted next-run survives restarts).
	return sched.Add(scheduler.Job{
		Name: jobRecycleClean, Interval: 12 * time.Hour,
		Timeout:         10 * time.Minute,
		FailureInterval: time.Hour,
		Enabled: func(ctx context.Context) bool {
			return deps.writeEnabled(ctx) && deps.pollConfigured(ctx) && deps.recycleRun != nil
		},
		Run: deps.recycleRun,
	})
}

// productionArchiveJobs builds the deps from live settings/store.
// Monitors are constructed per run so settings (retry cap, max per
// run, qB credentials) apply without restart.
func productionArchiveJobs(
	st *store.Store, settings *store.Settings,
	writeEnabled func(ctx context.Context) bool, log *slog.Logger,
) archiveJobDeps {
	pg := &archive.PGStore{Pool: st.Pool()}
	get := func(ctx context.Context, key, def string) string {
		v, _ := settings.Get(ctx, key, def)
		return strings.TrimSpace(v)
	}
	getInt := func(ctx context.Context, key string, def int) int {
		if n, err := strconv.Atoi(get(ctx, key, "")); err == nil && n > 0 {
			return n
		}
		return def
	}
	qbInterval := time.Duration(
		getInt(context.Background(), "qb_poll_interval_sec", 60)) * time.Second

	return archiveJobDeps{
		writeEnabled: writeEnabled,
		qbEnabled: func(ctx context.Context) bool {
			return boolx.Parse(get(ctx, "qb_archive_enabled", "0"), false) &&
				get(ctx, "qb_url", "") != ""
		},
		// Executors wired (archiveexec); the nil check stays as
		// a kill switch for tests/future disabling.
		pollConfigured: func(context.Context) bool { return pollExecutor != nil },
		qbConfigured:   func(context.Context) bool { return qbExecutor != nil },
		pollRun: func(ctx context.Context) error {
			if pollExecutor == nil {
				return archive.ErrNotConfigured
			}
			mon := &archive.PollMonitor{
				Sources: pollExecutor(ctx, st, settings),
				States:  pg,
			}
			mon.Enabled = writeEnabled
			subtitleOnly := archive.SubtitleOnlyEnabled(ctx, settings)
			if subtitleOnly {
				mon.Accept = archive.IsSubtitle
				// Never silent: this switch left on after a
				// settings test stopped ALL video archiving
				// for 4.5h while every poll reported success
				// (2026-12-27 新聊斋 E27/E28).
				log.Warn("archive poll: 仅字幕模式开启，视频文件不会归档（设置 archive_subtitle_only=1）")
			}
			mon.Locker = pg
			mon.MaxPerRun = getInt(ctx, "max_files_per_run", archive.DefaultMaxPerRun)
			mon.Logger = log
			mon.Record = pg.RecordArchive
			sum, err := mon.Run(ctx)
			log.Info("archive poll summary",
				"checked", sum.Checked, "filtered", sum.Filtered,
				"candidates", sum.Candidates, "archived", sum.Archived,
				"failed", sum.Failed, "skipped", sum.Skipped,
				"throttled", sum.Throttled, "subtitle_only", subtitleOnly)
			if err == nil && sum.Archived > 0 {
				// 同步任务完成通知 (notify_event_sync,
				// default off): one summary per poll round
				// that archived something.
				_ = notifyx.New(settings).Send(ctx, notifyx.EventSync,
					"同步任务完成",
					fmt.Sprintf("本轮归档 %d 个文件，失败 %d 个", sum.Archived, sum.Failed))
			}
			return err
		},
		qbRun: func(ctx context.Context) error {
			if qbExecutor == nil {
				return archive.ErrNotConfigured
			}
			mon := &archive.QBMonitor{
				List: func(ctx context.Context) ([]archive.Torrent, error) {
					// Fresh client per run: qb_url/credentials
					// changes apply without restart. The password
					// only travels in the login request body.
					qb := &archive.QBClient{
						BaseURL:  get(ctx, "qb_url", ""),
						Username: get(ctx, "qb_username", ""),
						Password: get(ctx, "qb_password", ""),
					}
					return qb.ListTesee(ctx)
				},
				States:      pg,
				ArchiveFile: qbExecutor(ctx, st, settings),
			}
			mon.Enabled = func(ctx context.Context) bool {
				return writeEnabled(ctx) &&
					boolx.Parse(get(ctx, "qb_archive_enabled", "0"), false)
			}
			mon.Locker = pg
			mon.RetryMax = getInt(ctx, "qb_archive_retry_max", archive.DefaultRetryMax)
			mon.Logger = log
			mon.Record = pg.RecordArchive
			_, err := mon.Run(ctx)
			if isQBOffline(err) {
				// qB stopped by hand is a known state, not a
				// failure: skip silently instead of WARNing
				// every poll (2026-12-22).
				log.Debug("qb-archive skipped: qBittorrent unreachable")
				return nil
			}
			return err
		},
		recycleRun: func(ctx context.Context) error {
			return archiveexec.CleanRecycleBins(ctx, st, settings)
		},
		linkSyncRun: func(ctx context.Context) error {
			return archiveexec.RunLinkSync(ctx, st, settings)
		},
		qbInterval: qbInterval,
	}
}

// Executor seams, wired to internal/archiveexec. Setting either
// to nil disables its job (the configured-check in the gate).
var (
	pollExecutor = archiveexec.PollSources
	qbExecutor   = archiveexec.QBArchiver
)

// isQBOffline reports whether err is qB being unreachable
// (stopped / network), as opposed to an auth or archive error
// that should still surface.
func isQBOffline(err error) bool {
	var qe *archive.QBError
	return errors.As(err, &qe) && strings.Contains(qe.Msg, "网络请求失败")
}
