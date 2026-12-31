package unlock

import (
	"context"
	"encoding/json"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Jying （聚影） client. Two credentials: the personal API Key
// (unbound-AppID scope per the account integration page: GET/HEAD
// queries plus the check-in POST) and the caller-supplied
// X-App-User-Token login state, which unlock POSTs still need.
// The server rotates the login token via the x-refreshed-token
// response header, captured here and reported through OnTokenRefresh
// so the caller can persist it. On a proven auth failure Relogin (if
// set) is called once and the request retried once — the caller owns
// credentials and login cooldown policy.
//
// Error discipline matches Tesee: only 401 / explicit login-expired
// wording triggers re-login; 403 and unknown errors are non-terminal
// retryable, never judged as a dead link.
type Jying struct {
	BaseURL string // default https://www.jying.top
	Token   string
	// APIKey is the personal API Key from the account integration
	// page. Preferred for queries/check-in (it does not expire
	// like the login token); never sent on unlock POSTs, which
	// the unbound key is not scoped for.
	APIKey string
	HTTP   *http.Client
	// OnTokenRefresh persists a rotated token.
	OnTokenRefresh func(token string)
	// Relogin returns a fresh token after an auth failure.
	Relogin func(ctx context.Context) (string, error)
	// SearchInterval paces every query/check-in request (the
	// movie search AND each resource-page expansion — pacing only
	// the first request let one search burst up to nine resource
	// calls and tripped the personal-Key cooldown 2026-12-23).
	// UnlockInterval paces unlock POSTs. NewJying defaults both
	// to 6s; zero disables pacing (tests).
	SearchInterval time.Duration
	UnlockInterval time.Duration

	mu          sync.Mutex
	unlockCache map[string]jyingCacheEntry
}

// jyingRequestLimiter is process-wide, not per-client: subs,
// check-in and manual paths construct separate Jying clients, and
// a per-client limiter would let those paths burst in parallel
// against the same personal API Key / account.
var jyingRequestLimiter rateLimiter

// jyingRequestSem enforces the personal-Key guide's concurrency
// limit of 1 across the whole process (the rate limiter only
// spaces request starts; a slow response could otherwise overlap
// the next paced request). Held only around the HTTP call, never
// across relogin recursion.
var jyingRequestSem = make(chan struct{}, 1)

type jyingCacheEntry struct {
	at  time.Time
	res Result
}

const jyingDefaultBase = "https://www.jying.top"

// JyingMaxUnlocksPerSearch is the per-search unlock budget the
// caller enforces (Tesee: 12).
const JyingMaxUnlocksPerSearch = 12

const jyingUnlockCacheTTL = 10 * time.Minute

var jyingAuthHints = []string{
	"未登录", "登录已失效", "请先登录", "重新登录", "登录失效",
	"登录已过期", "用户名或密码错误", "账号或密码错误",
}

// NewJying builds a client with conservative throttling: one
// upstream request start every 6s across the whole process.
func NewJying(token string) *Jying {
	return &Jying{
		BaseURL: jyingDefaultBase, Token: token,
		SearchInterval: 6 * time.Second, UnlockInterval: 6 * time.Second,
	}
}

func (c *Jying) Source() string { return SourceJying }

func (c *Jying) base() string {
	if strings.TrimSpace(c.BaseURL) == "" {
		return jyingDefaultBase
	}
	return strings.TrimSuffix(c.BaseURL, "/")
}

func (c *Jying) token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Token
}

func (c *Jying) setToken(tok string) {
	if tok == "" {
		return
	}
	c.mu.Lock()
	changed := tok != c.Token
	c.Token = tok
	cb := c.OnTokenRefresh
	c.mu.Unlock()
	if changed && cb != nil {
		cb(tok)
	}
}

