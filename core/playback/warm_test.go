package playback

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

// mockWarmer is a DriveResolver that also warms paths, persisting
// the representative into a fake path cache like the real
// Guangya client does (siblings are the client's job, covered by
// drives/mediaserver tests).
type mockWarmer struct {
	mu       sync.Mutex
	calls    []string
	urlCalls int // direct-URL fetches: warming must never make one
	errs     map[string]error
	cache    *fakePathCache
	drive    string // cache namespace for persisted rows (default guangya)
	pickcode string // persisted on warmed rows (115)
}

func (m *mockWarmer) ResolveURL(_ context.Context, cloudPath, _ string, _ bool) (drives.DirectURL, error) {
	m.mu.Lock()
	m.urlCalls++
	m.mu.Unlock()
	return drives.DirectURL{URL: "https://cdn.example.com/" + cloudPath, TTL: time.Hour}, nil
}

func (m *mockWarmer) WarmPath(_ context.Context, cloudPath string) error {
	m.mu.Lock()
	m.calls = append(m.calls, cloudPath)
	err := m.errs[cloudPath]
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if m.cache != nil {
		_ = m.cache.PutPaths(context.Background(), []drives.CachedPath{{
			Drive: m.drive,
			Path:  cloudPath,
			Entry: drives.Entry{ID: "id-" + cloudPath, Name: cloudPath,
				Pickcode: m.pickcode},
			ExpiresAt: time.Now().Add(time.Hour),
		}})
	}
	return nil
}

func (m *mockWarmer) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestWarmGuangyaBatchDedupeSkipCachedIdempotent(t *testing.T) {
	cache := &fakePathCache{rows: map[string]drives.CachedPath{
		"guangya|media/电影/远程片/远程片.mkv": {
			Path:      "media/电影/远程片/远程片.mkv",
			Entry:     drives.Entry{ID: "f-movie", Name: "远程片.mkv"},
			ExpiresAt: time.Now().Add(time.Hour),
		},
	}}
	warmer := &mockWarmer{cache: cache}
	r := NewWithOptions(Options{
		Settings:  &fakeSettings{kv: map[string]string{}},
		Logger:    quiet(),
		Drives:    map[string]DriveResolver{DriveGuangya: warmer},
		PathCache: cache,
	})
	sources := []string{
		"/media/光鸭云盘/剧集/金关/Season 1/S01E01.mkv",
		"/media/光鸭云盘/剧集/金关/Season 1/S01E02.mkv", // same dir: sibling-covered
		"/media/光鸭云盘/剧集/金关/Season 1/S01E01.mkv", // duplicate
		"/CloudNAS/光鸭云盘/媒体/电影/远程片/远程片.mkv",      // already cached
		"/CloudNAS/115open/媒体/电影/A/A.mkv",       // not Guangya
		"https://cdn.example.com/x.mkv",         // http STRM
		"/srv/media/local.mkv",                  // local
	}
	stats := r.WarmGuangya(context.Background(), sources)
	want := WarmStats{Candidates: 3, Dirs: 2, Cached: 1, Resolved: 1}
	if stats != want {
		t.Fatalf("stats = %+v, want %+v", stats, want)
	}
	if warmer.callCount() != 1 ||
		warmer.calls[0] != "media/剧集/金关/Season 1/S01E01.mkv" {
		t.Fatalf("warm calls = %v", warmer.calls)
	}
	// Idempotent: a second run over the same sources resolves
	// nothing (both representatives now cached).
	stats = r.WarmGuangya(context.Background(), sources)
	want = WarmStats{Candidates: 3, Dirs: 2, Cached: 2}
	if stats != want {
		t.Fatalf("second run stats = %+v, want %+v", stats, want)
	}
	if warmer.callCount() != 1 {
		t.Fatalf("second run made %d extra resolves", warmer.callCount()-1)
	}
}

