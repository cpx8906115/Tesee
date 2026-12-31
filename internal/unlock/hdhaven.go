package unlock

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HDHaven （栖影） OPENAPI client. Login state (App Key + OAuth access
// token) is supplied by the caller; BaseURL is injectable for mocks.
//
// Slug pitfall preserved from Tesee (2026-12-12): resource URLs carry
// both the hyphenated UUID slug and its 32-char compact hex form; the
// compact form queried verbatim is judged "resource not found"
// upstream and once caused a false 链接已失效 report. Slugs are
// canonicalised to the hyphenated form, and ResolveSlug verifies up
// to 3 equivalent forms before declaring a link dead.
type HDHaven struct {
	BaseURL     string // default https://hdhaven.com/api/openapi/v1
	AppKey      string
	AccessToken string
	HTTP        *http.Client
	// MinInterval between requests (default 1s via NewHDHaven);
	// UnlockInterval between unlocks (default 6s). Zero disables.
	MinInterval    time.Duration
	UnlockInterval time.Duration
	// DailyMax is the self-imposed daily call cap (default 200 via
	// NewHDHaven; 0 = no cap when set explicitly on the struct).
	DailyMax int
}

// hdhavenShared is the process-wide per-account throttling
// state (2026-12-18 audit P3-14): rate limiters, the daily
// call count and the profile cache used to live on each
// HDHaven instance, but callers rebuild clients freely
// (tgbot builds fresh clients per link), resetting the 1s /
// 6s spacing and the 200/day self cap every time. Keyed by
// base URL + credential fingerprint, so a re-login (new
// token) starts fresh while same-account instances share.
type hdhavenShared struct {
	limiter       rateLimiter
	unlockLimiter rateLimiter
	mu            sync.Mutex
	callDay       string
	callCount     int
	profileCache  *Profile
	profileCached time.Time
}

var (
	hdhavenSharedMu  sync.Mutex
	hdhavenSharedMap = map[string]*hdhavenShared{}
)

func (c *HDHaven) shared() *hdhavenShared {
	sum := sha1.Sum([]byte(c.base() + "\x00" + c.AppKey + "\x00" + c.AccessToken))
	key := hex.EncodeToString(sum[:])
	hdhavenSharedMu.Lock()
	defer hdhavenSharedMu.Unlock()
	if st, ok := hdhavenSharedMap[key]; ok {
		return st
	}
	if len(hdhavenSharedMap) >= 64 {
		// Token rotations accumulate keys; resetting the
		// registry only loses spacing/count state, never
		// correctness of the unlock ledger.
		hdhavenSharedMap = map[string]*hdhavenShared{}
	}
	st := &hdhavenShared{}
	hdhavenSharedMap[key] = st
	return st
}

const hdhavenDefaultBase = "https://hdhaven.com/api/openapi/v1"

// NewHDHaven builds a client with Tesee's production throttling
// (≤1 QPS, unlocks ≥6s apart, 200 calls/day self cap).
func NewHDHaven(appKey, accessToken string) *HDHaven {
	return &HDHaven{
		BaseURL: hdhavenDefaultBase, AppKey: appKey, AccessToken: accessToken,
		MinInterval: time.Second, UnlockInterval: 6 * time.Second, DailyMax: 200,
	}
}

func (c *HDHaven) Source() string { return SourceHDHaven }

func (c *HDHaven) base() string {
	if strings.TrimSpace(c.BaseURL) == "" {
		return hdhavenDefaultBase
	}
	return strings.TrimSuffix(c.BaseURL, "/")
}

func (c *HDHaven) httpClient() httpDoer {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTPClient()
}

var hex32Re = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// CanonicalHDHavenSlug normalises a 32-char hex slug to the
// hyphenated UUID form (lowercase); anything else passes through.
func CanonicalHDHavenSlug(slug string) string {
	v := strings.TrimSpace(slug)
	if hex32Re.MatchString(v) {
		v = strings.ToLower(v)
		return v[:8] + "-" + v[8:12] + "-" + v[12:16] + "-" + v[16:20] + "-" + v[20:]
	}
	return v
}

// HDHavenSlugVariants lists the equivalent forms of a slug,
// canonical first, at most 3: canonical, as-given, compact.
func HDHavenSlugVariants(slug string) []string {
	value := strings.TrimSpace(slug)
	var out []string
	for _, cand := range []string{
		CanonicalHDHavenSlug(value),
		value,
		strings.ReplaceAll(value, "-", ""),
	} {
		if cand == "" {
			continue
		}
		seen := false
		for _, o := range out {
			if o == cand {
				seen = true
			}
		}
		if !seen {
			out = append(out, cand)
		}
	}
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

var (
	hdhavenAuthCodes = map[string]string{
		"INVALID_ACCESS_TOKEN":       "栖影令牌已失效，请重新绑定栖影",
		"TOKEN_APPLICATION_MISMATCH": "栖影令牌与当前应用不匹配，请重新绑定栖影",
		"INSUFFICIENT_SCOPE":         "栖影令牌权限不足，请重新绑定并授予全部权限",
		"APP_REQUIRED":               "栖影应用未配置（缺少 App Key）",
		"INVALID_APP_CREDENTIAL":     "栖影应用凭证无效，请检查 App ID / App Key",
		"APP_UNAVAILABLE":            "栖影应用不可用，请检查应用状态或重新绑定",
		"INVALID_GRANT":              "栖影授权已失效，请重新绑定栖影",
	}
	hdhavenManualCodes = map[string]string{
		"ACTION_BLOCKED":            "栖影已阻断该操作，已停止并通知，请稍后在站点确认账号状态",
		"APP_USER_DENIED":           "栖影应用已被站点拒绝，请在站点检查应用授权",
		"APP_IP_DENIED":             "栖影拒绝了当前 IP 的应用请求",
		"ACCOUNT_UNAVAILABLE":       "栖影账号当前不可用",
		"SCRAPE_CHALLENGE_REQUIRED": "站点要求安全验证，已停止自动请求",
		"SESSION_VERIFY_REQUIRED":   "站点要求会话验证，已停止自动请求",
	}
	hdhavenInvalidCodes = map[string]string{
		"INSUFFICIENT_POINTS":    "积分不足",
		"PRICE_EXCEEDS_LIMIT":    "资源价格超过预算上限，未扣分",
		"RESOURCE_NOT_FOUND":     "资源不存在或已下架",
		"SUBMISSION_NOT_FOUND":   "提交记录不存在",
		"NOTIFICATION_NOT_FOUND": "通知不存在",
		"SUBMISSION_LIMIT":       "已达提交上限",
		"INVALID_PARAMETER":      "请求参数无效",
	}
	hdhavenThrottleCodes = map[string]bool{
		"RATE_LIMITED": true, "ACTION_RATE_LIMITED": true, "DAILY_QUOTA_EXCEEDED": true,
	}
)

func (c *HDHaven) countCall() error {
	if c.DailyMax <= 0 {
		return nil
	}
	st := c.shared()
	st.mu.Lock()
	defer st.mu.Unlock()
	today := time.Now().Format("2006-01-02")
	if today != st.callDay {
		st.callDay, st.callCount = today, 0
	}
	st.callCount++
	if st.callCount > c.DailyMax {
		e := newError(SourceHDHaven, KindThrottle, "HDHaven 今日调用已达自设上限，已停止")
		e.Retryable = false
		return e
	}
	return nil
}

// request performs one API call with throttling, daily cap, and
// bounded retries on transport errors / 429 only — except the
// unlock POST (unlock=true), which is non-idempotent: a transport
// error or 429 after the request may already have spent points,
// so it is sent exactly once and the ledger pending state guards
// any later attempt. The returned map
// is the unwrapped "data" payload (list payloads become
// {"items": [...], "pages": n, ...}).
func (c *HDHaven) request(ctx context.Context, method, path string,
	query url.Values, body any, unlock bool) (map[string]any, error) {
	if c.AppKey == "" || c.AccessToken == "" {
		return nil, newError(SourceHDHaven, KindNotConfigured,
			"栖影未绑定（缺少 App Key 或访问令牌），请在设置页绑定栖影")
	}
	if err := c.countCall(); err != nil {
		return nil, err
	}
	st := c.shared()
	lim, interval := &st.limiter, c.MinInterval
	if unlock {
		lim, interval = &st.unlockLimiter, c.UnlockInterval
	}
	if err := lim.wait(ctx, interval); err != nil {
		return nil, err
	}
	u := c.base() + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rawBody []byte
	if body != nil {
		rawBody, _ = json.Marshal(body)
	}
	headers := http.Header{
		"Accept":            {"application/json"},
		"User-Agent":        {"Tesea (personal NAS client)"},
		"X-HDHaven-App-Key": {c.AppKey},
		"Authorization":     {"Bearer " + c.AccessToken},
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := doJSON(ctx, c.httpClient(), SourceHDHaven, method, u, headers, rawBody)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if unlock {
				return nil, err // non-idempotent: never re-send
			}
			if attempt < 2 {
				if serr := sleepCtx(ctx, time.Duration(attempt+1)*time.Second); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, err
		}
		if resp.Status == http.StatusTooManyRequests && !unlock && attempt < 2 {
			wait := 2 * time.Second
			if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && ra > 0 {
				if ra > 30 {
					// Long declared cooldown: do not retry
					// into it (and do not block the caller
					// for a minute); surface throttle with
					// the recovery time instead.
					e := newError(SourceHDHaven, KindThrottle,
						"栖影请求过于频繁（429），稍后再试")
					e.StatusCode = 429
					e.CooldownUntil = retryAfterUntil(resp.Header)
					return nil, e
				}
				wait = time.Duration(ra) * time.Second
			}
			if serr := sleepCtx(ctx, wait); serr != nil {
				return nil, serr
			}
			continue
		}
		if !resp.JSONOK {
			// Non-JSON is usually a WAF/gateway page: retryable, never
			// judged as dead token/link — except a bare 401.
			// A bare 429 is throttle, never expired.
			if resp.Status == http.StatusTooManyRequests {
				e := newError(SourceHDHaven, KindThrottle,
					"栖影请求过于频繁（429），稍后再试")
				e.StatusCode = 429
				e.CooldownUntil = retryAfterUntil(resp.Header)
				return nil, e
			}
			if resp.Status == http.StatusUnauthorized {
				e := newError(SourceHDHaven, KindAuth, "栖影令牌已失效，请重新绑定栖影")
				e.StatusCode = 401
				return nil, e
			}
			e := newError(SourceHDHaven, KindNetwork, "栖影返回了非 JSON 响应（暂时无法确认）")
			e.StatusCode = resp.Status
			return nil, e
		}
		if err := hdhavenRaise(resp); err != nil {
			return nil, err
		}
		return unwrapHDHaven(resp.JSON), nil
	}
	return nil, lastErr
}

func hdhavenRaise(resp *rawResponse) error {
	code := firstStr(resp.JSON, "code")
	message := firstStr(resp.JSON, "message", "msg")
	mk := func(kind Kind, msg string) *Error {
		e := newError(SourceHDHaven, kind, msg)
		e.StatusCode = resp.Status
		e.Code = code
		return e
	}
	if msg, ok := hdhavenManualCodes[code]; ok {
		return mk(KindManual, msg)
	}
	if msg, ok := hdhavenAuthCodes[code]; ok {
		return mk(KindAuth, msg)
	}
	if hdhavenThrottleCodes[code] {
		return mk(KindThrottle, firstNonEmpty(message, "栖影限流，已暂停请求"))
	}
	if msg, ok := hdhavenInvalidCodes[code]; ok {
		return mk(KindInvalid, msg)
	}
	switch {
	case resp.Status == http.StatusTooManyRequests:
		// Throttle wins over any login wording in the body:
		// a 429 is never an expired token.
		e := mk(KindThrottle, firstNonEmpty(message, "栖影请求过于频繁"))
		e.CooldownUntil = retryAfterUntil(resp.Header)
		return e
	case resp.Status == http.StatusUnauthorized || strings.Contains(message, "请先登录"):
		e := mk(KindAuth, "栖影令牌已失效，请重新绑定栖影")
		if e.Code == "" {
			e.Code = "401"
		}
		return e
	case resp.Status == http.StatusNotFound || resp.Status == http.StatusGone:
		e := mk(KindInvalid, firstNonEmpty(message, "栖影资源不存在或已下架"))
		if e.Code == "" {
			e.Code = "RESOURCE_NOT_FOUND"
		}
		return e
	case resp.Status >= 400:
		// 403/400/422 without a known business code: non-terminal.
		return mk(KindNetwork, firstNonEmpty(message,
			"栖影请求失败（HTTP "+strconv.Itoa(resp.Status)+"）"))
	case code != "" && code != "0" && code != "200" && code != "OK" && code != "SUCCESS":
		// Unknown business code: retryable; only the tables above are terminal.
		return mk(KindNetwork, firstNonEmpty(message, "栖影返回错误（"+code+"）"))
	}
	return nil
}

func unwrapHDHaven(payload map[string]any) map[string]any {
	data, ok := payload["data"]
	if !ok {
		return payload
	}
	if list := asList(data); list != nil {
		meta := asMap(payload["meta"])
		return map[string]any{
			"items":     list,
			"total":     firstInt(meta, len(list), "total"),
			"pages":     firstInt(meta, 1, "total_pages", "pages"),
			"page":      firstInt(meta, 1, "page"),
			"page_size": firstInt(meta, len(list), "page_size"),
		}
	}
	if m := asMap(data); m != nil {
		return m
	}
	return payload
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Profile returns the bound account (GET /me), cached 10 minutes.
func (c *HDHaven) Profile(ctx context.Context) (Profile, error) {
	return c.profile(ctx, false)
}

func (c *HDHaven) profile(ctx context.Context, fresh bool) (Profile, error) {
	st := c.shared()
	st.mu.Lock()
	if !fresh && st.profileCache != nil && time.Since(st.profileCached) < 10*time.Minute {
		prof := *st.profileCache
		st.mu.Unlock()
		return prof, nil
	}
	st.mu.Unlock()
	data, err := c.request(ctx, http.MethodGet, "/me", nil, nil, false)
	if err != nil {
		return Profile{}, err
	}
	prof := Profile{
		ID:           firstStr(data, "id", "user_id"),
		Nickname:     firstStr(data, "nickname", "username", "name"),
		Points:       firstInt(data, 0, "points", "balance"),
		CheckinToday: firstBool(data, false, "checkin_today"),
	}
	st.mu.Lock()
	st.profileCache, st.profileCached = &prof, time.Now()
	st.mu.Unlock()
	return prof, nil
}

// Search lists candidates by TMDB id (preferred) or keyword, up to
// 3 pages of 50, skipping already-owned unless IncludeUnlocked.
func (c *HDHaven) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	if q.TMDBID == "" && q.Title == "" {
		return nil, nil
	}
	var out []Candidate
	for page := 1; page <= 3; page++ {
		params := url.Values{
			"page":      {strconv.Itoa(page)},
			"page_size": {"50"},
		}
		if q.TMDBID != "" {
			params.Set("tmdb_id", q.TMDBID)
			if q.MediaType != "" {
				params.Set("type", q.MediaType)
			}
		} else {
			params.Set("q", q.Title)
		}
		data, err := c.request(ctx, http.MethodGet, "/resources", params, nil, false)
		if err != nil {
			return nil, err
		}
		items := asList(data["items"])
		for _, raw := range items {
			item := asMap(raw)
			if item == nil {
				continue
			}
			if firstBool(item, false, "is_unlocked") && !q.IncludeUnlocked {
				continue
			}
			if cand, ok := hdhavenCandidate(item, q); ok {
				out = append(out, cand)
			}
		}
		if page >= firstInt(data, 1, "pages") || len(items) == 0 {
			break
		}
	}
	return out, nil
}

func hdhavenCandidate(item map[string]any, q SearchQuery) (Candidate, bool) {
	slug := firstStr(item, "slug", "id")
	if slug == "" {
		return Candidate{}, false
	}
	title := firstStr(item, "title", "media_title", "name")
	res := ""
	best := -1
	for _, r := range resolutionList(item["video_resolution"]) {
		if rank := ResolutionRank(r); rank > best {
			best, res = rank, r
		}
	}
	if res == "" {
		res = resFromTitle(title)
	}
	sizeRaw, _ := firstValue(item, "share_size", "size", "file_size")
	sizeBytes := ParseSizeToBytes(sizeRaw)
	sizeText := stringify(sizeRaw)
	if sizeBytes > 0 && isAllDigits(sizeText) {
		sizeText = formatSize(sizeBytes)
	}
	user := asMap(item["user"])
	points, priceKnown := firstIntKnown(item, "unlock_points", "unlockPoints", "points")
	needsUnlock := !firstBool(item, false, "is_unlocked")
	return Candidate{
		Source:       SourceHDHaven,
		Slug:         CanonicalHDHavenSlug(slug),
		Title:        title,
		MediaType:    firstNonEmpty(firstStr(item, "media_type", "type"), q.MediaType),
		TMDBID:       firstNonEmpty(firstStr(item, "tmdb_id"), q.TMDBID),
		Year:         firstInt(item, 0, "year", "media_year"),
		EpisodeRange: firstStr(item, "episode_range", "episodeRange"),
		Resolution:   res,
		SizeBytes:    sizeBytes,
		SizeText:     sizeText,
		Uploader:     firstStr(user, "nickname", "username"),
		PanType:      NormalizePan(firstStr(item, "pan_type", "pan"), ""),
		Points:       points,
		ResourceID:   CanonicalHDHavenSlug(slug),
		NeedsUnlock:  needsUnlock,
		PriceUnknown: needsUnlock && !priceKnown,
	}, true
}

func resolutionList(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			out = append(out, stringify(e))
		}
		return out
	}
	return nil
}

