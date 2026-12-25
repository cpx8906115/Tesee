// Package playback resolves existing STRM sources to signed
// cloud-drive direct URLs for 302 playback.
//
// Stock STRM contents are Tesee-internal mount paths
// (/CloudNAS/115open/..., /CloudNAS/光鸭云盘/..., plus the /media
// aliases). They are mapped to (drive, cloud path) by mapping rules
// (built-in defaults, optionally overridden/extended by the
// mappings_json setting, same shape as Tesee), then resolved through
// the core/drives clients: 115 Resolve+DirectURL (URL
// bound to the fetching UA) and 光鸭 Resolve+DirectURL (UA-free).
// Login state is read from settings secrets on every resolve
// (p115_cookie, guangya_access_token / guangya_refresh_token, with a
// guangya_session JSON fallback). This package never writes to a
// cloud drive, but a Guangya token rotation IS persisted back to
// settings (drives.PersistGuangyaTokens, when the settings store
// supports SetSecret): the old read-only stance let a playback
// rotation silently invalidate the stored refresh token, killing
// archive login later (2026-12-18 audit P1-2).
//
// Direct URLs are cached in memory with single-flight merging:
// cache key = drive + cloud path + UA hash (光鸭 keys are UA-free,
// its signed URLs do not bind UA). TTL is min(link TTL, the
// url_cache_expire setting, default 259200s = 3 days); a link with
// unknown TTL caches for 20 minutes, mirroring Tesee. A hit inside
// the stale-while-revalidate window (the last slice of the TTL,
// see refreshLead) serves the still-valid cached URL immediately
// and refreshes it in the background, single-flight; a failed
// refresh keeps the old URL until its hard expiry and backs off
// before the next early attempt instead of negative-caching over
// a working link. Media bytes are never proxied here — the caller
// 302-redirects to Decision.URL.
package playback

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/drives"
)

// Drive names used in mappings and cache keys.
const (
	Drive115     = "115"
	DriveGuangya = "guangya"
	DriveHTTP    = "http"
)

// Actions of a Decision.
const (
	ActionRedirect = "redirect" // URL ready: 302 to it
	ActionProxy    = "proxy"    // not a cloud STRM: caller serves local file
	ActionFailed   = "failed"   // mapped cloud path but resolution failed
)

// Setting keys read by this package (Guangya rotations are
// written back, see package doc).
const (
	KeyP115Cookie         = "p115_cookie"
	KeyGuangyaAccessToken = "guangya_access_token"
	KeyGuangyaRefreshTok  = "guangya_refresh_token"
	KeyGuangyaSession     = "guangya_session" // JSON fallback {access_token,refresh_token}
	KeyMappingsJSON       = "mappings_json"
	KeyUAStrategy         = "ua_strategy" // client (default) | fixed
	KeyUAFixed            = "ua_fixed"
	KeyURLCacheExpire     = "url_cache_expire" // seconds, default 259200 (3d)
	KeyPrefetchNext       = "prefetch_next_episode"
	KeyDriveMinInterval   = "drive_min_interval_sec" // seconds, floor 0.3
)

// BrowserUA is the fallback fetching UA when the client sends none
// (same string the drives clients default to).
const BrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

const (
	// unknownTTLDefault caches links whose TTL the drive did not
	// report (Tesee: 1200s — 光鸭 links live ~15min, 115 ~17d).
	unknownTTLDefault = 20 * time.Minute
	// defaultFetchTimeout bounds one cold resolution wait. 光鸭
	// segment-by-segment path walks under throttling can take
	// 70s+; the fetch itself continues in the background past the
	// wait timeout and still populates the cache.
	defaultFetchTimeout = 90 * time.Second
	// defaultExpire caps the cached TTL when url_cache_expire is
	// unset: 3 days (was 1). 115 links live ~17 days, so the cap
	// — not the link — was forcing a cold re-resolve on the play
	// path every day; SWR early refresh (below) now renews the
	// entry before the cap bites, and a link the drive reports a
	// shorter TTL for (光鸭 ~15min) still expires on its own TTL.
	// An explicit url_cache_expire setting still wins either way.
	defaultExpire = 3 * 24 * time.Hour
	// swrRefreshMaxLead caps how early SWR refresh may start, so
	// a user-raised expire cap (e.g. 30d) does not refresh days
	// ahead of expiry; swrRefreshMinLead floors it so a short
	// TTL still leaves room for a slow cold walk to finish
	// before hard expiry (bounded by half the TTL, see
	// refreshLead).
	swrRefreshMaxLead = 12 * time.Hour
	swrRefreshMinLead = time.Minute
	// swrBackoffMax caps the exponential retry backoff after a
	// failed early refresh (base = negativeTTL tier).
	swrBackoffMax = 30 * time.Minute
)

// refreshLead is the stale-while-revalidate window at the tail
// of a cached TTL: the last tenth, floored at swrRefreshMinLead
// (but never more than half the TTL) and capped at
// swrRefreshMaxLead. 3d TTL → refresh from 7.2h before expiry;
// unknown-TTL 20m → 2m; a 10m 光鸭 link → 1m.
func refreshLead(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return 0
	}
	lead := ttl / 10
	if lead < swrRefreshMinLead {
		lead = swrRefreshMinLead
	}
	if lead > ttl/2 {
		lead = ttl / 2
	}
	if lead > swrRefreshMaxLead {
		lead = swrRefreshMaxLead
	}
	return lead
}

