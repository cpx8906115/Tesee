package playback

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 省流 audit counters (stats.go counting rules): cold play =
// miss + one upstream fetch, repeat play = hit, prefetch and
// PlaybackInfo warm counted apart from plays, failures and
// negative hits apart from both.
func TestResolverStatsCounting(t *testing.T) {
	ctx := context.Background()
	p115 := &mockDrive{ttl: time.Hour}
	gy := &mockDrive{ttl: time.Hour}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115, DriveGuangya: gy},
	})

	// Local/http sources never enter the cache or the counters.
	r.Resolve(ctx, "/srv/local.mkv", "UA")
	r.Resolve(ctx, "https://cdn.example.com/x.mkv", "UA")
	if s := r.Stats(); s.ResolveTotal != 0 || s.UpstreamFetch != 0 {
		t.Fatalf("unmapped counted: %+v", s)
	}

	src := "/CloudNAS/115open/媒体/A.mkv"
	r.Resolve(ctx, src, "UA") // cold: miss + upstream
	r.Resolve(ctx, src, "UA") // hit
	r.Resolve(ctx, src, "UA") // hit
	s := r.Stats()
	if s.ResolveTotal != 3 || s.URLCacheHit != 2 || s.URLCacheMiss != 1 ||
		s.UpstreamFetch != 1 || s.ResolveFailed != 0 {
		t.Fatalf("play counters: %+v", s)
	}
	if s.CacheHitRate < 0.66 || s.CacheHitRate > 0.67 {
		t.Fatalf("hit rate = %v, want 2/3", s.CacheHitRate)
	}
	if s.CacheEntries != 1 {
		t.Fatalf("cache entries = %d, want 1", s.CacheEntries)
	}

	// Next-episode prefetch: warm counter, not a play; the
	// play that consumes it is a hit + prefetch hit.
	next := "/CloudNAS/115open/媒体/B.mkv"
	r.Prefetch(ctx, next, "UA")
	deadline := time.Now().Add(2 * time.Second)
	for r.Stats().WarmPrefetchNext == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	for r.CacheLen() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d := r.Resolve(ctx, next, "UA"); !d.PrefetchHit {
		t.Fatalf("prefetch consume: %+v", d)
	}
	s = r.Stats()
	if s.WarmPrefetchNext != 1 || s.WarmTotal != 1 || s.PrefetchHit != 1 ||
		s.ResolveTotal != 4 || s.URLCacheHit != 3 || s.UpstreamFetch != 2 {
		t.Fatalf("prefetch counters: %+v", s)
	}

	// PlaybackInfo warm, 光鸭 direct: warm_playbackinfo, and
	// the stream play after it is a plain hit.
	gySrc := "/media/光鸭云盘/剧集/E01.mkv"
	if drive, mode := r.WarmPlaybackInfo(ctx, gySrc, "UA"); drive != DriveGuangya || mode != "direct" {
		t.Fatalf("warm guangya: %s %s", drive, mode)
	}
	r.Resolve(ctx, gySrc, "UA")
	s = r.Stats()
	if s.WarmPlaybackInfo != 1 || s.WarmTotal != 2 ||
		s.ResolveTotal != 5 || s.URLCacheHit != 4 || s.UpstreamFetch != 3 {
		t.Fatalf("playbackinfo warm counters: %+v", s)
	}

	// PlaybackInfo warm, 115 path-only: counted once even
	// though the injected mock has no path warmer (attempt),
	// and it must not fetch a direct URL.
	before := p115.callCount()
	if drive, mode := r.WarmPlaybackInfo(ctx, "/CloudNAS/115open/媒体/C.mkv", "UA"); drive != Drive115 || mode != "" {
		t.Fatalf("warm 115 injected: %s %q", drive, mode)
	}
	if p115.callCount() != before {
		t.Fatal("115 PlaybackInfo warm fetched a direct URL")
	}
	if s = r.Stats(); s.WarmPlaybackInfo != 2 || s.WarmTotal != 3 {
		t.Fatalf("115 warm counters: %+v", s)
	}
}

func TestResolverStatsFailureAndNegativeHit(t *testing.T) {
	ctx := context.Background()
	p115 := &mockDrive{err: errors.New("boom")}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115},
	})
	src := "/CloudNAS/115open/A.mkv"
	r.Resolve(ctx, src, "UA") // cold failure: miss + failed + upstream
	r.Resolve(ctx, src, "UA") // negative hit: failed, no upstream
	s := r.Stats()
	if s.ResolveTotal != 2 || s.URLCacheMiss != 1 ||
		s.URLCacheNegativeHit != 1 || s.URLCacheHit != 0 ||
		s.ResolveFailed != 2 || s.UpstreamFetch != 1 {
		t.Fatalf("failure counters: %+v", s)
	}
	if s.URLCacheHit+s.URLCacheMiss+s.URLCacheNegativeHit != s.ResolveTotal {
		t.Fatalf("hit+miss+negative != total: %+v", s)
	}
	if s.CacheHitRate != 0 {
		t.Fatalf("hit rate = %v, want 0", s.CacheHitRate)
	}
}
