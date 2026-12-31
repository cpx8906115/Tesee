package archive

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeQBStates struct {
	mu sync.Mutex
	m  map[string]QBState
}

func newFakeQBStates() *fakeQBStates { return &fakeQBStates{m: map[string]QBState{}} }

func (s *fakeQBStates) GetQBState(_ context.Context, hash string) (QBState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.m[hash]
	return st, ok, nil
}

func (s *fakeQBStates) PutQBState(_ context.Context, st QBState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[st.Hash] = st
	return nil
}

func enabled() func(context.Context) bool {
	return func(context.Context) bool { return true }
}

func pollSource(obs []FileObs, archive func(FileObs) Result) WatchSource {
	return WatchSource{
		Name: "test",
		List: func(context.Context) ([]FileObs, error) { return obs, nil },
		Archive: func(_ context.Context, o FileObs) (Result, error) {
			return archive(o), nil
		},
	}
}

func TestPollMonitorGateAndStability(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	obs := []FileObs{{Path: "/watch/ep.mkv", Size: 100, Mtime: now}}
	calls := 0
	mon := &PollMonitor{
		Sources: []WatchSource{pollSource(obs, func(FileObs) Result {
			calls++
			return Result{Status: StatusSuccess, TargetPath: "/cloud/ep.mkv"}
		})},
		States: NewMemoryStateStore(),
	}
	mon.Now = func() time.Time { return now }

	// Gate closed: nothing listed/archived/recorded.
	mon.Enabled = func(context.Context) bool { return false }
	if _, err := mon.Run(ctx); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled run err = %v", err)
	}
	if calls != 0 {
		t.Fatal("archived while gate closed")
	}

	// First pass registers stability only; second archives; third
	// is idempotent (processed).
	mon.Enabled = enabled()
	sum, err := mon.Run(ctx)
	if err != nil || sum.Candidates != 0 || calls != 0 {
		t.Fatalf("first pass sum=%+v err=%v calls=%d", sum, err, calls)
	}
	sum, err = mon.Run(ctx)
	if err != nil || sum.Archived != 1 || calls != 1 {
		t.Fatalf("second pass sum=%+v err=%v calls=%d", sum, err, calls)
	}
	sum, err = mon.Run(ctx)
	if err != nil || sum.Archived != 0 || calls != 1 {
		t.Fatalf("third pass (idempotent) sum=%+v err=%v calls=%d", sum, err, calls)
	}
}

func TestPollMonitorFailureThrottleAndCap(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	obs := []FileObs{{Path: "/watch/bad.mkv", Size: 1, Mtime: now}}
	calls := 0
	mon := &PollMonitor{
		Sources: []WatchSource{pollSource(obs, func(FileObs) Result {
			calls++
			return Result{Status: StatusFailed, Error: "云端暂时失败"}
		})},
		States: NewMemoryStateStore(),
	}
	mon.Enabled = enabled()
	mon.RetryMax = 2
	mon.Now = func() time.Time { return now }

	_, _ = mon.Run(ctx) // stability registration
	sum, _ := mon.Run(ctx)
	if sum.Failed != 1 || calls != 1 {
		t.Fatalf("fail pass sum=%+v calls=%d", sum, calls)
	}
	// Inside the 1h throttle: not retried.
	sum, _ = mon.Run(ctx)
	if sum.Throttled != 1 || calls != 1 {
		t.Fatalf("throttled pass sum=%+v calls=%d", sum, calls)
	}
	// After the window: second (final) attempt, then cap stops it
	// even after another window.
	now = now.Add(2 * time.Hour)
	sum, _ = mon.Run(ctx)
	if sum.Failed != 1 || calls != 2 {
		t.Fatalf("retry pass sum=%+v calls=%d", sum, calls)
	}
	now = now.Add(2 * time.Hour)
	sum, _ = mon.Run(ctx)
	if calls != 2 || sum.Failed != 0 {
		t.Fatalf("capped pass sum=%+v calls=%d", sum, calls)
	}
	// File changes (size): state resets, stability gate applies again.
	obs[0].Size = 2
	mon.Sources = []WatchSource{pollSource(obs, func(FileObs) Result {
		calls++
		return Result{Status: StatusSuccess}
	})}
	_, _ = mon.Run(ctx)
	sum, _ = mon.Run(ctx)
	if sum.Archived != 1 || calls != 3 {
		t.Fatalf("changed-file pass sum=%+v calls=%d", sum, calls)
	}
}

func TestPollMonitorMutexAndSourceIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	entered := make(chan struct{})
	unblock := make(chan struct{})
	var once sync.Once
	mon := &PollMonitor{
		Sources: []WatchSource{
			{Name: "broken",
				List:    func(context.Context) ([]FileObs, error) { return nil, errors.New("list down") },
				Archive: func(context.Context, FileObs) (Result, error) { return Result{}, nil }},
			pollSource([]FileObs{{Path: "/w/a.mkv", Size: 1, Mtime: now}},
				func(FileObs) Result {
					once.Do(func() { close(entered); <-unblock })
					return Result{Status: StatusSuccess}
				}),
		},
		States: NewMemoryStateStore(),
	}
	mon.Enabled = enabled()
	mon.Now = func() time.Time { return now }
	// Pre-register stability so the blocking run reaches Archive.
	_, _ = mon.Run(ctx)

	done := make(chan error, 1)
	go func() {
		_, err := mon.Run(ctx)
		done <- err
	}()
	<-entered
	if _, err := mon.Run(ctx); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("concurrent run err = %v, want ErrAlreadyRunning", err)
	}
	close(unblock)
	// Broken source error is reported but did not stop the other.
	if err := <-done; err == nil {
		t.Fatal("expected broken-source error")
	}
}

func qbTorrent(hash string) Torrent {
	return Torrent{Hash: hash, Name: "Show", Progress: 1, State: "uploading",
		Category: TeseeCategory, ContentPath: "/dl/Show", Size: 100}
}

func TestQBMonitorIdempotentAndGate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	states := newFakeQBStates()
	calls := 0
	mon := &QBMonitor{
		List: func(context.Context) ([]Torrent, error) {
			return []Torrent{qbTorrent("h1"),
				{Hash: "h2", Name: "WIP", Progress: 0.5, State: "downloading"}}, nil
		},
		States: states,
		ArchiveFile: func(context.Context, Torrent, string) (Result, error) {
			calls++
			return Result{Status: StatusSuccess}, nil
		},
		CollectFiles: func(string) []string { return []string{"/dl/Show/ep.mkv"} },
	}
	mon.Now = func() time.Time { return now }

	mon.Enabled = func(context.Context) bool { return false }
	if _, err := mon.Run(ctx); !errors.Is(err, ErrDisabled) || calls != 0 {
		t.Fatalf("disabled err=%v calls=%d", err, calls)
	}
	mon.Enabled = enabled()
	sum, err := mon.Run(ctx)
	if err != nil || sum.Archived != 1 || calls != 1 {
		t.Fatalf("run sum=%+v err=%v calls=%d", sum, err, calls)
	}
	if st := states.m["h1"]; st.Status != "archived" || st.Attempts != 0 {
		t.Fatalf("state = %+v", st)
	}
	// Idempotent: archived hash never re-archives.
	sum, err = mon.Run(ctx)
	if err != nil || sum.Skipped != 1 || calls != 1 {
		t.Fatalf("rerun sum=%+v err=%v calls=%d", sum, err, calls)
	}
	// Dismissed (operator-closed terminal failure) never retries.
	states.m["h1"] = QBState{Hash: "h1", Name: "Show", Status: "dismissed", Attempts: 5}
	sum, err = mon.Run(ctx)
	if err != nil || sum.Skipped != 1 || calls != 1 {
		t.Fatalf("dismissed rerun sum=%+v err=%v calls=%d", sum, err, calls)
	}
	if st := states.m["h1"]; st.Status != "dismissed" {
		t.Fatalf("dismissed state overwritten: %+v", st)
	}
}

