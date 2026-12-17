package drives

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakePathCache is an in-memory PathCacheStore standing in for PG.
type fakePathCache struct {
	mu   sync.Mutex
	rows map[string]CachedPath
	puts int
}

func newFakePathCache() *fakePathCache {
	return &fakePathCache{rows: map[string]CachedPath{}}
}

func (f *fakePathCache) GetPaths(_ context.Context, drive string, paths []string) (map[string]CachedPath, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]CachedPath{}
	for _, p := range paths {
		if row, ok := f.rows[drive+"|"+p]; ok {
			out[p] = row
		}
	}
	return out, nil
}

func (f *fakePathCache) PutPaths(_ context.Context, entries []CachedPath) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	for _, e := range entries {
		drive := e.Drive
		if drive == "" {
			drive = "guangya"
		}
		f.rows[drive+"|"+e.Path] = e
	}
	return nil
}

func (f *fakePathCache) DeletePaths(_ context.Context, drive string, paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range paths {
		delete(f.rows, drive+"|"+p)
	}
	return nil
}

func (f *fakePathCache) has(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.rows["guangya|"+path]
	return ok
}

func newCachedGuangya(base string, store PathCacheStore) *Guangya {
	return NewGuangya(GuangyaConfig{
		Config: fastConfig(base), AccessToken: "fake-access",
		DeviceID: "fakedevice", SMID: "fakesmid", PathCache: store,
	})
}

// listingMock serves a fixed tree:
// "" -> media/ ; media -> 电影/,剧集/ ; media/电影 -> A/,B/ ;
// A -> a.mkv ; B -> b.mkv
func listingMock(t *testing.T, calls *atomic.Int32) *mockServer {
	t.Helper()
	trees := map[string]string{
		"":         `{"code":0,"data":{"total":1,"list":[{"fileId":"d-media","fileName":"media","resType":2}]}}`,
		"d-media":  `{"code":0,"data":{"total":2,"list":[{"fileId":"d-movie","fileName":"电影","resType":2},{"fileId":"d-tv","fileName":"剧集","resType":2}]}}`,
		"d-movie":  `{"code":0,"data":{"total":2,"list":[{"fileId":"d-a","fileName":"A","resType":2},{"fileId":"d-b","fileName":"B","resType":2}]}}`,
		"d-a":      `{"code":0,"data":{"total":1,"list":[{"fileId":"f-a","fileName":"a.mkv","resType":1,"fileSize":10}]}}`,
		"d-b":      `{"code":0,"data":{"total":1,"list":[{"fileId":"f-b","fileName":"b.mkv","resType":1,"fileSize":20}]}}`,
		"stale-id": `{"code":0,"data":{"total":0,"list":[]}}`,
	}
	return newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		req := decodeBody(t, body)
		parent, _ := req["parentId"].(string)
		resp, ok := trees[parent]
		if !ok {
			resp = `{"code":0,"data":{"total":0,"list":[]}}`
		}
		writeJSON(w, 200, resp)
	})
}

