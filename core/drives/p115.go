package drives

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// P115Config configures the 115 client. Cookie is the login state
// ("UID=...; CID=...; SEID=...; KID=...") supplied by the caller
// from the settings secret store.
type P115Config struct {
	Config
	Cookie string
	// Bases overrides individual hosts by key: webapi, proapi,
	// passport, my, uplb, lixian, www, points. Config.BaseURL
	// overrides all of them (mock).
	Bases map[string]string
	// OSSBaseURL, if set, replaces the OSS bucket host
	// (https://{bucket}.oss-cn-shenzhen.aliyuncs.com) for mocks.
	// The bucket still participates in the signature.
	OSSBaseURL string
	// VerifyDelay is the pause between landed-verification polls
	// (0 = 500ms default).
	VerifyDelay time.Duration
	// PathCache, when set, persists Resolve path -> entry
	// (incl. pickcode) across restarts, Guangya口径 (7d TTL).
	// Nil = in-process cache only (24h).
	PathCache PathCacheStore
}

var p115DefaultBases = map[string]string{
	"webapi":   "https://webapi.115.com",
	"proapi":   "https://proapi.115.com",
	"passport": "https://passportapi.115.com",
	"qrcode":   "https://qrcodeapi.115.com",
	"my":       "https://my.115.com",
	"uplb":     "https://uplb.115.com",
	"lixian":   "https://lixian.115.com",
	"www":      "https://115.com",
	"points":   "https://points.115.com",
}

// P115 is the 115 client. Requests are serialized through the
// process-wide shared 115 gate (shared_gate.go) with a default
// batch spacing of 0.8s (risk
// control) and a shorter playback spacing; both configurable.
// Transport errors and HTTP 5xx are retried with backoff; 429
// (throttle) and 401 (auth) are never retried.
type P115 struct {
	baseClient
	cfg    P115Config
	cookie string

	mu           sync.Mutex
	pathCache    memPathCache
	userKey      string
	sts          *stsCreds
	stsExpiresAt time.Time
	offlineSign  *offlineSignCache

	m115N *big.Int
	m115E *big.Int
}

type stsCreds struct {
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
}

type offlineSignCache struct {
	uid, sign, time string
	at              time.Time
}

func NewP115(cfg P115Config) *P115 {
	batch := cfg.MinInterval
	if batch == 0 {
		batch = 800 * time.Millisecond
	}
	playback := cfg.PlaybackInterval
	if playback == 0 {
		playback = 150 * time.Millisecond
	}
	// Real-endpoint instances share the process-wide 115 gate
	// (shared_gate.go); mock/disabled-spacing rigs stay private.
	gate := newSerialGate(batch, playback)
	if !privateGate(cfg.Config, len(cfg.Bases) > 0 || cfg.OSSBaseURL != "") {
		gate = gateFor("115", batch, playback,
			cfg.MinInterval != 0, cfg.PlaybackInterval != 0, 0, false)
	}
	return &P115{
		baseClient: baseClient{cfg: cfg.Config, provider: "115", gate: gate},
		cfg:        cfg,
		cookie:     strings.TrimSpace(cfg.Cookie),
		m115N:      m115RSAN,
		m115E:      m115RSAE,
	}
}

func (c *P115) Configured() bool { return c.cookie != "" }

// PathCacheEnabled reports whether the persistent path cache
// is injected (diagnostics/tests).
func (c *P115) PathCacheEnabled() bool { return c.cfg.PathCache != nil }

// UserID extracts the numeric UID from the cookie.
func (c *P115) UserID() (int64, error) {
	for _, part := range strings.Split(c.cookie, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "UID=") {
			head := strings.SplitN(strings.TrimPrefix(part, "UID="), "_", 2)[0]
			if n, err := strconv.ParseInt(head, 10, 64); err == nil {
				return n, nil
			}
		}
	}
	return 0, newError("115", KindAuth, "115 cookie 缺少有效的 UID")
}

