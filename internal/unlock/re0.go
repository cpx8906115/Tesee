package unlock

import (
	"context"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RE0 （影巢） client.
//
// Login state is supplied by the caller (see re0secure.go): a
// Cookie header, SessionJSON (Tesee re0_session format), and/or
// Username/Password. Any of those enables the secure-session
// transport (X25519 handshake + PoW, HMAC request signing,
// AES-GCM response decryption, response verification, action
// proof); OnSession receives session updates for persistence.
// With no login state injected the client sends plain unsigned
// requests (mock servers). Endpoint semantics:
//
// - TMDB search goes through the playlist resource-candidates
// endpoint first — it is the authoritative candidate source for
// movies/series. When playlist yields items, /resources is not
// consulted at all.
// - /resources is only a fallback. Its keyword channel currently
// returns 500 INTERNAL_ERROR upstream for every payload
// (2026-12-11 probe matrix); such invalid/network failures
// degrade to "no candidates" instead of failing the whole
// search round. Auth/manual/throttle errors still propagate so
// 风控 signals are never swallowed.
// - Unknown business codes / 400/403/409/422/5xx are non-terminal
// retryable, never judged as a dead link.
type RE0 struct {
	BaseURL string // default https://re0.me (a trailing /api is stripped)
	// Headers carries caller-supplied login state (Cookie, CSRF,...).
	// A Cookie header enables the secure-session transport.
	Headers http.Header
	HTTP    *http.Client
	// Username/Password bind the account: login (and one re-login
	// on auth failure) runs through the secure-session transport.
	Username string
	Password string
	// SessionJSON is a previously persisted secure session in
	// Tesee re0_session format (cid/keys/bind_secret/cookies).
	SessionJSON string
	// OnSession, if set, receives the updated session JSON after
	// every change (handshake, cookie rotation, clock sync) so
	// the caller can persist it to its secret store. It runs
	// under an internal lock: keep it quick and do not call back
	// into the client.
	OnSession func(sessionJSON string)
	// Prepare, if set, runs before each request. Signing headers
	// are re-applied afterwards, so it cannot break the signature.
	Prepare func(req *http.Request) error
	// MinInterval / UnlockInterval: defaults 1s / 6s via NewRE0.
	MinInterval    time.Duration
	UnlockInterval time.Duration

	limiter       rateLimiter
	unlockLimiter rateLimiter
	profileMu     sync.Mutex
	profileCache  *Profile
	profileCached time.Time

	secureMu         sync.Mutex
	handshakeMu      sync.Mutex
	loginMu          sync.Mutex
	loginInProgress  bool
	session          *re0SecureSession
	sessionLoaded    bool
	proofTablesCache map[string]*re0ProofTables
	sleepFn          func(ctx context.Context, d time.Duration) error
}

const re0DefaultBase = "https://re0.me"

const (
	re0CurrentPath  = "/api/customer/user/current"
	re0CheckinPath  = "/api/customer/user/checkin"
	re0Resources    = "/api/customer/resources"
	re0PlaylistPath = "/api/customer/playlists/resource-candidates"
)

// NewRE0 builds a client with Tesee's throttling (1s, unlocks 6s).
func NewRE0(headers http.Header) *RE0 {
	return &RE0{
		BaseURL: re0DefaultBase, Headers: headers,
		MinInterval: time.Second, UnlockInterval: 6 * time.Second,
	}
}

func (c *RE0) Source() string { return SourceRE0 }

func (c *RE0) base() string {
	raw := strings.TrimSuffix(strings.TrimSpace(c.BaseURL), "/")
	raw = strings.TrimSuffix(raw, "/api")
	if raw == "" {
		return re0DefaultBase
	}
	return raw
}

var (
	re0ManualCodes = map[string]bool{
		"probation_unlock_forbidden":            true,
		"probation_daily_unlock_limit_exceeded": true,
		"probation_action_forbidden":            true,
		"account_dormant":                       true,
	}
	re0ProofCodes = map[string]bool{
		"action_proof_required": true, "proof_required": true,
		"challenge_required": true, "action_proof_missing": true,
		"missing_action_proof": true, "action_proof_invalid": true,
		"invalid_action_proof": true, "action_proof_expired": true,
		"expired_challenge": true,
	}
)

// request performs one call and returns the unwrapped data payload.
// Secure mode applies Tesee's bounded recovery ladder (see
// signedRequest); unlock is never blindly re-sent — only with an
// action proof attached, or after a proven session/clock/replay
// rejection that spent nothing.
func (c *RE0) request(ctx context.Context, method, path string,
	query url.Values, body any, unlock bool) (any, error) {
	resp, err := c.signedRequest(ctx, method, path, query, body, re0CallOpts{
		authRequired: true, allowRecovery: true, unlock: unlock,
	})
	if err != nil {
		return nil, err
	}
	if err := re0Raise(resp); err != nil {
		return nil, err
	}
	return re0RespData(resp), nil
}

type prepareDoer struct {
	next    httpDoer
	prepare func(*http.Request) error
}

func (p prepareDoer) Do(req *http.Request) (*http.Response, error) {
	if err := p.prepare(req); err != nil {
		return nil, err
	}
	return p.next.Do(req)
}

func re0CodeMessage(resp *rawResponse) (code, message string) {
	if resp.JSON != nil {
		code = firstStr(resp.JSON, "code", "error_code")
		message = firstStr(resp.JSON, "message", "msg", "error")
		if code == "" {
			if v, ok := findValue(resp.JSON, "code"); ok {
				code = stringify(v)
			}
		}
	}
	return code, message
}

func re0Raise(resp *rawResponse) error {
	if resp.JSONOK && resp.Status < 400 {
		// Some payloads carry an error code with HTTP 200.
		code, message := re0CodeMessage(resp)
		if code == "" || code == "0" || code == "200" || code == "ok" || code == "success" {
			return nil
		}
		if re0ManualCodes[code] || re0ProofCodes[code] {
			e := newError(SourceRE0, KindManual, firstNonEmpty(message, "影巢需要手动处理"))
			e.StatusCode, e.Code = resp.Status, code
			return e
		}
		// Unknown code on 2xx with a data payload is treated as data;
		// without data it is a non-terminal failure.
		if _, hasData := resp.JSON["data"]; hasData {
			return nil
		}
		e := newError(SourceRE0, KindNetwork, firstNonEmpty(message, "影巢返回错误（"+code+"）"))
		e.StatusCode, e.Code = resp.Status, code
		return e
	}
	code, message := re0CodeMessage(resp)
	mk := func(kind Kind, msg string) *Error {
		e := newError(SourceRE0, kind, msg)
		e.StatusCode, e.Code = resp.Status, code
		return e
	}
	if !resp.JSONOK {
		switch resp.Status {
		case http.StatusTooManyRequests:
			e := mk(KindThrottle, "影巢请求过于频繁")
			e.Code = "rate_limited"
			return e
		case http.StatusUnauthorized:
			e := mk(KindAuth, "影巢登录已失效，请重新绑定影巢")
			e.Code = "auth_expired"
			return e
		default:
			e := mk(KindNetwork, "影巢返回了非 JSON 响应（暂时无法确认）")
			e.Code = "non_json"
			return e
		}
	}
	switch {
	case re0ManualCodes[code]:
		return mk(KindManual, firstNonEmpty(message, "影巢账号当前权限受限，需要手动处理"))
	case re0ProofCodes[code] || strings.Contains(code, "proof"):
		return mk(KindManual, firstNonEmpty(message, "影巢需要行动证明"))
	case resp.Status == http.StatusTooManyRequests:
		e := mk(KindThrottle, firstNonEmpty(message, "影巢请求过于频繁"))
		if e.Code == "" {
			e.Code = "rate_limited"
		}
		return e
	case resp.Status == http.StatusUnauthorized || code == "unauthorized" || code == "invalid_credentials":
		if strings.Contains(message, "用户名或密码错误") || strings.Contains(message, "账号或密码") {
			e := mk(KindAuth, "影巢账号或密码错误，请检查绑定信息")
			if e.Code == "" {
				e.Code = "invalid_credentials"
			}
			return e
		}
		e := mk(KindAuth, "影巢登录已失效，请重新绑定影巢")
		if e.Code == "" {
			e.Code = "auth_expired"
		}
		return e
	case strings.Contains(message, "积分不足") ||
		code == "insufficient_points" || code == "points_insufficient":
		e := mk(KindInvalid, firstNonEmpty(message, "影巢积分不足"))
		if e.Code == "" {
			e.Code = "insufficient_points"
		}
		return e
	case resp.Status == http.StatusNotFound:
		e := mk(KindInvalid, firstNonEmpty(message, "影巢资源不存在"))
		if e.Code == "" {
			e.Code = "not_found"
		}
		return e
	default:
		// 400/403/409/422/5xx + unknown codes: non-terminal retryable.
		e := mk(KindNetwork, firstNonEmpty(message,
			"影巢请求失败（HTTP "+strconv.Itoa(resp.Status)+"）"))
		if e.Code == "" {
			e.Code = "request_failed"
		}
		return e
	}
}

// Profile returns the current account (GET /api/customer/user/current),
// cached 10 minutes.
func (c *RE0) Profile(ctx context.Context) (Profile, error) {
	return c.profile(ctx, false)
}

func (c *RE0) profile(ctx context.Context, fresh bool) (Profile, error) {
	c.profileMu.Lock()
	if !fresh && c.profileCache != nil && time.Since(c.profileCached) < 10*time.Minute {
		prof := *c.profileCache
		c.profileMu.Unlock()
		return prof, nil
	}
	c.profileMu.Unlock()
	data, err := c.request(ctx, http.MethodGet, re0CurrentPath, nil, nil, false)
	if err != nil {
		return Profile{}, err
	}
	m := asMap(data)
	user := asMap(m["user"])
	if user == nil {
		user = m
	}
	points := 0
	if v, ok := findValue(data, "points", "balance", "score", "available_points", "total_points", "point"); ok {
		points = toInt(v, 0)
	}
	checkin := false
	if v, ok := findValue(data, "checkin_today", "checked_in_today", "today_checked_in", "is_checked_in", "checked_in"); ok {
		checkin = toBool(v, false)
	}
	prof := Profile{
		ID:           firstStr(user, "id", "user_id", "uid"),
		Nickname:     firstStr(user, "nickname", "username", "name", "display_name"),
		Points:       points,
		CheckinToday: checkin,
	}
	c.profileMu.Lock()
	c.profileCache, c.profileCached = &prof, time.Now()
	c.profileMu.Unlock()
	return prof, nil
}

func normalizeMediaType(mt string) string {
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "tv", "series", "show", "电视剧":
		return "tv"
	case "movie", "film", "电影":
		return "movie"
	default:
		return strings.ToLower(strings.TrimSpace(mt))
	}
}