// refreshBackoff is the wait before the next SWR attempt after
// fails consecutive early-refresh failures: the negativeTTL tier
// for the error kind, doubled per failure, capped at
// swrBackoffMax. Throttle/auth therefore quiet down for minutes
// (风控口径) while a transient network blip retries in seconds —
// the old link keeps serving throughout, so backing off costs
// nothing but freshness.
func refreshBackoff(err error, fails int) time.Duration {
	backoff := negativeTTL(err)
	for i := 1; i < fails && backoff < swrBackoffMax; i++ {
		backoff *= 2
	}
	if backoff > swrBackoffMax {
		backoff = swrBackoffMax
	}
	return backoff
}

// Settings is the subset of store.Settings used here.
// *store.Settings satisfies it.
type Settings interface {
	Get(ctx context.Context, key, def string) (string, error)
}

// MappingRule maps a STRM source prefix to a drive cloud path:
// cloudPath = To + strings.TrimPrefix(source, From).
type MappingRule struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Drive string `json:"drive"`
}

// DefaultMappings are Tesee's built-in rules: the /CloudNAS logical
// mount forms and the /media library forms. /media/光鸭云盘 is the
// media-folder alias, so it gains the media/ prefix; the historical
// /CloudNAS/光鸭云盘/媒体 form normalises the same way.
func DefaultMappings() []MappingRule {
	return []MappingRule{
		{From: "/CloudNAS/115open/", To: "", Drive: Drive115},
		{From: "/media/115open/", To: "", Drive: Drive115},
		{From: "/CloudNAS/光鸭云盘/媒体/", To: "media/", Drive: DriveGuangya},
		{From: "/CloudNAS/光鸭云盘/", To: "", Drive: DriveGuangya},
		{From: "/media/光鸭云盘/", To: "media/", Drive: DriveGuangya},
	}
}