var resTitleRe = regexp.MustCompile(`(?i)(2160|1080|720|480)\s*[Pp]|4K`)

func resFromTitle(title string) string {
	m := resTitleRe.FindString(title)
	return strings.ToUpper(strings.ReplaceAll(m, " ", ""))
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

func formatSize(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return strconv.FormatInt(n, 10) + "B"
	}
	return strconv.FormatFloat(f, 'f', 2, 64) + units[i]
}

// ResourceDetail fetches one resource by slug (canonicalised).
func (c *HDHaven) ResourceDetail(ctx context.Context, slug string) (Candidate, error) {
	data, err := c.request(ctx, http.MethodGet,
		"/resources/"+url.PathEscape(CanonicalHDHavenSlug(slug)), nil, nil, false)
	if err != nil {
		return Candidate{}, err
	}
	cand, ok := hdhavenCandidate(data, SearchQuery{})
	if !ok {
		return Candidate{}, newError(SourceHDHaven, KindNetwork,
			"栖影资源详情未返回 slug（暂时无法确认）")
	}
	return cand, nil
}

// RefreshCandidate re-fetches the resource detail for the
// pre-spend price re-check (PriceRefresher).
func (c *HDHaven) RefreshCandidate(ctx context.Context, cand Candidate) (Candidate, error) {
	return c.ResourceDetail(ctx, firstNonEmpty(cand.Slug, cand.ResourceID))
}