func (c *P115) base(host string) string {
	if c.cfg.BaseURL != "" {
		return strings.TrimSuffix(c.cfg.BaseURL, "/")
	}
	if b, ok := c.cfg.Bases[host]; ok && b != "" {
		return strings.TrimSuffix(b, "/")
	}
	return p115DefaultBases[host]
}

func (c *P115) url(host, path string, query url.Values) string {
	u := c.base(host) + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (c *P115) headers(ua string, extra map[string]string) map[string]string {
	if ua == "" {
		ua = c.cfg.UserAgent
	}
	if ua == "" {
		ua = browserUA
	}
	h := map[string]string{"Cookie": c.cookie, "User-Agent": ua}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func (c *P115) requireCookie() error {
	if c.cookie == "" {
		return newError("115", KindNotConfigured, "115 尚未配置 cookie，请先登录")
	}
	return nil
}

// do performs one gated request. Retry policy is idempotency-
// based: GET/HEAD retry on transport error / HTTP 5xx with
// backoff; every other method is treated as a non-idempotent
// write and is NEVER auto-retried — a transport failure or 5xx
// after the server applied the write (mkdir / move / delete /
// share-receive / offline-add / rapid-init) would otherwise
// duplicate it. The caller reconciles (landed checks, re-list)
// before any deliberate retry. Read-only POSTs (downurl) opt in
// via doIdempotent. 429 -> throttle, 401 -> auth, never retried.
func (c *P115) do(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte) (*rawResponse, error) {
	return c.doRetry(ctx, p, method, url, headers, body,
		method == http.MethodGet || method == http.MethodHead)
}

// doIdempotent is do for read-only POSTs whose repetition is safe.
func (c *P115) doIdempotent(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte) (*rawResponse, error) {
	return c.doRetry(ctx, p, method, url, headers, body, true)
}

func (c *P115) doRetry(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte, idempotent bool) (*rawResponse, error) {
	backoffs := c.backoffs()
	if !idempotent {
		backoffs = nil
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, backoffs[attempt-1]); err != nil {
				return nil, err
			}
		}
		release, err := c.acquire(ctx, p)
		if err != nil {
			return nil, err
		}
		resp, reqErr := c.doRaw(ctx, method, url, headers, body)
		release()
		if reqErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = reqErr
			if attempt < len(backoffs) {
				continue
			}
			msg := "115 网络请求失败"
			if !idempotent {
				msg += "（写请求未自动重试，结果未知，请核对后重试）"
			}
			e := newError("115", KindNetwork, "%s", msg)
			e.Err = lastErr
			return nil, e
		}
		switch {
		case resp.Status == 429:
			e := newError("115", KindThrottle, "115 请求过于频繁（429）")
			e.StatusCode = 429
			return nil, e
		case resp.Status == 401:
			e := newError("115", KindAuth, "115 登录已失效，请重新登录")
			e.StatusCode = 401
			return nil, e
		case resp.Status >= 500:
			lastErr = fmt.Errorf("http %d", resp.Status)
			if attempt < len(backoffs) {
				continue
			}
			msg := fmt.Sprintf("115 服务异常（HTTP %d，重试耗尽）", resp.Status)
			if !idempotent {
				msg = fmt.Sprintf("115 服务异常（HTTP %d，写请求未自动重试，结果未知，请核对后重试）", resp.Status)
			}
			e := newError("115", KindNetwork, "%s", msg)
			e.StatusCode = resp.Status
			return nil, e
		}
		return resp, nil
	}
}

func (c *P115) doJSON(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte) (jobj, error) {
	return c.doJSONRetry(ctx, p, method, url, headers, body,
		method == http.MethodGet || method == http.MethodHead)
}

// doJSONIdempotent is doJSON for read-only POSTs (downurl).
func (c *P115) doJSONIdempotent(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte) (jobj, error) {
	return c.doJSONRetry(ctx, p, method, url, headers, body, true)
}

