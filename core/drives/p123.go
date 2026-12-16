package drives

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// P123Config configures the 123 client. Token is the JWT login
// state supplied by the caller from the settings secret store
// (with or without the "Bearer " prefix). There is no refresh
// endpoint; an expired token is an auth error for the upper layer
// to re-login (QR/password flows live above this package).
type P123Config struct {
	Config
	Token string
	// Bases overrides hosts by key: api (default
	// https://www.123pan.com/b/api), login. Config.BaseURL
	// overrides the api base (mock); signing still uses the
	// canonical /b/api pathname.
	Bases map[string]string
	// VerifyDelay pauses between transfer landed checks (0 = 1s).
	VerifyDelay time.Duration
	// PathCache, when set, persists Resolve path -> entry
	// (incl. etag/s3keyFlag) across restarts, Guangya口径
	// (7d TTL). Nil = in-process cache only (24h).
	PathCache PathCacheStore
}

const (
	p123DefaultBase  = "https://www.123pan.com/b/api"
	p123SignTable    = "adefghlmyijnopkqrstubcvwsz"
	p123ListLimit    = 100
	p123ListPagesMax = 1000 // 100/page => 100k entries; serial spacing unchanged
)

var p123CST = time.FixedZone("CST", 8*3600)

// SignQuery123 builds the AList-style CRC32 query signature.
// CST time YYYYMMDDHHmm digits map through the sign table ->
// timeSign=crc32; data="{ts}|{rand}|{path}|web|3|{timeSign}" ->
// dataSign=crc32; result adds {timeSign: "{ts}-{rand}-{dataSign}"}.
// path is the URL pathname (e.g. /b/api/file/list/new).
// ts/randValue of 0 mean "now / random" (tests pass fixed values).
func SignQuery123(path string, params url.Values, ts, randValue int64) url.Values {
	if ts == 0 {
		ts = time.Now().Unix()
	}
	nowStr := time.Unix(ts, 0).In(p123CST).Format("200601021504")
	var mapped strings.Builder
	for _, d := range nowStr {
		mapped.WriteByte(p123SignTable[d-'0'])
	}
	timeSign := strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(mapped.String()))), 10)
	if randValue == 0 {
		randValue = int64(rand.Intn(10000000))
	}
	data := fmt.Sprintf("%d|%d|%s|web|3|%s", ts, randValue, path, timeSign)
	dataSign := strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(data))), 10)
	out := url.Values{}
	for k, vals := range params {
		out[k] = append([]string{}, vals...)
	}
	out.Set(timeSign, fmt.Sprintf("%d-%d-%s", ts, randValue, dataSign))
	return out
}

// P123 is the 123 client. Requests carry the CRC32 query signature
// and platform/app-version headers, spaced by a default 0.1s
// limiter. 429 is throttle without retry; unknown business codes
// are retryable; invalid only on explicit share-gone evidence;
// device-risk verification is manual.
type P123 struct {
	baseClient
	cfg   P123Config
	token string

	mu        sync.Mutex
	probeAt   time.Time
	pathCache memPathCache
}