func TestQBMonitorFailureThrottleCapPartial(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	states := newFakeQBStates()
	results := map[string]Status{
		"/dl/Show/a.mkv": StatusSuccess,
		"/dl/Show/b.mkv": StatusFailed,
	}
	calls := 0
	mon := &QBMonitor{
		List:   func(context.Context) ([]Torrent, error) { return []Torrent{qbTorrent("h1")}, nil },
		States: states,
		ArchiveFile: func(_ context.Context, _ Torrent, f string) (Result, error) {
			calls++
			return Result{Status: results[f], Error: "boom"}, nil
		},
		CollectFiles: func(string) []string {
			return []string{"/dl/Show/a.mkv", "/dl/Show/b.mkv"}
		},
	}
	mon.Enabled = enabled()
	mon.RetryMax = 2
	mon.Now = func() time.Time { return now }

	sum, _ := mon.Run(ctx)
	if sum.Partial != 1 || states.m["h1"].Attempts != 1 {
		t.Fatalf("partial sum=%+v state=%+v", sum, states.m["h1"])
	}
	// Throttled for 1h.
	sum, _ = mon.Run(ctx)
	if sum.Throttled != 1 || calls != 2 {
		t.Fatalf("throttled sum=%+v calls=%d", sum, calls)
	}
	now = now.Add(2 * time.Hour)
	sum, _ = mon.Run(ctx)
	if sum.Partial != 1 || states.m["h1"].Attempts != 2 {
		t.Fatalf("retry sum=%+v state=%+v", sum, states.m["h1"])
	}
	// Cap reached: no more attempts even after the window.
	now = now.Add(2 * time.Hour)
	sum, _ = mon.Run(ctx)
	if sum.Throttled != 1 || calls != 4 {
		t.Fatalf("capped sum=%+v calls=%d", sum, calls)
	}
}

func TestQBMonitorThrottledFilePersistsState(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	states := newFakeQBStates()
	prevAttempt := now.Add(-2 * time.Hour)
	states.m["h1"] = QBState{Hash: "h1", Status: "failed", Attempts: 1,
		LastAttempt: &prevAttempt, UpdatedAt: prevAttempt}
	mon := &QBMonitor{
		List:   func(context.Context) ([]Torrent, error) { return []Torrent{qbTorrent("h1")}, nil },
		States: states,
		ArchiveFile: func(context.Context, Torrent, string) (Result, error) {
			return Result{Status: StatusThrottled, Error: "上云失败待重试"}, nil
		},
		CollectFiles: func(string) []string { return []string{"/dl/Show/a.mkv"} },
	}
	mon.Enabled = enabled()
	mon.Now = func() time.Time { return now }
	sum, err := mon.Run(ctx)
	if err != nil || sum.Throttled != 1 {
		t.Fatalf("sum=%+v err=%v", sum, err)
	}
	// Throttled state is persisted (visible + restart-safe)
	// without consuming a retry attempt.
	if st := states.m["h1"]; st.Attempts != 1 || st.Status != "failed" ||
		!st.LastAttempt.Equal(now) {
		t.Fatalf("throttled state not persisted: %+v", st)
	}
}

