package playback

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

type fakeSettings struct {
	mu sync.Mutex
	kv map[string]string
}

func (f *fakeSettings) Get(_ context.Context, key, def string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.kv[key]; ok {
		return v, nil
	}
	return def, nil
}

func (f *fakeSettings) set(key, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kv == nil {
		f.kv = map[string]string{}
	}
	f.kv[key] = value
}

type mockDrive struct {
	mu    sync.Mutex
	calls []string // "cloudPath|ua"
	ttl   time.Duration
	err   error
	delay time.Duration
	url   string
}

func (m *mockDrive) ResolveURL(ctx context.Context, cloudPath, ua string, _ bool) (drives.DirectURL, error) {
	m.mu.Lock()
	m.calls = append(m.calls, cloudPath+"|"+ua)
	err, delay, ttl, rawURL := m.err, m.delay, m.ttl, m.url
	m.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return drives.DirectURL{}, ctx.Err()
		}
	}
	if err != nil {
		return drives.DirectURL{}, err
	}
	if rawURL == "" {
		rawURL = "https://cdn.example.com/" + cloudPath + "?sig=1"
	}
	return drives.DirectURL{URL: rawURL, TTL: ttl}, nil
}

func (m *mockDrive) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestDefaultMappings(t *testing.T) {
	cases := []struct {
		source, drive, cloud string
		ok                   bool
	}{
		{"/CloudNAS/115open/媒体/电影/A/A.mkv", Drive115, "媒体/电影/A/A.mkv", true},
		{"/media/115open/sylink/B.mkv", Drive115, "sylink/B.mkv", true},
		{"/CloudNAS/光鸭云盘/来自：分享/C.mkv", DriveGuangya, "来自：分享/C.mkv", true},
		{"/CloudNAS/光鸭云盘/媒体/剧集/D.mkv", DriveGuangya, "media/剧集/D.mkv", true},
		{"/media/光鸭云盘/剧集/E.mkv", DriveGuangya, "media/剧集/E.mkv", true},
		{"/srv/media/local.mkv", "", "", false},
		{"/CloudNAS/115open/", "", "", false}, // no file remainder
		{"", "", "", false},
	}
	for _, c := range cases {
		m, ok := MapSource(c.source, DefaultMappings())
		if ok != c.ok || (ok && (m.Drive != c.drive || m.CloudPath != c.cloud)) {
			t.Errorf("MapSource(%q) = %+v,%v want %s/%s,%v", c.source, m, ok, c.drive, c.cloud, c.ok)
		}
	}
}

func TestResolveRedirectProxyAndHTTP(t *testing.T) {
	p115 := &mockDrive{ttl: time.Hour}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115},
	})
	ctx := context.Background()

	d := r.Resolve(ctx, "https://cdn.example.com/x.mkv", "UA1")
	if d.Action != ActionRedirect || d.Drive != DriveHTTP || p115.callCount() != 0 {
		t.Fatalf("http source: %+v calls=%d", d, p115.callCount())
	}
	d = r.Resolve(ctx, "/srv/local.mkv", "UA1")
	if d.Action != ActionProxy {
		t.Fatalf("local source: %+v", d)
	}
	d = r.Resolve(ctx, "/CloudNAS/115open/媒体/A.mkv", "UA1")
	if d.Action != ActionRedirect || d.Drive != Drive115 || d.CloudPath != "媒体/A.mkv" || d.CacheHit {
		t.Fatalf("cloud source: %+v", d)
	}
	// Second resolve same UA: cache hit, no new fetch.
	d = r.Resolve(ctx, "/CloudNAS/115open/媒体/A.mkv", "UA1")
	if !d.CacheHit || p115.callCount() != 1 {
		t.Fatalf("cache hit: %+v calls=%d", d, p115.callCount())
	}
	// Different UA: 115 URL is UA-bound, must refetch.
	d = r.Resolve(ctx, "/CloudNAS/115open/媒体/A.mkv", "UA2")
	if d.CacheHit || p115.callCount() != 2 {
		t.Fatalf("ua-bound refetch: %+v calls=%d", d, p115.callCount())
	}
	if p115.calls[1] != "媒体/A.mkv|UA2" {
		t.Fatalf("fetch ua = %q", p115.calls[1])
	}
}