// ParseMappings parses a mappings_json setting value; invalid
// entries are skipped (Tesee behaviour).
func ParseMappings(raw string) []MappingRule {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var items []MappingRule
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil
	}
	out := items[:0]
	for _, r := range items {
		if r.From == "" || (r.Drive != Drive115 && r.Drive != DriveGuangya) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// MappedPath is a source path resolved to a drive + cloud path.
type MappedPath struct {
	Drive     string
	CloudPath string
}

// MapSource maps source through rules (longest prefix wins).
// ok=false when no rule matches or the remainder is empty.
func MapSource(source string, rules []MappingRule) (MappedPath, bool) {
	source = strings.ReplaceAll(strings.TrimSpace(source), "\\", "/")
	if source == "" {
		return MappedPath{}, false
	}
	var best *MappingRule
	bestPrefix := ""
	for i := range rules {
		prefix := strings.ReplaceAll(rules[i].From, "\\", "/")
		// Boundary match: a custom rule without a trailing
		// slash (/media/115open) must not claim a sibling tree
		// (/media/115open2/...) and resolve it on the wrong drive.
		if !strings.HasPrefix(source, prefix) {
			continue
		}
		if !strings.HasSuffix(prefix, "/") && len(source) > len(prefix) &&
			source[len(prefix)] != '/' {
			continue
		}
		if len(prefix) > len(bestPrefix) {
			best = &rules[i]
			bestPrefix = prefix
		}
	}
	if best == nil {
		return MappedPath{}, false
	}
	rest := strings.TrimPrefix(source[len(bestPrefix):], "/")
	cloud := strings.Trim(strings.ReplaceAll(best.To, "\\", "/")+rest, "/")
	if cloud == "" {
		return MappedPath{}, false
	}
	// A crafted STRM (../ segments) must not escape the mapped
	// cloud root into another tree on the same drive.
	for _, seg := range strings.Split(cloud, "/") {
		if seg == ".." || seg == "." {
			return MappedPath{}, false
		}
	}
	return MappedPath{Drive: best.Drive, CloudPath: cloud}, true
}

// IsHTTPURL reports whether source is already a direct URL.
func IsHTTPURL(source string) bool {
	s := strings.ToLower(strings.TrimSpace(source))
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// Decision is the outcome of one Resolve.
type Decision struct {
	Action      string // redirect | proxy | failed
	URL         string // redirect target when Action == redirect
	Drive       string // 115 | guangya | http | ""
	CloudPath   string
	CacheHit    bool
	PrefetchHit bool // served from a prefetch (or joined its fetch)
	// Stale marks a hit inside the SWR window: the URL is still
	// valid but a background early refresh was due (started, in
	// flight, or backing off after a failure).
	Stale bool
	Err   error // resolution failure when Action == failed
}

// DriveResolver fetches a signed direct URL for one cloud path.
// ua is the effective fetching UA (115 binds the URL to it).
// prefetch marks background warming (batch priority is the
// implementation's choice; the settings-backed adapters keep
// playback priority so a joined play request is never slowed).
type DriveResolver interface {
	ResolveURL(ctx context.Context, cloudPath, ua string, prefetch bool) (drives.DirectURL, error)
}

// Options configures a Resolver. Zero values get production
// defaults; tests inject Drives mocks and a fake clock.
type Options struct {
	Settings Settings
	Logger   *slog.Logger
	// Drives overrides the settings-backed drive adapters by name
	// ("115" / "guangya"). Injected drives bypass secret loading.
	Drives map[string]DriveResolver
	// Pool enables the persistent Guangya path cache
	// (guangya_path_cache in PG, 7d TTL): without it a restart's
	// first play re-walks huge directories (~24s cold).
	Pool *pgxpool.Pool
	// PathCache overrides the Pool-backed cache (tests).
	PathCache drives.PathCacheStore
	// GuangyaConfig, when set, templates the settings-backed
	// Guangya client (tests point BaseURL at a mock and zero the
	// request spacing). Access/refresh tokens and PathCache
	// always come from settings/Pool and override the template;
	// production leaves it nil, keeping client defaults
	// (batch 0.35s / playback 0.1s spacing, PageConcurrency 4).
	GuangyaConfig *drives.GuangyaConfig
	// Now overrides the clock (tests).
	Now func() time.Time
	// FetchTimeout bounds how long Resolve waits for a cold fetch
	// (the fetch continues in background). 0 = 90s, <0 = no bound
	// beyond ctx.
	FetchTimeout time.Duration
	// DefaultExpire caps cache TTL when url_cache_expire is unset.
	// 0 = 259200s (3 days).
	DefaultExpire time.Duration
}

type cacheEntry struct {
	url        string
	expiresAt  time.Time
	prefetched bool
	// refreshAt opens the SWR window: a hit at/after it serves
	// url immediately and triggers one background early refresh.
	// retryAt/refreshFails carry the failure backoff: a failed
	// refresh keeps this entry (never negative-caches over a
	// still-valid link) and suppresses further early attempts
	// until retryAt. Zero on negative entries.
	refreshAt    time.Time
	retryAt      time.Time
	refreshFails int
	// err marks a negative entry: a failed resolution cached
	// briefly (tiered by error kind, see negativeTTL) so a
	// player retrying the stream in a loop does not re-walk
	// the cloud directory on every attempt.
	err error
}

// negativeTTL tiers failure caching by kind: definitive
// absence/invalidity longest, credential problems until a
// re-login (which rebuilds the client and drops negatives),
// throttle a full minute of quiet, transient network/unknown
// just long enough to absorb a retry burst.
func negativeTTL(err error) time.Duration {
	switch drives.KindOf(err) {
	case drives.KindNotFound, drives.KindInvalid:
		return 5 * time.Minute
	case drives.KindAuth, drives.KindNotConfigured, drives.KindManual:
		return time.Minute
	case drives.KindThrottle:
		return time.Minute
	default: // network / unknown / timeout
		return 15 * time.Second
	}
}

type inflightCall struct {
	done     chan struct{}
	url      string
	err      error
	prefetch bool // fetch was started by a prefetch
	refresh  bool // SWR early refresh of a still-valid entry
}

type clientEntry struct {
	secretHash string
	resolver   DriveResolver
}

// Resolver resolves STRM sources to direct URLs with caching,
// single-flight merging and next-episode prefetch marking.
// Safe for concurrent use.
type Resolver struct {
	settings     Settings
	log          *slog.Logger
	injected     map[string]DriveResolver
	pathCache    drives.PathCacheStore
	guangyaCfg   *drives.GuangyaConfig
	now          func() time.Time
	fetchTimeout time.Duration
	defExpire    time.Duration
	// warmMu serializes scan-time cache warming runs.
	warmMu sync.Mutex
	// stats are the 省流 audit counters (stats.go).
	stats resolverStats

	mapMu    sync.Mutex
	mapRaw   string
	mapRules []MappingRule
	mapValid bool

	mu       sync.Mutex
	cache    map[string]cacheEntry
	inflight map[string]*inflightCall
	clients  map[string]*clientEntry
}

// New builds a settings-backed resolver.
func New(settings Settings, log *slog.Logger) *Resolver {
	return NewWithOptions(Options{Settings: settings, Logger: log})
}

func NewWithOptions(opts Options) *Resolver {
	r := &Resolver{
		settings:     opts.Settings,
		log:          opts.Logger,
		injected:     opts.Drives,
		pathCache:    opts.PathCache,
		guangyaCfg:   opts.GuangyaConfig,
		now:          opts.Now,
		fetchTimeout: opts.FetchTimeout,
		defExpire:    opts.DefaultExpire,
		cache:        map[string]cacheEntry{},
		inflight:     map[string]*inflightCall{},
		clients:      map[string]*clientEntry{},
	}
	if r.pathCache == nil && opts.Pool != nil {
		r.pathCache = newPGPathCache(opts.Pool, r.log)
	}
	if r.log == nil {
		r.log = slog.Default()
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.fetchTimeout == 0 {
		r.fetchTimeout = defaultFetchTimeout
	}
	if r.defExpire <= 0 {
		r.defExpire = defaultExpire
	}
	return r
}

func (r *Resolver) setting(ctx context.Context, key, def string) string {
	if r.settings == nil {
		return def
	}
	v, err := r.settings.Get(ctx, key, def)
	if err != nil {
		return def
	}
	return v
}

// batchSettings is the optional GetMany fast path
// (*store.Settings implements it): one query for all keys a
// resolve needs instead of one Get per key on every play
// (mappings + UA strategy, then secrets + expire cap in
// fetch). Missing keys are absent from the map.
type batchSettings interface {
	GetMany(ctx context.Context, keys []string) (map[string]string, error)
}

func (r *Resolver) settingsMany(ctx context.Context, keys ...string) map[string]string {
	out := map[string]string{}
	if r.settings == nil {
		return out
	}
	if bs, ok := r.settings.(batchSettings); ok {
		if vals, err := bs.GetMany(ctx, keys); err == nil {
			return vals
		}
	}
	for _, k := range keys {
		if v, err := r.settings.Get(ctx, k, ""); err == nil && v != "" {
			out[k] = v
		}
	}
	return out
}

// EffectiveUA applies the ua_strategy setting: "client" (default)
// fetches with the playback client's real UA so the 115 URL binding
// matches the eventual stream request; "fixed" uses ua_fixed (or
// the browser UA) — only for clients with unstable UAs, since a
// mismatch can 403 on 115.
func (r *Resolver) EffectiveUA(ctx context.Context, clientUA string) string {
	return effectiveUA(r.settingsMany(ctx, KeyUAStrategy, KeyUAFixed), clientUA)
}

func effectiveUA(vals map[string]string, clientUA string) string {
	if strings.EqualFold(strings.TrimSpace(vals[KeyUAStrategy]), "fixed") {
		if fixed := strings.TrimSpace(vals[KeyUAFixed]); fixed != "" {
			return fixed
		}
		return BrowserUA
	}
	if ua := strings.TrimSpace(clientUA); ua != "" {
		return ua
	}
	return BrowserUA
}

// PrefetchEnabled reports the prefetch_next_episode setting
// (default on, as in Tesee).
func (r *Resolver) PrefetchEnabled(ctx context.Context) bool {
	v := strings.TrimSpace(r.setting(ctx, KeyPrefetchNext, "1"))
	return boolx.Parse(v, true)
}

var defaultMappings = DefaultMappings()

// mapSource applies configured mappings first, then defaults.
// The parsed rules are cached keyed by the raw setting value:
// mapSource runs on every Mapped/Resolve call, and re-parsing
// the mappings JSON (plus rebuilding the defaults slice) each
// time was pure waste. A settings edit changes the raw value
// and re-parses exactly once.
func (r *Resolver) mapSource(ctx context.Context, source string) (MappedPath, bool) {
	return r.mapSourceRaw(r.setting(ctx, KeyMappingsJSON, ""), source)
}

func (r *Resolver) mapSourceRaw(raw, source string) (MappedPath, bool) {
	r.mapMu.Lock()
	if !r.mapValid || r.mapRaw != raw {
		r.mapRaw, r.mapRules, r.mapValid = raw, ParseMappings(raw), true
	}
	rules := r.mapRules
	r.mapMu.Unlock()
	if len(rules) > 0 {
		if m, ok := MapSource(source, rules); ok {
			return m, true
		}
	}
	return MapSource(source, defaultMappings)
}

// Resolve turns one STRM source into a Decision. It never returns
// an error: failures ride in Decision.Err with Action=failed, and
// unmapped sources return Action=proxy for local serving.
func (r *Resolver) Resolve(ctx context.Context, source, clientUA string) Decision {
	return r.resolve(ctx, source, clientUA, originPlay)
}

// Prefetch warms the cache for source (next episode) in the
// background and marks the entry so the eventual play counts as a
// prefetch hit. It returns immediately; failures are only logged.
func (r *Resolver) Prefetch(ctx context.Context, source, clientUA string) {
	if IsHTTPURL(source) || strings.TrimSpace(source) == "" {
		return
	}
	go func() {
		defer logx.Recover(r.log, "playback-prefetch")
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*defaultFetchTimeout)
		defer cancel()
		d := r.resolve(bg, source, clientUA, originPrefetchNext)
		if d.Action == ActionFailed {
			r.log.Debug("playback prefetch failed", "drive", d.Drive,
				"path", d.CloudPath, "err", d.Err)
		}
	}()
}

func (r *Resolver) resolve(ctx context.Context, source, clientUA string, origin resolveOrigin) Decision {
	prefetch := origin != originPlay
	source = strings.TrimSpace(source)
	if source == "" {
		return Decision{Action: ActionProxy}
	}
	if IsHTTPURL(source) {
		return Decision{Action: ActionRedirect, URL: source, Drive: DriveHTTP, CloudPath: source}
	}
	vals := r.settingsMany(ctx, KeyMappingsJSON, KeyUAStrategy, KeyUAFixed)
	mapped, ok := r.mapSourceRaw(vals[KeyMappingsJSON], source)
	if !ok {
		return Decision{Action: ActionProxy}
	}
	ua := effectiveUA(vals, clientUA)
	key := cacheKey(mapped.Drive, mapped.CloudPath, ua)
	// 省流 audit counters (stats.go): plays and warming are
	// counted separately so the hit rate is the play path's.
	switch origin {
	case originPlay:
		r.stats.resolveTotal.Add(1)
	case originPrefetchNext:
		r.stats.warmPrefetch.Add(1)
	case originWarmPlaybackInfo:
		// Counted by WarmPlaybackInfo itself (it also covers
		// the 115 path-only warm, which never reaches here).
	}

	r.mu.Lock()
	if e, hit := r.cache[key]; hit {
		now := r.now()
		if now.Before(e.expiresAt) {
			if e.err != nil {
				r.mu.Unlock()
				if !prefetch {
					r.stats.urlCacheNegHit.Add(1)
					r.stats.resolveFailed.Add(1)
				}
				return Decision{Action: ActionFailed, Drive: mapped.Drive,
					CloudPath: mapped.CloudPath, CacheHit: true, Err: e.err}
			}
			prefetchHit := e.prefetched && !prefetch
			if prefetchHit {
				e.prefetched = false // consumed once
				r.cache[key] = e
			}
			// SWR early refresh: inside the refresh window the
			// still-valid URL is served at once and one
			// background fetch renews it (single-flight via
			// inflight; a failed refresh backs off in fetch's
			// publish step). The play never waits for renewal.
			stale := !e.refreshAt.IsZero() && !now.Before(e.refreshAt)
			if stale && !now.Before(e.retryAt) {
				if _, flying := r.inflight[key]; !flying {
					call := &inflightCall{done: make(chan struct{}),
						prefetch: prefetch, refresh: true}
					r.inflight[key] = call
					r.stats.swrRefresh.Add(1)
					go r.fetch(key, mapped, ua, prefetch, call)
				}
			}
			r.mu.Unlock()
			if !prefetch {
				r.stats.urlCacheHit.Add(1)
				if prefetchHit {
					r.stats.prefetchHit.Add(1)
				}
			}
			return Decision{Action: ActionRedirect, URL: e.url, Drive: mapped.Drive,
				CloudPath: mapped.CloudPath, CacheHit: true,
				PrefetchHit: prefetchHit, Stale: stale}
		}
		// Hard expiry: drop the entry and fall through to the
		// cold path — joining an SWR refresh still in flight if
		// there is one, so its result (or failure) is shared
		// instead of starting a second walk.
		delete(r.cache, key)
	}
	if !prefetch {
		r.stats.urlCacheMiss.Add(1)
	}
	call, flying := r.inflight[key]
	if !flying {
		call = &inflightCall{done: make(chan struct{}), prefetch: prefetch}
		r.inflight[key] = call
		go r.fetch(key, mapped, ua, prefetch, call)
	}
	r.mu.Unlock()

	// Wait for the (possibly shared) fetch. On wait timeout the
	// fetch keeps running and still populates the cache.
	waitCtx := ctx
	var cancel context.CancelFunc
	if r.fetchTimeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, r.fetchTimeout)
		defer cancel()
	}
	select {
	case <-call.done:
	case <-waitCtx.Done():
		err := waitCtx.Err()
		if ctx.Err() == nil {
			err = fmt.Errorf("直链解析超时（%s）", r.fetchTimeout)
		}
		if !prefetch {
			r.stats.resolveFailed.Add(1)
		}
		return Decision{Action: ActionFailed, Drive: mapped.Drive,
			CloudPath: mapped.CloudPath, Err: err}
	}
	if call.err != nil {
		if !prefetch {
			r.stats.resolveFailed.Add(1)
		}
		return Decision{Action: ActionFailed, Drive: mapped.Drive,
			CloudPath: mapped.CloudPath, Err: call.err}
	}
	if !prefetch && flying && call.prefetch {
		r.stats.prefetchHit.Add(1)
	}
	return Decision{Action: ActionRedirect, URL: call.url, Drive: mapped.Drive,
		CloudPath:   mapped.CloudPath,
		CacheHit:    flying, // joined someone else's fetch
		PrefetchHit: flying && call.prefetch && !prefetch}
}