func (c *P115) doJSONRetry(ctx context.Context, p Priority, method, url string, headers map[string]string, body []byte, idempotent bool) (jobj, error) {
	resp, err := c.doRetry(ctx, p, method, url, headers, body, idempotent)
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		payload, _ := decodeJSON(resp.Body)
		return nil, c.payloadError(payload, resp.Status, "115 请求失败")
	}
	payload, err := decodeJSON(resp.Body)
	if err != nil {
		e := newError("115", KindNetwork, "115 响应不是有效 JSON（暂时无法确认）")
		e.StatusCode = resp.Status
		return nil, e
	}
	return payload, nil
}

func p115Errno(payload jobj) (int64, bool) {
	if payload == nil {
		return 0, false
	}
	for _, k := range []string{"errno", "errNo", "error_code", "code"} {
		if v, ok := payload.get(k); ok {
			return asInt(v), true
		}
	}
	return 0, false
}

func p115Msg(payload jobj) string {
	if payload == nil {
		return ""
	}
	return payload.str("msg", "message", "error")
}

// p115IsAuthErrno reports whether errno means the login state is
// gone: 99 (login invalid) and 990001 (LifeEvent 登录超时).
// Both are terminal auth failures, never retryable unknowns.
func p115IsAuthErrno(errno int64) bool {
	return errno == 99 || errno == 990001
}

// payloadError classifies a failed 115 payload. errno 99/990001 =
// auth, 911 = manual verification, 10008 = invalid; other errnos
// stay unknown (retryable) unless the message explicitly says
// otherwise.
func (c *P115) payloadError(payload jobj, status int, fallback string) *Error {
	errno, hasErrno := p115Errno(payload)
	msg := p115Msg(payload)
	kind := KindUnknown
	switch {
	case p115IsAuthErrno(errno):
		kind = KindAuth
		if msg == "" {
			msg = "115 登录已失效，请重新登录"
		}
	case errno == 911:
		kind = KindManual
		if msg == "" {
			msg = "115 需要安全验证，请在网页完成验证码后重试"
		}
	case errno == 10008:
		kind = KindInvalid
	default:
		if k, ok := classifyMessage(msg); ok {
			kind = k
		} else if status >= 400 {
			kind = classifyHTTP(status, msg)
		}
	}
	if msg == "" {
		msg = fallback
	}
	e := newError("115", kind, "%s", msg)
	e.StatusCode = status
	if hasErrno {
		e.ProviderCode = strconv.FormatInt(errno, 10)
	}
	return e
}

func p115StateOK(payload jobj) bool {
	errno, _ := p115Errno(payload)
	return truthy(payload["state"]) && !p115IsAuthErrno(errno)
}

func formBody(vals url.Values) []byte { return []byte(vals.Encode()) }

var formCT = map[string]string{"Content-Type": "application/x-www-form-urlencoded"}