// apiKeyPath maps an app path to the personal-Key surface
// (developer guide, verified live 2026-12-20): read queries live
// under /api/read/v1/, own check-in under /api/key/v1/. The key
// does NOT authenticate /api/app/ paths. ok=false means the key
// cannot carry this request (profile, bonus pool, unlock).
func apiKeyPath(method, path string) (string, bool) {
	switch {
	case method == http.MethodGet && path == "/api/app/movies/":
		return "/api/read/v1/movies/", true
	case method == http.MethodGet && strings.HasPrefix(path, "/api/app/movie/") &&
		strings.HasSuffix(path, "/resources/"):
		return "/api/read/v1/movie/" +
			strings.TrimSuffix(strings.TrimPrefix(path, "/api/app/movie/"), "/resources/") +
			"/resources/", true
	case method == http.MethodPost && path == "/api/app/checkin/do/":
		return "/api/key/v1/checkin/do/", true
	}
	return "", false
}

func (c *Jying) request(ctx context.Context, method, path string,
	query url.Values, body any, retryAuth bool) (map[string]any, error) {
	if c.APIKey != "" {
		if keyPath, ok := apiKeyPath(method, path); ok {
			out, err := c.requestAuth(ctx, method, keyPath, query, body, false, true)
			if err == nil {
				return out, nil
			}
			// Key rejected (revoked / disabled): fall back to the
			// login token on the app path when one is stored, so
			// a bad key never breaks a working login.
			if AsError(err).Kind != KindAuth || c.token() == "" {
				return nil, err
			}
		}
	}
	return c.requestAuth(ctx, method, path, query, body, retryAuth, false)
}