func TestWarmGuangyaFailureIsolation(t *testing.T) {
	notFound := &drives.Error{Kind: drives.KindNotFound, Provider: "guangya",
		Message: "光鸭中未找到"}
	warmer := &mockWarmer{errs: map[string]error{
		"media/电影/坏片/坏片.mkv": notFound,
	}}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{DriveGuangya: warmer},
	})
	stats := r.WarmGuangya(context.Background(), []string{
		"/media/光鸭云盘/电影/坏片/坏片.mkv",
		"/media/光鸭云盘/电影/好片/好片.mkv",
		"/media/光鸭云盘/剧集/金关/Season 1/S01E01.mkv",
	})
	want := WarmStats{Candidates: 3, Dirs: 3, Resolved: 2, Failed: 1}
	if stats != want {
		t.Fatalf("stats = %+v, want %+v (one bad path must not stop the batch)", stats, want)
	}
}

func TestWarmGuangyaAbortOnThrottleAndFailStreak(t *testing.T) {
	throttle := &drives.Error{Kind: drives.KindThrottle, Provider: "guangya",
		Message: "请求过于频繁"}
	warmer := &mockWarmer{errs: map[string]error{
		"media/a/a.mkv": throttle,
	}}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{DriveGuangya: warmer},
	})
	stats := r.WarmGuangya(context.Background(), []string{
		"/media/光鸭云盘/a/a.mkv",
		"/media/光鸭云盘/b/b.mkv",
		"/media/光鸭云盘/c/c.mkv",
	})
	if !stats.Aborted || stats.AbortKind != string(drives.KindThrottle) ||
		stats.Failed != 1 || stats.Resolved != 0 || stats.Deferred != 2 {
		t.Fatalf("throttle stats = %+v, want immediate abort", stats)
	}
	if warmer.callCount() != 1 {
		t.Fatalf("throttle must stop the run, calls=%v", warmer.calls)
	}

	// Five consecutive failures trip the breaker even when each
	// error is individually non-terminal.
	warmer2 := &mockWarmer{errs: map[string]error{}}
	var sources []string
	for i := 0; i < 8; i++ {
		p := fmt.Sprintf("media/d%d/f.mkv", i)
		warmer2.errs[p] = &drives.Error{Kind: drives.KindNotFound,
			Provider: "guangya", Message: "未找到"}
		sources = append(sources, "/media/光鸭云盘/"+p[len("media/"):])
	}
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{DriveGuangya: warmer2},
	})
	stats = r2.WarmGuangya(context.Background(), sources)
	if !stats.Aborted || stats.Failed != scanWarmFailStreak || stats.Deferred != 3 {
		t.Fatalf("fail-streak stats = %+v", stats)
	}
}

func TestWarmGuangyaCapAndSwitchAndNotConfigured(t *testing.T) {
	warmer := &mockWarmer{}
	settings := &fakeSettings{kv: map[string]string{}}
	r := NewWithOptions(Options{
		Settings: settings,
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{DriveGuangya: warmer},
	})
	if !r.ScanWarmEnabled(context.Background()) {
		t.Fatal("scan warm must default on")
	}
	var sources []string
	for i := 0; i < scanWarmMaxResolve+5; i++ {
		sources = append(sources,
			fmt.Sprintf("/media/光鸭云盘/电影/m%03d/f.mkv", i))
	}
	stats := r.WarmGuangya(context.Background(), sources)
	if stats.Resolved != scanWarmMaxResolve || stats.Deferred != 5 || stats.Aborted {
		t.Fatalf("cap stats = %+v", stats)
	}

	settings.set(KeyScanWarmGuangya, "0")
	if r.ScanWarmEnabled(context.Background()) {
		t.Fatal("scan_warm_guangya_cache=0 must disable")
	}
	before := warmer.callCount()
	if stats := r.WarmGuangya(context.Background(), sources); stats != (WarmStats{}) {
		t.Fatalf("disabled stats = %+v, want zero", stats)
	}
	if warmer.callCount() != before {
		t.Fatal("disabled warm must not resolve")
	}

	// No injected drive and no login state: silent abort, no
	// network attempt.
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
	})
	stats = r2.WarmGuangya(context.Background(),
		[]string{"/media/光鸭云盘/电影/A/A.mkv"})
	if !stats.Aborted || stats.AbortKind != string(drives.KindNotConfigured) ||
		stats.Deferred != 1 || stats.Failed != 0 {
		t.Fatalf("not-configured stats = %+v", stats)
	}
}
