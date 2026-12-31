package archive

// Scheduler-facing monitors: the archive polling fallback and the
// qBittorrent "先上云再归档" monitor. The engine pieces (stability
// gate, CloudFirst, QBClient) already existed; this file is the
// orchestration the scheduler drives:
//
//   - Write gating: Enabled is consulted at the start of every run
//     (wire it to cloud_write_enabled, plus qb_archive_enabled for
//     the qB monitor). While closed, Run returns ErrDisabled and
//     touches nothing — no listing, no state writes.
//   - Mutual exclusion: an in-process TryLock plus an optional
//     cross-process Locker (PG advisory lock, see PGStore.TryLock).
//     The scheduler's per-job mutex is the first line; this is the
//     second, so a manual trigger racing a scheduled run (or a
//     second instance) can never archive the same file twice.
//   - Idempotency: poll candidates already marked processed are
//     skipped until size/mtime changes; qB torrents recorded
//     "archived" in qb_archive_state are never re-archived.
//   - Failure throttling: a failed/unmatched poll file and a
//     failed/partial qB torrent retry at most once per
//     FailureThrottle (default 1h, Tesee parity) and stop after
//     RetryMax attempts (default 5) until the file/torrent changes
//     or an operator intervenes. Dry-run outcomes are throttled the
//     same way so a rehearsal does not spam every poll.
//
// Execution itself is injected: WatchSource.Archive for poll files
// (recognize + move/upload + STRM) and QBMonitor.ArchiveFile for qB
// downloads (CloudFirst per file). The production executors live
// in internal/archiveexec (archive_tasks -> watch sources /
// CloudFirst archiver); cmd registers the jobs behind the write
// gates with a configured-check so a nil executor disables its
// job rather than pretending to archive.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	// ErrDisabled: the write gate is closed; nothing was attempted.
	ErrDisabled = errors.New("archive: write gate disabled")
	// ErrAlreadyRunning: another run holds the monitor mutex/lock.
	ErrAlreadyRunning = errors.New("archive: monitor already running")
	// ErrNotConfigured: a required dependency (state store, lister,
	// executor) is missing; nothing was attempted.
	ErrNotConfigured = errors.New("archive: monitor not configured")
)

// DefaultMaxPerRun bounds one poll/qB run (Tesee max_files_per_run).
const DefaultMaxPerRun = 20

// DefaultRetryMax caps failed attempts before a file/torrent stops
// retrying (Tesee qb_archive_retry_max).
const DefaultRetryMax = 5

// Locker is a cross-process mutex (PG advisory lock). TryLock
// returns ok=false when another holder owns key.
type Locker interface {
	TryLock(ctx context.Context, key string) (release func(), ok bool, err error)
}

// RecordEvent is one archive outcome for the history ledger
// (archive_records). Record hooks are best-effort: a recording
// failure is logged, never fails the archive itself.
type RecordEvent struct {
	Source string // "poll" / "qb" / "orphan-repair"
	Drive  string // watch source name / "qb"
	Title  string
	// SourcePath / TaskID are the record provenance (schema
	// v55 archive_records.source_path/task_id): poll = the
	// watch_key + owning archive task, qB = torrent content
	// path + chosen task, orphan-repair = orphan source +
	// its task. ''/0 = unknown (legacy rows); the failure
	// inbox retries exactly by SourcePath when present.
	SourcePath string
	TaskID     int64
	TargetPath string
	StrmPath   string
	FileCount  int
	TotalSize  int64
	Status     string
	Detail     string
}

type monitorBase struct {
	Enabled         func(ctx context.Context) bool
	Locker          Locker
	LockKey         string
	MaxPerRun       int           // 0 = DefaultMaxPerRun
	FailureThrottle time.Duration // 0 = DefaultRetryInterval (1h)
	RetryMax        int           // 0 = DefaultRetryMax
	Now             func() time.Time
	Logger          *slog.Logger
	Record          func(ctx context.Context, ev RecordEvent) error
	// Accept filters poll candidates by path; nil = IsVideo.
	// Subtitle-only mode sets archive.IsSubtitle.
	Accept func(path string) bool

	mu sync.Mutex
}

