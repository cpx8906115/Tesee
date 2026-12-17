package drives

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Shared Resolve path cache for the 115 / 123 clients (Guangya
// has its own older, wave-parallel variant). Two layers, same
// 口径 as Guangya: in-process 24h, persistent (PathCacheStore,
// when configured) 7d. A full-path hit costs zero listing
// requests; a longest-directory-prefix hit walks only the
// remaining levels; walk siblings warm both layers so the next
// episode / next title under the same root is a hit.
//
// Correctness: file_id/pickcode/etag survive move+rename, so a
// cached entry stays valid across reorganization; delete/replace
// is healed by InvalidatePath on direct-URL failure (playback
// adapter) plus TTL expiry. Writes through the same client clear
// the in-process layer (see clearPathCache callers); writes
// through another client/process rely on the self-heal + TTL.
const (
	pathCacheMemTTL     = 24 * time.Hour
	pathCachePersistTTL = 7 * 24 * time.Hour
	pathCacheMemMax     = 50000
	pathCacheSiblingMax = 2000 // per level, in-process warming
	pathCachePersistMax = 20000
)

type memPathCache struct {
	mu      sync.Mutex
	entries map[string]pathCacheEntry
}

func (m *memPathCache) get(path string, now time.Time) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[path]
	if !ok || !now.Before(e.expires) {
		if ok {
			delete(m.entries, path)
		}
		return Entry{}, false
	}
	return e.entry, true
}

func (m *memPathCache) warm(entries map[string]Entry, now time.Time) {
	if len(entries) == 0 {
		return
	}
	expires := now.Add(pathCacheMemTTL)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[string]pathCacheEntry{}
	}
	if len(m.entries)+len(entries) > pathCacheMemMax {
		for path, e := range m.entries {
			if !now.Before(e.expires) {
				delete(m.entries, path)
			}
		}
		if len(m.entries)+len(entries) > pathCacheMemMax {
			m.entries = map[string]pathCacheEntry{}
		}
	}
	for path, e := range entries {
		if e.ID != "" {
			m.entries[path] = pathCacheEntry{entry: e, expires: expires}
		}
	}
}

func (m *memPathCache) delete(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, path)
}

func (m *memPathCache) clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = map[string]pathCacheEntry{}
}

// resolveWalk is the per-Resolve cache bookkeeping shared by the
// 115/123 walkers.
type resolveWalk struct {
	drive      string
	segments   []string
	prefixes   []string
	normalized string
	mem        *memPathCache
	store      PathCacheStore
	now        time.Time
	// start/parent: longest cached directory prefix to resume from.
	start  int
	parent string // parent id at start ("" / "0" = root, caller maps)
	// rootParent is the parent id for segment 0.
	rootParent string
	levels     []levelSiblings
	resolved   map[string]Entry
}

type levelSiblings struct {
	parentPath string
	entries    []Entry
}

// newResolveWalk consults both cache layers. full != nil means a
// complete-path hit: return it without any listing request.
func newResolveWalk(ctx context.Context, drive string, segments []string,
	mem *memPathCache, store PathCacheStore, now time.Time, rootParent string,
	validFile func(Entry) bool) (w *resolveWalk, full *Entry) {
	w = &resolveWalk{
		drive: drive, segments: segments, mem: mem, store: store,
		now: now, rootParent: rootParent, parent: rootParent,
		normalized: strings.Join(segments, "/"),
		resolved:   map[string]Entry{},
	}
	w.prefixes = make([]string, len(segments))
	for i := range segments {
		w.prefixes[i] = strings.Join(segments[:i+1], "/")
	}
	if e, ok := mem.get(w.normalized, now); ok && !e.IsDir && validFile(e) {
		return w, &e
	}
	for i := len(segments) - 1; i >= 1; i-- {
		if e, ok := mem.get(w.prefixes[i-1], now); ok && e.IsDir && e.ID != "" {
			w.parent, w.start = e.ID, i
			break
		}
	}
	if store != nil {
		getCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		rows, err := store.GetPaths(getCtx, drive, w.prefixes)
		cancel()
		if err == nil && len(rows) > 0 {
			if row, ok := rows[w.normalized]; ok && !row.Entry.IsDir &&
				validFile(row.Entry) &&
				(row.ExpiresAt.IsZero() || now.Before(row.ExpiresAt)) {
				mem.warm(map[string]Entry{w.normalized: row.Entry}, now)
				e := row.Entry
				return w, &e
			}
			for i := len(segments) - 1; i >= 1; i-- {
				row, ok := rows[w.prefixes[i-1]]
				if !ok || !row.Entry.IsDir || row.Entry.ID == "" ||
					(!row.ExpiresAt.IsZero() && !now.Before(row.ExpiresAt)) {
					continue
				}
				mem.warm(map[string]Entry{w.prefixes[i-1]: row.Entry}, now)
				if i > w.start {
					w.parent, w.start = row.Entry.ID, i
				}
				break
			}
		}
	}
	return w, nil
}