func TestGuangyaCacheUAFreeAndTTL(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	gy := &mockDrive{ttl: 10 * time.Minute}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{DriveGuangya: gy},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/media/光鸭云盘/剧集/E01.mkv"
	if d := r.Resolve(ctx, src, "UA1"); d.Action != ActionRedirect {
		t.Fatalf("first: %+v", d)
	}
	// Different UA shares the 光鸭 entry (signed URL is UA-free).
	if d := r.Resolve(ctx, src, "UA2"); !d.CacheHit || gy.callCount() != 1 {
		t.Fatalf("ua-free hit: %+v calls=%d", d, gy.callCount())
	}
	// Past TTL: refetch.
	now = now.Add(11 * time.Minute)
	if d := r.Resolve(ctx, src, "UA1"); d.CacheHit || gy.callCount() != 2 {
		t.Fatalf("ttl refetch: %+v calls=%d", d, gy.callCount())
	}
}

func TestUnknownTTLAndExpireCap(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	p115 := &mockDrive{ttl: 0} // unknown TTL -> 20m default
	settings := &fakeSettings{kv: map[string]string{KeyURLCacheExpire: "60"}}
	r := NewWithOptions(Options{
		Settings: settings, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/A.mkv"
	r.Resolve(ctx, src, "UA")
	now = now.Add(61 * time.Second) // expire cap 60s wins over 20m
	if d := r.Resolve(ctx, src, "UA"); d.CacheHit || p115.callCount() != 2 {
		t.Fatalf("expire cap: %+v calls=%d", d, p115.callCount())
	}
}

// Failures negative-cache briefly (unknown kind = 15s tier):
// an immediate retry is served the cached failure, and only
// after the tier expires does a retry re-resolve. (Invalidate
// / credential change drop negatives immediately.)
func TestFailureNegativeCachedBriefly(t *testing.T) {
	p115 := &mockDrive{err: errors.New("115 登录已失效")}
	now := time.Now()
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/A.mkv"
	d := r.Resolve(ctx, src, "UA")
	if d.Action != ActionFailed || d.Err == nil {
		t.Fatalf("failure decision: %+v", d)
	}
	p115.mu.Lock()
	p115.err = nil
	p115.mu.Unlock()
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionFailed || !d.CacheHit || p115.callCount() != 1 {
		t.Fatalf("negative hit: %+v calls=%d", d, p115.callCount())
	}
	now = now.Add(16 * time.Second)
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionRedirect || p115.callCount() != 2 {
		t.Fatalf("retry after tier: %+v calls=%d", d, p115.callCount())
	}
}

func TestSingleFlightAndPrefetch(t *testing.T) {
	p115 := &mockDrive{ttl: time.Hour, delay: 50 * time.Millisecond}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115},
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/剧集/S01E02.mkv"

	// Prefetch warms; play joins/hits and counts as prefetch hit.
	r.Prefetch(ctx, src, "UA")
	deadline := time.Now().Add(2 * time.Second)
	for r.CacheLen() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	d := r.Resolve(ctx, src, "UA")
	if d.Action != ActionRedirect || !d.PrefetchHit || p115.callCount() != 1 {
		t.Fatalf("prefetch hit: %+v calls=%d", d, p115.callCount())
	}
	// Prefetch mark consumed once.
	if d := r.Resolve(ctx, src, "UA"); d.PrefetchHit {
		t.Fatalf("prefetch mark not consumed: %+v", d)
	}

	// Concurrent cold resolves merge into one fetch.
	src2 := "/CloudNAS/115open/剧集/S01E03.mkv"
	var wg sync.WaitGroup
	var redirects atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d := r.Resolve(ctx, src2, "UA"); d.Action == ActionRedirect {
				redirects.Add(1)
			}
		}()
	}
	wg.Wait()
	if redirects.Load() != 8 || p115.callCount() != 2 {
		t.Fatalf("single-flight: redirects=%d calls=%d", redirects.Load(), p115.callCount())
	}
}

