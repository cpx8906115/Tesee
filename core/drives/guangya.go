package drives

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GuangyaConfig configures the Guangya client. Tokens are supplied
// by the caller from the settings secret store; when a refresh
// rotates tokens, OnTokens is called so the upper layer can persist
// them (this package never writes settings itself).
type GuangyaConfig struct {
	Config
	AccessToken  string
	RefreshToken string
	// DeviceID / SMID are stable per-install identifiers the API
	// expects; generated if empty (read back via DeviceID()/SMID()
	// and persist in the upper layer).
	DeviceID string
	SMID     string
	// OnTokens receives (accessToken, refreshToken, expiresInSec)
	// after a successful refresh. refreshToken may be "" if the
	// server did not rotate it.
	OnTokens func(accessToken, refreshToken string, expiresIn int64)
	// Bases overrides hosts by key: api, account.
	// Config.BaseURL overrides both (mock).
	Bases map[string]string
	// PollInterval / TaskTimeout / DiffInterval / DiffRetries tune
	// async-task polling and transfer landed-diff checks.
	// Zero = defaults (1s / 60s / 1s / 15).
	PollInterval time.Duration
	TaskTimeout  time.Duration
	DiffInterval time.Duration
	DiffRetries  int
	// PathCache, when set, persists path -> file_id across
	// restarts (Tesee guangya_path_cache口径: 7d TTL, prefixes and
	// siblings included). Nil = in-process cache only, which made
	// every restart's first play re-walk huge directories (~24s).
	PathCache PathCacheStore
	// PathCacheTTL bounds persistent entries. 0 = 7 days.
	PathCacheTTL time.Duration
	// PageConcurrency bounds overlapping playback page fetches
	// while locating an entry in a huge directory. 0 = 4;
	// 1 (or negative) = serial paging as before. Start spacing
	// (PlaybackInterval) still applies between page starts.
	PageConcurrency int
}

// CachedPath is one persisted path -> entry mapping. Drive
// namespaces the path: the same cloud path exists independently
// in 115 / Guangya, and Entry carries the drive-specific
// direct-link fields (115 Pickcode) so a
// cached hit needs no listing at all.
type CachedPath struct {
	Drive     string // "115" | "guangya"
	Path      string
	Entry     Entry
	ExpiresAt time.Time
}

// PathCacheStore persists path resolution results, scoped by
// drive. All operations are best-effort from the client's side:
// errors are treated as cache misses / dropped writes, never
// play failures.
type PathCacheStore interface {
	GetPaths(ctx context.Context, drive string, paths []string) (map[string]CachedPath, error)
	PutPaths(ctx context.Context, entries []CachedPath) error
	DeletePaths(ctx context.Context, drive string, paths []string) error
}

const (
	guangyaClientID = "aMe-8VSlkrbQXpUR" // public web client id (protocol constant)
	guangyaChromeUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
	guangyaListPageMax   = 1000 // get_file_list pageSize (API may cap lower; total drives paging)
	guangyaListPagesMax  = 1000
	guangyaSharePageMax  = 50
	guangyaSharePagesMax = 50

	// Path-cache TTLs (Tesee口径): file_id survives moves, and
	// delete/replace self-heals via DirectURL failure
	// invalidation, so the persistent layer can live 7 days.
	// The in-process layer stays at 24h; expiry there just falls
	// through to the persistent layer.
	guangyaPathCacheTTL = 7 * 24 * time.Hour
	guangyaMemCacheTTL  = 24 * time.Hour
	// Sibling warming caps per Resolve: memory keeps the last
	// level only (next episode), persistent also keeps
	// intermediate levels (next title in the same root) — a
	// movie-root walk fetches ~10k directory entries that would
	// otherwise be thrown away.
	guangyaMemSiblingMax     = 2000
	guangyaPersistSiblingMax = 20000
	guangyaCollectedMax      = 25000
	// In-process path cache cap: sibling warming adds up to
	// guangyaMemSiblingMax per Resolve, so without a bound a
	// long-lived client accumulates every directory it walked.
	// Over cap, expired entries go first, then the map resets
	// (the persistent layer still holds the mappings).
	guangyaMemCacheMax     = 50000
	guangyaDefaultPageConc = 4
)

type pathCacheEntry struct {
	entry   Entry
	expires time.Time
}

var guangyaOKCodes = map[int64]bool{0: true, 147: true, 156: true, 200: true}

// Guangya is the Guangya client. Requests are serialized with a
// default 0.35s batch / 0.1s playback spacing. Only connect errors
// are retried (backoff); 429 is throttle without retry; a single
// 401 triggers one token refresh + retry; 403 / non-JSON / unknown
// business codes are retryable, never judged as login/link failure.
type Guangya struct {
	baseClient
	cfg GuangyaConfig

	mu           sync.Mutex
	pathCache    map[string]pathCacheEntry
	accessToken  string
	refreshToken string
	deviceID     string
	smid         string
	refreshMu    sync.Mutex
}

