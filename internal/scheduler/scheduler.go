// Package scheduler runs periodic jobs for Tesea: interval jobs and
// daily-at-a-local-time jobs, with per-job mutual exclusion, timeouts,
// and restart safety persisted in settings + the job_runs table
// (migration v4).
//
// Restart semantics (mirroring Tesee's hard-won rules):
//
//   - Daily jobs record sched_last_{job}=<local date> in settings after
//     a successful run. A restart later the same local day does not
//     re-run a job that already succeeded; a job whose time passed
//     while the process was down runs once at startup (catch-up).
//     A failed daily run retries after DailyRetryInterval (in-memory
//     only), never in a tight loop.
//   - Interval jobs persist sched_next_{job}=<RFC3339> after every run
//     (next = finish + interval). A restart before next does not fire
//     early; a restart after next (overdue) runs once promptly, then
//     re-arms from that finish — no catch-up bursts, no starvation.
//     A brand-new interval job first runs after one interval unless
//     Job.RunImmediately is set, so first boot is not a thundering herd.
//
// Manual Trigger shares the same per-job mutex as scheduled runs: a
// concurrent trigger is skipped, recorded in job_runs as "skipped",
// and returns ErrAlreadyRunning. A manual success of a daily job marks
// the day done (the scheduled run is then suppressed); a manual
// failure does not delay the scheduled run. A manual run of an
// interval job re-arms next from its finish, like a scheduled run.
//
// Write gating: Job.Enabled is consulted before every run (manual
// included). While it reports false the job does not execute, the
// schedule is advanced/retried later, and a daily job is NOT marked
// done — flipping the gate on later the same day still lets it run.
// Wire it to cloudsvc.WriteEnabled. The
// disabled log line is emitted once per gated stretch, not per tick.
//
// Failure throttling: Job.FailureInterval stretches the re-arm of a
// failed interval job (next = finish + FailureInterval) so a fast
// poller does not hammer a down dependency at its poll cadence.
//
// A nil Pool disables job_runs recording; nil Settings falls back to
// an in-memory store (restart safety then only holds within the
// process). Production wiring passes both.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/cronx"
	"github.com/cpx8906115/Tesee/core/logx"
)

// Settings is the subset of store.Settings the scheduler needs.
// *store.Settings satisfies it.
type Settings interface {
	Get(ctx context.Context, key, def string) (string, error)
	Set(ctx context.Context, key, value string) error
}

// Settings key prefixes.
const (
	KeyLastPrefix = "sched_last_" // + job name -> local date "2006-01-02"
	KeyNextPrefix = "sched_next_" // + job name -> RFC3339 next run
	// KeyLastSuccessPrefix + job name -> RFC3339 finish time of
	// the last successful run (daily and interval jobs alike;
	// survives restarts, unlike the in-memory LastRun).
	KeyLastSuccessPrefix = "sched_last_success_"
	// KeyLastStatusPrefix + job name -> terminal status of the
	// last run; survives restarts so the logs page does not show
	// 未知状态 for jobs that simply have not run since boot.
	KeyLastStatusPrefix = "sched_last_status_"
)

// Job run statuses recorded in job_runs.status.
const (
	StatusRunning   = "running"
	StatusSuccess   = "success"
	StatusFailed    = "failed"
	StatusTimeout   = "timeout"
	StatusCancelled = "cancelled"
	StatusSkipped   = "skipped"
)

var (
	ErrUnknownJob     = errors.New("scheduler: unknown job")
	ErrAlreadyRunning = errors.New("scheduler: job already running")
	ErrDisabled       = errors.New("scheduler: job disabled")
	ErrTimeout        = errors.New("scheduler: job timed out")
)

// Job is one scheduled unit of work. Exactly one of Interval /
// DailyAt / Cron must be set.
type Job struct {
	Name string
	// Interval > 0 makes an interval job.
	Interval time.Duration
	// Cron is a 5-field cron expression (local time in
	// Options.Location); CronFunc resolves it dynamically (e.g.
	// from settings) like DailyAtFunc. Cron jobs re-arm to the
	// next cron fire after every run, success or failure.
	Cron     string
	CronFunc func(ctx context.Context) string
	// DailyAt "HH:MM" (local time in Options.Location) makes a daily job.
	DailyAt string
	// DailyAtFunc, when set, resolves the daily "HH:MM" dynamically
	// (e.g. from settings checkin_time) instead of DailyAt, so a
	// settings change takes effect without a restart. Resolution
	// is cached briefly; an invalid/empty result falls back to
	// DailyAt (or "00:00" when that is empty too).
	DailyAtFunc func(ctx context.Context) string
	// QuietSuccess: routine scheduled successes (qb-archive every
	// minute, archive-poll every 5) are not recorded in job_runs
	// and log at Debug. Failures, timeouts, slow runs (>60s) and
	// manual runs are always recorded.
	QuietSuccess bool
	// Timeout bounds one run via context cancellation; 0 = no timeout.
	// A run that ignores its context past the timeout is reported as
	// timed out and the caller is released, but the per-job mutex stays
	// held until the goroutine actually exits.
	Timeout time.Duration
	// RunImmediately (interval jobs only): first-ever run happens at
	// startup instead of after one interval. Ignored once a persisted
	// next exists.
	RunImmediately bool
	// Enabled, when non-nil and reporting false, prevents execution
	// (see package doc). Checked on every run, manual included.
	Enabled func(ctx context.Context) bool
	// FailureInterval (interval jobs only): after a failed/timed-out
	// run, next = finish + FailureInterval when that is longer than
	// Interval — failure throttling for fast-polling jobs (e.g. a
	// 60s qB monitor must not hammer a down qBittorrent every
	// minute). 0 = always re-arm with Interval.
	FailureInterval time.Duration
	// Lane is the global concurrency tier (D2): LaneSlow jobs
	// (scans, archive polls, backfills — minutes-long, CPU/IO
	// heavy) share a small semaphore so they cannot crowd out
	// LaneFast jobs (briefs, retries, housekeeping) under the
	// 1.05-core container cap, and vice versa. Empty = auto:
	// Timeout >= 30m counts as slow, everything else fast.
	Lane string
	Run  func(ctx context.Context) error
}

