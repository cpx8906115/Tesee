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
			return Result{Status: StatusUnmatched, Error: "未匹配到 TMDB"}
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
