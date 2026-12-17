package playback

import (
	"context"
	"testing"
	"time"
)

// PlaybackInfo preheating UA split: 115 warms the path only
// (its direct URL is bound to the fetching UA and the
// PlaybackInfo UA may not be the stream UA, so ResolveURL must
// never be called), Guangya prefetches the full UA-free
// direct URL into the cache, and unmapped/unconfigured sources
// warm nothing.
func TestWarmPlaybackInfoUASplit(t *testing.T) {
	ctx := context.Background()

	// 115 with a path warmer: WarmPath only, zero ResolveURL.
	warmer := &mockWarmer{}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{Drive115: warmer},
	})
	drive, mode := r.WarmPlaybackInfo(ctx,
		"/CloudNAS/115open/媒体/电影/A/A.mkv", "PlayerApp/1.0")
	if drive != Drive115 || mode != "path" {
		t.Fatalf("115 warm = %q/%q, want 115/path", drive, mode)
	}
	if warmer.callCount() != 1 || warmer.calls[0] != "媒体/电影/A/A.mkv" {
		t.Fatalf("115 warm calls = %v, want one path warm", warmer.calls)
	}
	if n := r.CacheLen(); n != 0 {
		t.Fatalf("115 path warm must not cache a direct URL, cache=%d", n)
	}

	// 115 without a path warmer: warm nothing rather than
	// fetching a UA-bound direct URL with the wrong UA.
	plain := &mockDrive{ttl: time.Hour}
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{Drive115: plain},
	})
	if drive, mode := r2.WarmPlaybackInfo(ctx,
		"/CloudNAS/115open/媒体/电影/A/A.mkv", "PlayerApp/1.0"); drive != Drive115 || mode != "" {
		t.Fatalf("115 no-warmer = %q/%q, want 115/\"\"", drive, mode)
	}
	if plain.callCount() != 0 {
		t.Fatalf("115 ResolveURL called %d times during PlaybackInfo warm, want 0",
			plain.callCount())
	}

	// Guangya: full direct-URL prefetch; the stream Resolve
	// (any UA) is then a cache hit with no second fetch.
	gy := &mockDrive{ttl: 10 * time.Minute}
	r3 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{DriveGuangya: gy},
	})
	src := "/media/光鸭云盘/剧集/金关/Season 1/S01E01.mkv"
	if drive, mode := r3.WarmPlaybackInfo(ctx, src, "PlayerApp/1.0"); drive != DriveGuangya || mode != "direct" {
		t.Fatalf("guangya warm = %q/%q, want guangya/direct", drive, mode)
	}
	if gy.callCount() != 1 {
		t.Fatalf("guangya warm fetches = %d, want 1", gy.callCount())
	}
	d := r3.Resolve(ctx, src, "mpv/0.38")
	if d.Action != ActionRedirect || !d.CacheHit || gy.callCount() != 1 {
		t.Fatalf("stream after warm = %+v fetches=%d, want cache hit, 1 fetch",
			d, gy.callCount())
	}

	// Unmapped / http / empty sources warm nothing; a mapped
	// drive without login state is skipped silently.
	r4 := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
	})
	for _, src := range []string{"", "/srv/media/local.mkv", "https://cdn.example.com/x.mkv"} {
		if drive, mode := r4.WarmPlaybackInfo(ctx, src, "UA"); drive != "" || mode != "" {
			t.Fatalf("warm %q = %q/%q, want empty", src, drive, mode)
		}
	}
	if drive, mode := r4.WarmPlaybackInfo(ctx,
		"/CloudNAS/115open/媒体/电影/A/A.mkv", "UA"); drive != Drive115 || mode != "" {
		t.Fatalf("115 unconfigured = %q/%q, want 115/\"\"", drive, mode)
	}
	if drive, mode := r4.WarmPlaybackInfo(ctx,
		"/media/光鸭云盘/剧集/金关/S01E01.mkv", "UA"); drive != DriveGuangya || mode != "" {
		t.Fatalf("guangya unconfigured = %q/%q, want guangya/\"\"", drive, mode)
	}
}