func NewGuangya(cfg GuangyaConfig) *Guangya {
	batch := cfg.MinInterval
	if batch == 0 {
		batch = 350 * time.Millisecond
	}
	playback := cfg.PlaybackInterval
	if playback == 0 {
		playback = 100 * time.Millisecond
	}
	// Real-endpoint instances share the process-wide guangya
	// gate (shared_gate.go), playback page concurrency
	// included; mock/disabled-spacing rigs stay private.
	gate := newSerialGate(batch, playback)
	gate.setPlaybackConcurrency(cfg.pageConcurrency())
	if !privateGate(cfg.Config, len(cfg.Bases) > 0) {
		gate = gateFor("guangya", batch, playback,
			cfg.MinInterval != 0, cfg.PlaybackInterval != 0,
			cfg.pageConcurrency(), cfg.PageConcurrency != 0)
	}
	return &Guangya{
		baseClient:   baseClient{cfg: cfg.Config, provider: "guangya", gate: gate},
		cfg:          cfg,
		accessToken:  strings.TrimSpace(cfg.AccessToken),
		refreshToken: strings.TrimSpace(cfg.RefreshToken),
		deviceID:     cfg.DeviceID,
		smid:         cfg.SMID,
	}
}

func (cfg GuangyaConfig) pageConcurrency() int {
	if cfg.PageConcurrency == 0 {
		return guangyaDefaultPageConc
	}
	if cfg.PageConcurrency < 1 {
		return 1
	}
	if cfg.PageConcurrency > 8 {
		return 8
	}
	return cfg.PageConcurrency
}

func (cfg GuangyaConfig) pathCacheTTL() time.Duration {
	if cfg.PathCacheTTL > 0 {
		return cfg.PathCacheTTL
	}
	return guangyaPathCacheTTL
}

func (c *Guangya) Configured() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accessToken != "" || c.refreshToken != ""
}

// PathCacheEnabled reports whether the persistent path cache
// is injected (diagnostics/tests).
func (c *Guangya) PathCacheEnabled() bool { return c.cfg.PathCache != nil }

// DeviceID returns the (possibly generated) device id.
func (c *Guangya) DeviceID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deviceID == "" {
		c.deviceID = randomHex(16)
	}
	return c.deviceID
}

// SMID returns the (possibly generated) smid fingerprint value.
func (c *Guangya) SMID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.smid == "" {
		fingerprint := strings.Join([]string{
			runtime.GOOS, runtime.GOARCH, runtime.Version(), c.deviceIDLocked(),
		}, "|")
		c.smid = base64.StdEncoding.EncodeToString([]byte(fingerprint))
	}
	return c.smid
}

func (c *Guangya) deviceIDLocked() string {
	if c.deviceID == "" {
		c.deviceID = randomHex(16)
	}
	return c.deviceID
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

func (c *Guangya) base(host string) string {
	if c.cfg.BaseURL != "" {
		return strings.TrimSuffix(c.cfg.BaseURL, "/")
	}
	if b, ok := c.cfg.Bases[host]; ok && b != "" {
		return strings.TrimSuffix(b, "/")
	}
	if host == "account" {
		return "https://account.guangyapan.com"
	}
	return "https://api.guangyapan.com"
}

func (c *Guangya) accountHeaders(sdkVersion string) map[string]string {
	deviceID := c.DeviceID()
	return map[string]string{
		"Accept":             "*/*",
		"Content-Type":       "application/json",
		"Origin":             "https://www.guangyapan.com",
		"Referer":            "https://www.guangyapan.com/",
		"User-Agent":         guangyaChromeUA,
		"X-Client-Id":        guangyaClientID,
		"X-Client-Version":   "0.0.1",
		"X-Device-Id":        deviceID,
		"X-Device-Model":     "chrome%2F147.0.0.0",
		"X-Device-Name":      "PC-Chrome",
		"X-Net-Work-Type":    "NONE",
		"X-Os-Version":       "MacIntel",
		"X-Platform-Version": "1",
		"X-Protocol-Version": "301",
		"X-Provider-Name":    "NONE",
		"X-Sdk-Version":      sdkVersion,
		"X-Device-Sign":      "wdi10." + deviceID + strings.Repeat("x", 32),
	}
}

func (c *Guangya) fileHeaders(auth, anonymous bool) map[string]string {
	did := c.DeviceID()
	if anonymous {
		did = randomHex(16)
	}
	headers := map[string]string{
		"Accept":          "application/json, text/plain, */*",
		"Accept-Language": "zh-CN,zh;q=0.8",
		"Content-Type":    "application/json",
		"Origin":          "https://www.guangyapan.com",
		"Referer":         "https://www.guangyapan.com/",
		"User-Agent":      guangyaChromeUA,
		"Did":             did,
		"Dt":              "4",
		"Traceparent":     "00-" + randomHex(16) + "-" + randomHex(8) + "-01",
		"Smid":            c.SMID(),
	}
	if auth && !anonymous {
		c.mu.Lock()
		token := c.accessToken
		c.mu.Unlock()
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	}
	return headers
}

// rawRequest runs one gated request; only connect errors
// retry. The gate is taken per attempt and released before
// the backoff sleep: holding it across 0.5+1+2s of sleeping
// stalled every other playback/batch request behind a dead
// connection. Each retry re-acquires, so start spacing and
// the rate window still count every attempt.
func (c *Guangya) rawRequest(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte) (*rawResponse, error) {
	backoffs := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	if c.cfg.RetryBackoffs != nil {
		backoffs = c.cfg.RetryBackoffs
	}
	for attempt := 0; ; attempt++ {
		release, err := c.acquire(ctx, p)
		if err != nil {
			return nil, err
		}
		resp, err := c.doRaw(ctx, method, url, headers, body)
		release()
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isConnectError(err) && attempt < len(backoffs) {
			if serr := c.sleep(ctx, backoffs[attempt]); serr != nil {
				return nil, serr
			}
			continue
		}
		e := newError("guangya", KindNetwork, "光鸭网络请求失败")
		e.Err = err
		return nil, e
	}
}

func isConnectError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Op == "dial"
	}
	return false
}