// ResolveSlug verifies a slug against upstream trying equivalent
// forms (canonical first, at most 3). Only when every form is proven
// not-found does it return an invalid_link error; any other failure
// (network, auth, unknown code) propagates as-is so callers can tell
// "link dead" apart from "parse failed, retry later".
func (c *HDHaven) ResolveSlug(ctx context.Context, slug string) (Candidate, error) {
	var lastNotFound error
	for _, variant := range HDHavenSlugVariants(slug) {
		data, err := c.request(ctx, http.MethodGet,
			"/resources/"+url.PathEscape(variant), nil, nil, false)
		if err != nil {
			if isHDHavenNotFound(err) {
				lastNotFound = err
				continue
			}
			return Candidate{}, err
		}
		cand, ok := hdhavenCandidate(data, SearchQuery{})
		if ok {
			// Ledger/reuse key follows the form that actually worked.
			cand.Slug = CanonicalHDHavenSlug(firstNonEmpty(cand.Slug, variant))
			cand.ResourceID = cand.Slug
			return cand, nil
		}
		lastNotFound = nil
	}
	if lastNotFound != nil {
		e := newError(SourceHDHaven, KindInvalid,
			"HDHaven 链接已失效：资源不存在或已下架（已核实）")
		e.Code = "invalid_link"
		return Candidate{}, e
	}
	return Candidate{}, newError(SourceHDHaven, KindNetwork,
		"HDHaven 链接解析失败（未确认失效，可稍后重发）")
}

