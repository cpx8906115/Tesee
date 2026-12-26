package scheduler_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
)

var shanghai = time.FixedZone("CST", 8*60*60)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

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

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newScheduler(clock *fakeClock, settings scheduler.Settings) *scheduler.Scheduler {
	return scheduler.New(scheduler.Options{
		Settings:           settings,
		Location:           shanghai,
		Now:                clock.now,
		Logger:             quietLogger(),
		DailyRetryInterval: 30 * time.Minute,
	})
}

func TestAddValidation(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	s := newScheduler(clock, newMemSettings())
	run := func(context.Context) error { return nil }
	for _, job := range []scheduler.Job{
		{Name: "", Interval: time.Hour, Run: run},
		{Name: "x", Run: run},                                             // neither
		{Name: "x", Interval: time.Hour, DailyAt: "07:00", Run: run},      // both
		{Name: "x", DailyAt: "25:00", Run: run},                           // bad hour
		{Name: "x", DailyAt: "7", Run: run},                               // bad format
		{Name: "x", Interval: time.Hour},                                  // no Run
		{Name: "x", Interval: time.Hour, Timeout: -time.Second, Run: run}, // bad timeout
	} {
		if err := s.Add(job); err == nil {
			t.Errorf("Add(%+v) should fail", job)
		}
	}
	if err := s.Add(scheduler.Job{Name: "ok", DailyAt: "7:05", Run: run}); err != nil {
		t.Fatalf("Add valid: %v", err)
	}
	if err := s.Add(scheduler.Job{Name: "ok", Interval: time.Hour, Run: run}); err == nil {
		t.Fatal("duplicate Add should fail")
	}
	if err := s.Trigger(context.Background(), "nope"); !errors.Is(err, scheduler.ErrUnknownJob) {
		t.Fatalf("Trigger unknown = %v", err)
	}
}