// Concurrency lanes (D2). Caps are deliberately small: the
// container is capped at 1.05 CPU, so more parallel jobs only
// timeshare the same core and stretch every run.
const (
	LaneFast = "fast"
	LaneSlow = "slow"
	// FastLaneCap / SlowLaneCap bound concurrently executing
	// jobs per lane; excess due jobs wait (stage 排队等待）
	// instead of piling onto the core.
	FastLaneCap = 4
	SlowLaneCap = 2
)

// LaneOf resolves a job's effective lane.
func LaneOf(j Job) string {
	if j.Lane == LaneSlow || j.Lane == LaneFast {
		return j.Lane
	}
	if j.Timeout >= 30*time.Minute {
		return LaneSlow
	}
	return LaneFast
}

// Options configures a Scheduler. Zero values get sane defaults.
type Options struct {
	Pool     *pgxpool.Pool // job_runs recording; nil disables it
	Settings Settings      // nil = in-memory fallback
	// Location for daily times and local dates. Default:
	// Asia/Shanghai if loadable, else time.Local.
	Location *time.Location
	// Now is the scheduling clock (injectable for tests). Default
	// time.Now. Timeouts always use real time.
	Now    func() time.Time
	Logger *slog.Logger
	// TickInterval is how often due jobs are checked. Default 10s.
	TickInterval time.Duration
	// DailyRetryInterval is the delay before retrying a failed (or
	// disabled) daily job the same day. Default 30m.
	DailyRetryInterval time.Duration
	// StopTimeout bounds how long Stop waits for running jobs after
	// cancelling them. Default 10s.
	StopTimeout time.Duration
}

type jobState struct {
	job      Job
	hour     int
	minute   int
	running  bool
	initDone bool
	// stage/startedAt feed the task bar (C5): honest phase
	// text (排队等待/运行中） + elapsed, never a fabricated %.
	stage     string
	startedAt time.Time
	// queuedAt/lastWait feed lane-wait visibility (E2): how
	// long this run waited for a lane slot, live while queued
	// and retained after it starts so the task bar can show
	// 排队等了多久 instead of silently resetting the clock.
	queuedAt time.Time
	lastWait time.Duration
	// Daily marker cache: isDue ticks every 10s and previously
	// re-read sched_last_* from settings each tick. The marker
	// only changes when this process records a success (updated
	// in execute) or externally (bounded by the TTL).
	lastMarker   string
	lastMarkerAt time.Time
	// DailyAtFunc resolution cache (settings-backed times).
	dailyAtCache   string
	dailyAtCacheAt time.Time
	// Cron resolution cache + the expression st.next was armed
	// from (a settings change re-arms from now).
	cronCache   string
	cronCacheAt time.Time
	cronArmed   string
	// disabledLogged dedupes the "disabled by gate" info line: a
	// fast interval job behind a closed gate would otherwise log
	// every interval (qB monitor at 60s) for the whole gated period.
	disabledLogged bool
	next           time.Time // interval jobs: next due time
	retryAt        time.Time // daily jobs: earliest retry after failure
	lastRun        time.Time
	lastStat       string
	lastErr        string
	// lastSuccess mirrors sched_last_success_{job}; loaded lazily
	// once (lastSuccessLoaded) then maintained by execute.
	lastSuccess       time.Time
	lastSuccessLoaded bool
	lastStatusLoaded  bool
}

// Scheduler owns a set of jobs and the loop that fires them.
type Scheduler struct {
	pool       *pgxpool.Pool
	settings   Settings
	loc        *time.Location
	now        func() time.Time
	log        *slog.Logger
	tick       time.Duration
	dailyRetry time.Duration
	stopWait   time.Duration

	mu       sync.Mutex
	fastSem  chan struct{}
	slowSem  chan struct{}
	jobs     map[string]*jobState
	order    []string
	started  bool
	cancel   context.CancelFunc
	loopDone chan struct{}
	wg       sync.WaitGroup // execute goroutines + job goroutines
}

func New(opts Options) *Scheduler {
	s := &Scheduler{
		pool:       opts.Pool,
		settings:   opts.Settings,
		loc:        opts.Location,
		now:        opts.Now,
		log:        opts.Logger,
		tick:       opts.TickInterval,
		dailyRetry: opts.DailyRetryInterval,
		stopWait:   opts.StopTimeout,
		fastSem:    make(chan struct{}, FastLaneCap),
		slowSem:    make(chan struct{}, SlowLaneCap),
		jobs:       map[string]*jobState{},
	}
	if s.settings == nil {
		s.settings = newMemSettings()
	}
	if s.loc == nil {
		if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
			s.loc = loc
		} else {
			s.loc = time.Local
		}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.tick <= 0 {
		s.tick = 10 * time.Second
	}
	if s.dailyRetry <= 0 {
		s.dailyRetry = 30 * time.Minute
	}
	if s.stopWait <= 0 {
		s.stopWait = 10 * time.Second
	}
	return s
}

// Location returns the scheduler's local timezone.
func (s *Scheduler) Location() *time.Location { return s.loc }

