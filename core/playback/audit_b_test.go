package playback

import (
	"context"
	"testing"
	"time"
)

// Audit B: custom mapping without trailing slash must not claim a
// sibling tree, and ../ segments must not escape the cloud root.
func TestMapSourceBoundaryAndTraversal(t *testing.T) {
	rules := []MappingRule{{From: "/media/115open", To: "", Drive: Drive115}}
	if _, ok := MapSource("/media/115open2/A.mkv", rules); ok {
		t.Fatal("sibling tree claimed by boundary-less prefix")
	}
	if m, ok := MapSource("/media/115open/A.mkv", rules); !ok || m.CloudPath != "A.mkv" {
		t.Fatalf("normal map = %+v,%v", m, ok)
	}
	for _, src := range []string{
		"/CloudNAS/115open/../secret.mkv",
		"/CloudNAS/115open/媒体/../../secret.mkv",
		"/media/光鸭云盘/../secret.mkv",
	} {
		if _, ok := MapSource(src, DefaultMappings()); ok {
			t.Errorf("traversal mapped: %s", src)
		}
	}
}

// Audit B: negative TTL (link expiring inside the safety margin)
// must not be cached for the unknown-TTL default.
func TestNegativeTTLNotCached(t *testing.T) {
	gy := &mockDrive{ttl: -time.Minute}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{DriveGuangya: gy},
	})
	ctx := context.Background()
	src := "/media/光鸭云盘/剧集/E01.mkv"
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionRedirect {
		t.Fatalf("first: %+v", d)
	}
	if d := r.Resolve(ctx, src, "UA"); d.CacheHit || gy.callCount() != 2 {
		t.Fatalf("negative TTL cached: %+v calls=%d", d, gy.callCount())
	}
	if r.CacheLen() != 0 {
		t.Fatalf("cache len = %d, want 0", r.CacheLen())
	}
}