func (b *monitorBase) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *monitorBase) log() *slog.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return slog.Default()
}

func (b *monitorBase) maxPerRun() int {
	if b.MaxPerRun > 0 {
		return b.MaxPerRun
	}
	return DefaultMaxPerRun
}

func (b *monitorBase) acceptSrc(src WatchSource, path string) bool {
	if src.Accept != nil {
		return src.Accept(path)
	}
	return b.accept(path)
}

func (b *monitorBase) accept(path string) bool {
	if b.Accept != nil {
		return b.Accept(path)
	}
	return IsVideo(path)
}

func (b *monitorBase) throttle() time.Duration {
	if b.FailureThrottle > 0 {
		return b.FailureThrottle
	}
	return DefaultRetryInterval
}

func (b *monitorBase) retryMax() int {
	if b.RetryMax > 0 {
		return b.RetryMax
	}
	return DefaultRetryMax
}

// acquire takes the in-process mutex and the optional cross-process
// lock, after the write gate. The returned release frees both.
func (b *monitorBase) acquire(ctx context.Context, what string) (func(), error) {
	if b.Enabled == nil || !b.Enabled(ctx) {
		return nil, ErrDisabled
	}
	if !b.mu.TryLock() {
		return nil, ErrAlreadyRunning
	}
	release := func() { b.mu.Unlock() }
	if b.Locker != nil {
		key := b.LockKey
		if key == "" {
			key = "archive:" + what
		}
		unlock, ok, err := b.Locker.TryLock(ctx, key)
		if err != nil {
			release()
			return nil, fmt.Errorf("archive: %s lock: %w", what, err)
		}
		if !ok {
			release()
			return nil, ErrAlreadyRunning
		}
		inner := release
		release = func() { unlock(); inner() }
	}
	return release, nil
}

func (b *monitorBase) record(ctx context.Context, ev RecordEvent) {
	if b.Record == nil {
		return
	}
	if err := b.Record(ctx, ev); err != nil {
		b.log().Warn("archive: record outcome failed",
			"source", ev.Source, "title", ev.Title, "err", err)
	}
}

// --- archive polling fallback ----------------------------------------

// WatchSource is one watch listing (115 sylink, 光鸭 来自：分享, a
// local mount dir, ...) plus its per-file executor.
type WatchSource struct {
	Name string
	// TaskID is the owning archive_tasks id (0 = none); it
	// stamps RecordEvent.TaskID for exact failure retry.
	TaskID  int64
	List    func(ctx context.Context) ([]FileObs, error)
	Archive func(ctx context.Context, obs FileObs) (Result, error)
	// Accept filters this source's candidates; nil = monitor
	// default (IsVideo, or the monitor-wide Accept override).
	// Music/audiobook tasks set IsAudio.
	Accept func(path string) bool
	// MaxPerRun overrides the monitor cap for this source
	// (bulk audio STRM sync); 0 = monitor default.
	MaxPerRun int
	// SkipStability archives on first sight (settled music
	// library, no two-pass wait) and NoRecord suppresses the
	// per-file history record (bulk sync would flood it).
	SkipStability bool
	NoRecord      bool
}

// PollSummary counts one poll run.
type PollSummary struct {
	Checked    int // accepted files observed
	Filtered   int // listed but not accepted (e.g. videos in subtitle-only mode)
	Candidates int // stable + unprocessed
	Archived   int
	Skipped    int // conflict / dry-run / over MaxPerRun
	Failed     int
	Throttled  int // inside failure-throttle window or retry cap
}

// PollMonitor is the 5-minute archive polling fallback: list every
// watch source, apply the two-pass stability gate, archive stable
// unprocessed files. One source failing never stops the others.
type PollMonitor struct {
	monitorBase
	Sources []WatchSource
	States  StateStore
}