// Add registers a job. Jobs may be added before or after Start.
func (s *Scheduler) Add(job Job) error {
	if strings.TrimSpace(job.Name) == "" {
		return errors.New("scheduler: job name is empty")
	}
	if job.Run == nil {
		return fmt.Errorf("scheduler: job %q has no Run func", job.Name)
	}
	daily := job.DailyAt != "" || job.DailyAtFunc != nil
	cron := job.Cron != "" || job.CronFunc != nil
	kinds := 0
	for _, on := range []bool{job.Interval > 0, daily, cron} {
		if on {
			kinds++
		}
	}
	if kinds != 1 {
		return fmt.Errorf("scheduler: job %q must set exactly one of Interval/DailyAt/Cron", job.Name)
	}
	if job.Cron != "" {
		if _, err := cronx.Parse(job.Cron); err != nil {
			return fmt.Errorf("scheduler: job %q: %w", job.Name, err)
		}
	}
	if job.Timeout < 0 {
		return fmt.Errorf("scheduler: job %q timeout is negative", job.Name)
	}
	if job.FailureInterval < 0 {
		return fmt.Errorf("scheduler: job %q failure interval is negative", job.Name)
	}
	st := &jobState{job: job}
	if job.DailyAt != "" || job.DailyAtFunc != nil {
		if job.DailyAt != "" {
			h, m, err := parseDailyAt(job.DailyAt)
			if err != nil {
				return fmt.Errorf("scheduler: job %q: %w", job.Name, err)
			}
			st.hour, st.minute = h, m
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.jobs[job.Name]; dup {
		return fmt.Errorf("scheduler: duplicate job %q", job.Name)
	}
	s.jobs[job.Name] = st
	s.order = append(s.order, job.Name)
	return nil
}

func parseDailyAt(v string) (hour, minute int, err error) {
	parts := strings.Split(v, ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("DailyAt %q is not HH:MM", v)
	}
	hour, err1 := strconv.Atoi(parts[0])
	minute, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, fmt.Errorf("DailyAt %q is not a valid HH:MM", v)
	}
	return hour, minute, nil
}

// Start launches the scheduling loop: due jobs fire immediately
// (daily catch-up / overdue interval), then on every tick. Cancelling
// ctx stops the loop and cancels running jobs, like Stop.
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler: already started")
	}
	s.started = true
	rootCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.loopDone = make(chan struct{})
	loopDone := s.loopDone
	s.mu.Unlock()

	go func() {
		defer logx.Recover(s.log, "scheduler-loop")
		defer close(loopDone)
		s.launchDue(rootCtx, false)
		ticker := time.NewTicker(s.tick)
		defer ticker.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-ticker.C:
				s.launchDue(rootCtx, false)
			}
		}
	}()
	return nil
}

// Stop cancels the loop and running jobs, then waits up to
// StopTimeout for job goroutines to exit. Idempotent; a scheduler
// that was never started stops trivially. Jobs that ignore their
// context may outlive Stop (their mutex stays held until they exit).
func (s *Scheduler) Stop() {
	s.mu.Lock()
	cancel, loopDone := s.cancel, s.loopDone
	s.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	if loopDone != nil {
		<-loopDone
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(s.stopWait):
		s.log.Warn("scheduler: stop timed out waiting for jobs")
	}
}

// Trigger runs a job now, synchronously, through the same mutex and
// bookkeeping as a scheduled run. It returns ErrAlreadyRunning if the
// job is currently executing (the skip is recorded), ErrDisabled if
// the Enabled gate is closed, ErrUnknownJob for an unregistered name,
// otherwise the job's own error (ErrTimeout-wrapped on timeout).
// Callers that must not block should invoke it in a goroutine.
func (s *Scheduler) Trigger(ctx context.Context, name string) error {
	s.mu.Lock()
	st, ok := s.jobs[name]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownJob, name)
	}
	return s.execute(ctx, st, true)
}

// RunDue fires every currently-due job and waits for those runs to
// finish (a timed-out straggler does not block it). The Start loop
// uses the non-waiting form; RunDue exists for tests and for callers
// driving the scheduler themselves.
func (s *Scheduler) RunDue(ctx context.Context) {
	s.launchDue(ctx, true)
}

func (s *Scheduler) launchDue(ctx context.Context, wait bool) {
	now := s.now()
	var dones []chan struct{}
	for _, st := range s.snapshot() {
		if !s.isDue(ctx, st, now) {
			continue
		}
		done := make(chan struct{})
		s.wg.Add(1)
		go func(st *jobState) {
			defer logx.Recover(s.log, "scheduler-job")
			defer s.wg.Done()
			defer close(done)
			// ErrAlreadyRunning/ErrDisabled are expected races here;
			// execute already logged/recorded what matters.
			_ = s.execute(ctx, st, false)
		}(st)
		dones = append(dones, done)
	}
	if wait {
		for _, d := range dones {
			<-d
		}
	}
}

func (s *Scheduler) snapshot() []*jobState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*jobState, 0, len(s.order))
	for _, name := range s.order {
		out = append(out, s.jobs[name])
	}
	return out
}

const (
	markerCacheTTL  = 5 * time.Minute
	dailyAtCacheTTL = time.Minute
	// slowRunThreshold: quiet jobs slower than this are recorded.
	slowRunThreshold = time.Minute
)

