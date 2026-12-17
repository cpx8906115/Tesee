package playback

// Scan-time 115 path-cache warming: independent default-on
// switch, small 50-directory cap, Resolve only (never a direct
// URL), pickcode-validated cache skips, and the tighter 115
// circuit breaker (throttle/auth/manual abort immediately, 3
// consecutive failures abort the run).

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

func TestWarm115DedupePickcodeSkipIdempotent(t *testing.T) {
	cache := &fakePathCache{rows: map[string]drives.CachedPath{
		"115|媒体/电影/已缓存/已缓存.mkv": {
			Drive: "115", Path: "媒体/电影/已缓存/已缓存.mkv",
			Entry:     drives.Entry{ID: "f-cached", Name: "已缓存.mkv", Pickcode: "pc-cached"},
			ExpiresAt: time.Now().Add(time.Hour),
		},
		// Cached row WITHOUT a pickcode cannot fetch a direct
		// URL: it must be re-resolved, not skipped.
		"115|媒体/电影/无码/无码.mkv": {
			Drive: "115", Path: "媒体/电影/无码/无码.mkv",
			Entry:     drives.Entry{ID: "f-nopc", Name: "无码.mkv"},
			ExpiresAt: time.Now().Add(time.Hour),
		},
	}}
	warmer := &mockWarmer{cache: cache, drive: Drive115, pickcode: "pc-new"}
	r := NewWithOptions(Options{
		Settings:  &fakeSettings{kv: map[string]string{}},
		Logger:    quiet(),
		Drives:    map[string]DriveResolver{Drive115: warmer},
		PathCache: cache,
	})
	sources := []string{
		"/CloudNAS/115open/媒体/剧集/金关/S01E01.mkv",
		"/CloudNAS/115open/媒体/剧集/金关/S01E02.mkv", // same dir: sibling-covered
		"/CloudNAS/115open/媒体/剧集/金关/S01E01.mkv", // duplicate
		"/CloudNAS/115open/媒体/电影/已缓存/已缓存.mkv",   // cached with pickcode
		"/CloudNAS/115open/媒体/电影/无码/无码.mkv",     // cached without pickcode
		"/media/光鸭云盘/电影/A/A.mkv",                // not 115
		"https://cdn.example.com/x.mkv",         // http STRM
		"/srv/media/local.mkv",                  // local
	}
	stats := r.Warm115(context.Background(), sources)
	want := WarmStats{Candidates: 4, Dirs: 3, Cached: 1, Resolved: 2}
	if stats != want {
		t.Fatalf("stats = %+v, want %+v", stats, want)
	}
	if warmer.urlCalls != 0 {
		t.Fatalf("warming fetched %d direct URLs, want 0", warmer.urlCalls)
	}
	// Idempotent: representatives now cached WITH pickcode.
	stats = r.Warm115(context.Background(), sources)
	want = WarmStats{Candidates: 4, Dirs: 3, Cached: 3}
	if stats != want {
		t.Fatalf("second run stats = %+v, want %+v", stats, want)
	}
	if warmer.callCount() != 2 {
		t.Fatalf("second run made %d extra resolves", warmer.callCount()-2)
	}
}

func TestWarm115CapSwitchIndependenceAndNotConfigured(t *testing.T) {
	warmer := &mockWarmer{drive: Drive115, pickcode: "pc"}
	settings := &fakeSettings{kv: map[string]string{}}
	r := NewWithOptions(Options{
		Settings: settings,
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{Drive115: warmer},
	})
	ctx := context.Background()
	if !r.ScanWarm115Enabled(ctx) || !r.ScanWarmAnyEnabled(ctx) {
		t.Fatal("115 scan warm must default on")
	}
	var sources []string
	for i := 0; i < scanWarm115MaxResolve+10; i++ {
		sources = append(sources,
			fmt.Sprintf("/CloudNAS/115open/媒体/电影/m%02d/f.mkv", i))
	}
	stats := r.Warm115(ctx, sources)
	if stats.Resolved != 50 || stats.Deferred != 10 || stats.Aborted {
		t.Fatalf("cap stats = %+v, want 50 resolved / 10 deferred", stats)
	}
	if warmer.urlCalls != 0 {
		t.Fatalf("warming fetched %d direct URLs, want 0", warmer.urlCalls)
	}

	// Independent switch: 115 off leaves Guangya on, and vice
	// versa.
	settings.set(KeyScanWarm115, "0")
	if r.ScanWarm115Enabled(ctx) || !r.ScanWarmEnabled(ctx) {
		t.Fatal("scan_warm_115_cache=0 must disable only 115")
	}
	before := warmer.callCount()
	if stats := r.Warm115(ctx, sources); stats != (WarmStats{}) {
		t.Fatalf("disabled stats = %+v, want zero", stats)
	}
	if warmer.callCount() != before {
		t.Fatal("disabled warm must not resolve")
	}
	settings.set(KeyScanWarm115, "1")
	settings.set(KeyScanWarmGuangya, "0")
	if stats := r.Warm115(ctx, sources[:1]); stats.Resolved != 1 {
		t.Fatalf("guangya off must not disable 115: %+v", stats)
	}
	if r.ScanWarmAnyEnabled(ctx) != true {
		t.Fatal("any-enabled must stay on while 115 is on")
	}
	settings.set(KeyScanWarm115, "0")
	if r.ScanWarmAnyEnabled(ctx) {
		t.Fatal("any-enabled must be off when both switches are off")
	}

	// No injected drive and no cookie: silent abort, no network.
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
	})
	stats = r2.Warm115(ctx, []string{"/CloudNAS/115open/媒体/A/A.mkv"})
	if !stats.Aborted || stats.AbortKind != string(drives.KindNotConfigured) ||
		stats.Deferred != 1 || stats.Failed != 0 {
		t.Fatalf("not-configured stats = %+v", stats)
	}
}