// A1 regression (2026-12-26): max_files_per_run never engaged
// because the per-source counter was never incremented — one
// poll archived every candidate. The cap must bound archived +
// failed attempts per source per run and defer the rest.
func TestPollMonitorMaxPerRunCap(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	mkObs := func(prefix string, n int) []FileObs {
		obs := make([]FileObs, 0, n)
		for i := 0; i < n; i++ {
			obs = append(obs, FileObs{
				Path:  "/watch/" + prefix + string(rune('a'+i)) + ".mkv",
				Size:  100,
				Mtime: now,
			})
		}
		return obs
	}
	calls := 0
	src := pollSource(mkObs("ep", 5), func(FileObs) Result {
		calls++
		return Result{Status: StatusSuccess}
	})
	src.SkipStability = true
	mon := &PollMonitor{Sources: []WatchSource{src}, States: NewMemoryStateStore()}
	mon.Enabled = enabled()
	mon.MaxPerRun = 2
	mon.Now = func() time.Time { return now }

	sum, err := mon.Run(ctx)
	if err != nil || sum.Archived != 2 || sum.Skipped != 3 || calls != 2 {
		t.Fatalf("capped run sum=%+v err=%v calls=%d, want archived=2 skipped=3 calls=2", sum, err, calls)
	}
	// Deferred files archive on later runs, still capped.
	sum, err = mon.Run(ctx)
	if err != nil || sum.Archived != 2 || calls != 4 {
		t.Fatalf("second run sum=%+v err=%v calls=%d, want archived=2 calls=4", sum, err, calls)
	}
	sum, err = mon.Run(ctx)
	if err != nil || sum.Archived != 1 || calls != 5 {
		t.Fatalf("third run sum=%+v err=%v calls=%d, want archived=1 calls=5", sum, err, calls)
	}

	// Failed attempts consume the cap too (real cloud work).
	failCalls := 0
	failSrc := pollSource(mkObs("bad", 4), func(FileObs) Result {
		failCalls++
		return Result{Status: StatusFailed, Error: "失败"}
	})
	failSrc.SkipStability = true
	mon2 := &PollMonitor{Sources: []WatchSource{failSrc}, States: NewMemoryStateStore()}
	mon2.Enabled = enabled()
	mon2.MaxPerRun = 3
	mon2.Now = func() time.Time { return now }
	sum, _ = mon2.Run(ctx)
	if sum.Failed != 3 || failCalls != 3 {
		t.Fatalf("failed-cap run sum=%+v calls=%d, want failed=3 calls=3", sum, failCalls)
	}

	// Per-source override still wins over the monitor cap.
	overCalls := 0
	overSrc := pollSource(mkObs("ov", 5), func(FileObs) Result {
		overCalls++
		return Result{Status: StatusSuccess}
	})
	overSrc.SkipStability = true
	overSrc.MaxPerRun = 4
	mon3 := &PollMonitor{Sources: []WatchSource{overSrc}, States: NewMemoryStateStore()}
	mon3.Enabled = enabled()
	mon3.MaxPerRun = 2
	mon3.Now = func() time.Time { return now }
	sum, _ = mon3.Run(ctx)
	if sum.Archived != 4 || overCalls != 4 {
		t.Fatalf("override run sum=%+v calls=%d, want archived=4 calls=4", sum, overCalls)
	}
}

// Unmatched is deterministic for an unchanged file: record once,
// never retry, and never fail the whole poll job (2026-12-28:
// S01E30.2160p...mkv with no title re-failed archive-poll hourly).
func TestPollMonitorUnmatchedTerminal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 1, 40, 0, 0, time.UTC)
	obs := []FileObs{{Path: "/watch/S01E30.2160p.mkv", Size: 1, Mtime: now}}
	calls := 0
	src := pollSource(obs, func(FileObs) Result {
		calls++
		return Result{Status: StatusUnmatched, Error: "文件名无法解析出标题，未匹配"}
	})
	src.SkipStability = true
	mon := &PollMonitor{Sources: []WatchSource{src}, States: NewMemoryStateStore()}
	mon.Enabled = enabled()
	mon.Now = func() time.Time { return now }
	sum, err := mon.Run(ctx)
	if err != nil || sum.Failed != 0 || sum.Skipped != 1 || calls != 1 {
		t.Fatalf("unmatched pass sum=%+v err=%v calls=%d", sum, err, calls)
	}
	now = now.Add(24 * time.Hour)
	sum, err = mon.Run(ctx)
	if err != nil || calls != 1 {
		t.Fatalf("unmatched must not retry sum=%+v err=%v calls=%d", sum, err, calls)
	}
}