// Run executes one poll pass. A source list/archive infrastructure
// error is returned after the other sources finish (the scheduler
// then applies its failure backoff); per-file failures are counted
// in the summary and throttled via the file state, not returned.
func (m *PollMonitor) Run(ctx context.Context) (PollSummary, error) {
	var sum PollSummary
	if m.States == nil {
		return sum, fmt.Errorf("%w: poll state store", ErrNotConfigured)
	}
	release, err := m.acquire(ctx, "poll")
	if err != nil {
		return sum, err
	}
	defer release()

	var firstErr error
	for _, src := range m.Sources {
		// Per-source handled count for MaxPerRun
		// (max_files_per_run): archived + failed attempts do
		// real cloud work, so both consume the cap; terminal
		// skips (already-existing/conflict/dry-run) do not, so
		// a backlog of already-archived files still drains.
		// Regression (2026-12-26 A1): this counter was never
		// incremented, so the cap never engaged and one poll
		// could archive unbounded files.
		srcHandled := 0
		srcCap := m.maxPerRun()
		if src.MaxPerRun > 0 {
			srcCap = src.MaxPerRun
		}
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		if src.List == nil || src.Archive == nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: watch source %q executor", ErrNotConfigured, src.Name)
			}
			continue
		}
		obs, err := src.List(ctx)
		if err != nil {
			m.log().Warn("archive poll: list failed", "source", src.Name, "err", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// Batch-load states for the whole listing (one query
		// instead of N+1); fall back to per-file reads.
		var states map[string]FileState
		if bs, ok := m.States.(BatchStateStore); ok {
			paths := make([]string, 0, len(obs))
			for _, o := range obs {
				if m.acceptSrc(src, o.Path) {
					paths = append(paths, o.Path)
				}
			}
			if loaded, lerr := bs.GetStates(ctx, paths); lerr == nil {
				states = loaded
			} else {
				m.log().Warn("archive poll: batch state load failed, per-file fallback",
					"source", src.Name, "err", lerr)
			}
		}
		for _, o := range obs {
			if !m.acceptSrc(src, o.Path) {
				// Counted, never silent: subtitle-only mode
				// filtering every video used to look exactly
				// like an idle success for 4.5h (2026-12-27).
				sum.Filtered++
				continue
			}
			sum.Checked++
			if err := ctx.Err(); err != nil {
				return sum, err
			}
			var prev *FileState
			preloaded := states != nil
			if preloaded {
				if st, found := states[o.Path]; found {
					prev = &st
				}
			}
			outcome, err := m.pollFile(ctx, src, o, srcHandled >= srcCap, prev, preloaded)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			switch outcome {
			case pollArchived:
				sum.Candidates++
				sum.Archived++
				srcHandled++
			case pollFailed:
				sum.Candidates++
				sum.Failed++
				srcHandled++
			case pollSkipped:
				sum.Candidates++
				sum.Skipped++
			case pollThrottled:
				sum.Throttled++
			case pollDeferred: // candidate, over MaxPerRun
				sum.Candidates++
				sum.Skipped++
			case pollNotCandidate:
			}
		}
	}
	if sum.Archived > 0 || sum.Failed > 0 || sum.Filtered > 0 {
		m.log().Info("archive poll finished",
			"checked", sum.Checked, "filtered", sum.Filtered,
			"candidates", sum.Candidates,
			"archived", sum.Archived, "failed", sum.Failed,
			"throttled", sum.Throttled, "skipped", sum.Skipped)
	} else if sum.Checked > 0 {
		// Idle round (only processed/conflict files re-listed):
		// routine, keep it out of the Info log.
		m.log().Debug("archive poll finished (idle)",
			"checked", sum.Checked, "throttled", sum.Throttled,
			"skipped", sum.Skipped)
	}
	if firstErr == nil && sum.Failed > 0 && sum.Archived == 0 {
		firstErr = fmt.Errorf("archive poll: 本轮 %d 个文件归档全部失败", sum.Failed)
	}
	return sum, firstErr
}