// dailyHM resolves the job's daily hour/minute, consulting
// DailyAtFunc (cached) when wired.
func (s *Scheduler) dailyHM(ctx context.Context, st *jobState) (int, int) {
	if st.job.DailyAtFunc == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return st.hour, st.minute
	}
	s.mu.Lock()
	if st.dailyAtCache != "" && time.Since(st.dailyAtCacheAt) < dailyAtCacheTTL {
		v := st.dailyAtCache
		s.mu.Unlock()
		if h, m, err := parseDailyAt(v); err == nil {
			return h, m
		}
	} else {
		s.mu.Unlock()
	}
	v := st.job.DailyAtFunc(ctx)
	if h, m, err := parseDailyAt(v); err == nil {
		s.mu.Lock()
		st.dailyAtCache, st.dailyAtCacheAt = v, time.Now()
		st.hour, st.minute = h, m
		s.mu.Unlock()
		return h, m
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.hour, st.minute
}

func isCronJob(st *jobState) bool {
	return st.job.Cron != "" || st.job.CronFunc != nil
}

// cronExpr resolves the job's cron expression (CronFunc wins,
// cached briefly like DailyAtFunc; invalid results fall back to
// the static Cron, then to a daily 02:30 default).
func (s *Scheduler) cronExpr(ctx context.Context, st *jobState) *cronx.Expr {
	raw := st.job.Cron
	if st.job.CronFunc != nil {
		s.mu.Lock()
		if st.cronCache != "" && time.Since(st.cronCacheAt) < dailyAtCacheTTL {
			raw = st.cronCache
			s.mu.Unlock()
		} else {
			s.mu.Unlock()
			if v := strings.TrimSpace(st.job.CronFunc(ctx)); v != "" {
				raw = v
				s.mu.Lock()
				st.cronCache, st.cronCacheAt = v, time.Now()
				s.mu.Unlock()
			}
		}
	}
	if e, err := cronx.Parse(raw); err == nil {
		return e
	}
	if e, err := cronx.Parse(st.job.Cron); err == nil {
		return e
	}
	e, _ := cronx.Parse("30 2 * * *")
	return e
}

// armCron (re)computes st.next from the current expression and
// persists it. Called on init, after every run, and when the
// expression changed since the last arm.
func (s *Scheduler) armCron(ctx context.Context, st *jobState, from time.Time) time.Time {
	e := s.cronExpr(ctx, st)
	next := e.Next(from.In(s.loc))
	if next.IsZero() {
		next = from.Add(24 * time.Hour)
	}
	s.mu.Lock()
	st.next, st.cronArmed, st.initDone = next, e.String(), true
	s.mu.Unlock()
	s.persistNext(ctx, st, next)
	return next
}

// ensureCronInit loads the persisted next once per process; a
// changed expression re-arms from now instead of honoring the
// stale persisted time.
func (s *Scheduler) ensureCronInit(ctx context.Context, st *jobState, now time.Time) {
	e := s.cronExpr(ctx, st)
	s.mu.Lock()
	init, armed := st.initDone, st.cronArmed
	s.mu.Unlock()
	if init && armed == e.String() {
		return
	}
	if !init {
		if raw, err := s.settings.Get(ctx, KeyNextPrefix+st.job.Name, ""); err == nil && raw != "" {
			if parsed, perr := time.Parse(time.RFC3339, raw); perr == nil {
				s.mu.Lock()
				st.next, st.cronArmed, st.initDone = parsed, e.String(), true
				s.mu.Unlock()
				return
			}
		}
	}
	s.armCron(ctx, st, now)
}

// lastMarker reads sched_last_{job} through the in-memory cache.
func (s *Scheduler) lastMarker(ctx context.Context, st *jobState) (string, error) {
	s.mu.Lock()
	if !st.lastMarkerAt.IsZero() && time.Since(st.lastMarkerAt) < markerCacheTTL {
		v := st.lastMarker
		s.mu.Unlock()
		return v, nil
	}
	s.mu.Unlock()
	v, err := s.settings.Get(ctx, KeyLastPrefix+st.job.Name, "")
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	st.lastMarker, st.lastMarkerAt = v, time.Now()
	s.mu.Unlock()
	return v, nil
}

// isDue reports whether a scheduled run should fire at now.
func (s *Scheduler) isDue(ctx context.Context, st *jobState, now time.Time) bool {
	s.mu.Lock()
	running, retryAt := st.running, st.retryAt
	s.mu.Unlock()
	if running {
		return false
	}
	if !retryAt.IsZero() && now.Before(retryAt) {
		return false
	}
	if st.job.Interval > 0 {
		s.ensureInit(ctx, st, now)
		s.mu.Lock()
		next := st.next
		s.mu.Unlock()
		return !now.Before(next)
	}
	if isCronJob(st) {
		s.ensureCronInit(ctx, st, now)
		s.mu.Lock()
		next := st.next
		s.mu.Unlock()
		return !next.IsZero() && !now.Before(next)
	}
	// Daily: due once today's local time has passed and today has not
	// already succeeded (settings is the restart-proof record).
	local := now.In(s.loc)
	hour, minute := s.dailyHM(ctx, st)
	scheduled := time.Date(local.Year(), local.Month(), local.Day(),
		hour, minute, 0, 0, s.loc)
	if now.Before(scheduled) {
		return false
	}
	last, err := s.lastMarker(ctx, st)
	if err != nil {
		s.log.Warn("scheduler: read last-run marker failed; not firing",
			"job", st.job.Name, "err", err)
		return false
	}
	return last != local.Format("2006-01-02")
}