func (c *Jying) requestAuth(ctx context.Context, method, path string,
	query url.Values, body any, retryAuth, useAPIKey bool) (map[string]any, error) {
	u := c.base() + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rawBody []byte
	if body != nil {
		rawBody, _ = json.Marshal(body)
	}
	headers := http.Header{
		"User-Agent":       {"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"},
		"Accept":           {"application/json, text/plain, */*"},
		"X-Requested-With": {"XMLHttpRequest"},
		"Origin":           {c.base()},
		"Referer":          {c.base() + "/"},
	}
	if useAPIKey {
		// Canonical personal-Key header per the developer guide.
		headers.Set("X-API-Key", c.APIKey)
	} else if tok := c.token(); tok != "" {
		headers.Set("X-App-User-Token", tok)
	}
	// Pace EVERY upstream request start, including resource-page
	// expansion, check-in and the auth fallback retry. The old
	// code paced only the initial movie search, so a single
	// subscription check could fire the search plus up to nine
	// resource requests back-to-back.
	interval := c.SearchInterval
	if strings.Contains(path, "/access/") {
		interval = c.UnlockInterval
	}
	if err := jyingRequestLimiter.wait(ctx, interval); err != nil {
		return nil, err
	}
	client := c.HTTP
	if client == nil {
		client = defaultHTTPClient()
	}
	select {
	case jyingRequestSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	resp, err := doJSON(ctx, client, SourceJying, method, u, headers, rawBody)
	<-jyingRequestSem
	if err != nil {
		return nil, err
	}
	if refreshed := resp.Header.Get("x-refreshed-token"); refreshed != "" && !useAPIKey {
		c.setToken(refreshed)
	}
	if resp.Status == http.StatusTooManyRequests {
		return nil, jyingThrottleError(resp)
	}
	if resp.Status >= 500 {
		e := newError(SourceJying, KindNetwork,
			"聚影服务异常（HTTP "+strconv.Itoa(resp.Status)+"）")
		e.StatusCode = resp.Status
		return nil, e
	}
	if !resp.JSONOK {
		if resp.Status == http.StatusUnauthorized {
			if retryAuth && c.Relogin != nil {
				if err := c.relogin(ctx); err != nil {
					return nil, err
				}
				return c.requestAuth(ctx, method, path, query, body, false, useAPIKey)
			}
			e := newError(SourceJying, KindAuth, jyingAuthMessage(useAPIKey))
			e.StatusCode = 401
			return nil, e
		}
		e := newError(SourceJying, KindNetwork, "聚影返回了非 JSON 响应（暂时无法确认）")
		e.StatusCode = resp.Status
		return nil, e
	}
	bodyMap := resp.JSON
	if bodyMap == nil {
		bodyMap = map[string]any{"data": resp.JSONArr}
	}
	status := firstStr(bodyMap, "status")
	message := firstStr(bodyMap, "message", "msg", "error")
	if status == "error" || (resp.Status >= 400 && status != "success") {
		if isJyingThrottleMessage(message) {
			return nil, jyingThrottleError(resp)
		}
		authish := resp.Status == http.StatusUnauthorized
		for _, hint := range jyingAuthHints {
			if strings.Contains(message, hint) {
				authish = true
			}
		}
		if authish {
			if retryAuth && c.Relogin != nil {
				if err := c.relogin(ctx); err != nil {
					return nil, err
				}
				return c.requestAuth(ctx, method, path, query, body, false, useAPIKey)
			}
			e := newError(SourceJying, KindAuth, jyingAuthMessage(useAPIKey))
			e.StatusCode = resp.Status
			return nil, e
		}
		for _, hint := range []string{"资源不存在", "资源已下架", "已删除", "链接已失效", "积分不足"} {
			if strings.Contains(message, hint) {
				e := newError(SourceJying, KindInvalid,
					"聚影接口错误："+firstNonEmpty(message, strconv.Itoa(resp.Status)))
				e.StatusCode = resp.Status
				return nil, e
			}
		}
		// Unknown error / 403: non-terminal, do not judge the link dead.
		e := newError(SourceJying, KindNetwork,
			"聚影接口错误（暂时无法确认）："+firstNonEmpty(message, strconv.Itoa(resp.Status)))
		e.StatusCode = resp.Status
		return nil, e
	}
	return bodyMap, nil
}

func jyingAuthMessage(useAPIKey bool) string {
	if useAPIKey {
		return "聚影个人 API Key 无效或无此权限，请核对设置中的 Key"
	}
	return "聚影登录已失效，请重新登录"
}

func isJyingThrottleMessage(message string) bool {
	for _, kw := range []string{
		"频繁", "冷静期", "请求过于密集", "异常调用",
		"暂时暂停", "暂停", "冷却", "额度", "限流",
		"rate limit", "too many requests",
	} {
		if strings.Contains(strings.ToLower(message), kw) {
			return true
		}
	}
	return false
}

var jyingCooldownTimeRe = regexp.MustCompile(
	`\d{4}[-/]\d{1,2}[-/]\d{1,2}[ T]\d{1,2}:\d{2}(?::\d{2})?`)

// jyingThrottleError preserves the upstream throttle/cooldown
// wording and recovery time instead of collapsing every 429 to a
// generic message. 2026-12-23 the personal-Key cooldown ran a
// full hour (to 08:12:28) while the local plain-429 pause was
// only 30m, so an automatic retry would have re-hit upstream
// during its cooldown and risked escalation.
func jyingThrottleError(resp *rawResponse) *Error {
	message := ""
	if resp.JSON != nil {
		message = firstStr(resp.JSON, "message", "msg", "error", "detail")
		if message == "" {
			message = firstStr(asMap(resp.JSON["data"]),
				"message", "msg", "error", "detail")
		}
	}
	if message == "" && len(resp.Body) > 0 && !resp.JSONOK {
		// Non-JSON throttle page: keep only a bounded snippet so a
		// declared recovery timestamp can still be parsed.
		message = strings.TrimSpace(string(resp.Body))
	}
	if !isJyingThrottleMessage(message) {
		message = "聚影请求过于频繁（429）"
	} else if r := []rune(message); len(r) > 200 {
		message = string(r[:200])
	}
	e := newError(SourceJying, KindThrottle, message)
	e.StatusCode = resp.Status
	e.CooldownUntil = parseJyingCooldownUntil(resp, message)
	return e
}

func parseJyingCooldownUntil(resp *rawResponse, message string) time.Time {
	now := time.Now()
	// Retry-After: delta-seconds or HTTP-date.
	if resp.Header != nil {
		if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
			if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
				return now.Add(time.Duration(secs) * time.Second)
			}
			if t, err := http.ParseTime(v); err == nil && t.After(now) {
				return t
			}
		}
	}
	// Structured fields, top level or under data.
	maps := []map[string]any{resp.JSON, asMap(resp.JSON["data"])}
	for _, m := range maps {
		if m == nil {
			continue
		}
		for _, key := range []string{
			"retry_after", "retry_after_seconds", "cooldown_seconds",
		} {
			if v, ok := firstValue(m, key); ok {
				if secs := toInt(v, 0); secs > 0 {
					return now.Add(time.Duration(secs) * time.Second)
				}
			}
		}
		for _, key := range []string{
			"cooldown_until", "recover_at", "recovery_at",
			"resume_at", "available_at", "unlock_at", "retry_at",
		} {
			if v, ok := firstValue(m, key); ok {
				if t := parseJyingTime(stringify(v)); t.After(now) {
					return t
				}
			}
		}
	}
	// Timestamp embedded in the human message, e.g.
	// "2026/12/23 08:12:28 后自动恢复".
	if loc := jyingCooldownTimeRe.FindString(message); loc != "" {
		if t := parseJyingTime(loc); t.After(now) {
			return t
		}
	}
	return time.Time{}
}

func parseJyingTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*60*60)
	}
	for _, layout := range []string{
		"2006/01/02 15:04:05", "2006/1/2 15:04:05",
		"2006-01-02 15:04:05", "2006-1-2 15:04:05",
		"2006/01/02 15:04", "2006/1/2 15:04",
		"2006-01-02 15:04", "2006-1-2 15:04",
		"2006-01-02T15:04:05", "2006/01/02T15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (c *Jying) relogin(ctx context.Context) error {
	tok, err := c.Relogin(ctx)
	if err != nil {
		return err
	}
	c.setToken(tok)
	return nil
}

// Profile returns the current account.
func (c *Jying) Profile(ctx context.Context) (Profile, error) {
	body, err := c.request(ctx, http.MethodGet, "/api/app/profile/", nil, nil, true)
	if err != nil {
		return Profile{}, err
	}
	user := asMap(body["user"])
	if user == nil {
		if data := asMap(body["data"]); data != nil {
			user = asMap(data["user"])
			if user == nil {
				user = data
			}
		}
	}
	if user == nil {
		user = body
	}
	return Profile{
		ID:       firstStr(user, "id", "user_id"),
		Nickname: firstStr(user, "username", "name", "nickname"),
		Points:   firstInt(user, 0, "points", "total_points", "balance", "score", "point"),
	}, nil
}

// ProbeAPIKey judges the personal API Key on a compliant read
// endpoint only (GET /api/read/v1/movies/, X-API-Key, one row):
// the key does not authenticate /api/app/profile/, so judging it
// there 401s a working key. No token fallback — the point is to
// judge the key itself. 429/suspension classify as throttle via
// the shared request path, never as expired.
func (c *Jying) ProbeAPIKey(ctx context.Context) error {
	if c.APIKey == "" {
		return newError(SourceJying, KindNotConfigured,
			"聚影未设置个人 API Key")
	}
	_, err := c.requestAuth(ctx, http.MethodGet, "/api/read/v1/movies/",
		url.Values{"page": {"1"}, "page_size": {"1"}, "count": {"1"}},
		nil, false, true)
	return err
}