// ListDirPage lists one page (limit capped at 1000).
func (c *P115) ListDirPage(ctx context.Context, cid string, offset, limit int, p Priority) ([]Entry, int, error) {
	if err := c.requireCookie(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	if cid == "" {
		cid = "0"
	}
	q := url.Values{
		"aid": {"1"}, "cid": {cid}, "show_dir": {"1"},
		"offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)},
		"o": {"file_name"}, "asc": {"1"}, "cur": {"1"},
	}
	payload, err := c.doJSON(ctx, p, http.MethodGet, c.url("webapi", "/files", q), c.headers("", nil), nil)
	if err != nil {
		return nil, 0, err
	}
	if !truthy(payload["state"]) {
		return nil, 0, c.payloadError(payload, 200, "115 列目录失败")
	}
	count := int(payload.integer("count"))
	var items []Entry
	for _, raw := range payload.list("data") {
		items = append(items, p115Entry(raw, cid))
	}
	return items, count, nil
}

func p115Entry(raw jobj, parentCID string) Entry {
	fc, hasFC := raw.get("fc")
	var isDir bool
	if hasFC {
		isDir = asInt(fc) == 0
	} else {
		_, hasFID := raw.get("fid")
		isDir = !hasFID
	}
	id := ""
	if isDir {
		id = raw.str("cid", "fid")
	} else {
		id = raw.str("fid", "cid")
	}
	var modified int64
	for _, k := range []string{"te", "tu", "t", "upt"} {
		if v, ok := raw.get(k); ok {
			if n := int64(asFloat(v)); n > modified {
				modified = n
			}
		}
	}
	parent := raw.str("pid")
	if parent == "" {
		parent = parentCID
	}
	return Entry{
		ID: id, Name: raw.str("n", "name"), Size: raw.integer("s", "size"),
		IsDir: isDir, ParentID: parent, Pickcode: raw.str("pc"),
		SHA1: strings.ToUpper(raw.str("sha1", "sha")), Modified: modified,
	}
}

const p115ListPagesMax = 10000

// ListDir lists a whole directory, paging at 1000. Hitting the
// page cap with entries outstanding is an error, never a silent
// partial listing (callers judge missing/deleted from it).
func (c *P115) ListDir(ctx context.Context, cid string, p Priority) ([]Entry, error) {
	var items []Entry
	offset := 0
	for page := 0; page < p115ListPagesMax; page++ {
		batch, count, err := c.ListDirPage(ctx, cid, offset, 1000, p)
		if err != nil {
			return nil, err
		}
		items = append(items, batch...)
		offset += len(batch)
		if len(batch) == 0 || (count > 0 && len(items) >= count) ||
			(count == 0 && len(batch) < 1000) {
			return items, nil
		}
	}
	return nil, newError("115", KindUnknown,
		"115 目录条目过多，超过分页上限 %d 页，无法确认完整列表", p115ListPagesMax)
}

// findEntry locates name under cid, stopping at the page that
// contains it (early stop: a huge root must not be listed whole
// per play). Serial paging only — 115风控口径 forbids raising
// the request rate, so no wave parallelism like Guangya; the
// path cache is what makes repeat resolves free. Collected
// siblings are returned for cache warming. Not-found is only
// reported after the listing provably ended; the page cap is an
// explicit unknown error, not a false not-found.
func (c *P115) findEntry(ctx context.Context, cid, name string, p Priority) (*Entry, []Entry, error) {
	var collected []Entry
	offset := 0
	for page := 0; page < p115ListPagesMax; page++ {
		batch, count, err := c.ListDirPage(ctx, cid, offset, 1000, p)
		if err != nil {
			return nil, nil, err
		}
		if len(collected) < pathCachePersistMax {
			collected = append(collected, batch...)
			if len(collected) > pathCachePersistMax {
				collected = collected[:pathCachePersistMax]
			}
		}
		for i := range batch {
			if batch[i].Name == name {
				return &batch[i], collected, nil
			}
		}
		offset += len(batch)
		if len(batch) == 0 || (count > 0 && offset >= count) ||
			(count == 0 && len(batch) < 1000) {
			return nil, collected, nil
		}
	}
	return nil, nil, newError("115", KindUnknown,
		"115 目录条目过多，超过分页上限，无法确认「%s」是否存在", name)
}

// InvalidatePath drops one path from both cache layers
// (direct-URL failure self-heal).
func (c *P115) InvalidatePath(ctx context.Context, cloudPath string) {
	normalized := strings.Join(splitCloudPath(cloudPath), "/")
	if normalized == "" {
		return
	}
	c.pathCache.delete(normalized)
	if c.cfg.PathCache != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = c.cfg.PathCache.DeletePaths(delCtx, "115", []string{normalized})
		cancel()
	}
}

// clearPathCache drops the in-process layer after a write
// through this client (move/rename/delete/mkdir/transfer may
// have changed any cached mapping). The persistent layer is
// left to TTL + direct-URL self-heal: it cannot be enumerated.
func (c *P115) clearPathCache() { c.pathCache.clear() }