func guangyaBizMessage(payload jobj) string {
	if payload == nil {
		return ""
	}
	if msg := payload.str("msg", "message", "errorMessage", "error_message", "detail", "error_description"); msg != "" {
		return msg
	}
	if data := payload.obj("data"); data != nil {
		return data.str("msg", "message", "errorMessage", "error_message", "detail")
	}
	return ""
}

func guangyaBizOK(payload jobj) bool {
	if payload == nil {
		return false
	}
	if payload.str("msg") == "success" {
		return true
	}
	code, hasCode := payload.get("code")
	if !hasCode {
		_, hasData := payload.get("data")
		return hasData && guangyaBizMessage(payload) == ""
	}
	return guangyaOKCodes[asInt(code)]
}

type guangyaAPIOptions struct {
	auth       bool
	anonymous  bool
	allowCodes map[int64]bool
	retryAuth  bool
	priority   Priority
}

func (c *Guangya) apiPost(ctx context.Context, path string, body any, opts guangyaAPIOptions) (jobj, error) {
	raw, _ := json.Marshal(body)
	// Token generation at request time: with wave-parallel paging
	// several pages can 401 together; only the first refreshes,
	// the rest see a changed token and retry directly.
	c.mu.Lock()
	seenToken := c.accessToken
	c.mu.Unlock()
	resp, err := c.rawRequest(ctx, opts.priority, http.MethodPost, c.base("api")+path,
		c.fileHeaders(opts.auth, opts.anonymous), raw)
	if err != nil {
		return nil, err
	}
	if resp.Status == 429 {
		e := newError("guangya", KindThrottle, "光鸭请求过于频繁（429）%s", retryAfterSuffix(resp.Header))
		e.StatusCode = 429
		return nil, e
	}
	if resp.Status >= 500 {
		e := newError("guangya", KindNetwork, "光鸭服务异常（HTTP %d）", resp.Status)
		e.StatusCode = resp.Status
		return nil, e
	}
	payload, jerr := decodeJSON(resp.Body)
	if jerr != nil {
		// Non-JSON is usually a WAF/gateway page: retryable, not a
		// login/link verdict. 401 is explicit auth failure.
		if resp.Status == 401 && opts.auth && !opts.anonymous && opts.retryAuth {
			if _, rerr := c.refreshIfStale(ctx, opts.priority, seenToken); rerr != nil {
				return nil, rerr
			}
			opts.retryAuth = false
			return c.apiPost(ctx, path, body, opts)
		}
		if resp.Status == 401 {
			e := newError("guangya", KindAuth, "光鸭登录已失效，请重新扫码登录")
			e.StatusCode = 401
			return nil, e
		}
		e := newError("guangya", KindNetwork, "光鸭返回了非 JSON 响应（暂时无法确认）")
		e.StatusCode = resp.Status
		return nil, e
	}
	codeVal, hasCode := payload.get("code")
	var code int64
	if hasCode {
		code = asInt(codeVal)
	}
	if opts.allowCodes != nil && hasCode && opts.allowCodes[code] {
		return payload, nil
	}
	if guangyaBizOK(payload) && resp.Status < 400 {
		return payload, nil
	}
	message := guangyaBizMessage(payload)
	if message == "" {
		message = fmt.Sprintf("HTTP %d", resp.Status)
	}
	// Only 401 / explicit login-failure wording refreshes; 403 does not.
	if resp.Status == 401 || containsAny(strings.ToLower(message),
		"登录已失效", "登录失效", "未登录", "请先登录", "令牌已失效",
		"token expired", "invalid token", "unauthorized") {
		if opts.auth && !opts.anonymous && opts.retryAuth {
			if _, rerr := c.refreshIfStale(ctx, opts.priority, seenToken); rerr != nil {
				return nil, rerr
			}
			opts.retryAuth = false
			return c.apiPost(ctx, path, body, opts)
		}
		e := newError("guangya", KindAuth, "光鸭登录已失效，请重新扫码登录")
		e.StatusCode = resp.Status
		if hasCode {
			e.ProviderCode = strconv.FormatInt(code, 10)
		}
		return nil, e
	}
	if kind, ok := classifyMessage(message); ok && kind == KindInvalid {
		e := newError("guangya", KindInvalid, "光鸭接口错误：%s", message)
		e.StatusCode = resp.Status
		if hasCode {
			e.ProviderCode = strconv.FormatInt(code, 10)
		}
		return nil, e
	}
	// Unknown business code / 403: non-terminal, retryable.
	e := newError("guangya", KindUnknown, "光鸭接口错误（暂时无法确认）：%s", message)
	e.StatusCode = resp.Status
	if hasCode {
		e.ProviderCode = strconv.FormatInt(code, 10)
	}
	return nil, e
}