func NewP123(cfg P123Config) *P123 {
	interval := cfg.MinInterval
	if interval == 0 {
		interval = 100 * time.Millisecond
	}
	token := strings.TrimSpace(cfg.Token)
	if len(token) > 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	return &P123{
		baseClient: baseClient{cfg: cfg.Config, provider: "123",
			limiter: &rateLimiter{interval: maxDuration(interval, 0)}},
		cfg:   cfg,
		token: token,
	}
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func (c *P123) Configured() bool { return c.token != "" }

func (c *P123) base() string {
	if c.cfg.BaseURL != "" {
		return strings.TrimSuffix(c.cfg.BaseURL, "/")
	}
	if b, ok := c.cfg.Bases["api"]; ok && b != "" {
		return strings.TrimSuffix(b, "/")
	}
	return p123DefaultBase
}

func (c *P123) headers(jsonBody bool) map[string]string {
	h := map[string]string{
		"User-Agent":  browserUA,
		"Platform":    "web",
		"App-Version": "3",
		"Origin":      "https://www.123pan.com",
		"Referer":     "https://www.123pan.com/",
		"Accept":      "application/json, text/plain, */*",
	}
	if jsonBody {
		h["Content-Type"] = "application/json"
	}
	if c.token != "" {
		h["Authorization"] = "Bearer " + c.token
	}
	return h
}

// request performs one signed API request and classifies failures.
func (c *P123) request(ctx context.Context, method, path string, params url.Values, jsonBody any) (jobj, error) {
	if err := c.limiter.acquire(ctx); err != nil {
		return nil, err
	}
	signed := SignQuery123("/b/api"+path, params, c.now().Unix(), 0)
	u := c.base() + path + "?" + signed.Encode()
	var body []byte
	if jsonBody != nil {
		body, _ = json.Marshal(jsonBody)
	}
	resp, err := c.doRaw(ctx, method, u, c.headers(jsonBody != nil), body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		e := newError("123", KindNetwork, "123 网络请求失败")
		e.Err = err
		return nil, e
	}
	if resp.Status == 429 {
		e := newError("123", KindThrottle, "123 请求过于频繁（429）")
		e.StatusCode = 429
		return nil, e
	}
	if resp.Status >= 500 {
		e := newError("123", KindNetwork, "123 服务异常（HTTP %d）", resp.Status)
		e.StatusCode = resp.Status
		return nil, e
	}
	payload, jerr := decodeJSON(resp.Body)
	if jerr != nil {
		if resp.Status == 401 {
			e := newError("123", KindAuth, "123 登录已失效，请重新扫码或粘贴 token")
			e.StatusCode = 401
			return nil, e
		}
		e := newError("123", KindNetwork, "123 返回了非 JSON 响应（暂时无法确认）")
		e.StatusCode = resp.Status
		return nil, e
	}
	code := int64(0)
	if _, ok := payload.get("code"); ok {
		code = payload.integer("code")
	}
	message := payload.str("message", "msg")
	if (code == 0 || code == 200) && resp.Status < 400 {
		return payload, nil
	}
	mk := func(kind Kind, format string, args ...any) *Error {
		e := newError("123", kind, format, args...)
		e.StatusCode = resp.Status
		e.ProviderCode = strconv.FormatInt(code, 10)
		return e
	}
	switch {
	case containsAny(message, "安全风险", "短信验证码", "微信进行登录", "人机验证", "验证码"):
		return nil, mk(KindManual, "123 账号触发安全验证，请先在 123 网页登录一次或用扫码登录")
	case code == 401 || resp.Status == 401:
		return nil, mk(KindAuth, "123 登录已失效，请重新扫码或粘贴 token")
	case code == 429:
		return nil, mk(KindThrottle, "123 请求过于频繁")
	case code == 5112:
		return nil, mk(KindAuth, "123 需要登录后操作")
	case code == 5113:
		return nil, mk(KindManual, "123 流量或配额已超限")
	case containsAny(message, "分享不存在", "分享已失效", "链接已失效", "链接失效",
		"文件不存在", "已删除", "提取码错误", "访问码错误", "分享码错误"):
		return nil, mk(KindInvalid, "123 接口错误：%s", firstNonEmpty(message, strconv.FormatInt(code, 10)))
	default:
		// Unknown business code / 403: non-terminal, retryable.
		return nil, mk(KindUnknown, "123 接口错误（暂时无法确认）：%s",
			firstNonEmpty(message, strconv.FormatInt(code, 10)))
	}
}

func (c *P123) ensureAuth(ctx context.Context, probe bool) error {
	if c.token == "" {
		return newError("123", KindNotConfigured, "123 尚未登录，请扫码、密码登录或粘贴 token")
	}
	if exp := jwtExp(c.token); exp > 0 && exp <= c.now().Unix() {
		return newError("123", KindAuth, "123 登录已失效，请重新扫码或粘贴 token")
	}
	if probe {
		c.mu.Lock()
		stale := c.now().Sub(c.probeAt) > 60*time.Second
		c.mu.Unlock()
		if stale {
			if _, err := c.request(ctx, http.MethodGet, "/user/info", nil, nil); err != nil {
				return err
			}
			c.mu.Lock()
			c.probeAt = c.now()
			c.mu.Unlock()
		}
	}
	return nil
}

func p123Entry(raw jobj, parentID string) Entry {
	return Entry{
		ID:        raw.str("FileId", "fileId", "id"),
		Name:      raw.str("FileName", "fileName", "name"),
		Size:      raw.integer("Size", "size"),
		IsDir:     raw.integer("Type", "type") == 1, // Type 1 = folder
		ParentID:  parentID,
		Etag:      raw.str("Etag", "etag"),
		S3KeyFlag: raw.str("S3KeyFlag", "s3keyFlag", "s3KeyFlag"),
	}
}

// listDirPage lists one page (limit 100). next=false means the
// listing provably ended (empty page or Next==-1).
func (c *P123) listDirPage(ctx context.Context, parent int64, page int) (entries []Entry, next bool, err error) {
	params := url.Values{
		"driveId": {"0"}, "limit": {strconv.Itoa(p123ListLimit)},
		"Page": {strconv.Itoa(page)}, "parentFileId": {strconv.FormatInt(parent, 10)},
		"orderBy": {"file_id"}, "orderDirection": {"asc"}, "trashed": {"false"},
		"SearchData": {""}, "OnlyLookAbnormalFile": {"0"}, "event": {"homeListFile"},
		"operateType": {"4"}, "inDirectSpace": {"false"}, "fileCategory": {"0"},
	}
	payload, err := c.request(ctx, http.MethodGet, "/file/list/new", params, nil)
	if err != nil {
		return nil, false, err
	}
	data := payload.obj("data")
	var infoList []jobj
	nextVal := "-1"
	if data != nil {
		infoList = data.list("InfoList")
		if _, ok := data.get("Next"); ok {
			nextVal = data.str("Next")
		}
	}
	for _, item := range infoList {
		entries = append(entries, p123Entry(item, strconv.FormatInt(parent, 10)))
	}
	return entries, len(infoList) > 0 && nextVal != "-1", nil
}

// ListDir lists a directory (limit 100/page, Next==-1 stops).
// Hitting the page cap with more entries outstanding is an
// explicit error, never a silent partial listing: at 100
// entries/page the old 100-page cap truncated any directory
// over the cap and Resolve then falsely reported not-found.
func (c *P123) ListDir(ctx context.Context, parentID string) ([]Entry, error) {
	if err := c.ensureAuth(ctx, true); err != nil {
		return nil, err
	}
	parent := parseIntOr(parentID, 0)
	var entries []Entry
	for page := 1; page <= p123ListPagesMax; page++ {
		batch, next, err := c.listDirPage(ctx, parent, page)
		if err != nil {
			return nil, err
		}
		entries = append(entries, batch...)
		if !next {
			return entries, nil
		}
	}
	return nil, newError("123", KindUnknown,
		"123 目录条目过多，超过分页上限 %d 页，无法确认完整列表", p123ListPagesMax)
}

// findEntry locates name under parent, stopping at the page that
// contains it. Not-found is only reported after the listing
// provably ended; the page cap is an explicit unknown error.
func (c *P123) findEntry(ctx context.Context, parentID, name string) (*Entry, []Entry, error) {
	parent := parseIntOr(parentID, 0)
	var collected []Entry
	for page := 1; page <= p123ListPagesMax; page++ {
		batch, next, err := c.listDirPage(ctx, parent, page)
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
		if !next {
			return nil, collected, nil
		}
	}
	return nil, nil, newError("123", KindUnknown,
		"123 目录条目过多，超过分页上限，无法确认「%s」是否存在", name)
}

// InvalidatePath drops one path from both cache layers.
func (c *P123) InvalidatePath(ctx context.Context, cloudPath string) {
	normalized := strings.Join(splitCloudPath(cloudPath), "/")
	if normalized == "" {
		return
	}
	c.pathCache.delete(normalized)
	if c.cfg.PathCache != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = c.cfg.PathCache.DeletePaths(delCtx, "123", []string{normalized})
		cancel()
	}
}