func TestUAStrategyFixedAndCustomMappings(t *testing.T) {
	p115 := &mockDrive{ttl: time.Hour}
	settings := &fakeSettings{kv: map[string]string{
		KeyUAStrategy:   "fixed",
		KeyUAFixed:      "FixedUA/1.0",
		KeyMappingsJSON: `[{"from":"/mnt/cloud115/","to":"sylink/","drive":"115"}]`,
	}}
	r := NewWithOptions(Options{
		Settings: settings, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115},
	})
	ctx := context.Background()
	d := r.Resolve(ctx, "/mnt/cloud115/A.mkv", "ClientUA")
	if d.Action != ActionRedirect || d.CloudPath != "sylink/A.mkv" {
		t.Fatalf("custom mapping: %+v", d)
	}
	if got := p115.calls[0]; got != "sylink/A.mkv|FixedUA/1.0" {
		t.Fatalf("fixed UA fetch = %q", got)
	}
	// Defaults still apply when custom rules do not match.
	if d := r.Resolve(ctx, "/CloudNAS/115open/B.mkv", "ClientUA"); d.Action != ActionRedirect {
		t.Fatalf("default mapping fallback: %+v", d)
	}
}

func TestDriveRebuildOnSecretChange(t *testing.T) {
	settings := &fakeSettings{kv: map[string]string{KeyP115Cookie: "UID=1_a"}}
	r := NewWithOptions(Options{Settings: settings, Logger: quiet()})
	ctx := context.Background()
	d1, err := r.drive(ctx, Drive115)
	if err != nil {
		t.Fatal(err)
	}
	d2, _ := r.drive(ctx, Drive115)
	if d1.(p115Adapter).client != d2.(p115Adapter).client {
		t.Fatal("same secret must reuse client (gate state)")
	}
	settings.set(KeyP115Cookie, "UID=2_b")
	d3, _ := r.drive(ctx, Drive115)
	if d1.(p115Adapter).client == d3.(p115Adapter).client {
		t.Fatal("changed secret must rebuild client")
	}
	// Guangya session JSON fallback parses.
	access, refresh := parseGuangyaSession(`{"access_token":"a","refresh_token":"r"}`)
	if access != "a" || refresh != "r" {
		t.Fatalf("session parse: %q %q", access, refresh)
	}
}

// Negative cache tiers: a failed play resolution is cached
// briefly by kind so player retry loops do not re-walk the
// drive; prefetch failures never negative-cache (the imminent
// play must retry for real).
func TestNegativeCacheTiers(t *testing.T) {
	notFound := &drives.Error{Kind: drives.KindNotFound, Provider: "115", Message: "gone"}
	gy := &mockDrive{err: notFound}
	now := time.Now()
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{DriveGuangya: gy},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/光鸭云盘/媒体/A.mkv"
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionFailed || gy.callCount() != 1 {
		t.Fatalf("first resolve: %+v calls=%d", d, gy.callCount())
	}
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionFailed || !d.CacheHit || gy.callCount() != 1 {
		t.Fatalf("negative hit: %+v calls=%d", d, gy.callCount())
	}
	now = now.Add(6 * time.Minute) // past the 5m not_found tier
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionFailed || gy.callCount() != 2 {
		t.Fatalf("after tier expiry: %+v calls=%d", d, gy.callCount())
	}
	// Tier table sanity.
	if negativeTTL(&drives.Error{Kind: drives.KindThrottle}) != time.Minute ||
		negativeTTL(&drives.Error{Kind: drives.KindNetwork}) != 15*time.Second ||
		negativeTTL(errors.New("boom")) != 15*time.Second {
		t.Fatal("negative tiers changed")
	}
	// Prefetch failure does not block the real play.
	gy2 := &mockDrive{err: notFound}
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{DriveGuangya: gy2},
	})
	r2.Prefetch(ctx, src, "UA")
	deadline := time.Now().Add(2 * time.Second)
	for gy2.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the fetch publish
	if d := r2.Resolve(ctx, src, "UA"); d.Action != ActionFailed || gy2.callCount() != 2 {
		t.Fatalf("play after prefetch failure: %+v calls=%d", d, gy2.callCount())
	}
}
