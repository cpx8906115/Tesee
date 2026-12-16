// Package playback resolves existing STRM sources to signed
// cloud-drive direct URLs for 302 playback (batch 6 wiring).
//
// Stock STRM contents are Tesee-internal mount paths
// (/CloudNAS/115open/..., /CloudNAS/光鸭云盘/..., plus the /media
// aliases). They are mapped to (drive, cloud path) by mapping rules
// (built-in defaults, optionally overridden/extended by the
// mappings_json setting, same shape as Tesee), then resolved through
// the batch-3 internal/drives clients: 115 Resolve+DirectURL (URL
// bound to the fetching UA) and 光鸭 Resolve+DirectURL (UA-free).
// Login state is read from settings secrets on every resolve
// (p115_cookie, guangya_access_token / guangya_refresh_token, with a
// guangya_session JSON fallback) and used read-only: this package
// never writes to a cloud drive and never persists rotated tokens
// (during parallel running Tesee owns the same sessions; a Tesea-side
// refresh rotation is kept in memory only — see Resolver docs).
//
// Direct URLs are cached in memory with single-flight merging:
// cache key = drive + cloud path + UA hash (光鸭 keys are UA-free,
// its signed URLs do not bind UA). TTL is min(link TTL, the
// url_cache_expire setting, default 86400s); a link with unknown TTL
// caches for 20 minutes, mirroring Tesee. Media bytes are never
// proxied here — the caller 302-redirects to Decision.URL.
package playback

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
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

// Setting keys read by this package (secrets are read-only here).
const (
	KeyP115Cookie         = "p115_cookie"
	KeyGuangyaAccessToken = "guangya_access_token"
	KeyGuangyaRefreshTok  = "guangya_refresh_token"
	KeyGuangyaSession     = "guangya_session" // JSON fallback {access_token,refresh_token}
	KeyMappingsJSON       = "mappings_json"
	KeyUAStrategy         = "ua_strategy" // client (default) | fixed
	KeyUAFixed            = "ua_fixed"
	KeyURLCacheExpire     = "url_cache_expire" // seconds, default 86400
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
	defaultExpire       = 86400 * time.Second
)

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
	PrefetchHit bool  // served from a prefetch (or joined its fetch)
	Err         error // resolution failure when Action == failed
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
	// 0 = 86400s.
	DefaultExpire time.Duration
}

type cacheEntry struct {
	url        string
	expiresAt  time.Time
	prefetched bool
}