// recordLevel notes one walked level for sibling warming.
func (w *resolveWalk) recordLevel(i int, collected []Entry) {
	parentPath := ""
	if i > 0 {
		parentPath = w.prefixes[i-1]
	}
	if len(collected) > pathCachePersistMax {
		collected = collected[:pathCachePersistMax]
	}
	w.levels = append(w.levels, levelSiblings{parentPath: parentPath, entries: collected})
}

// notFound handles a missing segment: a cached prefix that no
// longer resolves is dropped so the next attempt re-walks from a
// higher level instead of failing forever.
func (w *resolveWalk) notFound(ctx context.Context, i int) {
	if i == w.start && w.start > 0 {
		w.invalidate(ctx, w.prefixes[w.start-1])
	}
}

func (w *resolveWalk) invalidate(ctx context.Context, path string) {
	w.mem.delete(path)
	if w.store != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = w.store.DeletePaths(delCtx, w.drive, []string{path})
		cancel()
	}
}

// finish warms both layers from the walk: resolved prefixes plus
// siblings (last level in memory for next-episode, every level
// persisted for next-title/root hits).
func (w *resolveWalk) finish(ctx context.Context) {
	memWarm := map[string]Entry{}
	for path, e := range w.resolved {
		memWarm[path] = e
	}
	if len(w.levels) > 0 {
		last := w.levels[len(w.levels)-1]
		n := 0
		for _, sib := range last.entries {
			if sib.ID == "" || n >= pathCacheSiblingMax {
				continue
			}
			path := sib.Name
			if last.parentPath != "" {
				path = last.parentPath + "/" + sib.Name
			}
			if _, done := memWarm[path]; !done {
				memWarm[path] = sib
				n++
			}
		}
	}
	w.mem.warm(memWarm, w.now)

	if w.store != nil {
		expires := w.now.Add(pathCachePersistTTL)
		seen := map[string]bool{}
		var rows []CachedPath
		add := func(path string, e Entry) {
			if e.ID == "" || seen[path] || len(rows) >= pathCachePersistMax {
				return
			}
			seen[path] = true
			rows = append(rows, CachedPath{
				Drive: w.drive, Path: path, Entry: e, ExpiresAt: expires,
			})
		}
		for _, prefix := range w.prefixes[w.start:] {
			add(prefix, w.resolved[prefix])
		}
		for _, level := range w.levels {
			for _, sib := range level.entries {
				path := sib.Name
				if level.parentPath != "" {
					path = level.parentPath + "/" + sib.Name
				}
				add(path, sib)
			}
		}
		putPathsAsync(w.store, rows)
	}
}

// putPathsWG tracks async persistent-cache writes (tests flush
// via flushPathCacheWrites; production never waits — the
// in-process layer already holds the mapping, and a lost
// write only costs a re-walk after restart).
var putPathsWG sync.WaitGroup

// putPathsAsync persists sibling warming off the Resolve hot
// path: a root walk can warm ~20k rows (100 chunked upserts),
// and that write previously sat between Resolve and the
// DirectURL fetch on first play. Detached context, bounded;
// failures are dropped (best-effort cache). A concurrent
// InvalidatePath delete may land before a queued put and the
// stale row resurrects until TTL/self-heal — same healing
// path as a cross-process write.
func putPathsAsync(store PathCacheStore, rows []CachedPath) {
	if store == nil || len(rows) == 0 {
		return
	}
	putPathsWG.Add(1)
	go func() {
		defer putPathsWG.Done()
		defer func() { _ = recover() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = store.PutPaths(ctx, rows)
	}()
}

// FlushPathCacheWrites blocks until async PutPaths writes
// land (scan-warm completion / shutdown / tests).
func FlushPathCacheWrites() { putPathsWG.Wait() }

func flushPathCacheWrites() { FlushPathCacheWrites() }