// Resolve walks a cloud path to a FileRef: path cache first
// (in-process 24h -> persistent 7d, full hit = zero listing
// requests, longest directory prefix = remaining levels only),
// then an early-stop page walk that warms both layers with the
// resolved prefixes and the siblings seen along the way.
func (c *P115) Resolve(ctx context.Context, cloudPath string, p Priority) (FileRef, error) {
	segments := splitCloudPath(cloudPath)
	if len(segments) == 0 {
		return FileRef{}, newError("115", KindInvalid, "云盘路径为空")
	}
	valid := func(e Entry) bool { return e.ID != "" && e.Pickcode != "" }
	w, full := newResolveWalk(ctx, "115", segments, &c.pathCache,
		c.cfg.PathCache, c.now(), "0", valid)
	if full != nil {
		return FileRef{Drive: "115", CloudPath: w.normalized,
			FileID: full.ID, Pickcode: full.Pickcode,
			Name: full.Name, Size: full.Size}, nil
	}
	cid := w.parent
	var entry *Entry
	for i := w.start; i < len(segments); i++ {
		found, collected, err := c.findEntry(ctx, cid, segments[i], p)
		if err != nil {
			return FileRef{}, err
		}
		w.recordLevel(i, collected)
		if found == nil {
			w.notFound(ctx, i)
			return FileRef{}, newError("115", KindNotFound, "115 中未找到：%s", cloudPath)
		}
		entry = found
		w.resolved[w.prefixes[i]] = *entry
		if i < len(segments)-1 {
			if !entry.IsDir {
				return FileRef{}, newError("115", KindNotFound, "115 路径中间段不是目录：%s", segments[i])
			}
			cid = entry.ID
		}
	}
	if entry.IsDir {
		return FileRef{}, newError("115", KindNotFound, "115 路径指向目录而非文件：%s", cloudPath)
	}
	if entry.Pickcode == "" {
		return FileRef{}, newError("115", KindInvalid, "115 文件缺少 pickcode，无法取直链")
	}
	w.finish(ctx)
	return FileRef{Drive: "115", CloudPath: w.normalized,
		FileID: entry.ID, Pickcode: entry.Pickcode, Name: entry.Name, Size: entry.Size}, nil
}

// DirectURL fetches a download URL for ref. The URL is bound to
// the fetching UA (and possibly IP): pass the playback client's UA.
// Primary path is proapi chrome/downurl (M115); on failure it
// falls back to webapi files/download, except for auth/throttle/
// manual errors which are returned as-is.
func (c *P115) DirectURL(ctx context.Context, ref FileRef, ua string, p Priority) (DirectURL, error) {
	if err := c.requireCookie(); err != nil {
		return DirectURL{}, err
	}
	if ref.Pickcode == "" {
		return DirectURL{}, newError("115", KindInvalid, "115 直链缺少 pickcode")
	}
	du, err := c.directURLDownurl(ctx, ref, ua, p)
	if err == nil {
		return du, nil
	}
	switch KindOf(err) {
	case KindAuth, KindThrottle, KindManual, KindNotConfigured:
		return DirectURL{}, err
	}
	return c.directURLWebAPI(ctx, ref, ua, p)
}