func TestGuangyaPersistentPathCacheAcrossRestart(t *testing.T) {
	var calls atomic.Int32
	mock := listingMock(t, &calls)
	store := newFakePathCache()

	c1 := newCachedGuangya(mock.URL, store)
	ref, err := c1.Resolve(context.Background(), "media/电影/A/a.mkv", PriorityPlayback)
	if err != nil || ref.FileID != "f-a" {
		t.Fatalf("cold resolve = %+v, %v", ref, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("cold calls = %d, want 4 levels", calls.Load())
	}
	flushPathCacheWrites() // PutPaths is async off the hot path
	// Prefixes + intermediate siblings persisted (root定位):
	// 剧集 and B were only seen as siblings along the walk.
	for _, path := range []string{
		"media", "media/电影", "media/电影/A", "media/电影/A/a.mkv",
		"media/剧集", "media/电影/B",
	} {
		if !store.has(path) {
			t.Fatalf("persistent cache missing %q", path)
		}
	}

	// Simulated restart: fresh client, same store. Full-path hit
	// costs zero listing requests.
	c2 := newCachedGuangya(mock.URL, store)
	ref, err = c2.Resolve(context.Background(), "media/电影/A/a.mkv", PriorityPlayback)
	if err != nil || ref.FileID != "f-a" {
		t.Fatalf("warm resolve = %+v, %v", ref, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("warm calls = %d, want still 4 (zero listing)", calls.Load())
	}
	// Next title under the same root: B directory prefix hit, so
	// only B's own level is listed.
	ref, err = c2.Resolve(context.Background(), "media/电影/B/b.mkv", PriorityPlayback)
	if err != nil || ref.FileID != "f-b" {
		t.Fatalf("sibling-title resolve = %+v, %v", ref, err)
	}
	if calls.Load() != 5 {
		t.Fatalf("sibling-title calls = %d, want 5 (one level)", calls.Load())
	}
}

func TestGuangyaStalePrefixInvalidated(t *testing.T) {
	var calls atomic.Int32
	mock := listingMock(t, &calls)
	store := newFakePathCache()
	store.rows["guangya|media/电影"] = CachedPath{
		Path:      "media/电影",
		Entry:     Entry{ID: "stale-id", Name: "电影", IsDir: true},
		ExpiresAt: time.Now().Add(time.Hour),
	}
	c := newCachedGuangya(mock.URL, store)
	_, err := c.Resolve(context.Background(), "media/电影/A/a.mkv", PriorityPlayback)
	if KindOf(err) != KindNotFound {
		t.Fatalf("stale prefix err = %v, want not_found", err)
	}
	if store.has("media/电影") {
		t.Fatal("stale prefix must be invalidated from persistent cache")
	}
	// Next play re-walks from root and succeeds.
	ref, err := c.Resolve(context.Background(), "media/电影/A/a.mkv", PriorityPlayback)
	if err != nil || ref.FileID != "f-a" {
		t.Fatalf("re-walk resolve = %+v, %v", ref, err)
	}
}

// pageMock serves one huge directory: total entries, API page size
// capped at perPage despite pageSize=1000 requests, target on the
// last page. Each request sleeps latency and tracks concurrency.
func pageMock(t *testing.T, total, perPage int, latency time.Duration,
	calls, concurrent, maxConcurrent *atomic.Int32) *mockServer {
	t.Helper()
	return newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		cur := concurrent.Add(1)
		for {
			old := maxConcurrent.Load()
			if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
				break
			}
		}
		defer concurrent.Add(-1)
		if latency > 0 {
			time.Sleep(latency)
		}
		req := decodeBody(t, body)
		page := int(req["page"].(float64))
		var sb strings.Builder
		fmt.Fprintf(&sb, `{"code":0,"data":{"total":%d,"list":[`, total)
		for i := 0; i < perPage; i++ {
			idx := page*perPage + i
			if idx >= total {
				break
			}
			if i > 0 {
				sb.WriteString(",")
			}
			name := fmt.Sprintf("dir-%04d", idx)
			if idx == total-1 {
				name = "target.mkv"
			}
			fmt.Fprintf(&sb, `{"fileId":"id-%d","fileName":%q,"resType":1}`, idx, name)
		}
		sb.WriteString(`]}}`)
		writeJSON(w, 200, sb.String())
	})
}

func TestGuangyaParallelPaging(t *testing.T) {
	var calls, concurrent, maxConcurrent atomic.Int32
	// 1000 entries, API caps at 100/page => 10 pages, target last.
	mock := pageMock(t, 1000, 100, 50*time.Millisecond, &calls, &concurrent, &maxConcurrent)
	c := newTestGuangya(mock.URL)
	start := time.Now()
	ref, err := c.Resolve(context.Background(), "target.mkv", PriorityPlayback)
	elapsed := time.Since(start)
	if err != nil || ref.FileID != "id-999" {
		t.Fatalf("resolve = %+v, %v", ref, err)
	}
	if calls.Load() != 10 {
		t.Fatalf("calls = %d, want 10 pages", calls.Load())
	}
	if maxConcurrent.Load() < 3 {
		t.Fatalf("max concurrent page fetches = %d, want >=3", maxConcurrent.Load())
	}
	// Serial would be 10*50ms=500ms; page0 + 3 waves ≈ 200ms.
	if elapsed > 460*time.Millisecond {
		t.Fatalf("parallel paging took %v, want well under serial 500ms", elapsed)
	}
}