// fetch runs one resolution detached from any single caller,
// then publishes to the cache and wakes waiters. It serves both
// cold misses and SWR early refreshes (call.refresh): a refresh
// that fails — or returns an uncacheable link — while the old
// entry is still valid keeps the old URL and records the retry
// backoff on it, so a transient drive failure can never evict a
// working link or turn into a refresh storm.
// fetch runs fetchInner under a panic guard: a panic in a
// drive client must still publish a failure to every waiter
// (close call.done, drop the inflight entry) instead of
// hanging plays and leaking the single-flight slot forever.
func (r *Resolver) fetch(key string, mapped MappedPath, ua string, prefetch bool, call *inflightCall) {
	defer func() {
		if rec := recover(); rec != nil {
			r.log.Error("playback fetch panic", "drive", mapped.Drive,
				"path", mapped.CloudPath, "panic", rec)
			r.mu.Lock()
			if call.err == nil && call.url == "" {
				call.err = fmt.Errorf("直链解析异常中断")
			}
			if r.inflight[key] == call {
				delete(r.inflight, key)
			}
			select {
			case <-call.done: // already published
			default:
				close(call.done)
			}
			r.mu.Unlock()
		}
	}()
	r.fetchInner(key, mapped, ua, prefetch, call)
}

func (r *Resolver) fetchInner(key string, mapped MappedPath, ua string, prefetch bool, call *inflightCall) {
	r.stats.upstreamFetch.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*defaultFetchTimeout)
	defer cancel()
	vals := r.settingsMany(ctx, KeyDriveMinInterval, KeyP115Cookie,
		KeyGuangyaAccessToken, KeyGuangyaRefreshTok, KeyGuangyaSession,
		KeyURLCacheExpire)
	drv, err := r.driveWith(ctx, mapped.Drive, vals)
	var direct drives.DirectURL
	if err == nil {
		direct, err = drv.ResolveURL(ctx, mapped.CloudPath, ua, prefetch)
	}
	if err == nil && direct.URL == "" {
		err = fmt.Errorf("%s 直链响应缺少下载地址（暂时无法确认）", mapped.Drive)
	}

	r.mu.Lock()
	defer r.mu.Unlock() // panic-safe: the fetch guard re-locks to publish
	now := r.now()
	// oldLive: a still-valid positive entry survives this fetch
	// (the SWR case). It is only consulted when this fetch was
	// an early refresh — a cold fetch has no live entry by
	// construction, and an entry invalidated/cleared mid-refresh
	// must not resurrect.
	old, hasOld := r.cache[key]
	oldLive := call.refresh && hasOld && old.err == nil &&
		now.Before(old.expiresAt)
	if err == nil {
		ttl := direct.TTL
		if ttl == 0 {
			ttl = unknownTTLDefault
		}
		// ttl < 0: the drive reported a link expiring inside
		// the safety margin. Caching it for unknownTTLDefault
		// served an expired URL for minutes; serve it once,
		// uncached, and re-resolve next play.
		if expire := r.expireCapVal(vals[KeyURLCacheExpire]); ttl > expire {
			ttl = expire
		}
		if ttl > 0 {
			r.cache[key] = cacheEntry{
				url: direct.URL, expiresAt: now.Add(ttl),
				refreshAt:  now.Add(ttl - refreshLead(ttl)),
				prefetched: prefetch,
			}
			r.sweepCacheLocked()
		} else if oldLive {
			// Uncacheable renewal: the old link outlives the
			// new one, so keep it and back off like a failure
			// instead of re-refreshing on every hit. Joiners
			// past hard expiry still get the fresh URL.
			old.refreshFails++
			old.retryAt = now.Add(refreshBackoff(
				&drives.Error{Kind: drives.KindUnknown}, old.refreshFails))
			r.cache[key] = old
		}
		call.url = direct.URL
	} else {
		call.err = err
		switch {
		case oldLive:
			// Failed early refresh: keep serving the old link
			// until hard expiry; only the backoff state moves.
			old.refreshFails++
			old.retryAt = now.Add(refreshBackoff(err, old.refreshFails))
			r.cache[key] = old
			r.log.Debug("playback swr refresh failed, keeping cached link",
				"drive", mapped.Drive, "path", mapped.CloudPath,
				"fails", old.refreshFails, "err", err)
		case !prefetch:
			// Negative-cache real play failures (tiered); a
			// prefetch failure must not block the imminent play
			// from retrying for real. This also covers a
			// refresh that outlived the old entry: from hard
			// expiry on it is a cold failure like any other.
			r.cache[key] = cacheEntry{
				expiresAt: now.Add(negativeTTL(err)), err: err,
			}
			r.sweepCacheLocked()
		case hasOld && !now.Before(old.expiresAt):
			// Prefetch/refresh failure past hard expiry: drop
			// the dead entry so the next play cold-fetches.
			delete(r.cache, key)
		}
	}
	if r.inflight[key] == call {
		delete(r.inflight, key)
	}
	close(call.done)
}

