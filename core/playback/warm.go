package playback

import (
	"context"
	"strings"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/drives"
)

// KeyScanWarmGuangya gates scan-time warming of the persistent
// Guangya path cache (scan_warm_guangya_cache, default ON).
//
// Default-on rationale: warming is read-only directory listing at
// batch priority (the serial gate keeps the existing 0.35s batch
// start spacing and playback preempts it; PageConcurrency is a
// playback-only knob and is untouched), bounded per scan, and
// skips paths already in the persistent cache, so a steady-state
// scan costs ~zero Guangya requests. The payoff is first-play:
// without it a restart/cold cache re-walks huge roots segment by
// segment (~24s measured) on the play path. Turn it off only to
// freeze all scan-triggered Guangya traffic (风控排查时).
const KeyScanWarmGuangya = "scan_warm_guangya_cache"

const (
	// scanWarmMaxResolve bounds directory resolves per warm run
	// (one run per scanned root). Each resolve is normally one
	// small-directory listing after the first root walk persists
	// root siblings, so 300 ≈ 300 batch-spaced list requests
	// (~2min background) worst case; the rest defer to the next
	// scan (newest items first, so deferral hits the cold tail).
	scanWarmMaxResolve = 300
	// scanWarmFailStreak aborts a run after this many consecutive
	// failures: a wrong mapping / dead session must not burn the
	// whole cap paging directories that will never resolve.
	// Throttle/auth/manual errors abort immediately (风控口径:
	// stop, never retry into a limit).
	scanWarmFailStreak = 5
	// scanWarmCacheChunk bounds one GetPaths ANY() lookup.
	scanWarmCacheChunk = 2000
)

// WarmStats counts one WarmGuangya run. Counts only — warming
// never fetches a signed URL, so nothing sensitive can leak into
// logs through these numbers.
type WarmStats struct {
	Candidates int // Guangya cloud paths after mapping + dedupe
	Dirs       int // parent directories (one representative each)
	Cached     int // representatives already in the persistent cache
	Resolved   int // representatives resolved this run (siblings persisted too)
	Failed     int // representatives that failed to resolve
	Deferred   int // representatives left for a later scan (cap/abort)
	Aborted    bool
	AbortKind  string // drives.Kind of the aborting error, if any
}

// pathWarmer is implemented by drive adapters that can resolve a
// cloud path to its file_id (warming the path cache) without
// fetching a signed direct URL.
type pathWarmer interface {
	WarmPath(ctx context.Context, cloudPath string) error
}

// ScanWarmEnabled reports the scan_warm_guangya_cache setting
// (default on; see KeyScanWarmGuangya).
func (r *Resolver) ScanWarmEnabled(ctx context.Context) bool {
	v := strings.TrimSpace(r.setting(ctx, KeyScanWarmGuangya, "1"))
	return boolx.Parse(v, true)
}