func retryAfterSuffix(h http.Header) string {
	if v := h.Get("Retry-After"); v != "" {
		return "，Retry-After: " + v + " 秒"
	}
	return ""
}

// refreshIfStale refreshes only when the access token is still
// the one the failed request used.
func (c *Guangya) refreshIfStale(ctx context.Context, p Priority, seenToken string) (string, error) {
	c.mu.Lock()
	current := c.accessToken
	c.mu.Unlock()
	if current != "" && current != seenToken {
		return current, nil
	}
	return c.RefreshToken(ctx, p)
}

func (c *Guangya) accountPost(ctx context.Context, path string, body any, sdkVersion string, p Priority) (int, jobj, error) {
	return c.accountPostExtra(ctx, path, body, sdkVersion, p, nil)
}

func (c *Guangya) accountPostExtra(ctx context.Context, path string, body any, sdkVersion string, p Priority, extra map[string]string) (int, jobj, error) {
	raw, _ := json.Marshal(body)
	headers := c.accountHeaders(sdkVersion)
	for k, v := range extra {
		if v != "" {
			headers[k] = v
		}
	}
	resp, err := c.rawRequest(ctx, p, http.MethodPost, c.base("account")+path,
		headers, raw)
	if err != nil {
		return 0, nil, err
	}
	if resp.Status == 429 {
		e := newError("guangya", KindThrottle, "光鸭账号接口限流（429）%s", retryAfterSuffix(resp.Header))
		e.StatusCode = 429
		return resp.Status, nil, e
	}
	payload, jerr := decodeJSON(resp.Body)
	if jerr != nil {
		payload = jobj{}
	}
	return resp.Status, payload, nil
}

// RefreshToken single-flight refreshes the access token. A rotated
// refresh token is kept and reported via OnTokens.
func (c *Guangya) RefreshToken(ctx context.Context, p Priority) (string, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	c.mu.Lock()
	refresh := c.refreshToken
	c.mu.Unlock()
	if refresh == "" {
		return "", newError("guangya", KindAuth, "光鸭未登录，请扫码登录")
	}
	status, payload, err := c.accountPost(ctx, "/v1/auth/token", guangyaTokenRequest{
		ClientID: guangyaClientID, GrantType: "refresh_token", RefreshToken: refresh,
	}, "9.0.2", p)
	if err != nil {
		return "", err
	}
	access := payload.str("access_token")
	if status == 200 && access != "" {
		rotated := payload.str("refresh_token")
		expiresIn := payload.integer("expires_in")
		c.mu.Lock()
		c.accessToken = access
		if rotated != "" {
			c.refreshToken = rotated
		}
		c.mu.Unlock()
		if c.cfg.OnTokens != nil {
			c.cfg.OnTokens(access, rotated, expiresIn)
		}
		return access, nil
	}
	if payload.str("error") == "invalid_grant" || status == 400 || status == 401 {
		e := newError("guangya", KindAuth, "光鸭登录已失效，请重新扫码登录")
		e.StatusCode = status
		return "", e
	}
	e := newError("guangya", KindNetwork, "光鸭令牌刷新失败，请稍后重试")
	e.StatusCode = status
	return "", e
}

