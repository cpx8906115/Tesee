package playback

// Stale-while-revalidate direct-URL refresh + the 3-day default
// expire cap: a hit inside the refresh window serves the
// still-valid link immediately and renews it in the background
// (single-flight); a failed renewal keeps the old link until
// hard expiry and backs off exponentially instead of
// negative-caching over it or refreshing on every hit.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

// swrDrive returns a fresh URL per call (sig=<n>) so tests can
// tell the old link from the renewed one.
type swrDrive struct {
	mu    sync.Mutex
	calls int
	ttl   time.Duration
	err   error
	delay time.Duration
}

func (m *swrDrive) ResolveURL(ctx context.Context, cloudPath, _ string, _ bool) (drives.DirectURL, error) {
	m.mu.Lock()
	m.calls++
	n, ttl, err, delay := m.calls, m.ttl, m.err, m.delay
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
	return drives.DirectURL{
		URL: fmt.Sprintf("https://cdn.example.com/%s?sig=%d", cloudPath, n),
		TTL: ttl,
	}, nil
}

func (m *swrDrive) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *swrDrive) setErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

// waitIdle blocks until no fetch (cold or SWR refresh) is in
// flight, so fake-clock advances cannot race a publish.
func waitIdle(t *testing.T, r *Resolver) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		n := len(r.inflight)
		r.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("fetch never went idle")
}

func TestDefaultExpireThreeDaysUnknownTTLStays20m(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	ctx := context.Background()

	// A long-lived 115 link (17d) is capped at the new 3-day
	// default, not the old 1-day one.
	p115 := &swrDrive{ttl: 17 * 24 * time.Hour}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: p115}, Now: clock,
	})
	src := "/CloudNAS/115open/媒体/A.mkv"
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionRedirect || d.Stale {
		t.Fatalf("first resolve: %+v", d)
	}
	entries := r.CacheEntries()
	if len(entries) != 1 || !entries[0].ExpiresAt.Equal(now.Add(3*24*time.Hour)) {
		t.Fatalf("default cap: %+v, want expiry %v", entries, now.Add(3*24*time.Hour))
	}
	// Still a plain hit at +2d (refresh window opens at
	// 3d-7.2h); no early fetch yet.
	now = now.Add(2 * 24 * time.Hour)
	if d := r.Resolve(ctx, src, "UA"); !d.CacheHit || d.Stale || p115.callCount() != 1 {
		t.Fatalf("+2d hit: %+v calls=%d", d, p115.callCount())
	}

	// Unknown TTL still caches for exactly 20 minutes.
	now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	gy := &swrDrive{ttl: 0}
	r2 := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{DriveGuangya: gy}, Now: clock,
	})
	r2.Resolve(ctx, "/media/光鸭云盘/A.mkv", "UA")
	entries = r2.CacheEntries()
	if len(entries) != 1 || !entries[0].ExpiresAt.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("unknown TTL: %+v, want 20m", entries)
	}
	// An explicit url_cache_expire still wins over the default.
	settings := &fakeSettings{kv: map[string]string{KeyURLCacheExpire: "86400"}}
	r3 := NewWithOptions(Options{
		Settings: settings, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: &swrDrive{ttl: 17 * 24 * time.Hour}},
		Now:    clock,
	})
	r3.Resolve(ctx, src, "UA")
	if entries = r3.CacheEntries(); len(entries) != 1 ||
		!entries[0].ExpiresAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("explicit cap: %+v, want 1d", entries)
	}
}