type pollOutcome int

const (
	pollNotCandidate pollOutcome = iota
	pollArchived
	pollFailed
	pollSkipped
	pollThrottled
	pollDeferred
)

// pollFile applies stability + throttle, archives one candidate and
// persists the resulting state. State-store errors are returned;
// archive outcomes are folded into the persisted state.
func (m *PollMonitor) pollFile(ctx context.Context, src WatchSource, o FileObs, overCap bool, preloaded *FileState, havePreloaded bool) (pollOutcome, error) {
	prevPtr := preloaded
	if !havePreloaded {
		prev, found, err := m.States.GetState(ctx, o.Path)
		if err != nil {
			return pollNotCandidate, err
		}
		if found {
			prevPtr = &prev
		}
	}
	next, candidate := DecideStability(prevPtr, o)
	if src.SkipStability && !candidate {
		if prevPtr != nil && prevPtr.Processed &&
			prevPtr.Size == o.Size && prevPtr.Mtime.Equal(o.Mtime) {
			return pollNotCandidate, nil
		}
		next.StableCount = 2
		candidate = true
	}
	if !candidate {
		// Unchanged processed/conflict file: state already
		// records exactly this; skip the write (18 conflict
		// files were re-written every 5 minutes).
		if prevPtr != nil && prevPtr.Processed &&
			prevPtr.Size == o.Size && prevPtr.Mtime.Equal(o.Mtime) {
			return pollNotCandidate, nil
		}
		return pollNotCandidate, m.States.PutState(ctx, next)
	}
	// Failure throttle / retry cap (state carried by DecideStability
	// while size+mtime are unchanged; a changed file resets both).
	if next.FailCount >= m.retryMax() {
		if prevPtr != nil && prevPtr.Processed {
			return pollThrottled, nil
		}
		next.Processed = true // stop until the file changes
		return pollThrottled, m.States.PutState(ctx, next)
	}
	if !next.LastFailedAt.IsZero() && m.now().Sub(next.LastFailedAt) < m.throttle() {
		return pollThrottled, nil // unchanged state, no write needed
	}
	if overCap {
		return pollDeferred, nil // candidate state already persisted
	}

	res, aerr := src.Archive(ctx, o)
	if aerr != nil && res.Status == "" {
		res = Result{Status: StatusFailed, SourcePath: o.Path, Error: aerr.Error()}
	}
	ev := RecordEvent{
		Source: "poll", Drive: src.Name, Title: firstNonEmptyDetail(res.DisplayTitle, filepath.Base(o.Path)),
		SourcePath: o.Path, TaskID: src.TaskID,
		TargetPath: res.TargetPath, StrmPath: res.StrmPath,
		FileCount: 1, TotalSize: o.Size, Status: string(res.Status),
		Detail: firstNonEmptyDetail(res.Detail, res.Error),
	}
	switch res.Status {
	case StatusSuccess, StatusStaged:
		next.Processed = true
		next.FailCount = 0
		next.LastFailedAt = time.Time{}
		next.LastError = ""
		if err := m.States.PutState(ctx, next); err != nil {
			return pollNotCandidate, err
		}
		if !src.NoRecord {
			m.record(ctx, ev)
		}
		return pollArchived, nil
	case StatusSkippedConflict:
		// Different-size conflict is not terminal: the target
		// may be replaced/cleaned by the operator, so retry
		// on the failure throttle until the cap, then stop
		// with a warning. (Same-size already completed as
		// success upstream.)
		next.FailCount++
		next.LastFailedAt = m.now()
		next.LastError = res.Error
		if next.FailCount >= m.retryMax() {
			next.Processed = true
			m.log().Warn("archive poll: conflict retry cap reached, stopping until file changes",
				"path", o.Path, "attempts", next.FailCount, "err", res.Error)
		}
		if err := m.States.PutState(ctx, next); err != nil {
			return pollNotCandidate, err
		}
		if !src.NoRecord {
			m.record(ctx, ev)
		}
		return pollSkipped, nil
	case StatusSkippedExisting:
		// Already in library: terminal until the file
		// changes; record once, never notify/retry.
		next.Processed = true
		next.FailCount = 0
		next.LastFailedAt = time.Time{}
		next.LastError = ""
		if err := m.States.PutState(ctx, next); err != nil {
			return pollNotCandidate, err
		}
		if !src.NoRecord {
			m.record(ctx, ev)
		}
		return pollSkipped, nil
	case StatusDryRun, StatusThrottled:
		// Rehearsal / cloud-side throttle: not processed, but do not
		// re-plan every poll — reuse the failure-throttle window
		// without consuming retry attempts.
		next.LastFailedAt = m.now()
		next.LastError = string(res.Status)
		if err := m.States.PutState(ctx, next); err != nil {
			return pollNotCandidate, err
		}
		return pollSkipped, nil
	case StatusUnmatched:
		if res.Plan.Transient {
			// Transient external failure (TMDB search/details
			// error, or TMDB key unconfigured): the filename
			// may match fine next round. Throttle-retry like a
			// failure; only the retry cap stops it (and config
			// transients do not consume the cap at all).
			// Deterministic unmatched below stays terminal.
			if !res.Plan.TransientNoCap {
				next.FailCount++
			}
			next.LastFailedAt = m.now()
			next.LastError = res.Error
			if !res.Plan.TransientNoCap && next.FailCount >= m.retryMax() {
				next.Processed = true
				m.log().Warn("archive poll: transient unmatched retry cap reached, stopping until file changes",
					"path", o.Path, "attempts", next.FailCount, "err", res.Error)
			}
			if err := m.States.PutState(ctx, next); err != nil {
				return pollNotCandidate, err
			}
			if !src.NoRecord {
				m.record(ctx, ev)
			}
			return pollSkipped, nil
		}
		// Deterministic: an unchanged filename will not match
		// on retry (e.g. S01E30.2160p...mkv carries no title).
		// Record once for the failure inbox (manual exact-key
		// retry stays available) and stop — retrying hourly
		// only re-failed the whole archive-poll job. A rename
		// or file change resets the state and re-plans.
		next.Processed = true
		next.FailCount = 1
		next.LastFailedAt = m.now()
		next.LastError = res.Error
		if err := m.States.PutState(ctx, next); err != nil {
			return pollNotCandidate, err
		}
		if !src.NoRecord {
			m.record(ctx, ev)
		}
		return pollSkipped, nil
	default: // failed / planned-but-not-executed
		next.FailCount++
		next.LastFailedAt = m.now()
		next.LastError = res.Error
		if next.FailCount >= m.retryMax() {
			next.Processed = true
			m.log().Warn("archive poll: retry cap reached, stopping until file changes",
				"path", o.Path, "attempts", next.FailCount, "err", res.Error)
		}
		if err := m.States.PutState(ctx, next); err != nil {
			return pollNotCandidate, err
		}
		if !src.NoRecord {
			m.record(ctx, ev)
		}
		return pollFailed, nil
	}
}