func TestGuangyaParallelPagingThrottleAborts(t *testing.T) {
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		req := decodeBody(t, body)
		page := int(req["page"].(float64))
		if page >= 1 {
			w.Header().Set("Retry-After", "30")
			writeJSON(w, 429, `{"code":429,"msg":"too many"}`)
			return
		}
		var sb strings.Builder
		sb.WriteString(`{"code":0,"data":{"total":10000,"list":[`)
		for i := 0; i < 100; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{"fileId":"id-%d","fileName":"dir-%d","resType":2}`, i, i)
		}
		sb.WriteString(`]}}`)
		writeJSON(w, 200, sb.String())
	})
	c := newTestGuangya(mock.URL)
	_, err := c.Resolve(context.Background(), "target.mkv", PriorityPlayback)
	if KindOf(err) != KindThrottle {
		t.Fatalf("err = %v, want throttle", err)
	}
	// Page 0 + first wave only; no further waves after 429.
	if calls.Load() > 5 {
		t.Fatalf("calls = %d, want <=5 (abort after first wave)", calls.Load())
	}
}

func TestSerialGatePlaybackConcurrency(t *testing.T) {
	gate := newSerialGate(0, 0)
	gate.setPlaybackConcurrency(3)
	gate.batchMaxWait = 50 * time.Millisecond
	ctx := context.Background()
	acquire := func(p Priority) chan struct{} {
		done := make(chan struct{})
		go func() {
			_ = gate.acquire(ctx, p)
			close(done)
		}()
		return done
	}
	granted := func(done chan struct{}, wait time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(wait):
			return false
		}
	}
	// Three playback grants overlap; the fourth waits.
	for i := 0; i < 3; i++ {
		if err := gate.acquire(ctx, PriorityPlayback); err != nil {
			t.Fatal(err)
		}
	}
	fourth := acquire(PriorityPlayback)
	if granted(fourth, 60*time.Millisecond) {
		t.Fatal("4th playback grant must wait at concurrency 3")
	}
	gate.releasePriority(PriorityPlayback)
	if !granted(fourth, time.Second) {
		t.Fatal("4th playback grant must proceed after a release")
	}
	// Batch is exclusive and, once aged, blocks new playback.
	batch := acquire(PriorityBatch)
	time.Sleep(80 * time.Millisecond) // batch ages past batchMaxWait
	latePlayback := acquire(PriorityPlayback)
	if granted(batch, 30*time.Millisecond) {
		t.Fatal("batch must wait for running playback to drain")
	}
	if granted(latePlayback, 30*time.Millisecond) {
		t.Fatal("aged batch must block new playback grants")
	}
	gate.releasePriority(PriorityPlayback)
	gate.releasePriority(PriorityPlayback)
	gate.releasePriority(PriorityPlayback)
	if !granted(batch, time.Second) {
		t.Fatal("aged batch must run once playback drains")
	}
	if granted(latePlayback, 30*time.Millisecond) {
		t.Fatal("playback must not overlap running batch")
	}
	gate.releasePriority(PriorityBatch)
	if !granted(latePlayback, time.Second) {
		t.Fatal("playback must proceed after batch")
	}
	gate.releasePriority(PriorityPlayback)
}

// warmMemory must bound the in-process path cache.
func TestWarmMemoryBounded(t *testing.T) {
	c := &Guangya{}
	now := time.Now()
	for batch := 0; batch < 40; batch++ {
		entries := map[string]Entry{}
		for i := 0; i < 2000; i++ {
			entries[fmt.Sprintf("dir%d/file%d", batch, i)] = Entry{ID: "x"}
		}
		c.warmMemory(entries, now)
		if len(c.pathCache) > guangyaMemCacheMax {
			t.Fatalf("pathCache unbounded: %d", len(c.pathCache))
		}
	}
}