// ensureInit loads (or establishes and persists) an interval job's
// next-run time exactly once per process.
func (s *Scheduler) ensureInit(ctx context.Context, st *jobState, now time.Time) {
	s.mu.Lock()
	if st.initDone {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	next := time.Time{}
	if raw, err := s.settings.Get(ctx, KeyNextPrefix+st.job.Name, ""); err == nil && raw != "" {
		if parsed, perr := time.Parse(time.RFC3339, raw); perr == nil {
			next = parsed
		} else {
			s.log.Warn("scheduler: ignoring unparseable persisted next",
				"job", st.job.Name, "value", raw)
		}
	}
	fresh := next.IsZero()
	if fresh {
		if st.job.RunImmediately {
			next = now
		} else {
			next = now.Add(st.job.Interval)
		}
	}
	s.mu.Lock()
	if !st.initDone {
		st.next = next
		st.initDone = true
	}
	s.mu.Unlock()
	if fresh {
		s.persistNext(ctx, st, next)
	}
}

func (s *Scheduler) persistNext(ctx context.Context, st *jobState, next time.Time) {
	bg, cancel := bookkeepingCtx(ctx)
	defer cancel()
	if err := s.settings.Set(bg, KeyNextPrefix+st.job.Name,
		next.Format(time.RFC3339)); err != nil {
		s.log.Warn("scheduler: persist next failed", "job", st.job.Name, "err", err)
	}
}

// execute is the single run path for scheduled and manual runs.
func (s *Scheduler) execute(ctx context.Context, st *jobState, manual bool) error {
	// Per-job mutex: claim or skip.
	s.mu.Lock()
	if st.running {
		s.mu.Unlock()
		if manual {
			now := s.now()
			s.recordRun(ctx, 0, st.job.Name, StatusSkipped, now, now,
				"already running")
		}
		s.log.Debug("scheduler: job skipped, already running", "job", st.job.Name)
		return ErrAlreadyRunning
	}
	st.running = true
	st.stage = "排队等待"
	st.startedAt = s.now()
	st.queuedAt = st.startedAt
	st.lastWait = 0
	s.mu.Unlock()

	// The mutex is released when the job goroutine actually exits, or
	// by execute itself once it has the result — whichever first.
	var releaseOnce sync.Once
	var laneSem chan struct{}
	release := func() {
		releaseOnce.Do(func() {
			if laneSem != nil {
				<-laneSem
			}
			s.mu.Lock()
			st.running = false
			st.stage = ""
			s.mu.Unlock()
		})
	}

	// Write gate. A disabled job never executes and is never marked
	// done; its schedule is nudged so the loop does not spin on it.
	if st.job.Enabled != nil && !st.job.Enabled(ctx) {
		release()
		now := s.now()
		if isCronJob(st) && !manual {
			s.armCron(ctx, st, now)
		} else if st.job.Interval > 0 && !manual {
			s.ensureInit(ctx, st, now)
			next := now.Add(st.job.Interval)
			s.mu.Lock()
			st.next = next
			s.mu.Unlock()
			s.persistNext(ctx, st, next)
		} else if !manual {
			s.mu.Lock()
			st.retryAt = now.Add(s.dailyRetry)
			s.mu.Unlock()
		}
		s.mu.Lock()
		logDisabled := !st.disabledLogged
		st.disabledLogged = true
		s.mu.Unlock()
		if logDisabled {
			s.log.Info("scheduler: job disabled by gate, not running", "job", st.job.Name)
		}
		return ErrDisabled
	}
	s.mu.Lock()
	st.disabledLogged = false
	s.mu.Unlock()

	// D2 lane semaphore: wait for a slot in this job's tier.
	// The per-job mutex is already held, so the same job never
	// queues twice; ctx cancellation (shutdown) abandons the
	// wait without bookkeeping — the job stays due.
	laneSem = s.fastSem
	if LaneOf(st.job) == LaneSlow {
		laneSem = s.slowSem
	}
	select {
	case laneSem <- struct{}{}:
	case <-ctx.Done():
		laneSem = nil
		release()
		return ctx.Err()
	}
	s.mu.Lock()
	st.stage = "运行中"
	st.startedAt = s.now()
	if !st.queuedAt.IsZero() {
		st.lastWait = st.startedAt.Sub(st.queuedAt)
		if st.lastWait < 0 {
			st.lastWait = 0
		}
	}
	s.mu.Unlock()

	if st.job.Interval > 0 {
		s.ensureInit(ctx, st, s.now())
	}
	if isCronJob(st) {
		s.ensureCronInit(ctx, st, s.now())
	}

	started := s.now()
	quiet := st.job.QuietSuccess && !manual
	var runID int64
	if !quiet {
		runID = s.recordRun(ctx, 0, st.job.Name, StatusRunning, started, time.Time{}, "")
	}

	jobCtx := ctx
	var cancel context.CancelFunc
	if st.job.Timeout > 0 {
		jobCtx, cancel = context.WithTimeout(ctx, st.job.Timeout)
		defer cancel()
	}
	errCh := make(chan error, 1)
	// Late-result handshake (2026-12-18 audit P2-5): when the
	// timeout grace expires with the job still running, the
	// goroutine claims the late result and applies its
	// bookkeeping itself before releasing the per-job mutex —
	// a daily job that eventually succeeds must mark its day
	// done, not re-run on the retry tick. bookMu serializes
	// that against execute's own timeout bookkeeping so
	// neither overwrites the other; lateApplied tells execute
	// the late success already landed.
	var bookMu sync.Mutex
	lateClaimed, resultClaimed, lateApplied := false, false, false
	applyLate := func(runErr error) {
		finished := s.now()
		bookMu.Lock()
		defer bookMu.Unlock()
		if runErr == nil {
			lateApplied = true
			s.mu.Lock()
			st.lastRun, st.lastStat, st.lastErr = started, StatusSuccess, ""
			st.lastSuccess, st.lastSuccessLoaded = finished, true
			st.retryAt = time.Time{}
			s.mu.Unlock()
			bg, bgCancel := bookkeepingCtx(ctx)
			if err := s.settings.Set(bg, KeyLastSuccessPrefix+st.job.Name,
				finished.Format(time.RFC3339)); err != nil {
				s.log.Warn("scheduler: persist last-success failed",
					"job", st.job.Name, "err", err)
			}
			bgCancel()
			s.persistLastStatus(ctx, st.job.Name, StatusSuccess)
			if isCronJob(st) {
				s.armCron(ctx, st, finished)
			} else if st.job.Interval > 0 {
				next := finished.Add(st.job.Interval)
				s.mu.Lock()
				st.next = next
				s.mu.Unlock()
				s.persistNext(ctx, st, next)
			} else {
				day := started.In(s.loc).Format("2006-01-02")
				bg, bgCancel := bookkeepingCtx(ctx)
				if err := s.settings.Set(bg, KeyLastPrefix+st.job.Name, day); err != nil {
					s.log.Warn("scheduler: persist last-run marker failed",
						"job", st.job.Name, "err", err)
				}
				bgCancel()
				s.mu.Lock()
				st.lastMarker, st.lastMarkerAt = day, time.Now()
				s.mu.Unlock()
			}
			if runID > 0 {
				s.recordRun(ctx, runID, st.job.Name, StatusSuccess,
					started, finished, "timeout 后迟到成功")
			}
			s.log.Warn("scheduler: job succeeded after timeout; day marked done",
				"job", st.job.Name, "duration", finished.Sub(started).String())
			return
		}
		// Late failure: push the retry/re-arm out to the actual
		// finish so a long straggler does not make the next
		// run fire immediately on release.
		if isCronJob(st) {
			s.armCron(ctx, st, finished)
		} else if st.job.Interval > 0 {
			interval := st.job.Interval
			if st.job.FailureInterval > interval {
				interval = st.job.FailureInterval
			}
			next := finished.Add(interval)
			s.mu.Lock()
			if next.After(st.next) {
				st.next = next
			} else {
				next = st.next
			}
			s.mu.Unlock()
			s.persistNext(ctx, st, next)
		} else if !manual {
			s.mu.Lock()
			if retry := finished.Add(s.dailyRetry); retry.After(st.retryAt) {
				st.retryAt = retry
			}
			s.mu.Unlock()
		}
		s.log.Warn("scheduler: job failed after timeout",
			"job", st.job.Name, "err", truncate(logx.Redact(runErr.Error()), 1000))
	}
	s.wg.Add(1)
	go func() {
		defer logx.Recover(s.log, "scheduler-job-run")
		defer s.wg.Done()
		defer release()
		err := runSafely(jobCtx, st.job.Run)
		bookMu.Lock()
		late := lateClaimed
		if !late {
			resultClaimed = true
		}
		bookMu.Unlock()
		if late {
			applyLate(err)
		}
		errCh <- err
	}()

	var runErr error
	status := StatusSuccess
	select {
	case runErr = <-errCh:
		release() // goroutine is done; do not wait for its defer
		switch {
		case runErr == nil:
			status = StatusSuccess
		case st.job.Timeout > 0 && errors.Is(jobCtx.Err(), context.DeadlineExceeded):
			status = StatusTimeout
			runErr = fmt.Errorf("%w after %s: %v", ErrTimeout, st.job.Timeout, runErr)
		case errors.Is(jobCtx.Err(), context.Canceled):
			status = StatusCancelled
		default:
			status = StatusFailed
		}
	case <-jobCtx.Done():
		// Timeout or caller cancellation. Give a cooperative job a
		// short grace to return its own error; after that report
		// without it — the goroutine keeps the mutex until it
		// exits and applies its late result itself (applyLate).
		gotResult := false
		grace := time.NewTimer(250 * time.Millisecond)
		select {
		case runErr = <-errCh:
			gotResult = true
			release()
		case <-grace.C:
			bookMu.Lock()
			if resultClaimed {
				// Finished as the grace expired: take the
				// real result instead of discarding it.
				bookMu.Unlock()
				runErr = <-errCh
				gotResult = true
				release()
			} else {
				lateClaimed = true
				bookMu.Unlock()
			}
		}
		grace.Stop()
		switch {
		case gotResult && runErr == nil:
			status = StatusSuccess // finished despite timeout/cancel
		case errors.Is(jobCtx.Err(), context.DeadlineExceeded):
			status = StatusTimeout
			if runErr != nil {
				runErr = fmt.Errorf("%w after %s: %v", ErrTimeout, st.job.Timeout, runErr)
			} else {
				runErr = fmt.Errorf("%w after %s", ErrTimeout, st.job.Timeout)
			}
		case !gotResult:
			// Cancelled and the job never returned.
			status = StatusCancelled
			runErr = jobCtx.Err()
		case runErr == nil:
			status = StatusSuccess // finished despite cancellation
		default:
			status = StatusCancelled
		}
	}
	finished := s.now()

	errText := ""
	if runErr != nil {
		errText = truncate(logx.Redact(runErr.Error()), 1000)
	}
	// Serialized against applyLate: if the late success
	// already landed, its bookkeeping wins and the timeout
	// verdict below must not overwrite marker/next/status.
	bookMu.Lock()
	defer bookMu.Unlock()
	if lateApplied {
		return runErr
	}
	if !(quiet && status == StatusSuccess &&
		finished.Sub(started) < slowRunThreshold) {
		s.recordRun(ctx, runID, st.job.Name, status, started, finished, errText)
	}

	s.mu.Lock()
	st.lastRun, st.lastStat, st.lastErr = started, status, errText
	st.lastStatusLoaded = true
	if status == StatusSuccess {
		st.lastSuccess, st.lastSuccessLoaded = finished, true
	}
	s.mu.Unlock()
	s.persistLastStatus(ctx, st.job.Name, status)
	if status == StatusSuccess {
		bg, bgCancel := bookkeepingCtx(ctx)
		if err := s.settings.Set(bg, KeyLastSuccessPrefix+st.job.Name,
			finished.Format(time.RFC3339)); err != nil {
			s.log.Warn("scheduler: persist last-success failed",
				"job", st.job.Name, "err", err)
		}
		bgCancel()
	}

	// Schedule bookkeeping.
	switch {
	case isCronJob(st):
		s.mu.Lock()
		st.retryAt = time.Time{}
		s.mu.Unlock()
		s.armCron(ctx, st, finished)
	case st.job.Interval > 0:
		interval := st.job.Interval
		if (status == StatusFailed || status == StatusTimeout) &&
			st.job.FailureInterval > interval {
			interval = st.job.FailureInterval
		}
		next := finished.Add(interval)
		s.mu.Lock()
		st.next, st.retryAt = next, time.Time{}
		s.mu.Unlock()
		s.persistNext(ctx, st, next)
	case status == StatusSuccess:
		// Daily success: mark the local date of the run start so a
		// restart today does not re-run it.
		day := started.In(s.loc).Format("2006-01-02")
		bg, bgCancel := bookkeepingCtx(ctx)
		if err := s.settings.Set(bg, KeyLastPrefix+st.job.Name, day); err != nil {
			s.log.Warn("scheduler: persist last-run marker failed",
				"job", st.job.Name, "err", err)
		}
		bgCancel()
		s.mu.Lock()
		st.retryAt = time.Time{}
		st.lastMarker, st.lastMarkerAt = day, time.Now()
		s.mu.Unlock()
	case !manual:
		// Daily scheduled failure: retry later today, not every tick.
		// A manual failure leaves the schedule untouched.
		s.mu.Lock()
		st.retryAt = finished.Add(s.dailyRetry)
		s.mu.Unlock()
	}

	if status == StatusCancelled {
		// Shutdown/deploy interrupt: expected, resumes on the
		// next schedule. INFO, not a WARNING 误报.
		s.log.Info("scheduler: job cancelled (shutdown)",
			"job", st.job.Name, "err", errText)
	} else if runErr != nil {
		s.log.Warn("scheduler: job finished with error",
			"job", st.job.Name, "status", status, "err", errText)
	} else if quiet && finished.Sub(started) < slowRunThreshold {
		s.log.Debug("scheduler: job finished", "job", st.job.Name,
			"duration", finished.Sub(started).String())
	} else {
		s.log.Info("scheduler: job finished", "job", st.job.Name,
			"duration", finished.Sub(started).String())
	}
	return runErr
}

func runSafely(ctx context.Context, run func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return run(ctx)
}

// bookkeepingCtx detaches settings/DB writes from a cancelled job
// context so markers still land, with a bound so they cannot hang.
func bookkeepingCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func (s *Scheduler) persistLastStatus(ctx context.Context, job, status string) {
	bg, cancel := bookkeepingCtx(ctx)
	defer cancel()
	if err := s.settings.Set(bg, KeyLastStatusPrefix+job, status); err != nil {
		s.log.Warn("scheduler: persist last-status failed", "job", job, "err", err)
	}
}

// recordRun inserts a job_runs row (runID==0) or finalizes an existing
// one (runID>0), returning the row id. Recording failures are logged
// and never block the job itself: if the initial "running" insert
// fails, the finish path inserts the complete row instead.
func (s *Scheduler) recordRun(ctx context.Context, runID int64, job, status string,
	started, finished time.Time, errText string) int64 {
	if s.pool == nil {
		return 0
	}
	bg, cancel := bookkeepingCtx(ctx)
	defer cancel()
	if runID > 0 {
		_, err := s.pool.Exec(bg, `
UPDATE job_runs SET status=$2, finished_at=$3, error=$4 WHERE id=$1`,
			runID, status, finished, errText)
		if err != nil {
			s.log.Warn("scheduler: update job_runs failed", "job", job, "err", err)
		}
		return runID
	}
	var finishedArg any
	if !finished.IsZero() {
		finishedArg = finished
	}
	var id int64
	err := s.pool.QueryRow(bg, `
INSERT INTO job_runs(job, status, started_at, finished_at, error)
VALUES($1,$2,$3,$4,$5) RETURNING id`,
		job, status, started, finishedArg, errText).Scan(&id)
	if err != nil {
		s.log.Warn("scheduler: insert job_runs failed", "job", job, "err", err)
		return 0
	}
	return id
}

// JobStatus is a point-in-time snapshot for admin display.
type JobStatus struct {
	Name        string
	Running     bool
	Lane        string
	Stage       string        // 排队等待 / 运行中 (C5 task bar)
	StartedAt   time.Time     // current run start (zero if idle)
	QueuedAt    time.Time     // lane-queue entry of current run (E2)
	Wait        time.Duration // live queue wait, or last wait once running (E2)
	Interval    time.Duration
	DailyAt     string
	Cron        string
	LastRun     time.Time
	LastStatus  string
	LastError   string
	LastSuccess time.Time // persisted; zero if never succeeded
	NextRun     time.Time // zero when not yet established
}

// laneWait is the E2 wait figure for a job state: while
// queued it grows live from queuedAt; once running it is the
// finished wait; idle jobs report their last wait.
func laneWait(st *jobState, now time.Time) time.Duration {
	if st.running && st.stage == "排队等待" && !st.queuedAt.IsZero() {
		if w := now.Sub(st.queuedAt); w > 0 {
			return w
		}
		return 0
	}
	return st.lastWait
}

// Status snapshots all jobs in registration order.
func (s *Scheduler) Status() []JobStatus {
	now := s.now()
	out := make([]JobStatus, 0)
	for _, st := range s.snapshot() {
		s.mu.Lock()
		needLoad := !st.lastSuccessLoaded || !st.lastStatusLoaded
		s.mu.Unlock()
		if needLoad {
			// Restart recovery: last success lives in settings.
			var loaded time.Time
			if raw, err := s.settings.Get(context.Background(),
				KeyLastSuccessPrefix+st.job.Name, ""); err == nil && raw != "" {
				loaded, _ = time.Parse(time.RFC3339, raw)
			}
			loadedStatus, _ := s.settings.Get(context.Background(),
				KeyLastStatusPrefix+st.job.Name, "")
			s.mu.Lock()
			if !st.lastSuccessLoaded {
				st.lastSuccess, st.lastSuccessLoaded = loaded, true
			}
			if !st.lastStatusLoaded {
				// Only trust known terminal statuses; anything else
				// (legacy/corrupt) stays empty -> UI shows 未运行.
				switch loadedStatus {
				case StatusSuccess, StatusFailed, StatusTimeout, StatusCancelled, StatusSkipped:
					if st.lastStat == "" {
						st.lastStat = loadedStatus
					}
				}
				st.lastStatusLoaded = true
			}
			s.mu.Unlock()
		}
		s.mu.Lock()
		js := JobStatus{
			Name:        st.job.Name,
			Running:     st.running,
			Lane:        LaneOf(st.job),
			Stage:       st.stage,
			StartedAt:   st.startedAt,
			QueuedAt:    st.queuedAt,
			Wait:        laneWait(st, now),
			Interval:    st.job.Interval,
			DailyAt:     st.job.DailyAt,
			LastRun:     st.lastRun,
			LastStatus:  st.lastStat,
			LastError:   st.lastErr,
			LastSuccess: st.lastSuccess,
		}
		if st.job.Interval > 0 {
			js.NextRun = st.next
		}
		s.mu.Unlock()
		if st.job.DailyAt != "" || st.job.DailyAtFunc != nil {
			if st.job.DailyAtFunc != nil {
				js.DailyAt = st.job.DailyAtFunc(context.Background())
			}
			js.NextRun = s.nextDaily(st, now)
		}
		if isCronJob(st) {
			js.Cron = s.cronExpr(context.Background(), st).String()
			s.ensureCronInit(context.Background(), st, now)
			s.mu.Lock()
			js.NextRun = st.next
			s.mu.Unlock()
		}
		out = append(out, js)
	}
	return out
}

func (s *Scheduler) nextDaily(st *jobState, now time.Time) time.Time {
	local := now.In(s.loc)
	hour, minute := s.dailyHM(context.Background(), st)
	today := time.Date(local.Year(), local.Month(), local.Day(),
		hour, minute, 0, 0, s.loc)
	s.mu.Lock()
	retryAt := st.retryAt
	s.mu.Unlock()
	if !retryAt.IsZero() && retryAt.After(now) {
		return retryAt
	}
	if now.Before(today) {
		return today
	}
	if last, err := s.lastMarker(context.Background(), st); err == nil &&
		last == local.Format("2006-01-02") {
		return today.AddDate(0, 0, 1)
	}
	return now // due now (catch-up / retry pending)
}

// Names returns registered job names in registration order.
func (s *Scheduler) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.order...)
}

