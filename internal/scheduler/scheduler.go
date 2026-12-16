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
// Wire it to cloudsvc.WriteEnabled during parallel running. The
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

	"github.com/cpx8906115/Tesee/internal/logx"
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

// Job is one scheduled unit of work. Exactly one of Interval / DailyAt
// must be set.
type Job struct {
	Name string
	// Interval > 0 makes an interval job.
	Interval time.Duration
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
	Run             func(ctx context.Context) error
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
	// Daily marker cache: isDue ticks every 10s and previously
	// re-read sched_last_* from settings each tick. The marker
	// only changes when this process records a success (updated
	// in execute) or externally (bounded by the TTL).
	lastMarker   string
	lastMarkerAt time.Time
	// DailyAtFunc resolution cache (settings-backed times).
	dailyAtCache   string
	dailyAtCacheAt time.Time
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
	if (job.Interval > 0) == daily {
		return fmt.Errorf("scheduler: job %q must set exactly one of Interval/DailyAt", job.Name)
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
		s.wg.Wait()
		close(done)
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
	s.mu.Unlock()

	// The mutex is released when the job goroutine actually exits, or
	// by execute itself once it has the result — whichever first.
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			s.mu.Lock()
			st.running = false
			s.mu.Unlock()
		})
	}

	// Write gate. A disabled job never executes and is never marked
	// done; its schedule is nudged so the loop does not spin on it.
	if st.job.Enabled != nil && !st.job.Enabled(ctx) {
		release()
		now := s.now()
		if st.job.Interval > 0 && !manual {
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

	if st.job.Interval > 0 {
		s.ensureInit(ctx, st, s.now())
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
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer release()
		errCh <- runSafely(jobCtx, st.job.Run)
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
		// without it — the goroutine keeps the mutex until it exits
		// and its eventual result is discarded.
		gotResult := false
		grace := time.NewTimer(250 * time.Millisecond)
		select {
		case runErr = <-errCh:
			gotResult = true
			release()
		case <-grace.C:
		}
		grace.Stop()
		switch {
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
	if !(quiet && status == StatusSuccess &&
		finished.Sub(started) < slowRunThreshold) {
		s.recordRun(ctx, runID, st.job.Name, status, started, finished, errText)
	}

	s.mu.Lock()
	st.lastRun, st.lastStat, st.lastErr = started, status, errText
	if status == StatusSuccess {
		st.lastSuccess, st.lastSuccessLoaded = finished, true
	}
	s.mu.Unlock()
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

	if runErr != nil {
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
	Interval    time.Duration
	DailyAt     string
	LastRun     time.Time
	LastStatus  string
	LastError   string
	LastSuccess time.Time // persisted; zero if never succeeded
	NextRun     time.Time // zero when not yet established
}

// Status snapshots all jobs in registration order.
func (s *Scheduler) Status() []JobStatus {
	now := s.now()
	out := make([]JobStatus, 0)
	for _, st := range s.snapshot() {
		s.mu.Lock()
		needLoad := !st.lastSuccessLoaded
		s.mu.Unlock()
		if needLoad {
			// Restart recovery: last success lives in settings.
			var loaded time.Time
			if raw, err := s.settings.Get(context.Background(),
				KeyLastSuccessPrefix+st.job.Name, ""); err == nil && raw != "" {
				loaded, _ = time.Parse(time.RFC3339, raw)
			}
			s.mu.Lock()
			if !st.lastSuccessLoaded {
				st.lastSuccess, st.lastSuccessLoaded = loaded, true
			}
			s.mu.Unlock()
		}
		s.mu.Lock()
		js := JobStatus{
			Name:        st.job.Name,
			Running:     st.running,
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