func TestWarm115CircuitBreaker(t *testing.T) {
	ctx := context.Background()
	// Throttle aborts immediately, however many dirs remain.
	throttle := &drives.Error{Kind: drives.KindThrottle, Provider: "115",
		Message: "请求过于频繁"}
	warmer := &mockWarmer{drive: Drive115, errs: map[string]error{
		"媒体/a/a.mkv": throttle,
	}}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{Drive115: warmer},
	})
	stats := r.Warm115(ctx, []string{
		"/CloudNAS/115open/媒体/a/a.mkv",
		"/CloudNAS/115open/媒体/b/b.mkv",
		"/CloudNAS/115open/媒体/c/c.mkv",
	})
	if !stats.Aborted || stats.AbortKind != string(drives.KindThrottle) ||
		stats.Failed != 1 || stats.Deferred != 2 || warmer.callCount() != 1 {
		t.Fatalf("throttle stats = %+v calls=%d, want immediate abort",
			stats, warmer.callCount())
	}

	// Three consecutive failures (the tighter 115 streak) trip
	// the breaker even when each error is individually
	// non-terminal — including pickcode-invalid resolves.
	warmer2 := &mockWarmer{drive: Drive115, errs: map[string]error{}}
	var sources []string
	for i := 0; i < 6; i++ {
		p := fmt.Sprintf("媒体/d%d/f.mkv", i)
		warmer2.errs[p] = &drives.Error{Kind: drives.KindInvalid,
			Provider: "115", Message: "115 预热解析缺少 pickcode"}
		sources = append(sources, "/CloudNAS/115open/"+p)
	}
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{Drive115: warmer2},
	})
	stats = r2.Warm115(ctx, sources)
	if !stats.Aborted || stats.Failed != scanWarm115FailStreak || stats.Deferred != 3 {
		t.Fatalf("fail-streak stats = %+v, want abort after %d",
			stats, scanWarm115FailStreak)
	}
	if warmer2.urlCalls != 0 {
		t.Fatalf("warming fetched %d direct URLs, want 0", warmer2.urlCalls)
	}
}

// The real adapter warms via Resolve at batch priority only: a
// pickcode-bearing file warms with listing requests alone, a
// pickcode-less file fails validation, and no direct-URL
// endpoint is ever touched.
func TestP115AdapterWarmPathResolveOnlyPickcode(t *testing.T) {
	var listCalls, otherCalls atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/files" {
			otherCalls.Add(1) // downurl / download endpoints land here
			_, _ = io.WriteString(w, `{"state":false}`)
			return
		}
		listCalls.Add(1)
		switch r.URL.Query().Get("cid") {
		case "0":
			_, _ = io.WriteString(w, `{"state":true,"count":1,"data":[
				{"cid":"d1","n":"电影","fc":0}]}`)
		case "d1":
			_, _ = io.WriteString(w, `{"state":true,"count":2,"data":[
				{"fid":"f1","n":"a.mkv","fc":1,"s":10,"pc":"pick-a"},
				{"fid":"f2","n":"b.mkv","fc":1,"s":20}]}`)
		default:
			_, _ = io.WriteString(w, `{"state":true,"count":0,"data":[]}`)
		}
	}))
	defer mock.Close()
	adapter := p115Adapter{client: drives.NewP115(drives.P115Config{
		Config: drives.Config{BaseURL: mock.URL, MinInterval: -1,
			PlaybackInterval: -1, RetryBackoffs: []time.Duration{}},
		Cookie: "UID=1_x",
	})}
	ctx := context.Background()
	if err := adapter.WarmPath(ctx, "电影/a.mkv"); err != nil {
		t.Fatalf("warm pickcode file: %v", err)
	}
	if err := adapter.WarmPath(ctx, "电影/b.mkv"); drives.KindOf(err) != drives.KindInvalid {
		t.Fatalf("warm pickcode-less file err = %v, want invalid", err)
	}
	if listCalls.Load() == 0 {
		t.Fatal("warming made no listing requests")
	}
	if otherCalls.Load() != 0 {
		t.Fatalf("warming touched %d non-listing endpoints (direct URL?)", otherCalls.Load())
	}
}