func isHDHavenNotFound(err error) bool {
	e := AsError(err)
	return e.Kind == KindInvalid &&
		(e.Code == "RESOURCE_NOT_FOUND" ||
			strings.Contains(e.Message, "资源不存在") ||
			strings.Contains(e.Message, "已下架"))
}

// Unlock spends up to maxPoints for the candidate's link. A response
// without a link is non-terminal (points may already be spent;
// already_owned settles it next round).
func (c *HDHaven) Unlock(ctx context.Context, cand Candidate, maxPoints int) (Result, error) {
	slug := CanonicalHDHavenSlug(firstNonEmpty(cand.Slug, cand.ResourceID))
	if slug == "" {
		return Result{}, newError(SourceHDHaven, KindInvalid, "HDHaven 候选缺少 slug，无法解锁")
	}
	if !cand.NeedsUnlock {
		// Already owned: fetch the link with a hard 0 cap so
		// upstream can never charge for it, whatever the list
		// price says.
		maxPoints = 0
	} else if maxPoints < 0 {
		maxPoints = cand.Points
	}
	if cand.NeedsUnlock && cand.Points > maxPoints {
		e := newError(SourceHDHaven, KindInvalid, "资源价格超过预算上限，未扣分")
		e.Code = "PRICE_EXCEEDS_LIMIT"
		return Result{}, e
	}
	var before *int
	if prof, err := c.Profile(ctx); err == nil {
		before = intPtr(prof.Points)
	}
	data, err := c.request(ctx, http.MethodPost,
		"/resources/"+url.PathEscape(slug)+"/unlock", nil,
		map[string]any{"max_points": maxPoints}, true)
	if err != nil {
		return Result{}, err
	}
	rawURL := firstStr(data, "url", "share_url", "link")
	code := firstStr(data, "access_code", "code")
	already := firstBool(data, false, "already_owned")
	if rawURL == "" {
		return Result{}, newError(SourceHDHaven, KindNetwork,
			"栖影解锁响应未返回链接（暂时无法确认）")
	}
	var lines []string
	for _, ln := range strings.Split(rawURL, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	pan := NormalizePan(cand.PanType, lines[0])
	folded := make([]string, len(lines))
	for i, ln := range lines {
		folded[i] = FoldAccessCode(ln, code, firstNonEmpty(NormalizePan("", ln), pan))
	}
	res := Result{
		Link: strings.Join(folded, "\n"), PanType: pan,
		PointsBefore: before, Status: "ok",
	}
	if already {
		res.Status = "already_owned"
		res.PointsAfter = before
	} else if prof, err := c.profile(ctx, true); err == nil {
		res.PointsAfter = intPtr(prof.Points)
	}
	res.PointsCost = pointsCost(res, cand.Points)
	return res, nil
}

// Checkin performs the daily check-in (+5 points; gamble variant is
// deliberately not used). Already-checked-in is terminal success.
func (c *HDHaven) Checkin(ctx context.Context) (CheckinResult, error) {
	data, err := c.request(ctx, http.MethodPost, "/checkin", nil, map[string]any{}, false)
	if err != nil {
		return CheckinResult{}, err
	}
	already := firstBool(data, false, "already_checked_in")
	awarded := 0
	if !already {
		awarded = firstInt(data, 5, "awarded", "reward")
	}
	total := firstInt(data, -1, "points", "balance", "total")
	var totalPtr *int
	if total >= 0 && total > 100 {
		totalPtr = intPtr(total)
	} else {
		if total >= 0 && !already && total <= 100 {
			awarded = total // points field was the award, not the balance
		}
		if prof, err := c.profile(ctx, true); err == nil {
			totalPtr = intPtr(prof.Points)
		}
	}
	msg := "签到成功，获得 " + strconv.Itoa(awarded) + " 积分"
	if already {
		msg = "今日已签到"
	}
	return CheckinResult{Points: awarded, Total: totalPtr, Already: already, Message: msg}, nil
}