func (r *Resolver) expireCapVal(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		var secs float64
		if _, err := fmt.Sscanf(raw, "%g", &secs); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return r.defExpire
}

// Invalidate drops one cached URL (e.g. after a client reports a
// 403 on a supposedly fresh link).
func (r *Resolver) Invalidate(ctx context.Context, source, clientUA string) {
	mapped, ok := r.mapSource(ctx, source)
	if !ok {
		return
	}
	key := cacheKey(mapped.Drive, mapped.CloudPath, r.EffectiveUA(ctx, clientUA))
	r.mu.Lock()
	delete(r.cache, key)
	r.mu.Unlock()
}

// maxCacheEntries bounds the in-memory direct-URL cache (each entry
// holds a signed URL string; prefetch + per-UA keys otherwise grow
// it without limit over long uptimes).
const maxCacheEntries = 2000

// sweepCacheLocked drops expired entries and, if still over the
// cap, evicts soonest-to-expire first. Caller holds r.mu.
func (r *Resolver) sweepCacheLocked() {
	if len(r.cache) <= maxCacheEntries {
		return
	}
	now := r.now()
	for k, e := range r.cache {
		if !now.Before(e.expiresAt) {
			delete(r.cache, k)
		}
	}
	for len(r.cache) > maxCacheEntries {
		var oldestKey string
		var oldest time.Time
		for k, e := range r.cache {
			if oldestKey == "" || e.expiresAt.Before(oldest) {
				oldestKey, oldest = k, e.expiresAt
			}
		}
		delete(r.cache, oldestKey)
	}
}