// --- qB 先上云再归档 ---------------------------------------------------

// QBState is one qb_archive_state row.
type QBState struct {
	Hash        string
	Name        string
	Status      string // archived / partial / failed / dry_run / pending / dismissed
	Detail      string
	Attempts    int
	LastAttempt *time.Time
	UpdatedAt   time.Time
}

// QBStateStore persists QBState rows keyed by torrent hash.
type QBStateStore interface {
	GetQBState(ctx context.Context, hash string) (QBState, bool, error)
	PutQBState(ctx context.Context, st QBState) error
}

// QBSummary counts one qB monitor run.
type QBSummary struct {
	Checked   int // tesee-category torrents listed
	Completed int
	Archived  int
	Partial   int
	Failed    int
	Skipped   int // already archived / dry-run throttled / over cap
	Throttled int // failure window or retry cap
}

// QBMonitor archives completed tesee-category qB downloads
// cloud-first (ArchiveFile is CloudFirst.Archive per video file:
// rapid-upload, verify landing, then STRM; source kept seeding).
type QBMonitor struct {
	monitorBase
	// List returns the tesee-category torrents; cmd builds a fresh
	// QBClient from settings on every call so credential/url changes
	// apply without restart.
	List        func(ctx context.Context) ([]Torrent, error)
	States      QBStateStore
	ArchiveFile func(ctx context.Context, t Torrent, file string) (Result, error)
	// CollectFiles expands content_path; nil = CollectVideoFiles.
	CollectFiles func(contentPath string) []string
}