// Search finds candidates by title (TMDB id alone is not supported by
// 聚影； the title drives the search). Expansion is deliberately
// small — at most 2 matching movies × 2 resource pages, so one
// subscription costs at most 5 paced requests (was 1 + 3×3 = 10,
// mostly unpaced, before the 2026-12-23 Key cooldown).
func (c *Jying) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	keyword := strings.TrimSpace(q.Title)
	if keyword == "" {
		return nil, nil
	}
	body, err := c.request(ctx, http.MethodGet, "/api/app/movies/", url.Values{
		"page": {"1"}, "page_size": {"30"}, "count": {"1"}, "q": {keyword},
	}, nil, true)
	if err != nil {
		return nil, err
	}
	results := asList(body["results"])
	if results == nil {
		results = asList(asMap(body["data"])["results"])
	}
	var movies []map[string]any
	for _, raw := range results {
		item := asMap(raw)
		if item == nil || firstBool(item, false, "is_private") || firstBool(item, false, "is_adult") {
			continue
		}
		if v, ok := firstValue(item, "resource_count"); ok && toInt(v, 0) <= 0 {
			continue
		}
		itemType := strings.ToLower(firstStr(item, "media_type", "type"))
		if q.MediaType != "" && itemType != "" && itemType != strings.ToLower(q.MediaType) {
			continue
		}
		movies = append(movies, item)
		if len(movies) >= 2 {
			break
		}
	}
	var out []Candidate
	for _, movie := range movies {
		cands, err := c.movieResources(ctx, movie, q.MediaType)
		if err != nil {
			return nil, err
		}
		out = append(out, cands...)
	}
	return out, nil
}

func (c *Jying) movieResources(ctx context.Context, movie map[string]any, mediaType string) ([]Candidate, error) {
	movieID := firstStr(movie, "id", "movie_id")
	if movieID == "" {
		return nil, nil
	}
	movieTitle := firstStr(movie, "title", "name")
	var out []Candidate
	for page := 1; page <= 2; page++ {
		body, err := c.request(ctx, http.MethodGet,
			"/api/app/movie/"+url.PathEscape(movieID)+"/resources/",
			url.Values{"page": {strconv.Itoa(page)}, "page_size": {"50"}}, nil, true)
		if err != nil {
			return nil, err
		}
		resources := asList(body["resources"])
		if resources == nil {
			data := asMap(body["data"])
			resources = asList(data["resources"])
			if resources == nil {
				resources = asList(data["list"])
			}
		}
		for _, raw := range resources {
			res := asMap(raw)
			if res == nil {
				continue
			}
			if v, ok := res["link_exposed"]; ok && !toBool(v, true) {
				continue
			}
			rid := firstStr(res, "id", "resource_id")
			if rid == "" {
				continue
			}
			title := firstNonEmpty(
				firstStr(res, "title", "resource_description", "description", "name"), movieTitle)
			sizeRaw, _ := firstValue(res, "file_size", "size", "size_text")
			points, priceKnown := firstIntKnown(res, "points", "cost", "price", "point")
			// Read-API resources expose share_link directly: no
			// unlock spend. App-API resources hide it behind the
			// access POST (NeedsUnlock).
			link := firstStr(res, "share_link", "link", "url", "target")
			needsUnlock := link == ""
			out = append(out, Candidate{
				Source:       SourceJying,
				Slug:         movieID + ":" + rid,
				Title:        title,
				MediaType:    firstNonEmpty(mediaType, firstStr(movie, "media_type", "type", "tmdb_media_type")),
				TMDBID:       firstStr(movie, "tmdb_id"),
				Year:         firstInt(movie, 0, "year", "release_year"),
				EpisodeRange: jyingEpisodes(title),
				Resolution:   firstNonEmpty(firstStr(res, "resolution"), jyingRes(title)),
				SizeBytes:    ParseSizeToBytes(sizeRaw),
				SizeText:     stringify(sizeRaw),
				Uploader:     firstStr(res, "uploader", "username", "user"),
				PanType: GuessJyingPan(
					link,
					firstStr(res, "resource_type", "type")),
				Points:       points,
				Link:         link,
				AccessCode:   firstStr(res, "extraction_code", "access_code", "code"),
				PriceUnknown: needsUnlock && !priceKnown,
				ResourceID:   rid,
				Ticket:       firstStr(res, "access_ticket", "ticket"),
				NeedsUnlock:  needsUnlock,
			})
		}
		hasMore := firstBool(body, false, "has_more")
		if _, ok := body["has_more"]; !ok {
			hasMore = firstBool(asMap(body["data"]), false, "has_more")
		}
		if !hasMore || len(resources) == 0 {
			break
		}
	}
	return out, nil
}