// CacheEntryInfo is one live direct-URL cache entry for the
// admin cache page. The signed URL itself is never exposed.
type CacheEntryInfo struct {
	Key        string
	ExpiresAt  time.Time
	Prefetched bool
	Negative   bool // cached failure, not a usable URL
	Stale      bool // inside the SWR early-refresh window
}

// CacheEntries lists live entries (soonest expiry last),
// pruning expired ones. Backs the admin 直链缓存 page.
func (r *Resolver) CacheEntries() []CacheEntryInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make([]CacheEntryInfo, 0, len(r.cache))
	for k, e := range r.cache {
		if !now.Before(e.expiresAt) {
			delete(r.cache, k)
			continue
		}
		out = append(out, CacheEntryInfo{Key: k, ExpiresAt: e.expiresAt, Prefetched: e.prefetched, Negative: e.err != nil,
			Stale: e.err == nil && !e.refreshAt.IsZero() && !now.Before(e.refreshAt)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.After(out[j].ExpiresAt) })
	if len(out) > 100 {
		out = out[:100]
	}
	return out
}

// ClearCache invalidates every cached direct URL (admin
// 清空缓存); returns how many live entries were dropped.
// In-flight fetches still land and repopulate their entry.
func (r *Resolver) ClearCache() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.cache)
	r.cache = map[string]cacheEntry{}
	return n
}