// Run executes one qB pass. Listing/state infrastructure errors are
// returned; per-torrent failures are recorded in qb_archive_state
// (throttled + capped) and counted, not returned.
func (m *QBMonitor) Run(ctx context.Context) (QBSummary, error) {
	var sum QBSummary
	if m.List == nil || m.States == nil || m.ArchiveFile == nil {
		return sum, fmt.Errorf("%w: qb lister/state/executor", ErrNotConfigured)
	}
	release, err := m.acquire(ctx, "qb")
	if err != nil {
		return sum, err
	}
	defer release()

	torrents, err := m.List(ctx)
	if err != nil {
		return sum, err
	}
	sum.Checked = len(torrents)
	handled := 0
	var firstErr error
	for _, t := range torrents {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		if !t.Completed() {
			continue
		}
		sum.Completed++
		if handled >= m.maxPerRun() {
			sum.Skipped++
			continue
		}
		outcome, err := m.qbTorrent(ctx, t)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		switch outcome {
		case qbArchived:
			sum.Archived++
			handled++
		case qbPartial:
			sum.Partial++
			handled++
		case qbFailed:
			sum.Failed++
			handled++
		case qbThrottled:
			sum.Throttled++
		case qbSkipped:
			sum.Skipped++
		}
	}
	if sum.Archived > 0 || sum.Partial > 0 || sum.Failed > 0 {
		m.log().Info("qb archive monitor finished",
			"checked", sum.Checked, "completed", sum.Completed,
			"archived", sum.Archived, "partial", sum.Partial,
			"failed", sum.Failed, "throttled", sum.Throttled,
			"skipped", sum.Skipped)
	} else if sum.Completed > 0 {
		m.log().Debug("qb archive monitor finished (idle)",
			"checked", sum.Checked, "completed", sum.Completed,
			"throttled", sum.Throttled, "skipped", sum.Skipped)
	}
	if firstErr == nil && sum.Failed > 0 && sum.Archived == 0 && sum.Partial == 0 {
		firstErr = fmt.Errorf("qb archive: 本轮 %d 个任务归档全部失败", sum.Failed)
	}
	return sum, firstErr
}

type qbOutcome int

const (
	qbSkipped qbOutcome = iota
	qbArchived
	qbPartial
	qbFailed
	qbThrottled
)

