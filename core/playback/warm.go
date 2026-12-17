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

// KeyScanWarm115 gates scan-time warming of the persistent 115
// path cache (scan_warm_115_cache, default ON, independent of
// the Guangya switch so either drive's scan traffic can be
// frozen alone during 风控排查).
//
// Same default-on rationale as Guangya, with tighter bounds for
// 115风控: at most scanWarm115MaxResolve (50) directories per
// run, batch priority only (the client's 0.8s default batch
// start spacing is unchanged and playback preempts), Resolve
// only — never a signed direct URL — and a resolved/cached
// representative only counts when it carries a pickcode, the
// field playback actually needs. Steady state skips cached
// representatives, so a repeat scan costs ~zero 115 requests.
const KeyScanWarm115 = "scan_warm_115_cache"

const (
	// scanWarmMaxResolve bounds Guangya directory resolves per
	// warm run (one run per scanned root). Each resolve is
	// normally one small-directory listing after the first root
	// walk persists root siblings, so 300 ≈ 300 batch-spaced
	// list requests (~2min background) worst case; the rest
	// defer to the next scan (newest items first, so deferral
	// hits the cold tail).
	scanWarmMaxResolve = 300
	// scanWarm115MaxResolve is the deliberately small 115 cap:
	// 50 directories per run. A cold 115 root walk pages huge
	// directories serially (no wave parallelism, 风控口径), so
	// backfill spreads over scans instead of one long burst;
	// newest items first means the cap defers only the cold
	// tail.
	scanWarm115MaxResolve = 50
	// scanWarmFailStreak aborts a Guangya run after this many
	// consecutive failures: a wrong mapping / dead session must
	// not burn the whole cap paging directories that will never
	// resolve. Throttle/auth/manual errors abort immediately
	// (风控口径: stop, never retry into a limit).
	scanWarmFailStreak = 5
	// scanWarm115FailStreak is the tighter 115 breaker: three
	// consecutive failures end the run.
	scanWarm115FailStreak = 3
	// scanWarmCacheChunk bounds one GetPaths ANY() lookup.
	scanWarmCacheChunk = 2000
)

// WarmStats counts one warm run (WarmGuangya / Warm115). Counts
// only — warming never fetches a signed URL, so nothing
// sensitive can leak into logs through these numbers.
type WarmStats struct {
	Candidates int // cloud paths for the drive after mapping + dedupe
	Dirs       int // parent directories (one representative each)
	Cached     int // representatives already in the persistent cache
	Resolved   int // representatives resolved this run (siblings persisted too)
	Failed     int // representatives that failed to resolve
	Deferred   int // representatives left for a later scan (cap/abort)
	Aborted    bool
	AbortKind  string // drives.Kind of the aborting error, if any
}

// pathWarmer is implemented by drive adapters that can resolve a
// cloud path to its file reference (warming the path cache)
// without fetching a signed direct URL.
type pathWarmer interface {
	WarmPath(ctx context.Context, cloudPath string) error
}

// warmConfig parameterizes the shared warm run per drive.
type warmConfig struct {
	drive      string
	maxResolve int
	failStreak int
	configured func(ctx context.Context) bool
	// validCached decides whether a persistent-cache row counts
	// as warmed (115 additionally requires a pickcode).
	validCached func(e drives.Entry) bool
}

// ScanWarmEnabled reports the scan_warm_guangya_cache setting
// (default on; see KeyScanWarmGuangya).
func (r *Resolver) ScanWarmEnabled(ctx context.Context) bool {
	v := strings.TrimSpace(r.setting(ctx, KeyScanWarmGuangya, "1"))
	return boolx.Parse(v, true)
}

// ScanWarm115Enabled reports the scan_warm_115_cache setting
// (default on; see KeyScanWarm115).
func (r *Resolver) ScanWarm115Enabled(ctx context.Context) bool {
	v := strings.TrimSpace(r.setting(ctx, KeyScanWarm115, "1"))
	return boolx.Parse(v, true)
}

// ScanWarmAnyEnabled reports whether either drive's scan warm
// is on (the scanner's launch gate).
func (r *Resolver) ScanWarmAnyEnabled(ctx context.Context) bool {
	return r.ScanWarmEnabled(ctx) || r.ScanWarm115Enabled(ctx)
}