// jyingEpisodes: Jying profile in core/episodemark.
var jyingEpisodes = episodemark.JyingRangeText

func jyingRes(text string) string {
	if rank := ResolutionRank(text); rank > 0 {
		return strconv.Itoa(rank) + "p"
	}
	return ""
}

// GuessJyingPan infers the pan from an unlocked link or resource type.
func GuessJyingPan(target, resourceType string) string {
	lower := strings.ToLower(target)
	if strings.HasPrefix(lower, "magnet:") {
		return "magnet"
	}
	if strings.HasPrefix(lower, "ed2k://") {
		return "ed2k"
	}
	host := ""
	if u, err := url.Parse(target); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	switch {
	case host == "115.com" || strings.HasSuffix(host, ".115.com") ||
		strings.Contains(host, "115cdn") || strings.Contains(host, "anxia"):
		return "115"
	case strings.Contains(host, "guangyapan"):
		return "guangya"
	case strings.Contains(host, "aliyun") || strings.Contains(host, "alipan"):
		return "aliyun"
	case strings.Contains(host, "baidu"):
		return "baidu"
	case strings.Contains(host, "quark"):
		return "quark"
	case strings.Contains(host, "xunlei"):
		return "xunlei"
	case strings.Contains(host, "189.cn"):
		return "tianyi"
	}
	rtype := strings.ToLower(resourceType)
	switch {
	case strings.Contains(rtype, "magnet"):
		return "magnet"
	case strings.Contains(rtype, "ed2k"):
		return "ed2k"
	case strings.Contains(rtype, "115"):
		return "115"
	case strings.Contains(rtype, "guangya") || strings.Contains(resourceType, "光鸭"):
		return "guangya"
	}
	return ""
}

// foldJyingCode folds the extraction code into the link (115:
// password=, others pwd=; magnet/ed2k untouched), replacing any
// existing code parameter.
func foldJyingCode(target, code, pan string) string {
	if code == "" || pan == "magnet" || pan == "ed2k" {
		return target
	}
	param := "pwd"
	if pan == "115" {
		param = "password"
	}
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	q := u.Query()
	for _, k := range []string{"password", "pwd", "receive_code"} {
		q.Del(k)
	}
	q.Set(param, code)
	u.RawQuery = q.Encode()
	return u.String()
}

// Unlock exchanges the candidate's ticket for its link, with a
// 10-minute result cache per resource id (Tesee behaviour; the
// ledger remains the durable anti-double-spend layer).
func (c *Jying) Unlock(ctx context.Context, cand Candidate, maxPoints int) (Result, error) {
	rid := cand.ResourceID
	if rid == "" {
		// Slug form "movieID:resourceID".
		if _, after, ok := strings.Cut(cand.Slug, ":"); ok {
			rid = after
		}
	}
	if rid == "" {
		return Result{}, newError(SourceJying, KindInvalid, "候选资源缺少 resource_id，无法解锁")
	}
	if maxPoints >= 0 && cand.Points > maxPoints {
		e := newError(SourceJying, KindInvalid, "资源价格超过预算上限，未扣分")
		e.Code = "PRICE_EXCEEDS_LIMIT"
		return Result{}, e
	}
	c.mu.Lock()
	if c.unlockCache == nil {
		c.unlockCache = map[string]jyingCacheEntry{}
	}
	if entry, ok := c.unlockCache[rid]; ok && time.Since(entry.at) < jyingUnlockCacheTTL {
		c.mu.Unlock()
		return entry.res, nil
	}
	c.mu.Unlock()

	if c.token() == "" {
		// Unbound personal Key cannot spend points; do not send
		// the access POST with it and risk a misleading failure.
		return Result{}, newError(SourceJying, KindAuth,
			"聚影解锁需登录令牌（个人 API Key 未绑定 AppID 只能查询与签到），请在设置填聚影令牌")
	}
	// Pacing happens in requestAuth (shared process-wide limiter).
	// retryAuth=false: the access POST spends points and is
	// non-idempotent; an auth failure returns for a later fresh
	// attempt instead of blindly re-sending the spend.
	body, err := c.request(ctx, http.MethodPost,
		"/api/app/resource/"+url.PathEscape(rid)+"/access/", nil,
		map[string]any{"access_ticket": cand.Ticket}, false)
	if err != nil {
		return Result{}, err
	}
	data := asMap(body["data"])
	target := firstNonEmpty(firstStr(body, "target", "link", "url"),
		firstStr(data, "target", "link", "url"))
	code := firstNonEmpty(firstStr(body, "access_code", "code", "password"),
		firstStr(data, "access_code", "code", "password"))
	if target == "" {
		return Result{}, newError(SourceJying, KindNetwork, "聚影解锁未返回链接（暂时无法确认）")
	}
	pan := GuessJyingPan(target, cand.PanType)
	res := Result{Link: foldJyingCode(target, code, pan), PanType: pan, Status: "ok"}
	if v, ok := firstValue(body, "points_before"); ok {
		res.PointsBefore = intPtr(toInt(v, 0))
	}
	if v, ok := firstValue(body, "points_after", "points", "balance"); ok {
		res.PointsAfter = intPtr(toInt(v, 0))
	}
	res.PointsCost = pointsCost(res, cand.Points)
	c.mu.Lock()
	c.unlockCache[rid] = jyingCacheEntry{at: time.Now(), res: res}
	c.mu.Unlock()
	return res, nil
}