// WarmGuangya batch-warms the persistent Guangya path cache for
// STRM sources (scan-time preheat). Sources are mapped through the
// same rules as playback; non-Guangya sources are ignored. Paths
// are grouped by parent directory and only one representative per
// directory is resolved — Resolve persists the directory's
// siblings (and every ancestor level's siblings) into
// guangya_path_cache, so one resolve covers the whole season /
// movie folder and the shared roots above it.
//
// Representatives already in the persistent cache are skipped
// (idempotent across scans; the 7d TTL expiry re-warms gradually
// under the same per-run cap). Resolution is sequential at batch
// priority: the drives serial gate applies the existing batch
// start spacing and lets playback jump ahead, so warming never
// widens the request start rate and never slows a play. Failures
// are counted, never returned: warming must not fail a scan.
func (r *Resolver) WarmGuangya(ctx context.Context, sources []string) WarmStats {
	var stats WarmStats
	if !r.ScanWarmEnabled(ctx) || len(sources) == 0 {
		return stats
	}
	// Serialize warm runs (concurrent root scans): the second run
	// then mostly cache-skips instead of duplicating resolves.
	r.warmMu.Lock()
	defer r.warmMu.Unlock()

	seen := map[string]bool{}
	seenDir := map[string]bool{}
	var reps []string
	for _, source := range sources {
		if IsHTTPURL(source) {
			continue
		}
		mapped, ok := r.mapSource(ctx, source)
		if !ok || mapped.Drive != DriveGuangya || seen[mapped.CloudPath] {
			continue
		}
		seen[mapped.CloudPath] = true
		stats.Candidates++
		dir := mapped.CloudPath
		if i := strings.LastIndex(dir, "/"); i >= 0 {
			dir = dir[:i]
		} else {
			dir = ""
		}
		if seenDir[dir] {
			continue
		}
		seenDir[dir] = true
		reps = append(reps, mapped.CloudPath)
	}
	stats.Dirs = len(reps)
	if len(reps) == 0 {
		return stats
	}
	if !r.guangyaConfigured(ctx) {
		// No login state: stay silent (counts only) instead of
		// logging an auth failure per scan.
		stats.Aborted = true
		stats.AbortKind = string(drives.KindNotConfigured)
		stats.Deferred = len(reps)
		return stats
	}
	drv, err := r.drive(ctx, DriveGuangya)
	if err != nil {
		stats.Aborted = true
		stats.AbortKind = string(drives.KindOf(err))
		stats.Deferred = len(reps)
		return stats
	}
	warmer, ok := drv.(pathWarmer)
	if !ok {
		// Injected resolver without path warming (tests): nothing
		// to warm through it.
		stats.Aborted = true
		stats.Deferred = len(reps)
		return stats
	}

	cached := r.cachedPaths(ctx, reps)
	failStreak := 0
	for i, rep := range reps {
		if cached[rep] {
			stats.Cached++
			continue
		}
		if stats.Resolved+stats.Failed >= scanWarmMaxResolve {
			stats.Deferred += len(reps) - i
			break
		}
		if ctx.Err() != nil {
			stats.Aborted = true
			stats.Deferred += len(reps) - i
			break
		}
		err := warmer.WarmPath(ctx, rep)
		if err == nil {
			stats.Resolved++
			failStreak = 0
			continue
		}
		stats.Failed++
		failStreak++
		kind := drives.KindOf(err)
		if kind == drives.KindThrottle || kind == drives.KindAuth ||
			kind == drives.KindManual || kind == drives.KindNotConfigured ||
			failStreak >= scanWarmFailStreak {
			stats.Aborted = true
			stats.AbortKind = string(kind)
			stats.Deferred += len(reps) - i - 1
			break
		}
	}
	return stats
}

// cachedPaths reports which of reps already have a live persistent
// cache row. Best-effort: any error means "unknown", and Resolve
// itself re-checks the cache before listing, so a missed skip
// costs at most one cache-hit resolve, never a wrong result.
func (r *Resolver) cachedPaths(ctx context.Context, reps []string) map[string]bool {
	out := map[string]bool{}
	if r.pathCache == nil {
		return out
	}
	now := r.now()
	for start := 0; start < len(reps); start += scanWarmCacheChunk {
		end := start + scanWarmCacheChunk
		if end > len(reps) {
			end = len(reps)
		}
		rows, err := r.pathCache.GetPaths(ctx, DriveGuangya, reps[start:end])
		if err != nil {
			return out
		}
		for path, row := range rows {
			if row.Entry.ID == "" || row.Entry.IsDir {
				continue
			}
			if !row.ExpiresAt.IsZero() && !now.Before(row.ExpiresAt) {
				continue
			}
			out[path] = true
		}
	}
	return out
}

// guangyaConfigured reports whether any Guangya login state is
// available (injected drive, token secrets, or session fallback)
// without building a client or touching the network.
func (r *Resolver) guangyaConfigured(ctx context.Context) bool {
	if drv, ok := r.injected[DriveGuangya]; ok && drv != nil {
		return true
	}
	access := strings.TrimSpace(r.setting(ctx, KeyGuangyaAccessToken, ""))
	refresh := strings.TrimSpace(r.setting(ctx, KeyGuangyaRefreshTok, ""))
	if access == "" && refresh == "" {
		access, refresh = parseGuangyaSession(r.setting(ctx, KeyGuangyaSession, ""))
	}
	return access != "" || refresh != ""
}
