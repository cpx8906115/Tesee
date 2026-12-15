package scheduler_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/scheduler"
)

// DailyAtFunc resolves the time dynamically (settings-backed):
// changing the returned time changes due-ness without restart.
func TestDailyAtFuncDynamic(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 15, 7, 0, 0, 0, shanghai)}
	settings := newMemSettings()
	s := newScheduler(clock, settings)
	at := "09:00"
	var calls atomic.Int32
	if err := s.Add(scheduler.Job{
		Name: "brief", DailyAt: "09:00",
		DailyAtFunc: func(context.Context) string { return at },
		Run:         func(context.Context) error { calls.Add(1); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	s.RunDue(context.Background())
	if calls.Load() != 0 {
		t.Fatalf("ran before dynamic time: %d", calls.Load())
	}
	// Operator moves it earlier in settings; cache TTL is 1m of
	// wall time, so use a fresh scheduler to prove resolution
	// (production picks it up within a minute).
	at = "06:30"
	s2 := newScheduler(clock, settings)
	if err := s2.Add(scheduler.Job{
		Name: "brief", DailyAt: "09:00",
		DailyAtFunc: func(context.Context) string { return at },
		Run:         func(context.Context) error { calls.Add(1); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	s2.RunDue(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("did not run at dynamic time: %d", calls.Load())
	}
	if v, _ := settings.Get(context.Background(), "sched_last_brief", ""); v != "2026-12-15" {
		t.Fatalf("marker = %q", v)
	}
}

// QuietSuccess: routine scheduled success leaves no job_runs row;
// failure and manual runs are recorded.
func TestQuietSuccessJobRuns(t *testing.T) {
	st, settings := openDB(t)
	clock := &fakeClock{t: time.Date(2026, 12, 15, 8, 0, 0, 0, shanghai)}
	s := scheduler.New(scheduler.Options{
		Pool: st.Pool(), Settings: settings, Location: shanghai,
		Now: clock.now, Logger: quietLogger(),
	})
	fail := false
	if err := s.Add(scheduler.Job{
		Name: "qb-archive", Interval: time.Minute, RunImmediately: true,
		QuietSuccess: true,
		Run: func(context.Context) error {
			if fail {
				return errors.New("qb down")
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s.RunDue(ctx) // scheduled success: quiet
	runs, err := s.RecentRuns(ctx, "qb-archive", 10)
	if err != nil || len(runs) != 0 {
		t.Fatalf("quiet success recorded: %v %+v", err, runs)
	}
	fail = true
	clock.advance(2 * time.Minute)
	s.RunDue(ctx) // scheduled failure: recorded
	runs, _ = s.RecentRuns(ctx, "qb-archive", 10)
	if len(runs) != 1 || runs[0].Status != scheduler.StatusFailed {
		t.Fatalf("failure not recorded: %+v", runs)
	}
	fail = false
	if err := s.Trigger(ctx, "qb-archive"); err != nil { // manual success: recorded
		t.Fatal(err)
	}
	runs, _ = s.RecentRuns(ctx, "qb-archive", 10)
	if len(runs) != 2 {
		t.Fatalf("manual success not recorded: %+v", runs)
	}
}