// RunRecord is one job_runs row.
type RunRecord struct {
	ID         int64
	Job        string
	Status     string
	StartedAt  time.Time
	FinishedAt *time.Time
	Error      string
}

// RecentRuns returns the newest job_runs rows, optionally for one job
// (job=="" for all). Requires a Pool.
func (s *Scheduler) RecentRuns(ctx context.Context, job string, limit int) ([]RunRecord, error) {
	if s.pool == nil {
		return nil, errors.New("scheduler: no pool configured")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
SELECT id, job, status, started_at, finished_at, error
FROM job_runs WHERE ($1='' OR job=$1)
ORDER BY started_at DESC, id DESC LIMIT $2`, job, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunRecord
	for rows.Next() {
		var r RunRecord
		if err := rows.Scan(&r.ID, &r.Job, &r.Status, &r.StartedAt,
			&r.FinishedAt, &r.Error); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneRuns deletes finished job_runs rows started before the cutoff
// (retention housekeeping; wire to a daily job if wanted).
func (s *Scheduler) PruneRuns(ctx context.Context, before time.Time) (int64, error) {
	if s.pool == nil {
		return 0, errors.New("scheduler: no pool configured")
	}
	tag, err := s.pool.Exec(ctx, `
DELETE FROM job_runs WHERE started_at < $1 AND status <> 'running'`, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// PruneOldJobNames deletes finished job_runs rows whose job name is
// not a currently registered job — legacy naming from before a
// rename (daily_briefing/pt_checkin/subs/…) that no code writes
// anymore and that only pollutes the logs page. Running rows are
// never touched; with no registered jobs it deletes nothing.
func (s *Scheduler) PruneOldJobNames(ctx context.Context) (int64, error) {
	if s.pool == nil {
		return 0, errors.New("scheduler: no pool configured")
	}
	names := s.Names()
	if len(names) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `
DELETE FROM job_runs
WHERE status <> 'running' AND NOT (job = ANY($1))`, names)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// memSettings is the in-memory Settings fallback (no restart safety).
type memSettings struct {
	mu sync.Mutex
	kv map[string]string
}

func newMemSettings() *memSettings { return &memSettings{kv: map[string]string{}} }

func (m *memSettings) Get(_ context.Context, key, def string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.kv[key]; ok {
		return v, nil
	}
	return def, nil
}

func (m *memSettings) Set(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kv[key] = value
	return nil
}