// clearPathCache drops the in-process layer after a write
// through this client.
func (c *P123) clearPathCache() { c.pathCache.clear() }

// Resolve walks a cloud path to a FileRef: path cache first
// (in-process 24h -> persistent 7d, full hit = zero listing
// requests), then an early-stop page walk that warms both
// layers. The auth probe runs once per walk, not per level.
func (c *P123) Resolve(ctx context.Context, cloudPath string) (FileRef, error) {
	segments := splitCloudPath(cloudPath)
	if len(segments) == 0 {
		return FileRef{}, newError("123", KindInvalid, "云盘路径为空")
	}
	valid := func(e Entry) bool { return e.ID != "" }
	w, full := newResolveWalk(ctx, "123", segments, &c.pathCache,
		c.cfg.PathCache, c.now(), "0", valid)
	if full != nil {
		return FileRef{Drive: "123", CloudPath: w.normalized,
			FileID: full.ID, Name: full.Name, Size: full.Size,
			Etag: full.Etag, S3KeyFlag: full.S3KeyFlag}, nil
	}
	if err := c.ensureAuth(ctx, true); err != nil {
		return FileRef{}, err
	}
	parent := w.parent
	var entry *Entry
	for i := w.start; i < len(segments); i++ {
		found, collected, err := c.findEntry(ctx, parent, segments[i])
		if err != nil {
			return FileRef{}, err
		}
		w.recordLevel(i, collected)
		if found == nil {
			w.notFound(ctx, i)
			return FileRef{}, newError("123", KindNotFound, "123 中未找到：%s", cloudPath)
		}
		entry = found
		w.resolved[w.prefixes[i]] = *entry
		if i < len(segments)-1 {
			if !entry.IsDir {
				return FileRef{}, newError("123", KindNotFound, "123 路径中间段不是目录：%s", segments[i])
			}
			parent = entry.ID
		}
	}
	if entry.IsDir {
		return FileRef{}, newError("123", KindNotFound, "123 路径指向目录而非文件：%s", cloudPath)
	}
	w.finish(ctx)
	return FileRef{Drive: "123", CloudPath: w.normalized,
		FileID: entry.ID, Name: entry.Name, Size: entry.Size,
		Etag: entry.Etag, S3KeyFlag: entry.S3KeyFlag}, nil
}