// Checkin performs daily check-in plus the bonus-pool draw when
// available (draw failure never fails the check-in).
func (c *Jying) Checkin(ctx context.Context) (CheckinResult, error) {
	points := 0
	message := ""
	var total *int
	body, err := c.request(ctx, http.MethodPost, "/api/app/checkin/do/", nil, map[string]any{}, true)
	if err != nil {
		msg := AsError(err).Message
		if strings.Contains(msg, "已签到") || strings.Contains(msg, "已经签到") ||
			strings.Contains(msg, "重复签到") {
			message = "今日已签到"
		} else {
			return CheckinResult{}, err
		}
	} else {
		message = firstNonEmpty(firstStr(body, "message", "msg"), "签到成功")
		points += firstInt(body, 0, "points", "point", "added_points", "reward", "reward_points")
		if points == 0 {
			points += firstInt(asMap(body["data"]), 0, "points", "point")
		}
		if v, ok := firstValue(body, "total", "total_points", "balance"); ok {
			total = intPtr(toInt(v, 0))
		}
	}
	already := message == "今日已签到"
	// Bonus pool + profile are login-token surfaces, outside the
	// personal-Key scope; skip them when a key is configured so
	// an expired token cannot noise up a working key check-in.
	if c.APIKey == "" {
		if poolBody, err := c.request(ctx, http.MethodGet, "/api/app/checkin/bonus-pool/", nil, nil, true); err == nil {
			pool := asMap(poolBody["pool"])
			if pool == nil {
				pool = asMap(asMap(poolBody["data"])["pool"])
			}
			if pool != nil && firstBool(pool, false, "can_draw") {
				if draw, err := c.request(ctx, http.MethodPost,
					"/api/app/checkin/bonus-pool/draw/", nil,
					map[string]any{"pool_id": pool["id"]}, true); err == nil {
					drawPoints := firstInt(draw, 0, "points", "point", "reward")
					if drawPoints == 0 {
						drawPoints = firstInt(asMap(draw["data"]), 0, "points", "point")
					}
					points += drawPoints
					if drawPoints > 0 {
						message += "；奖池 +" + strconv.Itoa(drawPoints) + " 积分"
					}
					if v, ok := firstValue(draw, "total", "total_points", "balance"); ok {
						total = intPtr(toInt(v, 0))
					}
				}
			}
		}
		if total == nil {
			if prof, err := c.Profile(ctx); err == nil {
				total = intPtr(prof.Points)
			}
		}
	}
	if message == "" {
		message = "签到完成"
	}
	return CheckinResult{Points: points, Total: total, Already: already, Message: message}, nil
}