type inflightCall struct {
	done     chan struct{}
	url      string
	err      error
	prefetch bool // fetch was started by a prefetch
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

// EffectiveUA applies the ua_strategy setting: "client" (default)
// fetches with the playback client's real UA so the 115 URL binding
// matches the eventual stream request; "fixed" uses ua_fixed (or
// the browser UA) — only for clients with unstable UAs, since a
// mismatch can 403 on 115.
func (r *Resolver) EffectiveUA(ctx context.Context, clientUA string) string {
	if strings.EqualFold(strings.TrimSpace(r.setting(ctx, KeyUAStrategy, "client")), "fixed") {
		if fixed := strings.TrimSpace(r.setting(ctx, KeyUAFixed, "")); fixed != "" {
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
	raw := r.setting(ctx, KeyMappingsJSON, "")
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

// Mapped reports whether source is a cloud STRM path this resolver
// handles (http URLs and local paths are not).
func (r *Resolver) Mapped(ctx context.Context, source string) bool {
	if IsHTTPURL(source) {
		return false
	}
	_, ok := r.mapSource(ctx, source)
	return ok
}

// Resolve turns one STRM source into a Decision. It never returns
// an error: failures ride in Decision.Err with Action=failed, and
// unmapped sources return Action=proxy for local serving.
func (r *Resolver) Resolve(ctx context.Context, source, clientUA string) Decision {
	return r.resolve(ctx, source, clientUA, false)
}

// Prefetch warms the cache for source (next episode) in the
// background and marks the entry so the eventual play counts as a
// prefetch hit. It returns immediately; failures are only logged.
func (r *Resolver) Prefetch(ctx context.Context, source, clientUA string) {
	if IsHTTPURL(source) || strings.TrimSpace(source) == "" {
		return
	}
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*defaultFetchTimeout)
		defer cancel()
		d := r.resolve(bg, source, clientUA, true)
		if d.Action == ActionFailed {
			r.log.Debug("playback prefetch failed", "drive", d.Drive,
				"path", d.CloudPath, "err", d.Err)
		}
	}()
}

func (r *Resolver) resolve(ctx context.Context, source, clientUA string, prefetch bool) Decision {
	source = strings.TrimSpace(source)
	if source == "" {
		return Decision{Action: ActionProxy}
	}
	if IsHTTPURL(source) {
		return Decision{Action: ActionRedirect, URL: source, Drive: DriveHTTP, CloudPath: source}
	}
	mapped, ok := r.mapSource(ctx, source)
	if !ok {
		return Decision{Action: ActionProxy}
	}
	ua := r.EffectiveUA(ctx, clientUA)
	key := cacheKey(mapped.Drive, mapped.CloudPath, ua)

	r.mu.Lock()
	if e, hit := r.cache[key]; hit {
		if r.now().Before(e.expiresAt) {
			prefetchHit := e.prefetched && !prefetch
			if prefetchHit {
				e.prefetched = false // consumed once
				r.cache[key] = e
			}
			r.mu.Unlock()
			return Decision{Action: ActionRedirect, URL: e.url, Drive: mapped.Drive,
				CloudPath: mapped.CloudPath, CacheHit: true, PrefetchHit: prefetchHit}
		}
		delete(r.cache, key)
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
		return Decision{Action: ActionFailed, Drive: mapped.Drive,
			CloudPath: mapped.CloudPath, Err: err}
	}
	if call.err != nil {
		return Decision{Action: ActionFailed, Drive: mapped.Drive,
			CloudPath: mapped.CloudPath, Err: call.err}
	}
	return Decision{Action: ActionRedirect, URL: call.url, Drive: mapped.Drive,
		CloudPath:   mapped.CloudPath,
		CacheHit:    flying, // joined someone else's fetch
		PrefetchHit: flying && call.prefetch && !prefetch}
}

// fetch runs one cold resolution detached from any single caller,
// then publishes to the cache and wakes waiters.
func (r *Resolver) fetch(key string, mapped MappedPath, ua string, prefetch bool, call *inflightCall) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*defaultFetchTimeout)
	defer cancel()
	drv, err := r.drive(ctx, mapped.Drive)
	var direct drives.DirectURL
	if err == nil {
		direct, err = drv.ResolveURL(ctx, mapped.CloudPath, ua, prefetch)
	}
	if err == nil && direct.URL == "" {
		err = fmt.Errorf("%s 直链响应缺少下载地址（暂时无法确认）", mapped.Drive)
	}

	r.mu.Lock()
	if err == nil {
		ttl := direct.TTL
		if ttl == 0 {
			ttl = unknownTTLDefault
		}
		// ttl < 0: the drive reported a link expiring inside
		// the safety margin. Caching it for unknownTTLDefault
		// served an expired URL for minutes; serve it once,
		// uncached, and re-resolve next play.
		if expire := r.expireCap(ctx); ttl > expire {
			ttl = expire
		}
		if ttl > 0 {
			r.cache[key] = cacheEntry{
				url: direct.URL, expiresAt: r.now().Add(ttl), prefetched: prefetch,
			}
			r.sweepCacheLocked()
		}
		call.url = direct.URL
	} else {
		call.err = err
	}
	if r.inflight[key] == call {
		delete(r.inflight, key)
	}
	close(call.done)
	r.mu.Unlock()
}

func (r *Resolver) expireCap(ctx context.Context) time.Duration {
	raw := strings.TrimSpace(r.setting(ctx, KeyURLCacheExpire, ""))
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
	if drv, ok := r.injected[name]; ok && drv != nil {
		return drv, nil
	}
	minInterval := drives.ParseMinInterval(r.setting(ctx, KeyDriveMinInterval, ""))
	var secretMaterial string
	var build func() DriveResolver
	switch name {
	case Drive115:
		cookie := strings.TrimSpace(r.setting(ctx, KeyP115Cookie, ""))
		secretMaterial = cookie + "\x00" + minInterval.String()
		build = func() DriveResolver {
			return p115Adapter{client: drives.NewP115(drives.P115Config{
				Config: drives.Config{MinInterval: minInterval},
				Cookie: cookie, PathCache: r.pathCache,
			})}
		}
	case DriveGuangya:
		access := strings.TrimSpace(r.setting(ctx, KeyGuangyaAccessToken, ""))
		refresh := strings.TrimSpace(r.setting(ctx, KeyGuangyaRefreshTok, ""))
		if access == "" && refresh == "" {
			access, refresh = parseGuangyaSession(r.setting(ctx, KeyGuangyaSession, ""))
		}
		secretMaterial = access + "\x00" + refresh + "\x00" + minInterval.String()
		build = func() DriveResolver {
			cfg := drives.GuangyaConfig{}
			if r.guangyaCfg != nil {
				cfg = *r.guangyaCfg
			}
			// OnTokens deliberately nil: read-only use. A rotated
			// refresh token lives in this client only; persisting
			// it would fight Tesee over the same session during
			// parallel running. Re-login state comes from settings
			// on the next rebuild/restart.
			if minInterval > 0 {
				cfg.MinInterval = minInterval
			}
			cfg.AccessToken = access
			cfg.RefreshToken = refresh
			cfg.OnTokens = nil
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