// CacheLen reports live cache entries (admin/diagnostics).
func (r *Resolver) CacheLen() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	n := 0
	for k, e := range r.cache {
		if now.Before(e.expiresAt) {
			n++
		} else {
			delete(r.cache, k)
		}
	}
	return n
}

// cacheKey mirrors Tesee: drive|cloudPath|uaHash, with 光鸭 keys
// UA-free because its signed URLs do not bind the fetching UA.
func cacheKey(drive, cloudPath, ua string) string {
	if drive == DriveGuangya {
		ua = ""
	}
	sum := sha1.Sum([]byte(ua))
	return drive + "|" + cloudPath + "|" + hex.EncodeToString(sum[:])[:12]
}

// drive returns the resolver for a drive, rebuilding the underlying
// drives client when the stored secret changed since last use (so a
// re-login takes effect without restart, while the client's serial
// gate / throttling state survives across plays).
func (r *Resolver) drive(ctx context.Context, name string) (DriveResolver, error) {
	return r.driveWith(ctx, name, r.settingsMany(ctx, KeyDriveMinInterval,
		KeyP115Cookie, KeyGuangyaAccessToken, KeyGuangyaRefreshTok,
		KeyGuangyaSession))
}

func (r *Resolver) driveWith(ctx context.Context, name string, vals map[string]string) (DriveResolver, error) {
	if drv, ok := r.injected[name]; ok && drv != nil {
		return drv, nil
	}
	minInterval := drives.ParseMinInterval(vals[KeyDriveMinInterval])
	var secretMaterial string
	var build func() DriveResolver
	switch name {
	case Drive115:
		cookie := strings.TrimSpace(vals[KeyP115Cookie])
		secretMaterial = cookie + "\x00" + minInterval.String()
		build = func() DriveResolver {
			return p115Adapter{client: drives.NewP115(drives.P115Config{
				Config: drives.Config{MinInterval: minInterval},
				Cookie: cookie, PathCache: r.pathCache,
			})}
		}
	case DriveGuangya:
		access := strings.TrimSpace(vals[KeyGuangyaAccessToken])
		refresh := strings.TrimSpace(vals[KeyGuangyaRefreshTok])
		if access == "" && refresh == "" {
			access, refresh = parseGuangyaSession(vals[KeyGuangyaSession])
		}
		secretMaterial = access + "\x00" + refresh + "\x00" + minInterval.String()
		build = func() DriveResolver {
			cfg := drives.GuangyaConfig{}
			if r.guangyaCfg != nil {
				cfg = *r.guangyaCfg
			}
			if minInterval > 0 {
				cfg.MinInterval = minInterval
			}
			cfg.AccessToken = access
			cfg.RefreshToken = refresh
			// Persist rotations (P1-2) when settings can
			// store secrets; a Get-only fake (tests) keeps
			// the old in-memory-only behaviour. The next
			// resolve sees the new secret hash and rebuilds
			// the client from the persisted tokens.
			cfg.OnTokens = nil
			if store, ok := r.settings.(drives.SecretStore); ok {
				cfg.OnTokens = drives.PersistGuangyaTokens(store, refresh)
			}
			cfg.PathCache = r.pathCache
			return guangyaAdapter{client: drives.NewGuangya(cfg)}
		}
	default:
		return nil, fmt.Errorf("未知网盘 %q", name)
	}
	sum := sha1.Sum([]byte(secretMaterial))
	hash := hex.EncodeToString(sum[:])

	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.clients[name]; ok && e.secretHash == hash {
		return e.resolver, nil
	}
	drv := build()
	r.clients[name] = &clientEntry{secretHash: hash, resolver: drv}
	// Credential changed (re-login): negative entries for
	// this drive were judged under the old secret.
	for k, e := range r.cache {
		if e.err != nil && strings.HasPrefix(k, name+"|") {
			delete(r.cache, k)
		}
	}
	return drv, nil
}