// Search implements the playlist-authoritative strategy described on
// the type. Resources 500s degrade to no candidates.
func (c *RE0) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	mediaType := normalizeMediaType(q.MediaType)
	var items []map[string]any
	if q.TMDBID != "" {
		playlist, err := c.playlistCandidates(ctx, q.TMDBID, mediaType)
		if err != nil {
			kind := AsError(err).Kind
			if kind != KindInvalid && kind != KindNetwork {
				return nil, err // auth/manual/throttle: stop, don't hammer
			}
			// playlist unknown/transient: fall back to resources.
		} else {
			items = playlist
		}
		if len(items) == 0 {
			res, err := c.resourcesItems(ctx, q.TMDBID, mediaType, q.Title)
			if err != nil {
				kind := AsError(err).Kind
				if kind != KindInvalid && kind != KindNetwork {
					return nil, err
				}
				items = nil // resources fallback failure must not sink the search
			} else {
				items = res
			}
		}
	} else if q.Title != "" {
		res, err := c.resourcesItems(ctx, "", mediaType, q.Title)
		if err != nil {
			kind := AsError(err).Kind
			if kind != KindInvalid && kind != KindNetwork {
				return nil, err
			}
			items = nil // keyword channel 500s upstream: degrade to none
		} else {
			items = res
		}
	}
	return c.candidatesFromItems(items, q, mediaType), nil
}

