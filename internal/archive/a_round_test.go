package archive

// A-round regression tests: A3 transient unmatched throttle,
// A4 real first-seen, A7 MarkOpen error surfacing.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A3: transient unmatched is throttle-retried until the cap;
// deterministic unmatched is terminal at once.
func TestPollTransientUnmatchedThrottle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	obs := []FileObs{{Path: "/watch/ep.mkv", Size: 100, Mtime: now}}
	calls := 0
	states := NewMemoryStateStore()
	mon := &PollMonitor{
		Sources: []WatchSource{pollSource(obs, func(FileObs) Result {
			calls++
			return Result{Status: StatusUnmatched, Error: "TMDB 搜索失败（待重试）",
				Plan: Plan{Status: StatusUnmatched, Transient: true}}
		})},
		States: states,
	}
	mon.Enabled = enabled()
	mon.RetryMax = 2
	mon.Now = func() time.Time { return now }

	_, _ = mon.Run(ctx) // stability registration
	if _, err := mon.Run(ctx); err != nil || calls != 1 {
		t.Fatalf("first transient pass calls=%d err=%v", calls, err)
	}
	st, _, _ := states.GetState(ctx, obs[0].Path)
	if st.Processed || st.FailCount != 1 {
		t.Fatalf("after 1 transient: %+v, want not processed, fail=1", st)
	}
	// Inside throttle: no retry.
	if _, err := mon.Run(ctx); err != nil || calls != 1 {
		t.Fatalf("throttled pass calls=%d err=%v", calls, err)
	}
	// Past throttle: retry; cap reached -> processed.
	now = now.Add(2 * time.Hour)
	if _, err := mon.Run(ctx); err != nil || calls != 2 {
		t.Fatalf("retry pass calls=%d err=%v", calls, err)
	}
	st, _, _ = states.GetState(ctx, obs[0].Path)
	if !st.Processed || st.FailCount != 2 {
		t.Fatalf("after cap: %+v, want processed, fail=2", st)
	}

	// Deterministic unmatched: terminal immediately.
	calls = 0
	states2 := NewMemoryStateStore()
	mon2 := &PollMonitor{
		Sources: []WatchSource{pollSource(obs, func(FileObs) Result {
			calls++
			return Result{Status: StatusUnmatched, Error: "TMDB 无搜索结果",
				Plan: Plan{Status: StatusUnmatched}}
		})},
		States: states2,
	}
	mon2.Enabled = enabled()
	mon2.Now = func() time.Time { return now }
	_, _ = mon2.Run(ctx)
	_, _ = mon2.Run(ctx)
	st, _, _ = states2.GetState(ctx, obs[0].Path)
	if !st.Processed || calls != 1 {
		t.Fatalf("deterministic: %+v calls=%d, want processed after 1", st, calls)
	}
	now = now.Add(48 * time.Hour)
	_, _ = mon2.Run(ctx)
	if calls != 1 {
		t.Fatalf("deterministic retried: calls=%d", calls)
	}
}

// A4: first-seen is observation time, never mtime; legacy
// first_seen==mtime rows restamp.
func TestFirstSeenIsObservationTime(t *testing.T) {
	mtime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	obs := FileObs{Path: "/watch/old.mkv", Size: 100, Mtime: mtime}
	next, _ := DecideStabilityAt(nil, obs, now)
	if !next.FirstSeenAt.Equal(now) {
		t.Fatalf("first sight FirstSeenAt=%v, want %v (not mtime)", next.FirstSeenAt, now)
	}
	legacy := &FileState{Path: obs.Path, Size: 100, Mtime: mtime,
		StableCount: 2, Processed: true, FirstSeenAt: mtime}
	next, _ = DecideStabilityAt(legacy, obs, now)
	if !next.FirstSeenAt.Equal(now) {
		t.Fatalf("legacy restamp FirstSeenAt=%v, want %v", next.FirstSeenAt, now)
	}
	real := &FileState{Path: obs.Path, Size: 100, Mtime: mtime,
		StableCount: 2, FirstSeenAt: now.Add(-time.Hour)}
	next, _ = DecideStabilityAt(real, obs, now)
	if !next.FirstSeenAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("real first-seen moved: %v", next.FirstSeenAt)
	}
}

type failingSink struct{ err error }

func (s failingSink) BeginIntent(context.Context, Orphan) error { return s.err }
func (s failingSink) MarkOpen(context.Context, Orphan) error    { return s.err }
func (s failingSink) CloseIntent(context.Context, string, string, string) error {
	return s.err
}

// A7: MarkOpen/CloseIntent failures surface in the result.
func TestMarkOpenOrReportSurfacesError(t *testing.T) {
	ctx := context.Background()
	sink := failingSink{err: errors.New("db down")}
	res := Result{Status: StatusFailed, Error: "move failed"}
	MarkOpenOrReport(ctx, sink, Orphan{Kind: OrphanMoveUncertain}, &res)
	if !strings.Contains(res.Error, "MarkOpen 写入失败") ||
		!strings.Contains(res.Error, "db down") {
		t.Fatalf("res.Error=%q, want MarkOpen failure surfaced", res.Error)
	}
	ok := Result{Status: StatusSuccess}
	CloseIntentOrReport(ctx, sink, "a", "b", "c", &ok)
	if !strings.Contains(ok.Detail, "CloseIntent 写入失败") {
		t.Fatalf("ok.Detail=%q, want CloseIntent failure surfaced", ok.Detail)
	}
}