func TestMutexConcurrentTriggerSkips(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	s := newScheduler(clock, newMemSettings())
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	err := s.Add(scheduler.Job{
		Name: "slow", Interval: time.Hour,
		Run: func(context.Context) error {
			if calls.Add(1) == 1 {
				once.Do(func() { close(started) })
				<-release
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "slow") }()
	<-started
	if err := s.Trigger(context.Background(), "slow"); !errors.Is(err, scheduler.ErrAlreadyRunning) {
		t.Fatalf("concurrent Trigger = %v, want ErrAlreadyRunning", err)
	}
	// A due scheduled run also skips while the manual run holds the job.
	s.RunDue(context.Background())
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first Trigger = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("job ran %d times, want 1", calls.Load())
	}
	// After completion the job can run again.
	if err := s.Trigger(context.Background(), "slow"); err != nil {
		t.Fatalf("Trigger after completion = %v", err)
	}
}

func TestTimeoutCancelsContext(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	s := newScheduler(clock, newMemSettings())
	var sawCancel atomic.Bool
	err := s.Add(scheduler.Job{
		Name: "hang", Interval: time.Hour, Timeout: 50 * time.Millisecond,
		Run: func(ctx context.Context) error {
			<-ctx.Done()
			sawCancel.Store(true)
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = s.Trigger(context.Background(), "hang")
	if !errors.Is(err, scheduler.ErrTimeout) {
		t.Fatalf("Trigger = %v, want ErrTimeout", err)
	}
	if !sawCancel.Load() {
		t.Fatal("job context was not cancelled")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
	if st := s.Status(); len(st) != 1 || st[0].LastStatus != scheduler.StatusTimeout {
		t.Fatalf("status = %+v", st)
	}
}

func TestTimeoutReleasesCallerButKeepsMutex(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	s := newScheduler(clock, newMemSettings())
	release := make(chan struct{})
	err := s.Add(scheduler.Job{
		Name: "stubborn", Interval: time.Hour, Timeout: 30 * time.Millisecond,
		Run: func(context.Context) error {
			<-release // ignores ctx entirely
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "stubborn"); !errors.Is(err, scheduler.ErrTimeout) {
		t.Fatalf("Trigger = %v, want ErrTimeout", err)
	}
	// Goroutine still alive: mutex must still be held.
	if err := s.Trigger(context.Background(), "stubborn"); !errors.Is(err, scheduler.ErrAlreadyRunning) {
		t.Fatalf("Trigger while straggler alive = %v, want ErrAlreadyRunning", err)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for s.Status()[0].Running && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.Status()[0].Running {
		t.Fatal("mutex not released after goroutine exit")
	}
}

func TestDailyRestartDoesNotRepeat(t *testing.T) {
	settings := newMemSettings()
	// 08:00 Shanghai = 00:00 UTC; daily 07:00 already passed.
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	var calls atomic.Int32
	job := scheduler.Job{
		Name: "checkin", DailyAt: "07:00",
		Run: func(context.Context) error { calls.Add(1); return nil },
	}

	s1 := newScheduler(clock, settings)
	if err := s1.Add(job); err != nil {
		t.Fatal(err)
	}
	s1.RunDue(context.Background()) // catch-up run
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if v, _ := settings.Get(context.Background(), "sched_last_checkin", ""); v != "2026-12-14" {
		t.Fatalf("sched_last_checkin = %q", v)
	}
	s1.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("same-process rerun: calls = %d", calls.Load())
	}

	// Simulated restart: new scheduler, same settings, same day.
	s2 := newScheduler(clock, settings)
	if err := s2.Add(job); err != nil {
		t.Fatal(err)
	}
	s2.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("restart same day reran job: calls = %d", calls.Load())
	}

	// Next day after 07:00 it runs again.
	clock.advance(24 * time.Hour)
	s2.RunDue(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("next day calls = %d, want 2", calls.Load())
	}
}

func TestDailyNotDueBeforeTimeAndFailureRetries(t *testing.T) {
	settings := newMemSettings()
	clock := &fakeClock{t: time.Date(2026, 12, 14, 6, 0, 0, 0, shanghai)}
	var calls atomic.Int32
	fail := atomic.Bool{}
	fail.Store(true)
	s := newScheduler(clock, settings)
	err := s.Add(scheduler.Job{
		Name: "daily", DailyAt: "07:00",
		Run: func(context.Context) error {
			calls.Add(1)
			if fail.Load() {
				return errors.New("boom")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.RunDue(context.Background()) // 06:00, not due
	if calls.Load() != 0 {
		t.Fatalf("ran before daily time: %d", calls.Load())
	}
	clock.advance(time.Hour) // 07:00
	s.RunDue(context.Background())
	s.RunDue(context.Background()) // failure must not hammer every tick
	if calls.Load() != 1 {
		t.Fatalf("calls after failure = %d, want 1", calls.Load())
	}
	clock.advance(29 * time.Minute)
	s.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("retried before retry interval: %d", calls.Load())
	}
	fail.Store(false)
	clock.advance(2 * time.Minute) // past 30m retry interval
	s.RunDue(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("calls after retry = %d, want 2", calls.Load())
	}
	if v, _ := settings.Get(context.Background(), "sched_last_daily", ""); v != "2026-12-14" {
		t.Fatalf("marker after eventual success = %q", v)
	}
}

func TestDailyManualSuccessSuppressesScheduled(t *testing.T) {
	settings := newMemSettings()
	clock := &fakeClock{t: time.Date(2026, 12, 14, 6, 0, 0, 0, shanghai)}
	var calls atomic.Int32
	s := newScheduler(clock, settings)
	if err := s.Add(scheduler.Job{
		Name: "daily", DailyAt: "07:00",
		Run: func(context.Context) error { calls.Add(1); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "daily"); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Hour) // 08:00, past scheduled time
	s.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("scheduled run not suppressed after manual success: %d", calls.Load())
	}
}

func TestIntervalPersistedNextAcrossRestart(t *testing.T) {
	settings := newMemSettings()
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	var calls atomic.Int32
	job := scheduler.Job{
		Name: "scan", Interval: time.Hour,
		Run: func(context.Context) error { calls.Add(1); return nil },
	}

	s1 := newScheduler(clock, settings)
	if err := s1.Add(job); err != nil {
		t.Fatal(err)
	}
	s1.RunDue(context.Background()) // first ever: arms next=+1h, no immediate fire
	if calls.Load() != 0 {
		t.Fatalf("brand-new interval job fired immediately: %d", calls.Load())
	}
	raw, _ := settings.Get(context.Background(), "sched_next_scan", "")
	next, err := time.Parse(time.RFC3339, raw)
	if err != nil || !next.Equal(clock.now().Add(time.Hour)) {
		t.Fatalf("sched_next_scan = %q (%v)", raw, err)
	}

	clock.advance(30 * time.Minute)
	s2 := newScheduler(clock, settings) // restart before next
	if err := s2.Add(job); err != nil {
		t.Fatal(err)
	}
	s2.RunDue(context.Background())
	if calls.Load() != 0 {
		t.Fatalf("restart fired before persisted next: %d", calls.Load())
	}

	clock.advance(31 * time.Minute) // now overdue
	s2.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("overdue job did not run: %d", calls.Load())
	}
	s2.RunDue(context.Background()) // no catch-up burst
	if calls.Load() != 1 {
		t.Fatalf("catch-up burst: %d", calls.Load())
	}
	raw, _ = settings.Get(context.Background(), "sched_next_scan", "")
	next, err = time.Parse(time.RFC3339, raw)
	if err != nil || !next.Equal(clock.now().Add(time.Hour)) {
		t.Fatalf("re-armed sched_next_scan = %q, want finish+1h", raw)
	}
}

func TestIntervalRunImmediatelyAndOverdueRestart(t *testing.T) {
	settings := newMemSettings()
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	var calls atomic.Int32
	job := scheduler.Job{
		Name: "poll", Interval: time.Hour, RunImmediately: true,
		Run: func(context.Context) error { calls.Add(1); return nil },
	}
	s1 := newScheduler(clock, settings)
	if err := s1.Add(job); err != nil {
		t.Fatal(err)
	}
	s1.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("RunImmediately calls = %d", calls.Load())
	}
	// Long downtime: restart 5h later runs exactly once.
	clock.advance(5 * time.Hour)
	s2 := newScheduler(clock, settings)
	if err := s2.Add(job); err != nil {
		t.Fatal(err)
	}
	s2.RunDue(context.Background())
	s2.RunDue(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("overdue restart calls = %d, want 2 total", calls.Load())
	}
}

func TestDisabledGate(t *testing.T) {
	settings := newMemSettings()
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	enabled := atomic.Bool{} // gate closed (parallel running)
	var calls atomic.Int32
	s := newScheduler(clock, settings)
	err := s.Add(scheduler.Job{
		Name: "checkin", DailyAt: "07:00",
		Enabled: func(context.Context) bool { return enabled.Load() },
		Run:     func(context.Context) error { calls.Add(1); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.RunDue(context.Background())
	if calls.Load() != 0 {
		t.Fatal("disabled job executed")
	}
	if v, _ := settings.Get(context.Background(), "sched_last_checkin", ""); v != "" {
		t.Fatalf("disabled daily job marked done: %q", v)
	}
	if err := s.Trigger(context.Background(), "checkin"); !errors.Is(err, scheduler.ErrDisabled) {
		t.Fatalf("manual Trigger while disabled = %v", err)
	}
	// Gate opens later the same day: after the retry nudge it runs.
	enabled.Store(true)
	clock.advance(31 * time.Minute)
	s.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("job did not run after gate opened: %d", calls.Load())
	}
}

func TestStartStopLoop(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	s := scheduler.New(scheduler.Options{
		Settings: newMemSettings(), Location: shanghai, Now: clock.now,
		Logger: quietLogger(), TickInterval: 5 * time.Millisecond,
	})
	ran := make(chan struct{}, 1)
	if err := s.Add(scheduler.Job{
		Name: "daily", DailyAt: "07:00",
		Run: func(context.Context) error {
			select {
			case ran <- struct{}{}:
			default:
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err == nil {
		t.Fatal("second Start should fail")
	}
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not fire due daily job at startup")
	}
	s.Stop()
	s.Stop() // idempotent
}

// --- real PostgreSQL -------------------------------------------------

func openDB(t *testing.T) (*store.Store, *store.Settings) {
	t.Helper()
	dsn := testdb.DSN(t)
	st, err := store.Open(context.Background(), dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	// Migration v4 (parent agent) provides job_runs; create it here
	// with the specified shape so this package's tests run before and
	// after v4 lands (IF NOT EXISTS makes it a no-op afterwards).
	_, err = st.Pool().Exec(context.Background(), `
CREATE TABLE IF NOT EXISTS job_runs (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job         TEXT NOT NULL,
    status      TEXT NOT NULL,
    started_at  TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ,
    error       TEXT NOT NULL DEFAULT ''
)`)
	if err != nil {
		t.Fatal(err)
	}
	return st, settings
}

func TestJobRunsRecordedInDB(t *testing.T) {
	st, settings := openDB(t)
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	s := scheduler.New(scheduler.Options{
		Pool: st.Pool(), Settings: settings, Location: shanghai,
		Now: clock.now, Logger: quietLogger(),
	})
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	if err := s.Add(scheduler.Job{
		Name: "mixed", Interval: time.Hour,
		Run: func(context.Context) error {
			once.Do(func() { close(started); <-release })
			return errors.New("token=abc123 failed")
		},
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "mixed") }()
	<-started
	if err := s.Trigger(context.Background(), "mixed"); !errors.Is(err, scheduler.ErrAlreadyRunning) {
		t.Fatalf("concurrent = %v", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("expected job error")
	}

	runs, err := s.RecentRuns(context.Background(), "mixed", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("job_runs rows = %d, want 2 (skipped + failed): %+v", len(runs), runs)
	}
	byStatus := map[string]scheduler.RunRecord{}
	for _, r := range runs {
		byStatus[r.Status] = r
		if r.FinishedAt == nil {
			t.Errorf("run %d (%s) has no finished_at", r.ID, r.Status)
		}
	}
	if _, ok := byStatus[scheduler.StatusSkipped]; !ok {
		t.Errorf("no skipped row: %+v", runs)
	}
	failed, ok := byStatus[scheduler.StatusFailed]
	if !ok {
		t.Fatalf("no failed row: %+v", runs)
	}
	if strings.Contains(failed.Error, "abc123") {
		t.Fatalf("secret leaked into job_runs.error: %q", failed.Error)
	}
}

func TestDailyRestartWithRealSettings(t *testing.T) {
	st, settings := openDB(t)
	// 00:30 Shanghai on the 14th is still the 13th in UTC: the local
	// date, not UTC, must decide.
	clock := &fakeClock{t: time.Date(2026, 12, 14, 0, 30, 0, 0, shanghai)}
	var calls atomic.Int32
	job := scheduler.Job{
		Name: "nightly", DailyAt: "00:10",
		Run: func(context.Context) error { calls.Add(1); return nil },
	}
	for i := 0; i < 2; i++ { // second iteration = restart
		s := scheduler.New(scheduler.Options{
			Pool: st.Pool(), Settings: settings, Location: shanghai,
			Now: clock.now, Logger: quietLogger(),
		})
		if err := s.Add(job); err != nil {
			t.Fatal(err)
		}
		s.RunDue(context.Background())
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 across restart", calls.Load())
	}
	if v, _ := settings.Get(context.Background(), "sched_last_nightly", ""); v != "2026-12-14" {
		t.Fatalf("sched_last_nightly = %q, want local date 2026-12-14", v)
	}
	var successes int
	err := st.Pool().QueryRow(context.Background(),
		"SELECT count(*) FROM job_runs WHERE job='nightly' AND status='success'").
		Scan(&successes)
	if err != nil || successes != 1 {
		t.Fatalf("success rows = %d, %v", successes, err)
	}
}

func TestFailureIntervalBackoffAndDisabledLogDedupe(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 14, 8, 0, 0, 0, shanghai)}
	var logBuf strings.Builder
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, b: &logBuf}, nil))
	s := scheduler.New(scheduler.Options{
		Settings: newMemSettings(), Location: shanghai,
		Now: clock.now, Logger: logger,
	})
	enabled := false
	fail := true
	var calls atomic.Int32
	err := s.Add(scheduler.Job{
		Name: "qb-like", Interval: time.Minute, RunImmediately: true,
		FailureInterval: 5 * time.Minute,
		Enabled:         func(context.Context) bool { return enabled },
		Run: func(context.Context) error {
			calls.Add(1)
			if fail {
				return errors.New("qb down")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Gated: due every minute, but the disabled line logs once.
	for i := 0; i < 3; i++ {
		s.RunDue(ctx)
		clock.advance(time.Minute)
	}
	if calls.Load() != 0 {
		t.Fatalf("calls = %d while gated", calls.Load())
	}
	logMu.Lock()
	logged := strings.Count(logBuf.String(), "disabled by gate")
	logMu.Unlock()
	if logged != 1 {
		t.Fatalf("disabled log lines = %d, want 1 (deduped)", logged)
	}
	// Gate opens, run fails: next re-arm is FailureInterval, not 1m.
	enabled = true
	s.RunDue(ctx)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d after gate opens", calls.Load())
	}
	clock.advance(time.Minute)
	s.RunDue(ctx)
	if calls.Load() != 1 {
		t.Fatal("failed job re-ran after 1m despite FailureInterval=5m")
	}
	clock.advance(4 * time.Minute)
	fail = false
	s.RunDue(ctx)
	if calls.Load() != 2 {
		t.Fatalf("calls = %d after failure interval", calls.Load())
	}
	// Success re-arms with the plain interval.
	clock.advance(time.Minute)
	s.RunDue(ctx)
	if calls.Load() != 3 {
		t.Fatalf("calls = %d after success interval", calls.Load())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func TestLastSuccessPersistedAndOldJobNamesPruned(t *testing.T) {
	st, settings := openDB(t)
	ctx := context.Background()
	clock := &fakeClock{t: time.Date(2026, 12, 15, 6, 30, 0, 0, shanghai)}
	s := scheduler.New(scheduler.Options{
		Pool: st.Pool(), Settings: settings, Location: shanghai,
		Now: clock.now, Logger: quietLogger(),
	})
	if err := s.Add(scheduler.Job{Name: "checkin", DailyAt: "06:30",
		Run: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(scheduler.Job{Name: "radar", Interval: 20 * time.Minute,
		Run: func(context.Context) error { return errors.New("boom") }}); err != nil {
		t.Fatal(err)
	}
	s.RunDue(ctx) // checkin succeeds; radar not due yet
	if err := s.Trigger(ctx, "radar"); err == nil {
		t.Fatal("radar trigger should fail")
	}
	v, _ := settings.Get(ctx, "sched_last_success_checkin", "")
	if v != "2026-12-15T06:30:00+08:00" {
		t.Fatalf("sched_last_success_checkin = %q", v)
	}
	if v, _ := settings.Get(ctx, "sched_last_success_radar", ""); v != "" {
		t.Fatalf("failed job recorded last success %q", v)
	}
	// Restart: Status recovers last success from settings.
	s2 := scheduler.New(scheduler.Options{
		Pool: st.Pool(), Settings: settings, Location: shanghai,
		Now: clock.now, Logger: quietLogger(),
	})
	_ = s2.Add(scheduler.Job{Name: "checkin", DailyAt: "06:30",
		Run: func(context.Context) error { return nil }})
	_ = s2.Add(scheduler.Job{Name: "radar", Interval: 20 * time.Minute,
		Run: func(context.Context) error { return nil }})
	status := s2.Status()
	if len(status) != 2 || status[0].LastSuccess.IsZero() ||
		status[0].LastSuccess.Format("2006-01-02 15:04") != "2026-12-15 06:30" ||
		status[0].LastStatus != scheduler.StatusSuccess ||
		status[1].LastStatus != scheduler.StatusFailed {
		t.Fatalf("status after restart = %+v", status)
	}
	// Legacy-named rows pruned; registered + running rows kept.
	for _, row := range [][2]string{
		{"daily_briefing", "success"}, {"pt_checkin", "success"},
		{"subs", "failed"}, {"checkin", "success"},
		{"old_running", "running"},
	} {
		if _, err := st.Pool().Exec(ctx,
			`INSERT INTO job_runs(job,status,started_at) VALUES($1,$2,now())`,
			row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	// s (not s2) has both registered jobs.
	n, err := s.PruneOldJobNames(ctx)
	if err != nil || n != 3 {
		t.Fatalf("PruneOldJobNames = %d, %v; want 3", n, err)
	}
	var left []string
	rows, err := st.Pool().Query(ctx,
		`SELECT DISTINCT job FROM job_runs ORDER BY job`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var j string
		if err := rows.Scan(&j); err != nil {
			t.Fatal(err)
		}
		left = append(left, j)
	}
	if strings.Join(left, ",") != "checkin,old_running,radar" {
		t.Fatalf("remaining jobs = %v", left)
	}
}

// P2-5 (2026-12-18 audit): a daily job that ignores its
// timeout context but eventually succeeds must mark the day
// done when it lands, not re-run on the retry tick.
func TestDailyLateSuccessAfterTimeoutMarksDay(t *testing.T) {
	settings := newMemSettings()
	clock := &fakeClock{t: time.Date(2026, 12, 18, 8, 0, 0, 0, shanghai)}
	s := newScheduler(clock, settings)
	release := make(chan struct{})
	var calls atomic.Int32
	err := s.Add(scheduler.Job{
		Name: "late", DailyAt: "07:00", Timeout: 30 * time.Millisecond,
		Run: func(context.Context) error {
			calls.Add(1)
			<-release // ignores ctx, succeeds late
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "late"); !errors.Is(err, scheduler.ErrTimeout) {
		t.Fatalf("Trigger = %v, want ErrTimeout", err)
	}
	close(release)
	// Late bookkeeping lands from the job goroutine.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if v, _ := settings.Get(context.Background(), "sched_last_late", ""); v == "2026-12-18" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("late success did not mark the day done")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Same-day due check must not re-run it.
	clock.advance(2 * time.Hour)
	s.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("daily job re-ran after late success: calls=%d", calls.Load())
	}
}

// Shutdown/deploy cancellation is routine: INFO log, never WARN
// (link-sync interrupted by a deploy used to surface as a
// WARNING 误报 in the global log every release).
func TestCancelledJobLogsInfoNotWarn(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 26, 0, 21, 0, 0, shanghai)}
	var logBuf strings.Builder
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, b: &logBuf}, nil))
	s := scheduler.New(scheduler.Options{
		Settings: newMemSettings(), Location: shanghai,
		Now: clock.now, Logger: logger,
	})
	if err := s.Add(scheduler.Job{
		Name: "link-sync", Interval: 15 * time.Minute,
		Run: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Trigger(ctx, "link-sync") }()
	time.Sleep(50 * time.Millisecond)
	cancel() // deploy shutdown
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Trigger = %v, want context.Canceled", err)
	}
	if st := s.Status(); len(st) != 1 || st[0].LastStatus != scheduler.StatusCancelled {
		t.Fatalf("status = %+v", st)
	}
	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if strings.Contains(logged, "level=WARN") {
		t.Fatalf("cancelled job logged WARN:\n%s", logged)
	}
	if !strings.Contains(logged, "level=INFO") ||
		!strings.Contains(logged, "job cancelled (shutdown)") {
		t.Fatalf("cancelled job missing INFO line:\n%s", logged)
	}
}