func (m *QBMonitor) qbTorrent(ctx context.Context, t Torrent) (qbOutcome, error) {
	prev, found, err := m.States.GetQBState(ctx, t.Hash)
	if err != nil {
		return qbSkipped, err
	}
	if found && prev.Status == "archived" {
		return qbSkipped, nil // idempotent: never re-archive
	}
	if found && prev.Status == "dismissed" {
		// Operator closed a terminal failure (content already
		// in the library via another channel, duplicate
		// version, …): never retry, never count as pending.
		return qbSkipped, nil
	}
	if found && (prev.Status == "failed" || prev.Status == "partial") {
		if prev.Attempts >= m.retryMax() {
			return qbThrottled, nil
		}
		if m.withinThrottle(prev) {
			return qbThrottled, nil
		}
	}
	if found && prev.Status == "dry_run" && m.withinThrottle(prev) {
		return qbThrottled, nil
	}

	contentPath := t.ContentPath
	if contentPath == "" && t.SavePath != "" {
		contentPath = filepath.Join(t.SavePath, t.Name)
	}
	collect := m.CollectFiles
	if collect == nil {
		collect = CollectVideoFiles
	}
	files := collect(contentPath)

	now := m.now()
	record := func(status, detail string, attempts int) error {
		return m.States.PutQBState(ctx, QBState{
			Hash: t.Hash, Name: t.Name, Status: status, Detail: detail,
			Attempts: attempts, LastAttempt: &now, UpdatedAt: now,
		})
	}
	if len(files) == 0 {
		detail := "下载路径下未找到视频文件"
		if err := record("failed", detail, prev.Attempts+1); err != nil {
			return qbSkipped, err
		}
		m.record(ctx, RecordEvent{Source: "qb", Drive: "qb", Title: t.Name,
			SourcePath: contentPath, Status: "failed", Detail: detail})
		return qbFailed, nil
	}

	var done, dry, throttled, failed int
	var details []string
	var taskID int64
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return qbSkipped, err
		}
		res, aerr := m.ArchiveFile(ctx, t, f)
		if taskID == 0 {
			taskID = res.TaskID
		}
		if aerr != nil && res.Status == "" {
			res = Result{Status: StatusFailed, SourcePath: f, Error: aerr.Error()}
		}
		switch res.Status {
		case StatusSuccess:
			done++
		case StatusSkippedConflict:
			// Conflict is not done: counting it archived
			// buried different-size collisions forever.
			failed++
		case StatusDryRun:
			dry++
		case StatusThrottled:
			throttled++
		default:
			failed++
		}
		d := fmt.Sprintf("%s: %s", filepath.Base(f), res.Status)
		if note := firstNonEmptyDetail(res.Detail, res.Error); note != "" {
			d += "（" + note + "）"
		}
		details = append(details, d)
	}
	detail := truncateRunes(strings.Join(details, "；"), 1000)

	// Cloud-side throttle in play: record the throttled state
	// (status partial/failed with the throttle detail) so the
	// window survives restarts and is visible, instead of
	// silently keeping whatever stale state was there.
	// Successes re-verify idempotently next round (AlreadyInCloud).
	if throttled > 0 && done < len(files) {
		status := "failed"
		if done > 0 {
			status = "partial"
		}
		if err := record(status, "throttled: "+detail, prev.Attempts); err != nil {
			return qbSkipped, err
		}
		return qbThrottled, nil
	}

	var status string
	var outcome qbOutcome
	attempts := prev.Attempts
	switch {
	case done == len(files):
		status, outcome, attempts = "archived", qbArchived, 0
	case dry == len(files):
		status, outcome = "dry_run", qbSkipped
	case done > 0:
		status, outcome, attempts = "partial", qbPartial, prev.Attempts+1
	default:
		status, outcome, attempts = "failed", qbFailed, prev.Attempts+1
	}
	if err := record(status, detail, attempts); err != nil {
		return qbSkipped, err
	}
	if outcome == qbArchived || outcome == qbPartial || outcome == qbFailed {
		m.record(ctx, RecordEvent{
			Source: "qb", Drive: "qb", Title: t.Name, FileCount: len(files),
			SourcePath: contentPath, TaskID: taskID,
			TotalSize: t.Size, Status: status, Detail: detail,
		})
	}
	if (status == "failed" || status == "partial") && attempts >= m.retryMax() && prev.Attempts < m.retryMax() {
		m.log().Warn("qb archive: retry cap reached, stopping retries",
			"name", t.Name, "attempts", attempts, "detail", detail)
	}
	return outcome, nil
}

func (m *QBMonitor) withinThrottle(st QBState) bool {
	last := st.UpdatedAt
	if st.LastAttempt != nil && st.LastAttempt.After(last) {
		last = *st.LastAttempt
	}
	return !last.IsZero() && m.now().Sub(last) < m.throttle()
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func firstNonEmptyDetail(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