// EnsureToken returns a usable access token, refreshing proactively
// when the JWT expires within 5 minutes.
func (c *Guangya) EnsureToken(ctx context.Context, p Priority) (string, error) {
	c.mu.Lock()
	access := c.accessToken
	refresh := c.refreshToken
	c.mu.Unlock()
	if access != "" {
		exp := jwtExp(access)
		if exp == 0 || exp-c.now().Unix() > 300 {
			return access, nil
		}
		return c.RefreshToken(ctx, p)
	}
	if refresh == "" {
		return "", newError("guangya", KindNotConfigured, "光鸭尚未登录，请先扫码登录")
	}
	return c.RefreshToken(ctx, p)
}

func jwtExp(token string) int64 {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return 0
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		padded := parts[1] + strings.Repeat("=", (4-len(parts[1])%4)%4)
		payload, err = base64.URLEncoding.DecodeString(padded)
		if err != nil {
			return 0
		}
	}
	obj, err := decodeJSON(payload)
	if err != nil {
		return 0
	}
	return int64(asFloat(obj["exp"]))
}

func guangyaExtractList(payload jobj) []jobj {
	if data := payload.list("data"); data != nil {
		return data
	}
	if data := payload.obj("data"); data != nil {
		for _, k := range []string{"list", "items", "records", "rows", "fileList", "files"} {
			if lst := data.list(k); lst != nil {
				return lst
			}
		}
	}
	for _, k := range []string{"list", "items", "records", "rows", "fileList", "files"} {
		if lst := payload.list(k); lst != nil {
			return lst
		}
	}
	return nil
}

func guangyaModified(raw jobj) int64 {
	// 光鸭 list entries carried none of the original keys in
	// production (Modified was 0 for every entry, which silently
	// disabled sylink leftover cleanup until 2026-12-28), so
	// accept create/upload-time aliases and string dates too.
	for _, k := range []string{
		"updateTime", "modifyTime", "lastModifyTime", "modifiedTime",
		"mtime", "update_time", "createTime", "createdAt", "gmtCreate",
		"ctime", "create_time", "fileCreateTime", "uploadTime",
		"created_time", "lastModified", "modified_at", "created_at",
	} {
		v, ok := raw.get(k)
		if !ok {
			continue
		}
		if n := asFloat(v); n > 0 {
			if n > 1e12 {
				n /= 1000
			}
			return int64(n)
		}
		if s := strings.TrimSpace(asString(v)); s != "" {
			for _, layout := range []string{
				time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05",
			} {
				if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
					return t.Unix()
				}
			}
		}
	}
	return 0
}

func guangyaEntryOwn(raw jobj, parentID string) Entry {
	// resType: 1=file 2=folder. fileType is a media category
	// (2=video) and must not be used to judge directories.
	parent := raw.str("parentId")
	if parent == "" {
		parent = parentID
	}
	return Entry{
		ID:       raw.str("fileId", "fid", "id", "resId"),
		Name:     raw.str("fileName", "file_name", "name", "title"),
		Size:     raw.integer("fileSize", "size", "file_size"),
		IsDir:    raw.integer("resType") == 2,
		ParentID: parent,
		Modified: guangyaModified(raw),
	}
}

func guangyaEntryShare(raw jobj, parentID string) Entry {
	isDir := truthy(raw["dir"]) || truthy(raw["isDir"]) || truthy(raw["isFolder"]) ||
		truthy(raw["folder"]) || raw.integer("resType") == 2
	return Entry{
		ID:       raw.str("fid", "fileId", "id", "resId"),
		Name:     raw.str("file_name", "fileName", "name", "title"),
		Size:     raw.integer("fileSize", "size", "file_size"),
		IsDir:    isDir,
		ParentID: parentID,
		Modified: guangyaModified(raw),
	}
}

func normalizeGuangyaParent(parentID string) string {
	if parentID == "0" || parentID == "/" || parentID == "root" {
		return ""
	}
	return parentID
}

// ListDirPage lists one page of the personal drive (page from 0).
// Returns entries and total.
func (c *Guangya) ListDirPage(ctx context.Context, parentID string, page, pageSize int, p Priority) ([]Entry, int, error) {
	if _, err := c.EnsureToken(ctx, p); err != nil {
		return nil, 0, err
	}
	if pageSize <= 0 || pageSize > guangyaListPageMax {
		pageSize = guangyaListPageMax
	}
	parent := normalizeGuangyaParent(parentID)
	payload, err := c.apiPost(ctx, "/userres/v1/file/get_file_list", guangyaListRequest{
		ParentID: parent, Page: page, PageSize: pageSize,
		OrderBy: 3, SortType: 1, ClientID: guangyaClientID,
	}, guangyaAPIOptions{auth: true, retryAuth: true, priority: p})
	if err != nil {
		return nil, 0, err
	}
	items := guangyaExtractList(payload)
	entries := make([]Entry, 0, len(items))
	for _, item := range items {
		entries = append(entries, guangyaEntryOwn(item, parent))
	}
	total := 0
	if data := payload.obj("data"); data != nil {
		total = int(data.integer("total"))
	}
	return entries, total, nil
}

