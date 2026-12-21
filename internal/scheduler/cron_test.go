package scheduler_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/scheduler"
)

func TestCronJobFiresAndRearms(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 20, 13, 57, 0, 0, shanghai)}
	s := newScheduler(clock, newMemSettings())
	var runs atomic.Int32
	if err := s.Add(scheduler.Job{Name: "rules", Cron: "30 2 * * *",
		Run: func(context.Context) error { runs.Add(1); return nil }}); err != nil {
		t.Fatal(err)
	}
	s.RunDue(context.Background())
	if runs.Load() != 0 {
		t.Fatal("cron job fired before its time")
	}
	st := s.Status()
	if len(st) != 1 || st[0].Cron != "30 2 * * *" ||
		!st[0].NextRun.Equal(time.Date(2026, 12, 21, 2, 30, 0, 0, shanghai)) {
		t.Fatalf("status = %+v", st)
	}
	clock.advance(13 * time.Hour) // 2026-12-21 02:57
	s.RunDue(context.Background())
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
	st = s.Status()
	if !st[0].NextRun.Equal(time.Date(2026, 12, 22, 2, 30, 0, 0, shanghai)) {
		t.Fatalf("next after run = %v", st[0].NextRun)
	}
	// Bad cron rejected at Add.
	if err := s.Add(scheduler.Job{Name: "bad", Cron: "99 * * * *",
		Run: func(context.Context) error { return nil }}); err == nil {
		t.Fatal("bad cron Add should fail")
	}
}