func (c *P115) directURLDownurl(ctx context.Context, ref FileRef, ua string, p Priority) (DirectURL, error) {
	body := fmt.Sprintf(`{"pickcode":%q}`, ref.Pickcode)
	q := url.Values{"t": {strconv.FormatInt(c.now().UnixMilli(), 10)}}
	headers := c.headers(ua, map[string]string{
		"Referer": "https://115.com/", "Accept": "application/json, text/plain, */*",
		"Content-Type": "application/x-www-form-urlencoded",
	})
	form := url.Values{"data": {m115Encrypt([]byte(body), c.m115N, c.m115E)}}
	payload, err := c.doJSONIdempotent(ctx, p, http.MethodPost, c.url("proapi", "/app/chrome/downurl", q), headers, formBody(form))
	if err != nil {
		return DirectURL{}, err
	}
	if state, ok := payload.get("state"); ok && !truthy(state) {
		return DirectURL{}, c.payloadError(payload, 200, "115 直链获取失败")
	}
	encoded := payload.str("data")
	if encoded == "" {
		return DirectURL{}, newError("115", KindUnknown, "115 直链响应缺少加密数据（暂时无法确认）")
	}
	plain, err := m115Decrypt(encoded, c.m115N, c.m115E)
	if err != nil {
		e := newError("115", KindUnknown, "115 直链响应解密失败（暂时无法确认）")
		e.Err = err
		return DirectURL{}, e
	}
	decoded, err := decodeJSON(plain)
	if err != nil {
		return DirectURL{}, newError("115", KindUnknown, "115 直链响应解密后非 JSON（暂时无法确认）")
	}
	downloadURL := extractDownurlURL(decoded, ref.FileID)
	if !strings.HasPrefix(downloadURL, "http://") && !strings.HasPrefix(downloadURL, "https://") {
		return DirectURL{}, newError("115", KindUnknown, "115 直链响应缺少下载地址（暂时无法确认）")
	}
	return DirectURL{URL: downloadURL, TTL: ttlFromURL(downloadURL, c.now())}, nil
}

// extractDownurlURL handles the downurl payload shapes: direct
// {url:{url}} / {url:"..."} and the live shape keyed by file_id
// {<file_id>:{url:{url:...},...}}. The ref's file_id wins when
// present; otherwise keys are tried in sorted order.
func extractDownurlURL(decoded jobj, fileID string) string {
	pick := func(o jobj) string {
		if o == nil {
			return ""
		}
		if u := o.obj("url"); u != nil {
			if s := u.str("url"); s != "" {
				return s
			}
		}
		return o.str("url", "download_url", "down_url")
	}
	if s := pick(decoded); s != "" {
		return s
	}
	if fileID != "" {
		if s := pick(decoded.obj(fileID)); s != "" {
			return s
		}
	}
	for _, k := range sortedKeys(decoded) {
		if s := pick(decoded.obj(k)); s != "" {
			return s
		}
	}
	return ""
}

func (c *P115) directURLWebAPI(ctx context.Context, ref FileRef, ua string, p Priority) (DirectURL, error) {
	q := url.Values{"pickcode": {ref.Pickcode}}
	headers := c.headers(ua, map[string]string{
		"Referer": "https://115.com/", "Accept": "application/json, text/plain, */*",
	})
	payload, err := c.doJSON(ctx, p, http.MethodGet, c.url("webapi", "/files/download", q), headers, nil)
	if err != nil {
		return DirectURL{}, err
	}
	if state, ok := payload.get("state"); ok && !truthy(state) {
		return DirectURL{}, c.payloadError(payload, 200, "115 直链获取失败")
	}
	downloadURL := extractDownloadURL(payload)
	if downloadURL == "" {
		return DirectURL{}, newError("115", KindUnknown, "115 直链响应缺少下载地址（暂时无法确认）")
	}
	return DirectURL{URL: downloadURL, TTL: ttlFromURL(downloadURL, c.now())}, nil
}

func extractDownloadURL(payload jobj) string {
	candidates := []string{payload.str("file_url")}
	if data := payload.obj("data"); data != nil {
		if u := data.obj("url"); u != nil {
			candidates = append(candidates, u.str("url"))
		}
		candidates = append(candidates, data.str("url"), data.str("download_url"), data.str("down_url"))
	}
	candidates = append(candidates, payload.str("url"))
	for _, cand := range candidates {
		if strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://") {
			return cand
		}
	}
	return ""
}

// ttlFromURL: the `t` query param is the expiry unix timestamp;
// cache for t-300-now (5-minute safety margin).
func ttlFromURL(rawURL string, now time.Time) time.Duration {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	ts, err := strconv.ParseFloat(u.Query().Get("t"), 64)
	if err != nil {
		return 0
	}
	// Expiry known but inside the safety margin: negative
	// do-not-cache sentinel (0 would mean unknown and the
	// playback cache would keep the dying link for 20 minutes).
	return time.Duration(ts-300-float64(now.Unix())) * time.Second
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