// ListDir aggregates all pages. Paging is total-driven: the API
// may cap pageSize below the request, so a short page alone does
// not mean the listing ended.
func (c *Guangya) ListDir(ctx context.Context, parentID string, p Priority) ([]Entry, error) {
	var entries []Entry
	for page := 0; page < guangyaListPagesMax; page++ {
		batch, total, err := c.ListDirPage(ctx, parentID, page, guangyaListPageMax, p)
		if err != nil {
			return nil, err
		}
		entries = append(entries, batch...)
		if len(batch) == 0 || (total > 0 && len(entries) >= total) ||
			(total == 0 && len(batch) < guangyaListPageMax) {
			return entries, nil
		}
	}
	// Page cap hit with more entries outstanding: a partial
	// listing must never masquerade as complete (callers judge
	// missing/deleted from it).
	return nil, newError("guangya", KindUnknown,
		"光鸭目录条目过多，超过分页上限 %d 页，无法确认完整列表", guangyaListPagesMax)
}

// findEntry locates name under parentID, stopping at the page that
// contains it (the movie root holds >10k subdirectories; listing
// them all per play took minutes). Collected siblings (capped)
// are returned for path-cache warming.
//
// Playback paging is wave-parallel: page 0 is fetched first to
// learn total and the API's real page size (it caps pageSize
// below the 1000 requested, ~100 in production, so a 13k-entry
// root is ~130 pages), then remaining pages are fetched
// PageConcurrency at a time, checking each wave before fetching
// the next. Start spacing still applies via the gate, so wall
// time drops from sum-of-RTTs + window-cap stalls (~24s cold) to
// roughly pages*playbackInterval. A throttle/auth error in any
// page aborts the wave immediately — no retry, no extra pages.
// Batch priority stays serial (scan风控口径 unchanged).
func (c *Guangya) findEntry(ctx context.Context, parentID, name string, p Priority) (*Entry, []Entry, error) {
	first, total, err := c.ListDirPage(ctx, parentID, 0, guangyaListPageMax, p)
	if err != nil {
		return nil, nil, err
	}
	collected := append([]Entry{}, first...)
	for i := range first {
		if first[i].Name == name {
			return &first[i], collected, nil
		}
	}
	if len(first) == 0 || (total > 0 && len(first) >= total) ||
		(total == 0 && len(first) < guangyaListPageMax) {
		return nil, collected, nil
	}
	if total <= 0 {
		// No total to plan waves with: page serially until a
		// short/empty page ends the listing (legacy behaviour).
		for page := 1; page < guangyaListPagesMax; page++ {
			batch, _, err := c.ListDirPage(ctx, parentID, page, guangyaListPageMax, p)
			if err != nil {
				return nil, nil, err
			}
			collected = appendCapped(collected, batch)
			for i := range batch {
				if batch[i].Name == name {
					return &batch[i], collected, nil
				}
			}
			if len(batch) == 0 || len(batch) < guangyaListPageMax {
				return nil, collected, nil
			}
		}
		return nil, nil, newError("guangya", KindUnknown,
			"光鸭目录条目过多，超过分页上限，无法确认「%s」是否存在", name)
	}
	pageCount := (total + len(first) - 1) / len(first)
	truncated := pageCount > guangyaListPagesMax
	if truncated {
		pageCount = guangyaListPagesMax
	}
	conc := 1
	if p == PriorityPlayback {
		conc = c.cfg.pageConcurrency()
	}
	for waveStart := 1; waveStart < pageCount; waveStart += conc {
		waveEnd := waveStart + conc
		if waveEnd > pageCount {
			waveEnd = pageCount
		}
		pages := make([][]Entry, waveEnd-waveStart)
		errs := make([]error, waveEnd-waveStart)
		var wg sync.WaitGroup
		for i := waveStart; i < waveEnd; i++ {
			wg.Add(1)
			go func(idx, page int) {
				defer logx.Recover(nil, "guangya-list-page")
				defer wg.Done()
				pages[idx], _, errs[idx] = c.ListDirPage(ctx, parentID, page, guangyaListPageMax, p)
			}(i-waveStart, i)
		}
		wg.Wait()
		for i := range pages {
			if errs[i] != nil {
				return nil, nil, errs[i]
			}
			collected = appendCapped(collected, pages[i])
			for j := range pages[i] {
				if pages[i][j].Name == name {
					return &pages[i][j], collected, nil
				}
			}
		}
	}
	if truncated {
		// Not found within the page cap is not proof of absence.
		return nil, nil, newError("guangya", KindUnknown,
			"光鸭目录条目过多（共 %d），超过分页上限，无法确认「%s」是否存在", total, name)
	}
	return nil, collected, nil
}