func TestSWRRefreshServesStaleThenRenews(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	drv := &swrDrive{ttl: time.Hour} // refresh window: last 6m
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: drv},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/媒体/A.mkv"
	d := r.Resolve(ctx, src, "UA")
	oldURL := d.URL
	if d.Stale || drv.callCount() != 1 {
		t.Fatalf("cold resolve: %+v calls=%d", d, drv.callCount())
	}
	// Before the window: plain hit, no refresh.
	now = now.Add(50 * time.Minute)
	if d := r.Resolve(ctx, src, "UA"); !d.CacheHit || d.Stale || drv.callCount() != 1 {
		t.Fatalf("pre-window hit: %+v calls=%d", d, drv.callCount())
	}
	// Inside the window, a burst of hits all serve the old link
	// immediately and merge into ONE background refresh.
	drv.mu.Lock()
	drv.delay = 60 * time.Millisecond
	drv.mu.Unlock()
	now = now.Add(5 * time.Minute) // +55m, inside the window
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := r.Resolve(ctx, src, "UA")
			if d.Action != ActionRedirect || d.URL != oldURL || !d.Stale || !d.CacheHit {
				t.Errorf("stale hit: %+v, want old URL served stale", d)
			}
		}()
	}
	wg.Wait()
	waitIdle(t, r)
	if drv.callCount() != 2 {
		t.Fatalf("refresh calls=%d, want exactly 1 refresh", drv.callCount())
	}
	// Renewed: new link, fresh window, no further fetch.
	d = r.Resolve(ctx, src, "UA")
	if d.URL == oldURL || d.Stale || !d.CacheHit || drv.callCount() != 2 {
		t.Fatalf("renewed hit: %+v calls=%d", d, drv.callCount())
	}
	if entries := r.CacheEntries(); len(entries) != 1 || entries[0].Stale {
		t.Fatalf("cache entries after renewal: %+v", entries)
	}
}

func TestSWRFailureKeepsOldLinkAndBacksOff(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	drv := &swrDrive{ttl: time.Hour}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: drv},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/媒体/A.mkv"
	oldURL := r.Resolve(ctx, src, "UA").URL

	throttle := &drives.Error{Kind: drives.KindThrottle, Provider: "115",
		Message: "请求过于频繁"}
	drv.setErr(throttle)
	now = now.Add(55 * time.Minute) // inside the refresh window
	if d := r.Resolve(ctx, src, "UA"); d.URL != oldURL || !d.Stale {
		t.Fatalf("stale hit: %+v", d)
	}
	waitIdle(t, r) // refresh #1 failed; backoff = 1m (throttle tier)
	if drv.callCount() != 2 {
		t.Fatalf("calls=%d, want 2", drv.callCount())
	}
	// Inside the backoff: old link keeps serving, NO new attempt
	// and no negative entry over the working link.
	now = now.Add(30 * time.Second)
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionRedirect || d.URL != oldURL {
		t.Fatalf("backoff hit must keep old link: %+v", d)
	}
	waitIdle(t, r)
	if drv.callCount() != 2 {
		t.Fatalf("backoff violated: calls=%d", drv.callCount())
	}
	if entries := r.CacheEntries(); len(entries) != 1 || entries[0].Negative || !entries[0].Stale {
		t.Fatalf("entries during backoff: %+v", entries)
	}
	// Past the backoff: one retry, fails again, backoff doubles.
	now = now.Add(31 * time.Second)
	r.Resolve(ctx, src, "UA")
	waitIdle(t, r)
	if drv.callCount() != 3 {
		t.Fatalf("retry calls=%d, want 3", drv.callCount())
	}
	now = now.Add(time.Minute) // < 2m second backoff
	r.Resolve(ctx, src, "UA")
	waitIdle(t, r)
	if drv.callCount() != 3 {
		t.Fatalf("second backoff violated: calls=%d", drv.callCount())
	}
	// Drive recovers; past the backoff the renewal lands and
	// the new link serves fresh. (Still before hard expiry +1h
	// from the original fetch? No: +55m+0.5+~0.5+1 = +57m, the
	// retry below lands at +58m01s, inside the old TTL.)
	drv.setErr(nil)
	now = now.Add(61 * time.Second)
	if d := r.Resolve(ctx, src, "UA"); d.URL != oldURL || !d.Stale {
		t.Fatalf("pre-renewal hit: %+v", d)
	}
	waitIdle(t, r)
	if d := r.Resolve(ctx, src, "UA"); d.URL == oldURL || d.Stale {
		t.Fatalf("renewed after recovery: %+v", d)
	}
}