// DirectURL fetches a download URL via POST /file/download_info
// (signed query + Bearer token, like every 123 call here).
// NOTE: the Python Tesee client has no 123 direct-url path (123 is
// transfer-only there); this follows the AList 123pan driver shape
// and still needs live verification before playback use. A ref
// missing etag/s3keyFlag/name/size is completed from CloudPath via
// Resolve first, since download_info keys off those fields.
func (c *P123) DirectURL(ctx context.Context, ref FileRef) (DirectURL, error) {
	if err := c.ensureAuth(ctx, false); err != nil {
		return DirectURL{}, err
	}
	if (ref.FileID == "" || ref.Etag == "" || ref.S3KeyFlag == "" ||
		ref.Name == "" || ref.Size == 0) && ref.CloudPath != "" {
		resolved, err := c.Resolve(ctx, ref.CloudPath)
		if err != nil {
			return DirectURL{}, err
		}
		if ref.FileID == "" {
			ref.FileID = resolved.FileID
		}
		if ref.Etag == "" {
			ref.Etag = resolved.Etag
		}
		if ref.S3KeyFlag == "" {
			ref.S3KeyFlag = resolved.S3KeyFlag
		}
		if ref.Name == "" {
			ref.Name = resolved.Name
		}
		if ref.Size == 0 {
			ref.Size = resolved.Size
		}
	}
	fileID := parseIntOr(ref.FileID, 0)
	if fileID == 0 {
		return DirectURL{}, newError("123", KindInvalid, "123 直链缺少 fileId")
	}
	payload, err := c.request(ctx, http.MethodPost, "/file/download_info", nil, p123DownloadInfoRequest{
		DriveID: 0, Etag: ref.Etag, FileID: fileID,
		S3KeyFlag: ref.S3KeyFlag, Type: 0,
		FileName: ref.Name, Size: ref.Size,
	})
	if err != nil {
		return DirectURL{}, err
	}
	downloadURL := p123DownloadURL(payload)
	if !strings.HasPrefix(downloadURL, "http://") && !strings.HasPrefix(downloadURL, "https://") {
		return DirectURL{}, newError("123", KindUnknown, "123 直链响应缺少下载地址（暂时无法确认）")
	}
	return DirectURL{URL: downloadURL, TTL: p123TTLFromURL(downloadURL, c.now())}, nil
}

// p123DownloadURL extracts the download URL from a download_info
// payload, tolerating the field-name and nesting variants the API
// has used (data.DownloadUrl / downloadUrl / url, occasionally
// one level deeper).
func p123DownloadURL(payload jobj) string {
	keys := []string{"DownloadUrl", "downloadUrl", "DownloadURL",
		"download_url", "url", "Url"}
	if data := payload.obj("data"); data != nil {
		if u := data.str(keys...); u != "" {
			return u
		}
		if nested := data.obj("data"); nested != nil {
			if u := nested.str(keys...); u != "" {
				return u
			}
		}
	}
	return payload.str(keys...)
}

// p123TTLFromURL derives the cache TTL from an expiry query param
// (t / expires / expire / exp, unix seconds or milliseconds) with
// the same 5-minute safety margin as ttlFromURL. Unknown expiry
// returns 0, which the playback cache treats as its short default.
func p123TTLFromURL(rawURL string, now time.Time) time.Duration {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	for _, key := range []string{"t", "expires", "expire", "exp"} {
		v := u.Query().Get(key)
		if v == "" {
			continue
		}
		ts, err := strconv.ParseFloat(v, 64)
		if err != nil || ts <= 0 {
			continue
		}
		if ts > 1e12 { // milliseconds
			ts /= 1000
		}
		// Known expiry inside the margin: negative
		// do-not-cache sentinel, not unknown (0).
		return time.Duration(ts-300-float64(now.Unix())) * time.Second
	}
	return 0
}

// ResolveURL resolves a cloud path to a direct URL, matching the
// playback drive interface shape (ua/prefetch unused: 123 links
// are not UA-bound in the download_info flow).
func (c *P123) ResolveURL(ctx context.Context, cloudPath, _ string, _ bool) (DirectURL, error) {
	ref, err := c.Resolve(ctx, cloudPath)
	if err != nil {
		return DirectURL{}, err
	}
	return c.DirectURL(ctx, ref)
}

func parseIntOr(s string, def int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return def
	}
	return n
}