func (c *RE0) playlistCandidates(ctx context.Context, tmdbID, mediaType string) ([]map[string]any, error) {
	params := url.Values{"tmdb_id": {tmdbID}}
	if mediaType != "" {
		params.Set("media_type", mediaType)
	}
	data, err := c.request(ctx, http.MethodGet, re0PlaylistPath, params, nil, false)
	if err != nil {
		return nil, err
	}
	return extractRE0Items(data, ""), nil
}

func (c *RE0) resourcesItems(ctx context.Context, tmdbID, mediaType, query string) ([]map[string]any, error) {
	const pageSize = 50
	if !c.secureEnabled() {
		// Plain mode (mock): single unsigned variant.
		params := url.Values{"page": {"1"}, "page_size": {"50"}}
		if tmdbID != "" {
			params.Set("tmdb_id", tmdbID)
		}
		if mediaType != "" {
			params.Set("media_type", mediaType)
			params.Set("type", mediaType)
		}
		if query != "" {
			params.Set("keyword", query)
		}
		data, err := c.request(ctx, http.MethodGet, re0Resources, params, nil, false)
		if err != nil {
			return nil, err
		}
		return extractRE0Items(data, ""), nil
	}
	// Secure mode mirrors re0.py _resources_items: the keyword
	// channel takes an encrypted query payload (plaintext is
	// rejected as missing/decrypt-failed). Upstream currently
	// 500s on every payload after the decrypt layer (2026-12-11
	// probe matrix — handler fault, the web UI never calls this
	// endpoint); the encrypted variant stays first so it recovers
	// automatically, and Search degrades the failure to no
	// candidates. TMDB precision is guarded in candidatesFromItems.
	var variants []url.Values
	if query != "" {
		if !c.hasAuthCookie() && c.configured() {
			if _, err := c.loginForce(ctx); err != nil {
				return nil, err
			}
		}
		session, err := c.ensureSession(ctx)
		if err != nil {
			return nil, err
		}
		payload := map[string]any{
			"keyword": query, "page": 1, "page_size": pageSize,
		}
		if mediaType != "" {
			payload["media_type"] = mediaType
		}
		if tmdbID != "" {
			payload["tmdb_id"] = tmdbID
		}
		encrypted, err := re0EncryptQueryPayload(session.encKey, payload)
		if err != nil {
			return nil, err
		}
		variants = append(variants, url.Values{
			"query": {encrypted}, "page_size": {strconv.Itoa(pageSize)},
		})
	}
	if tmdbID != "" {
		base := url.Values{"tmdb_id": {tmdbID}, "page_size": {strconv.Itoa(pageSize)}}
		if mediaType != "" {
			withType := cloneValues(base)
			withType.Set("type", mediaType)
			withMediaType := cloneValues(base)
			withMediaType.Set("media_type", mediaType)
			variants = append(variants, withType, withMediaType)
		} else {
			variants = append(variants, base)
		}
	} else if query == "" {
		variants = append(variants, url.Values{"page_size": {strconv.Itoa(pageSize)}})
	}
	var items []map[string]any
	var chosen url.Values
	for i, variant := range variants {
		params := cloneValues(variant)
		params.Set("page", "1")
		data, err := c.request(ctx, http.MethodGet, re0Resources, params, nil, false)
		if err != nil {
			kind := AsError(err).Kind
			if (kind == KindInvalid || kind == KindNetwork) && i < len(variants)-1 {
				continue
			}
			return nil, err
		}
		pageItems := extractRE0Items(data, "")
		if len(pageItems) > 0 {
			items, chosen = pageItems, variant
			break
		}
		if i == len(variants)-1 {
			chosen = variant
		}
	}
	if chosen == nil || len(items) == 0 {
		return items, nil
	}
	for page := 2; page <= 3; page++ {
		if len(items) < pageSize {
			break
		}
		params := cloneValues(chosen)
		params.Set("page", strconv.Itoa(page))
		data, err := c.request(ctx, http.MethodGet, re0Resources, params, nil, false)
		if err != nil {
			return nil, err
		}
		pageItems := extractRE0Items(data, "")
		if len(pageItems) == 0 {
			break
		}
		items = append(items, pageItems...)
		if totalVal, ok := findValue(data, "total", "total_count", "count"); ok {
			if total := toInt(totalVal, 0); total > 0 && len(items) >= total {
				break
			}
		}
	}
	return items, nil
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vals := range v {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

// ResourceDetail fetches one resource by slug.
func (c *RE0) ResourceDetail(ctx context.Context, slug string) (Candidate, error) {
	data, err := c.request(ctx, http.MethodGet,
		re0Resources+"/"+url.PathEscape(slug), nil, nil, false)
	if err != nil {
		return Candidate{}, err
	}
	items := extractRE0Items(data, "")
	if len(items) == 0 {
		if m := asMap(data); m != nil {
			items = []map[string]any{m}
		}
	}
	for _, item := range items {
		if cand, ok := c.candidateFromItem(item, SearchQuery{}, ""); ok {
			if cand.Slug == "" {
				cand.Slug = slug
			}
			return cand, nil
		}
	}
	return Candidate{}, newError(SourceRE0, KindNetwork, "影巢资源详情未返回资源（暂时无法确认）")
}

// MediaResources lists candidates for a site media page id/slug,
// trying the known endpoint shapes; invalid shapes are skipped.
func (c *RE0) MediaResources(ctx context.Context, mediaSlug, mediaType string, includeUnlocked bool) ([]Candidate, error) {
	if strings.TrimSpace(mediaSlug) == "" {
		return nil, nil
	}
	mediaType = normalizeMediaType(mediaType)
	type attempt struct {
		path   string
		params url.Values
	}
	var attempts []attempt
	for _, key := range []string{"media_id", "media_slug", "mediaId"} {
		p := url.Values{key: {mediaSlug}, "page": {"1"}, "page_size": {"50"}}
		if mediaType != "" {
			p.Set("type", mediaType)
		}
		attempts = append(attempts, attempt{re0Resources, p})
	}
	if mediaType == "tv" || mediaType == "movie" {
		attempts = append(attempts,
			attempt{"/api/customer/" + mediaType + "/" + url.PathEscape(mediaSlug) + "/resources", nil},
			attempt{"/api/customer/" + mediaType + "/" + url.PathEscape(mediaSlug), nil})
	}
	attempts = append(attempts,
		attempt{"/api/customer/media/" + url.PathEscape(mediaSlug) + "/resources", nil})
	for _, at := range attempts {
		data, err := c.request(ctx, http.MethodGet, at.path, at.params, nil, false)
		if err != nil {
			if AsError(err).Kind == KindInvalid {
				continue
			}
			return nil, err
		}
		items := extractRE0Items(data, "")
		if len(items) > 0 {
			return c.candidatesFromItems(items,
				SearchQuery{MediaType: mediaType, IncludeUnlocked: includeUnlocked}, mediaType), nil
		}
	}
	return nil, nil
}

func (c *RE0) candidatesFromItems(items []map[string]any, q SearchQuery, mediaType string) []Candidate {
	var out []Candidate
	seen := map[string]bool{}
	queryNorm := titleNorm(q.Title)
	for _, item := range items {
		cand, ok := c.candidateFromItem(item, q, mediaType)
		if !ok || seen[cand.Slug] {
			continue
		}
		if q.TMDBID != "" && cand.TMDBID != "" && cand.TMDBID != q.TMDBID {
			continue // tmdb mismatch: precision guard for fallback channels
		}
		if q.TMDBID == "" && queryNorm != "" {
			mediaTitle := firstStr(item, "media_title", "media_name")
			if !strings.Contains(titleNorm(cand.Title), queryNorm) &&
				!(mediaTitle != "" && strings.Contains(queryNorm, titleNorm(mediaTitle))) {
				continue
			}
		}
		if !q.IncludeUnlocked && firstBool(item, false, "is_unlocked", "unlocked", "already_owned") {
			continue
		}
		seen[cand.Slug] = true
		out = append(out, cand)
	}
	return out
}

var titleNormRe = regexp.MustCompile(`[\s\-_·:：/\\|()（）\[\].,，。!！?？]+`)

func titleNorm(s string) string {
	return titleNormRe.ReplaceAllString(strings.ToLower(s), "")
}

func normalizeRE0Item(item map[string]any) map[string]any {
	merged := make(map[string]any, len(item))
	for k, v := range item {
		merged[k] = v
	}
	if res := asMap(item["resource"]); res != nil {
		for k, v := range res {
			merged[k] = v
		}
	}
	if media := asMap(item["media"]); media != nil {
		setDefault(merged, "media_title", firstStr(media, "title", "name"))
		setDefault(merged, "tmdb_id", firstStr(media, "tmdb_id", "tmdbId", "id"))
		setDefault(merged, "media_type", firstStr(media, "media_type", "type"))
		setDefault(merged, "year", firstStr(media, "year", "release_year"))
	}
	return merged
}

func setDefault(m map[string]any, key, val string) {
	if _, ok := m[key]; !ok && val != "" {
		m[key] = val
	}
}

func looksLikeRE0Resource(obj map[string]any) bool {
	hasID := false
	for _, k := range []string{"slug", "resource_slug", "resource_id", "id", "resource"} {
		if _, ok := obj[k]; ok {
			hasID = true
		}
	}
	hasFields := false
	for _, k := range []string{"unlock_points", "pan_type", "website", "video_resolution",
		"share_size", "media_url", "hide_link", "subtitle_language", "resource"} {
		if _, ok := obj[k]; ok {
			hasFields = true
		}
	}
	return hasID && hasFields
}

func extractRE0Items(data any, panHint string) []map[string]any {
	var out []map[string]any
	var collect func(obj any, hint string)
	collect = func(obj any, hint string) {
		switch t := obj.(type) {
		case []any:
			for _, e := range t {
				collect(e, hint)
			}
		case map[string]any:
			if looksLikeRE0Resource(t) {
				entry := make(map[string]any, len(t)+1)
				for k, v := range t {
					entry[k] = v
				}
				if hint != "" && firstStr(entry, "pan_type", "website", "pan") == "" {
					entry["_pan_hint"] = hint
				}
				out = append(out, entry)
				return
			}
			known := []string{"items", "resources", "results", "list", "data",
				"candidates", "records", "groups"}
			found := false
			for _, k := range known {
				if _, ok := t[k]; ok {
					found = true
				}
			}
			if found {
				groupHint := firstNonEmpty(firstStr(t, "pan_type", "website", "pan"), hint)
				for _, k := range known {
					if v, ok := t[k]; ok {
						collect(v, groupHint)
					}
				}
				return
			}
			for k, v := range t {
				switch v.(type) {
				case []any, map[string]any:
					h := hint
					if NormalizePan(k, "") != "" {
						h = k
					}
					collect(v, h)
				}
			}
		}
	}
	collect(data, panHint)
	return out
}

// episodeRangeFromText: RE0 profile in core/episodemark.
var episodeRangeFromText = episodemark.RE0RangeText

var yearRe = episodemark.Year

// Package-level: normalizeRE0Pan runs per candidate; compiling the
// regexp and rebuilding the alias map per call was pure waste.
var (
	re0PanName    = regexp.MustCompile(`^[a-z0-9_-]+$`)
	re0PanAliases = map[string]string{
		"quark": "quark", "夸克": "quark", "xunlei": "xunlei", "迅雷": "xunlei",
		"baidu": "baidu", "百度": "baidu", "189": "189", "天翼": "189",
		"p115": "115", "p123": "123", "guangya": "guangya", "光鸭": "guangya",
	}
)

func normalizeRE0Pan(raw, link string) string {
	if p := NormalizePan(raw, link); p != "" {
		return p
	}
	text := strings.ToLower(strings.TrimSpace(raw))
	if p, ok := re0PanAliases[text]; ok {
		return p
	}
	if re0PanName.MatchString(text) {
		return text
	}
	return ""
}

func (c *RE0) candidateFromItem(item map[string]any, q SearchQuery, mediaType string) (Candidate, bool) {
	item = normalizeRE0Item(item)
	slug := firstStr(item, "slug", "resource_slug", "resource_id", "id")
	if slug == "" {
		return Candidate{}, false
	}
	title := firstStr(item, "title", "resource_title", "name", "media_title", "media_name")
	mediaTitle := firstStr(item, "media_title", "media_name", "movie_title", "tv_title")
	if title == "" {
		title = firstNonEmpty(mediaTitle, q.Title)
	}
	desc := firstStr(item, "description", "desc", "remark", "caption", "content", "summary")
	explicit := firstStr(item, "episode_range", "episodes", "episode_text", "episode_info", "range_text")
	epRange := ""
	if explicit != "" {
		epRange = firstNonEmpty(episodeRangeFromText(explicit), explicit)
	}
	if epRange == "" {
		epRange = episodeRangeFromText(strings.Join(
			[]string{title, mediaTitle, desc, explicit}, " "))
	}
	res := ""
	for _, r := range resolutionList(item["video_resolution"]) {
		if ResolutionRank(r) > ResolutionRank(res) {
			res = r
		}
	}
	if res == "" {
		res = firstStr(item, "resolution", "quality", "res")
	}
	if ResolutionRank(res) <= 0 {
		if m := resTitleRe.FindString(title + " " + desc); m != "" {
			res = strings.ToLower(strings.ReplaceAll(m, " ", ""))
		}
	}
	sizeRaw, _ := firstValue(item, "share_size", "size", "file_size", "total_size")
	if sm := asMap(sizeRaw); sm != nil {
		sizeRaw, _ = firstValue(sm, "size", "bytes", "text")
	}
	user := asMap(item["user"])
	uploader := firstNonEmpty(firstStr(user, "nickname", "username", "name"),
		firstStr(item, "uploader", "publisher", "author", "username"))
	isUnlocked := firstBool(item, false,
		"is_unlocked", "unlocked", "already_owned", "already_unlocked", "has_unlocked")
	hideLink := firstBool(item, true, "hide_link")
	rawLink := firstStr(item, "full_url", "url", "share_url", "link", "media_url")
	link := ""
	if isUnlocked || (rawLink != "" && !hideLink) {
		link = rawLink
	}
	accessCode := ""
	if link != "" {
		accessCode = firstStr(item, "access_code", "code", "pwd")
	}
	year := firstInt(item, 0, "year", "media_year", "release_year")
	if year == 0 {
		if m := yearRe.FindString(firstStr(item, "release_date", "first_air_date")); m != "" {
			year, _ = strconv.Atoi(m)
		}
	}
	points, priceKnown := firstIntKnown(item, "unlock_points", "points", "price", "cost", "default_unlock_points")
	needsUnlock := !isUnlocked && link == ""
	return Candidate{
		Source:       SourceRE0,
		Slug:         slug,
		Title:        title,
		MediaType:    normalizeMediaType(firstNonEmpty(firstStr(item, "media_type", "type"), mediaType)),
		TMDBID:       firstNonEmpty(firstStr(item, "tmdb_id", "tmdbId"), q.TMDBID),
		Year:         year,
		EpisodeRange: epRange,
		Resolution:   res,
		SizeBytes:    ParseSizeToBytes(sizeRaw),
		SizeText:     stringify(sizeRaw),
		Uploader:     uploader,
		PanType: normalizeRE0Pan(
			firstStr(item, "pan_type", "website", "pan", "provider", "disk_type", "drive_type", "_pan_hint"), link),
		Points:       points,
		Link:         link,
		AccessCode:   accessCode,
		ResourceID:   slug,
		NeedsUnlock:  needsUnlock,
		PriceUnknown: needsUnlock && !priceKnown,
	}, true
}

// Unlock spends points for the candidate's link. Already-visible
// links short-circuit as already_owned. A response without a link is
// non-terminal. Action-proof challenges are solved automatically
// (ap-v1, see re0secure.go); unsolved proof demands surface as
// manual errors.
func (c *RE0) Unlock(ctx context.Context, cand Candidate, maxPoints int) (Result, error) {
	slug := firstNonEmpty(cand.Slug, cand.ResourceID)
	if slug == "" {
		return Result{}, newError(SourceRE0, KindInvalid, "影巢资源缺少 slug")
	}
	if maxPoints >= 0 && cand.Points > maxPoints {
		e := newError(SourceRE0, KindInvalid, "资源价格超过预算上限，未扣分")
		e.Code = "PRICE_EXCEEDS_LIMIT"
		return Result{}, e
	}
	if cand.Link != "" && !cand.NeedsUnlock {
		return Result{
			Link: cand.Link, PanType: normalizeRE0Pan(cand.PanType, cand.Link),
			Status: "already_owned",
		}, nil
	}
	var before *int
	if prof, err := c.Profile(ctx); err == nil {
		before = intPtr(prof.Points)
	}
	resp, err := c.signedRequest(ctx, http.MethodPost,
		re0Resources+"/"+url.PathEscape(slug)+"/unlock", nil, map[string]any{},
		re0CallOpts{authRequired: true, allowRecovery: true, unlock: true})
	if err != nil {
		return Result{}, err
	}
	if !re0RespOK(resp) && re0ProofRequired(resp) {
		resp, err = c.unlockWithProof(ctx, slug, resp)
		if err != nil {
			return Result{}, err
		}
		if !re0RespOK(resp) && re0ProofRequired(resp) {
			e := newError(SourceRE0, KindManual,
				"影巢解锁需要行动证明，自动求解未通过，请在站点手动解锁")
			e.StatusCode = resp.Status
			e.Code = "action_proof_failed"
			return Result{}, e
		}
	}
	if err := re0Raise(resp); err != nil {
		return Result{}, err
	}
	data := re0RespData(resp)
	fullURL, _ := findValue(data, "full_url", "fullUrl")
	rawURL, _ := findValue(data, "url", "share_url", "link", "media_url")
	codeVal, _ := findValue(data, "access_code", "code", "pwd")
	alreadyVal, _ := findValue(data, "already_owned", "already_unlocked", "is_unlocked")
	panVal, _ := findValue(data, "pan_type", "website", "pan", "provider")
	already := toBool(alreadyVal, false)
	pan := normalizeRE0Pan(firstNonEmpty(stringify(panVal), cand.PanType),
		firstNonEmpty(stringify(fullURL), stringify(rawURL)))
	link := stringify(fullURL)
	if link == "" && stringify(rawURL) != "" {
		var lines []string
		for _, ln := range strings.Split(stringify(rawURL), "\n") {
			if ln = strings.TrimSpace(ln); ln != "" {
				lines = append(lines, FoldAccessCode(ln, stringify(codeVal), pan))
			}
		}
		link = strings.Join(lines, "\n")
	}
	if link == "" {
		return Result{}, newError(SourceRE0, KindNetwork,
			"影巢解锁未返回分享链接（暂时无法确认）")
	}
	res := Result{Link: link, PanType: pan, PointsBefore: before, Status: "ok"}
	if already {
		res.Status = "already_owned"
		res.PointsAfter = before
	} else if prof, err := c.profile(ctx, true); err == nil {
		res.PointsAfter = intPtr(prof.Points)
	} else if before != nil {
		res.PointsAfter = intPtr(*before - cand.Points)
	}
	res.PointsCost = pointsCost(res, cand.Points)
	return res, nil
}

// Checkin performs the daily check-in; "already checked in" replies
// are terminal success.
func (c *RE0) Checkin(ctx context.Context) (CheckinResult, error) {
	var before *int
	if prof, err := c.profile(ctx, true); err == nil {
		before = intPtr(prof.Points)
	}
	alreadyMarkers := []string{"已签到", "已经签到", "签到过了", "重复签到", "今日已签"}
	data, err := c.request(ctx, http.MethodPost, re0CheckinPath, nil, map[string]any{}, false)
	if err != nil {
		msg := AsError(err).Message
		for _, marker := range alreadyMarkers {
			if strings.Contains(msg, marker) {
				total := before
				if prof, perr := c.profile(ctx, true); perr == nil {
					total = intPtr(prof.Points)
				}
				return CheckinResult{Already: true, Total: total, Message: "今日已签到"}, nil
			}
		}
		return CheckinResult{}, err
	}
	message := ""
	if v, ok := findValue(data, "message", "description", "msg"); ok {
		message = stringify(v)
	}
	already := false
	if v, ok := findValue(data, "already_checked_in", "already", "already_checkin", "checked_in_today"); ok {
		already = toBool(v, false)
	}
	for _, marker := range alreadyMarkers {
		if strings.Contains(message, marker) {
			already = true
		}
	}
	var after *int
	if prof, err := c.profile(ctx, true); err == nil {
		after = intPtr(prof.Points)
	}
	awarded := 0
	if !already {
		if v, ok := findValue(data, "awarded", "reward", "points_awarded", "earned", "gain", "bonus"); ok {
			awarded = toInt(v, 0)
		} else if before != nil && after != nil && *after >= *before {
			awarded = *after - *before
		} else if v, ok := findValue(data, "points"); ok && toInt(v, 0) <= 100 {
			awarded = toInt(v, 0)
		}
	}
	total := after
	if total == nil {
		if v, ok := findValue(data, "total", "balance", "points_total", "current_points"); ok {
			total = intPtr(toInt(v, 0))
		} else if v, ok := findValue(data, "points"); ok && toInt(v, 0) > 100 {
			total = intPtr(toInt(v, 0))
		}
	}
	if already {
		message = "今日已签到"
	} else if message == "" {
		message = "签到成功 +" + strconv.Itoa(awarded) + " 积分"
	}
	return CheckinResult{Points: awarded, Total: total, Already: already, Message: message}, nil
}