func TestSWRRefreshOutlivingExpiryJoinsAndNegativeCaches(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	drv := &swrDrive{ttl: 10 * time.Minute} // window: last 1m
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: drv},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/媒体/A.mkv"
	r.Resolve(ctx, src, "UA")

	drv.setErr(errors.New("boom"))
	drv.mu.Lock()
	drv.delay = 80 * time.Millisecond
	drv.mu.Unlock()
	now = now.Add(9*time.Minute + 30*time.Second)
	if d := r.Resolve(ctx, src, "UA"); !d.Stale {
		t.Fatalf("stale hit: %+v", d)
	}
	// Wait for the refresh to start, then jump past hard expiry:
	// the next play joins the in-flight refresh instead of
	// starting a second walk, and shares its failure.
	deadline := time.Now().Add(2 * time.Second)
	for drv.callCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	now = now.Add(2 * time.Minute) // past expiry
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionFailed || drv.callCount() != 2 {
		t.Fatalf("joined refresh failure: %+v calls=%d", d, drv.callCount())
	}
	// From hard expiry on it is a cold failure: negative-cached
	// (unknown kind = 15s), so an immediate retry does not
	// re-walk the drive.
	if d := r.Resolve(ctx, src, "UA"); d.Action != ActionFailed || !d.CacheHit || drv.callCount() != 2 {
		t.Fatalf("negative hit after expiry: %+v calls=%d", d, drv.callCount())
	}
}

func TestSWRUncacheableRenewalKeepsOldLink(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	drv := &swrDrive{ttl: time.Hour}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{}, Logger: quiet(),
		Drives: map[string]DriveResolver{Drive115: drv},
		Now:    func() time.Time { return now },
	})
	ctx := context.Background()
	src := "/CloudNAS/115open/媒体/A.mkv"
	oldURL := r.Resolve(ctx, src, "UA").URL

	// Renewal returns a link expiring inside the safety margin
	// (ttl<0): it must not evict the still-valid old link, and
	// the next attempt backs off instead of refreshing per hit.
	drv.mu.Lock()
	drv.ttl = -time.Minute
	drv.mu.Unlock()
	now = now.Add(55 * time.Minute)
	r.Resolve(ctx, src, "UA")
	waitIdle(t, r)
	if drv.callCount() != 2 {
		t.Fatalf("calls=%d, want 2", drv.callCount())
	}
	if d := r.Resolve(ctx, src, "UA"); d.URL != oldURL || !d.Stale {
		t.Fatalf("old link must survive uncacheable renewal: %+v", d)
	}
	waitIdle(t, r)
	if drv.callCount() != 2 {
		t.Fatalf("uncacheable renewal must back off: calls=%d", drv.callCount())
	}
}

func TestRefreshLeadAndBackoffTables(t *testing.T) {
	for ttl, want := range map[time.Duration]time.Duration{
		3 * 24 * time.Hour:  7*time.Hour + 12*time.Minute, // 3d/10
		20 * time.Minute:    2 * time.Minute,              // unknown TTL
		10 * time.Minute:    time.Minute,
		2 * time.Minute:     time.Minute, // floor, capped at ttl/2
		30 * time.Second:    15 * time.Second,
		30 * 24 * time.Hour: 12 * time.Hour, // cap
		0:                   0,
		-time.Minute:        0,
	} {
		if got := refreshLead(ttl); got != want {
			t.Errorf("refreshLead(%v) = %v, want %v", ttl, got, want)
		}
	}
	throttle := &drives.Error{Kind: drives.KindThrottle}
	notFound := &drives.Error{Kind: drives.KindNotFound}
	for _, c := range []struct {
		err   error
		fails int
		want  time.Duration
	}{
		{throttle, 1, time.Minute},
		{throttle, 2, 2 * time.Minute},
		{throttle, 3, 4 * time.Minute},
		{throttle, 10, 30 * time.Minute}, // cap
		{notFound, 1, 5 * time.Minute},
		{notFound, 3, 20 * time.Minute},
		{notFound, 4, 30 * time.Minute}, // cap
		{errors.New("boom"), 1, 15 * time.Second},
		{errors.New("boom"), 2, 30 * time.Second},
	} {
		if got := refreshBackoff(c.err, c.fails); got != c.want {
			t.Errorf("refreshBackoff(%v, %d) = %v, want %v", c.err, c.fails, got, c.want)
		}
	}
}