func appendCapped(dst, batch []Entry) []Entry {
	if len(dst) >= guangyaCollectedMax {
		return dst
	}
	if len(dst)+len(batch) > guangyaCollectedMax {
		batch = batch[:guangyaCollectedMax-len(dst)]
	}
	return append(dst, batch...)
}

// InvalidatePath drops one path from the in-process and persistent
// path caches (DirectURL failure self-heal: the cached file_id
// points at a deleted/replaced file).
func (c *Guangya) InvalidatePath(ctx context.Context, cloudPath string) {
	normalized := strings.Join(splitCloudPath(cloudPath), "/")
	if normalized == "" {
		return
	}
	c.mu.Lock()
	delete(c.pathCache, normalized)
	c.mu.Unlock()
	if c.cfg.PathCache != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = c.cfg.PathCache.DeletePaths(delCtx, "guangya", []string{normalized})
		cancel()
	}
}

// Resolve walks a cloud path to a FileRef. Lookup order:
// in-process cache (24h) -> persistent cache (7d, survives
// restart; full-path hit = zero listing requests, longest
// directory-prefix hit = only the remaining levels) -> directory
// walk. Walk results warm both layers with the resolved prefixes
// and the siblings seen along the way (last level in memory for
// next-episode, every level persisted for next-title/root hits).
func (c *Guangya) Resolve(ctx context.Context, cloudPath string, p Priority) (FileRef, error) {
	segments := splitCloudPath(cloudPath)
	if len(segments) == 0 {
		return FileRef{}, newError("guangya", KindInvalid, "云盘路径为空")
	}
	normalized := strings.Join(segments, "/")
	prefixes := make([]string, len(segments))
	for i := range segments {
		prefixes[i] = strings.Join(segments[:i+1], "/")
	}
	now := c.now()
	c.mu.Lock()
	if c.pathCache == nil {
		c.pathCache = map[string]pathCacheEntry{}
	}
	if hit, ok := c.pathCache[normalized]; ok && now.Before(hit.expires) && !hit.entry.IsDir && hit.entry.ID != "" {
		e := hit.entry
		c.mu.Unlock()
		return FileRef{Drive: "guangya", CloudPath: normalized,
			FileID: e.ID, Name: e.Name, Size: e.Size}, nil
	}
	// Longest cached directory prefix as the starting point.
	parent, start := "", 0
	for i := len(segments) - 1; i >= 1; i-- {
		if hit, ok := c.pathCache[prefixes[i-1]]; ok && now.Before(hit.expires) && hit.entry.IsDir && hit.entry.ID != "" {
			parent, start = hit.entry.ID, i
			break
		}
	}
	c.mu.Unlock()

	if c.cfg.PathCache != nil {
		getCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		rows, err := c.cfg.PathCache.GetPaths(getCtx, "guangya", prefixes)
		cancel()
		if err == nil && len(rows) > 0 {
			if full, ok := rows[normalized]; ok && !full.Entry.IsDir && full.Entry.ID != "" &&
				(full.ExpiresAt.IsZero() || now.Before(full.ExpiresAt)) {
				c.warmMemory(map[string]Entry{normalized: full.Entry}, now)
				return FileRef{Drive: "guangya", CloudPath: normalized,
					FileID: full.Entry.ID, Name: full.Entry.Name, Size: full.Entry.Size}, nil
			}
			warm := map[string]Entry{}
			for i := len(segments) - 1; i >= 1; i-- {
				row, ok := rows[prefixes[i-1]]
				if !ok || !row.Entry.IsDir || row.Entry.ID == "" ||
					(!row.ExpiresAt.IsZero() && !now.Before(row.ExpiresAt)) {
					continue
				}
				warm[prefixes[i-1]] = row.Entry
				if i > start {
					parent, start = row.Entry.ID, i
				}
				break
			}
			if len(warm) > 0 {
				c.warmMemory(warm, now)
			}
		}
	}

	var entry *Entry
	resolved := map[string]Entry{}
	type levelSiblings struct {
		parentPath string
		entries    []Entry
	}
	var levels []levelSiblings
	for i := start; i < len(segments); i++ {
		found, collected, err := c.findEntry(ctx, parent, segments[i], p)
		if err != nil {
			return FileRef{}, err
		}
		parentPath := ""
		if i > 0 {
			parentPath = prefixes[i-1]
		}
		levels = append(levels, levelSiblings{parentPath: parentPath, entries: collected})
		if found == nil {
			if i == start && start > 0 {
				// Cached prefix points at a moved/deleted
				// directory: drop it so the next play
				// re-walks from a higher level instead of
				// failing forever (Tesee口径).
				c.InvalidatePath(ctx, prefixes[start-1])
			}
			return FileRef{}, newError("guangya", KindNotFound, "光鸭中未找到：%s", cloudPath)
		}
		entry = found
		resolved[prefixes[i]] = *entry
		if i < len(segments)-1 {
			if !entry.IsDir {
				return FileRef{}, newError("guangya", KindNotFound, "光鸭路径中间段不是目录：%s", segments[i])
			}
			parent = entry.ID
		}
	}
	if entry.IsDir {
		return FileRef{}, newError("guangya", KindNotFound, "光鸭路径指向目录而非文件：%s", cloudPath)
	}

	// Warm memory: resolved prefixes + last-level siblings.
	memWarm := map[string]Entry{}
	for path, e := range resolved {
		memWarm[path] = e
	}
	if len(levels) > 0 {
		last := levels[len(levels)-1]
		n := 0
		for _, sib := range last.entries {
			if sib.ID == "" || n >= guangyaMemSiblingMax {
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
	c.warmMemory(memWarm, now)

	// Persist: resolved prefixes + siblings from every level
	// walked (root/intermediate directories included, so the
	// next title under the same root starts at its own
	// directory instead of re-paging the root).
	if c.cfg.PathCache != nil {
		expires := now.Add(c.cfg.pathCacheTTL())
		seenPath := map[string]bool{}
		var rows []CachedPath
		add := func(path string, e Entry) {
			if e.ID == "" || seenPath[path] || len(rows) >= guangyaPersistSiblingMax {
				return
			}
			seenPath[path] = true
			rows = append(rows, CachedPath{Drive: "guangya", Path: path, Entry: e, ExpiresAt: expires})
		}
		for _, prefix := range prefixes[start:] {
			add(prefix, resolved[prefix])
		}
		for _, level := range levels {
			for _, sib := range level.entries {
				path := sib.Name
				if level.parentPath != "" {
					path = level.parentPath + "/" + sib.Name
				}
				add(path, sib)
			}
		}
		putPathsAsync(c.cfg.PathCache, rows)
	}
	return FileRef{Drive: "guangya", CloudPath: normalized,
		FileID: entry.ID, Name: entry.Name, Size: entry.Size}, nil
}

func (c *Guangya) warmMemory(entries map[string]Entry, now time.Time) {
	expires := now.Add(guangyaMemCacheTTL)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pathCache == nil {
		c.pathCache = map[string]pathCacheEntry{}
	}
	if len(c.pathCache)+len(entries) > guangyaMemCacheMax {
		for path, e := range c.pathCache {
			if !now.Before(e.expires) {
				delete(c.pathCache, path)
			}
		}
		if len(c.pathCache)+len(entries) > guangyaMemCacheMax {
			c.pathCache = map[string]pathCacheEntry{}
		}
	}
	for path, e := range entries {
		c.pathCache[path] = pathCacheEntry{entry: e, expires: expires}
	}
}

// DirectURL fetches a download URL (data.signedURL, fallback
// downloadURL; cache TTL = urlDuration-300s).
func (c *Guangya) DirectURL(ctx context.Context, fileID string, p Priority) (DirectURL, error) {
	if _, err := c.EnsureToken(ctx, p); err != nil {
		return DirectURL{}, err
	}
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/get_res_download_url",
		guangyaFileIDRequest{FileID: fileID},
		guangyaAPIOptions{auth: true, retryAuth: true, priority: p})
	if err != nil {
		return DirectURL{}, err
	}
	data := payload.obj("data")
	if data == nil {
		data = jobj{}
	}
	downloadURL := data.str("signedURL", "downloadURL", "url")
	if !strings.HasPrefix(downloadURL, "http://") && !strings.HasPrefix(downloadURL, "https://") {
		return DirectURL{}, newError("guangya", KindUnknown, "光鸭直链响应缺少下载地址（暂时无法确认）")
	}
	duration := data.integer("urlDuration", "duration")
	var ttl time.Duration
	if duration > 0 {
		// duration<=300 yields a negative TTL (do-not-cache
		// sentinel), not 0: 0 means unknown and the playback
		// cache would keep the dying link for 20 minutes.
		ttl = time.Duration(duration-300) * time.Second
	}
	return DirectURL{URL: downloadURL, TTL: ttl}, nil
}
