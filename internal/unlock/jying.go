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

// Jying （聚影） client. Login state is the caller-supplied
// X-App-User-Token; the server rotates it via the x-refreshed-token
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
	HTTP    *http.Client
	// OnTokenRefresh persists a rotated token.
	OnTokenRefresh func(token string)
	// Relogin returns a fresh token after an auth failure.
	Relogin func(ctx context.Context) (string, error)
	// SearchInterval (default 3s via NewJying), UnlockInterval (0.3s).
	SearchInterval time.Duration
	UnlockInterval time.Duration

	searchLimiter rateLimiter
	unlockLimiter rateLimiter
	mu            sync.Mutex
	unlockCache   map[string]jyingCacheEntry
}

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

// NewJying builds a client with Tesee's throttling.
func NewJying(token string) *Jying {
	return &Jying{
		BaseURL: jyingDefaultBase, Token: token,
		SearchInterval: 3 * time.Second, UnlockInterval: 300 * time.Millisecond,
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

func (c *Jying) request(ctx context.Context, method, path string,
	query url.Values, body any, retryAuth bool) (map[string]any, error) {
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
	if tok := c.token(); tok != "" {
		headers.Set("X-App-User-Token", tok)
	}
	client := c.HTTP
	if client == nil {
		client = defaultHTTPClient()
	}
	resp, err := doJSON(ctx, client, SourceJying, method, u, headers, rawBody)
	if err != nil {
		return nil, err
	}
	if refreshed := resp.Header.Get("x-refreshed-token"); refreshed != "" {
		c.setToken(refreshed)
	}
	if resp.Status == http.StatusTooManyRequests {
		e := newError(SourceJying, KindThrottle, "聚影请求过于频繁（429）")
		e.StatusCode = 429
		return nil, e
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
				return c.request(ctx, method, path, query, body, false)
			}
			e := newError(SourceJying, KindAuth, "聚影登录已失效，请重新登录")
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
		if strings.Contains(message, "频繁") {
			e := newError(SourceJying, KindThrottle, "聚影资源访问过于频繁，请稍后再试")
			e.StatusCode = resp.Status
			return nil, e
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
				return c.request(ctx, method, path, query, body, false)
			}
			e := newError(SourceJying, KindAuth, "聚影登录已失效，请重新登录")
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

// Search finds candidates by title (TMDB id alone is not supported by
// 聚影； the title drives the search). At most 3 matching movies'
// resources are expanded, as in Tesee.
func (c *Jying) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	keyword := strings.TrimSpace(q.Title)
	if keyword == "" {
		return nil, nil
	}
	if err := c.searchLimiter.wait(ctx, c.SearchInterval); err != nil {
		return nil, err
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
		if len(movies) >= 3 {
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
	for page := 1; page <= 3; page++ {
		body, err := c.request(ctx, http.MethodGet,
			"/api/app/movie/"+url.PathEscape(movieID)+"/resources/",
			url.Values{"page": {strconv.Itoa(page)}, "page_size": {"100"}}, nil, true)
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
			out = append(out, Candidate{
				Source:       SourceJying,
				Slug:         movieID + ":" + rid,
				Title:        title,
				MediaType:    firstNonEmpty(mediaType, firstStr(movie, "media_type", "type")),
				TMDBID:       firstStr(movie, "tmdb_id"),
				Year:         firstInt(movie, 0, "year"),
				EpisodeRange: jyingEpisodes(title),
				Resolution:   jyingRes(title),
				SizeBytes:    ParseSizeToBytes(sizeRaw),
				SizeText:     stringify(sizeRaw),
				Uploader:     firstStr(res, "uploader", "username", "user"),
				PanType: GuessJyingPan(
					firstStr(res, "link", "url", "target"),
					firstStr(res, "resource_type", "type")),
				Points:       points,
				PriceUnknown: !priceKnown,
				ResourceID:   rid,
				Ticket:       firstStr(res, "access_ticket", "ticket"),
				NeedsUnlock:  true,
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

var jying123HostRe = regexp.MustCompile(`123(pan|684|865|912|yun)`)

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
	case jying123HostRe.MatchString(host):
		return "123"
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
	case strings.Contains(rtype, "123"):
		return "123"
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

	if err := c.unlockLimiter.wait(ctx, c.UnlockInterval); err != nil {
		return Result{}, err
	}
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
		points += firstInt(body, 0, "points", "point", "added_points", "reward")
		if points == 0 {
			points += firstInt(asMap(body["data"]), 0, "points", "point")
		}
		if v, ok := firstValue(body, "total", "total_points", "balance"); ok {
			total = intPtr(toInt(v, 0))
		}
	}
	already := message == "今日已签到"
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
	if message == "" {
		message = "签到完成"
	}
	return CheckinResult{Points: points, Total: total, Already: already, Message: message}, nil
}