// WarmGuangya batch-warms the persistent Guangya path cache for
// STRM sources (scan-time preheat). See warmDrive for the shared
// mechanics.
func (r *Resolver) WarmGuangya(ctx context.Context, sources []string) WarmStats {
	if !r.ScanWarmEnabled(ctx) {
		return WarmStats{}
	}
	return r.warmDrive(ctx, sources, warmConfig{
		drive:      DriveGuangya,
		maxResolve: scanWarmMaxResolve,
		failStreak: scanWarmFailStreak,
		configured: r.guangyaConfigured,
		validCached: func(e drives.Entry) bool {
			return e.ID != "" && !e.IsDir
		},
	})
}

// Warm115 batch-warms the persistent 115 path cache for STRM
// sources (scan-time preheat): Resolve only, never a direct
// URL, at most 50 directories per run, pickcode-validated, with
// the tighter 115 circuit breaker. See warmDrive.
func (r *Resolver) Warm115(ctx context.Context, sources []string) WarmStats {
	if !r.ScanWarm115Enabled(ctx) {
		return WarmStats{}
	}
	return r.warmDrive(ctx, sources, warmConfig{
		drive:      Drive115,
		maxResolve: scanWarm115MaxResolve,
		failStreak: scanWarm115FailStreak,
		configured: r.p115Configured,
		validCached: func(e drives.Entry) bool {
			// A cached row without a pickcode cannot fetch a
			// direct URL; re-resolve instead of skipping.
			return e.ID != "" && !e.IsDir && e.Pickcode != ""
		},
	})
}

// warmDrive is the shared scan-warm run. Sources are mapped
// through the same rules as playback; other drives' sources are
// ignored. Paths are grouped by parent directory and only one
// representative per directory is resolved — Resolve persists
// the directory's siblings (and every ancestor level's siblings)
// into the persistent path cache, so one resolve covers the
// whole season / movie folder and the shared roots above it.
//
// Representatives already in the persistent cache are skipped
// (idempotent across scans; the 7d TTL expiry re-warms gradually
// under the same per-run cap). Resolution is sequential at batch
// priority: the drives serial gate applies the existing batch
// start spacing and lets playback jump ahead, so warming never
// widens the request start rate and never slows a play. The
// circuit breaker aborts the run immediately on
// throttle/auth/manual/not-configured errors and after
// cfg.failStreak consecutive failures. Failures are counted,
// never returned: warming must not fail a scan.
func (r *Resolver) warmDrive(ctx context.Context, sources []string, cfg warmConfig) WarmStats {
	var stats WarmStats
	if len(sources) == 0 {
		return stats
	}
	// Serialize warm runs (concurrent root scans, and the
	// Guangya/115 pair of one scan): the second run then mostly
	// cache-skips instead of duplicating resolves.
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
		if !ok || mapped.Drive != cfg.drive || seen[mapped.CloudPath] {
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
	if !cfg.configured(ctx) {
		// No login state: stay silent (counts only) instead of
		// logging an auth failure per scan.
		stats.Aborted = true
		stats.AbortKind = string(drives.KindNotConfigured)
		stats.Deferred = len(reps)
		return stats
	}
	drv, err := r.drive(ctx, cfg.drive)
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

	cached := r.cachedPaths(ctx, cfg, reps)
	failStreak := 0
	for i, rep := range reps {
		if cached[rep] {
			stats.Cached++
			continue
		}
		if stats.Resolved+stats.Failed >= cfg.maxResolve {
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
			failStreak >= cfg.failStreak {
			stats.Aborted = true
			stats.AbortKind = string(kind)
			stats.Deferred += len(reps) - i - 1
			break
		}
	}
	return stats
}

// cachedPaths reports which of reps already have a live
// persistent cache row valid for playback on this drive.
// Best-effort: any error means "unknown", and Resolve itself
// re-checks the cache before listing, so a missed skip costs at
// most one cache-hit resolve, never a wrong result.
func (r *Resolver) cachedPaths(ctx context.Context, cfg warmConfig, reps []string) map[string]bool {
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
		rows, err := r.pathCache.GetPaths(ctx, cfg.drive, reps[start:end])
		if err != nil {
			return out
		}
		for path, row := range rows {
			if !cfg.validCached(row.Entry) {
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

// p115Configured reports whether 115 login state is available
// (injected drive or cookie secret) without building a client
// or touching the network.
func (r *Resolver) p115Configured(ctx context.Context) bool {
	if drv, ok := r.injected[Drive115]; ok && drv != nil {
		return true
	}
	return strings.TrimSpace(r.setting(ctx, KeyP115Cookie, "")) != ""
}