func parseGuangyaSession(raw string) (access, refresh string) {
	var s struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &s); err != nil {
		return "", ""
	}
	return strings.TrimSpace(s.AccessToken), strings.TrimSpace(s.RefreshToken)
}

// --- drives adapters (read-only: resolve + direct URL only) ---

type p115Adapter struct{ client *drives.P115 }

func (a p115Adapter) ResolveURL(ctx context.Context, cloudPath, ua string, _ bool) (drives.DirectURL, error) {
	// Playback priority even for prefetch: a play request joining
	// this fetch must not queue behind batch work.
	ref, err := a.client.Resolve(ctx, cloudPath, drives.PriorityPlayback)
	if err != nil {
		return drives.DirectURL{}, err
	}
	direct, err := a.client.DirectURL(ctx, ref, ua, drives.PriorityPlayback)
	if err == nil {
		return direct, nil
	}
	// Self-heal (Guangya口径): a not_found/invalid direct-URL
	// failure may mean the path cache points at a
	// deleted/replaced file. Invalidate and re-resolve once;
	// only retry the fetch when the pickcode actually changed.
	if kind := drives.KindOf(err); kind != drives.KindNotFound && kind != drives.KindInvalid {
		return drives.DirectURL{}, err
	}
	a.client.InvalidatePath(ctx, cloudPath)
	fresh, rerr := a.client.Resolve(ctx, cloudPath, drives.PriorityPlayback)
	if rerr != nil || fresh.Pickcode == "" || fresh.Pickcode == ref.Pickcode {
		return drives.DirectURL{}, err
	}
	return a.client.DirectURL(ctx, fresh, ua, drives.PriorityPlayback)
}

// WarmPath resolves cloudPath to its pickcode at batch priority,
// persisting the path and its siblings into the path cache
// (scan-time preheat, see Warm115). It deliberately does not
// fetch a signed direct URL: warming needs only the listing, and
// batch priority keeps the existing 115 start spacing (0.8s
// default) while playback preempts. A resolve that lands without
// a pickcode is useless for playback, so it is reported as a
// failure (counts toward the warm run's circuit breaker) rather
// than warmed silently.
func (a p115Adapter) WarmPath(ctx context.Context, cloudPath string) error {
	ref, err := a.client.Resolve(ctx, cloudPath, drives.PriorityBatch)
	if err != nil {
		return err
	}
	if ref.Pickcode == "" || ref.FileID == "" {
		return &drives.Error{Kind: drives.KindInvalid, Provider: Drive115,
			Message: "115 预热解析缺少 pickcode，无法取直链"}
	}
	return nil
}

type guangyaAdapter struct{ client *drives.Guangya }

func (a guangyaAdapter) ResolveURL(ctx context.Context, cloudPath, _ string, _ bool) (drives.DirectURL, error) {
	ref, err := a.client.Resolve(ctx, cloudPath, drives.PriorityPlayback)
	if err != nil {
		return drives.DirectURL{}, err
	}
	direct, err := a.client.DirectURL(ctx, ref.FileID, drives.PriorityPlayback)
	if err == nil {
		return direct, nil
	}
	// Self-heal (Tesee口径): a not_found/invalid direct-URL
	// failure may mean the (persistent) path cache points at a
	// deleted/replaced file. Invalidate and re-resolve once;
	// only retry the fetch when the file_id actually changed.
	if kind := drives.KindOf(err); kind != drives.KindNotFound && kind != drives.KindInvalid {
		return drives.DirectURL{}, err
	}
	a.client.InvalidatePath(ctx, cloudPath)
	fresh, rerr := a.client.Resolve(ctx, cloudPath, drives.PriorityPlayback)
	if rerr != nil || fresh.FileID == "" || fresh.FileID == ref.FileID {
		return drives.DirectURL{}, err
	}
	return a.client.DirectURL(ctx, fresh.FileID, drives.PriorityPlayback)
}

// WarmPath resolves cloudPath to its file_id at batch priority,
// persisting the path and its siblings into the path cache
// (scan-time preheat, see WarmGuangya). It deliberately does not
// fetch a signed direct URL: warming needs only the listing, and
// batch priority keeps the existing start spacing while playback
// preempts. PageConcurrency stays playback-only (batch paging is
// serial in the drives client).
func (a guangyaAdapter) WarmPath(ctx context.Context, cloudPath string) error {
	_, err := a.client.Resolve(ctx, cloudPath, drives.PriorityBatch)
	return err
}
