package playback

import "sync/atomic"

// 省流/探活审计计数 (FBZ A2, 2026-12-20).
//
// Audit conclusion, recorded here because it is the premise of
// these counters: the playback path never probes media files —
// there is no ffprobe (or any stream probing) anywhere in
// Tesea. Stream info (resolution/HDR/audio badges, Emby
// MediaStreams) comes solely from the imported media_streams
// probe cache; an unprobed item simply has no stream info and
// the poster badge falls back to filename tokens. What the
// play path DOES spend upstream is direct-URL resolution
// against 115/光鸭， and that is what is counted here: how many
// real plays were served from the in-memory URL cache (zero
// upstream requests), how many went cold, and how many actual
// upstream fetches single-flight + prefetching saved.
//
// Counting rules (all counters are process-lifetime, atomic,
// and reset only by restart; hooks never change cache
// semantics or 风控 throttling):
//
//   - ResolveTotal: real-play resolves of mapped cloud STRMs
//     (origin=play). Local/http/unmapped sources never enter
//     the cache and are not counted; prefetch/warm resolves
//     are counted under Warm*, not here, so the hit rate is
//     the play-path hit rate.
//   - URLCacheHit: plays served from a live positive cache
//     entry (including SWR-stale and prefetch-consumed hits).
//   - URLCacheMiss: plays not served from a positive entry —
//     cold fetch started or an in-flight fetch joined
//     (single-flight). Misses can exceed UpstreamFetch; the
//     difference is single-flight sharing.
//   - URLCacheNegativeHit: plays served a cached failure
//     (negative entry) without touching upstream.
//     Hit+Miss+NegativeHit == ResolveTotal.
//   - UpstreamFetch: fetch() executions, i.e. actual drive
//     ResolveURL attempts (cold plays, prefetch/warm, SWR
//     refreshes). A drive adapter's internal self-heal retry
//     is part of the same fetch and not counted separately.
//   - WarmTotal = WarmPlaybackInfo + WarmPrefetchNext:
//     background warming attempts. PlaybackInfo warming counts
//     both drives (115 path-only warm and 光鸭 direct-URL
//     prefetch); next-episode Prefetch counts at resolve entry.
//     Scan-time path-cache warming (WarmGuangya/Warm115) is
//     NOT included — it already reports its own WarmStats per
//     run and never fetches a signed URL.
//   - PrefetchHit: plays served from a prefetched entry or by
//     joining a prefetch fetch (subset of Hit+Miss).
//   - SWRRefresh: background early-refresh fetches started
//     from a stale-but-valid hit.
//   - ResolveFailed: real plays that returned ActionFailed
//     (cold failure, negative hit, or wait timeout). Prefetch
//     failures are not counted (they never block a play).
type resolverStats struct {
	resolveTotal   atomic.Int64
	urlCacheHit    atomic.Int64
	urlCacheMiss   atomic.Int64
	urlCacheNegHit atomic.Int64
	upstreamFetch  atomic.Int64
	warmPlayback   atomic.Int64
	warmPrefetch   atomic.Int64
	prefetchHit    atomic.Int64
	swrRefresh     atomic.Int64
	resolveFailed  atomic.Int64
}

// Stats is a point-in-time snapshot of the 省流 audit counters
// (see resolverStats for the counting rules). JSON field names
// are the audit API contract (env-check media_coverage extra).
type Stats struct {
	ResolveTotal        int64   `json:"resolve_total"`
	URLCacheHit         int64   `json:"url_cache_hit"`
	URLCacheMiss        int64   `json:"url_cache_miss"`
	URLCacheNegativeHit int64   `json:"url_cache_negative_hit"`
	UpstreamFetch       int64   `json:"upstream_fetch"`
	WarmTotal           int64   `json:"warm_total"`
	WarmPlaybackInfo    int64   `json:"warm_playbackinfo"`
	WarmPrefetchNext    int64   `json:"warm_prefetch_next"`
	PrefetchHit         int64   `json:"prefetch_hit"`
	SWRRefresh          int64   `json:"swr_refresh"`
	ResolveFailed       int64   `json:"resolve_failed"`
	CacheEntries        int     `json:"cache_entries"`
	CacheHitRate        float64 `json:"cache_hit_rate"` // URLCacheHit/ResolveTotal, 0 when no plays yet
}

// Stats returns the current audit counters. Safe for
// concurrent use; each counter is read atomically (the
// snapshot is not transactional across counters, which is
// fine for an audit readout).
func (r *Resolver) Stats() Stats {
	s := Stats{
		ResolveTotal:        r.stats.resolveTotal.Load(),
		URLCacheHit:         r.stats.urlCacheHit.Load(),
		URLCacheMiss:        r.stats.urlCacheMiss.Load(),
		URLCacheNegativeHit: r.stats.urlCacheNegHit.Load(),
		UpstreamFetch:       r.stats.upstreamFetch.Load(),
		WarmPlaybackInfo:    r.stats.warmPlayback.Load(),
		WarmPrefetchNext:    r.stats.warmPrefetch.Load(),
		PrefetchHit:         r.stats.prefetchHit.Load(),
		SWRRefresh:          r.stats.swrRefresh.Load(),
		ResolveFailed:       r.stats.resolveFailed.Load(),
		CacheEntries:        r.CacheLen(),
	}
	s.WarmTotal = s.WarmPlaybackInfo + s.WarmPrefetchNext
	if s.ResolveTotal > 0 {
		s.CacheHitRate = float64(s.URLCacheHit) / float64(s.ResolveTotal)
	}
	return s
}

// resolveOrigin distinguishes who asked for a resolution, for
// the warm counters. prefetch semantics (negative-cache
// exemption, prefetched marking) are origin != originPlay.
type resolveOrigin int

const (
	originPlay             resolveOrigin = iota
	originPrefetchNext                   // Prefetch(): next-episode warming
	originWarmPlaybackInfo               // WarmPlaybackInfo(): 光鸭 direct-URL prefetch
)
