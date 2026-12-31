package scheduler_test

// D2 lane caps: slow jobs cannot exceed SlowLaneCap concurrent
// executions, and a fast job still runs while the slow lane is
// saturated. C5: Status exposes stage + started_at.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/scheduler"
)

func TestLaneCapsAndFastNotBlocked(t *testing.T) {
	s := scheduler.New(scheduler.Options{})
	release := make(chan struct{})
	var slowCur, slowMax atomic.Int32
	for i := 0; i < scheduler.SlowLaneCap+2; i++ {
		name := fmt.Sprintf("slow-%d", i)
		if err := s.Add(scheduler.Job{
			Name: name, Interval: time.Hour, Lane: scheduler.LaneSlow,
			Run: func(ctx context.Context) error {
				c := slowCur.Add(1)
				for {
					m := slowMax.Load()
					if c <= m || slowMax.CompareAndSwap(m, c) {
						break
					}
				}
				<-release
				slowCur.Add(-1)
				return nil
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	fastRan := make(chan struct{}, 1)
	if err := s.Add(scheduler.Job{
		Name: "fast-1", Interval: time.Hour, Lane: scheduler.LaneFast,
		Run: func(ctx context.Context) error {
			fastRan <- struct{}{}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < scheduler.SlowLaneCap+2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = s.Trigger(context.Background(), fmt.Sprintf("slow-%d", i))
		}(i)
	}
	// Wait until the slow lane is saturated.
	deadline := time.Now().Add(3 * time.Second)
	for slowCur.Load() < int32(scheduler.SlowLaneCap) {
		if time.Now().After(deadline) {
			t.Fatalf("slow lane never saturated, cur=%d", slowCur.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Fast job must not be blocked by the saturated slow lane.
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "fast-1") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("fast trigger: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fast job blocked behind slow lane")
	}
	// Queued slow jobs report 排队等待； running ones 运行中.
	stages := map[string]int{}
	for _, js := range s.Status() {
		if js.Running {
			stages[js.Stage]++
			if js.StartedAt.IsZero() {
				t.Fatalf("running job %s has zero StartedAt", js.Name)
			}
			if js.Lane == "" {
				t.Fatalf("running job %s has empty Lane", js.Name)
			}
		}
	}
	if stages["排队等待"] != 2 || stages["运行中"] != scheduler.SlowLaneCap {
		t.Fatalf("stages = %v, want 2 queued + %d running", stages, scheduler.SlowLaneCap)
	}
	close(release)
	wg.Wait()
	if got := slowMax.Load(); got != int32(scheduler.SlowLaneCap) {
		t.Fatalf("slow concurrency max = %d, want cap %d", got, scheduler.SlowLaneCap)
	}
}

func TestLaneOfAuto(t *testing.T) {
	if got := scheduler.LaneOf(scheduler.Job{Timeout: time.Hour}); got != scheduler.LaneSlow {
		t.Fatalf("long timeout lane = %s", got)
	}
	if got := scheduler.LaneOf(scheduler.Job{Timeout: time.Minute}); got != scheduler.LaneFast {
		t.Fatalf("short timeout lane = %s", got)
	}
	if got := scheduler.LaneOf(scheduler.Job{
		Timeout: 2 * time.Hour, Lane: scheduler.LaneFast}); got != scheduler.LaneFast {
		t.Fatalf("explicit fast lane = %s", got)
	}
}

// E2: lane wait is visible live while queued and retained
// after the job starts (not reset to zero).
func TestLaneWaitVisible(t *testing.T) {
	s := scheduler.New(scheduler.Options{})
	release := make(chan struct{})
	block := func(ctx context.Context) error { <-release; return nil }
	for i := 0; i < scheduler.SlowLaneCap+1; i++ {
		if err := s.Add(scheduler.Job{
			Name: fmt.Sprintf("wait-%d", i), Interval: time.Hour,
			Lane: scheduler.LaneSlow, Run: block,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < scheduler.SlowLaneCap+1; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = s.Trigger(context.Background(), fmt.Sprintf("wait-%d", i))
		}(i)
	}
	// One job must be queued with a growing wait.
	deadline := time.Now().Add(3 * time.Second)
	var queued scheduler.JobStatus
	for {
		found := false
		for _, js := range s.Status() {
			if js.Stage == "排队等待" {
				queued, found = js, true
			}
		}
		if found && queued.Wait > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no queued job with wait>0: %+v", s.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if queued.QueuedAt.IsZero() {
		t.Fatal("queued job must expose QueuedAt")
	}
	close(release)
	wg.Wait()
	// After completion the last wait is retained in Status.
	retained := false
	for _, js := range s.Status() {
		if js.Name == queued.Name && js.Wait > 0 {
			retained = true
		}
	}
	if !retained {
		t.Fatalf("last wait not retained for %s: %+v", queued.Name, s.Status())
	}
}
