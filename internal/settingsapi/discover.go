package settingsapi

// B4/B7 (2026-12-26 设置剩余项): auto-discovery + credential
// probes so the settings page can offer derived/tested values
// instead of asking the admin to hand-type addresses and IDs.
//
//   - GET  /api/settings/discover: values derived from the
//     request's own origin (public_url = this origin) plus
//     the built-in defaults for drive mount prefixes / API
//     bases / unlock-source bases. Suggestions only: nothing
//     is saved until the admin fills + saves (advanced
//     override stays hand-typed in the same fields).
//   - POST /api/settings/probe {kind, value?}: one-shot tests
//     using SAVED settings only (secrets never travel from the
//     browser, never echo back). Kinds: qb_detect (probe the
//     usual qB locations, no credentials sent), qb (saved
//     url+login), tg (getMe), tg_bind (read the latest pending
//     private message so chat_id/admin_id can be back-filled;
//     refuses while the poller is on, since getUpdates would
//     fight it), tmdb, ai, hdhaven/jying (reachability only —
//     their signed/profile calls live in internal/unlock and
//     C1: hdhaven/jying now run real profile probes via
//     internal/unlock (balance included, cached with backoff
//     in extstatus.go), radar_channel (verify a public
//     t.me/s preview exists; there is no public channel
//     directory to search, so this validates a name/link).
//
// Mount both behind RequireAdmin (server.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Built-in defaults mirrored from their readers (archiveexec
// loadConfig / unlock clients). Kept as data here so the UI
// can show "自动/默认" values without hard-coding its own copy.
const (
	defaultHDHavenBase = "https://hdhaven.com/api/openapi/v1"
	defaultJyingHost   = "https://www.jying.top"
	defaultTMDBBase    = "https://api.themoviedb.org/3"
)

// Test seams: upstream bases / client factory.
var (
	probeTGBase    = "https://api.telegram.org"
	probeRadarBase = "https://t.me"
	probeHTTP      = func(timeout time.Duration) *http.Client {
		return httpx.NewClient(timeout)
	}
)

// requestOrigin derives scheme://host from the request. The
// forwarded proto is honoured only as a suggestion source
// (admin-only endpoint, value is shown for confirmation, not
// auto-saved).
func requestOrigin(r *http.Request) (scheme, host string) {
	scheme = "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); p == "http" || p == "https" {
		scheme = p
	}
	host = r.Host
	if h := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); h != "" {
		host = h
	}
	return scheme, host
}

// DiscoverHandler serves GET /api/settings/discover. With a
// pool (D2), file_manager_root is derived from library roots
// (their common prefix) and mount prefixes are reverse-derived
// from stored STRM source paths; without one, built-in
// defaults are suggested. Suggestions only — hand-typed
// advanced override always wins once saved.
func DiscoverHandler(settings *store.Settings, pools ...*pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, host := requestOrigin(r)
		origin := scheme + "://" + host
		get := func(key string) string {
			if settings == nil {
				return ""
			}
			v, _ := settings.Get(r.Context(), key, "")
			return strings.TrimSpace(v)
		}
		defaults := map[string]string{
			"media_p115_mount_prefix":    Defaults["media_p115_mount_prefix"],
			"media_guangya_mount_prefix": Defaults["media_guangya_mount_prefix"],
			// archiveexec.apiBases defaults (JSON object:
			// mount prefix -> cloud base path).
			"media_p115_api_bases":    `{"/media/115open":"媒体","/CloudNAS/115open":""}`,
			"media_guangya_api_bases": `{"/media/光鸭云盘":"media","/CloudNAS/光鸭云盘":""}`,
			"hdhaven_api_base":        defaultHDHavenBase,
			"jying_host":              defaultJyingHost,
			"tmdb_base_url":           defaultTMDBBase,
		}
		if len(pools) > 0 && pools[0] != nil {
			deriveFromLibrary(r.Context(), pools[0], defaults)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"origin":     origin,
			"public_url": origin,
			"defaults":   defaults,
			// Which auto fields already carry a hand-typed
			// override (presence only, values come from
			// GET /api/settings).
			"overridden": map[string]bool{
				"public_url": get("public_url") != "",
				"qb_url":     get("qb_url") != "",
			},
		})
	}
}

// deriveFromLibrary fills defaults from live library data:
// file_manager_root = common prefix of enabled library roots;
// mount prefixes = most common two-segment prefix of STRM
// source paths naming each drive. Best-effort: any query
// failure leaves the built-in defaults.
func deriveFromLibrary(ctx context.Context, pool *pgxpool.Pool, defaults map[string]string) {
	if rows, err := pool.Query(ctx,
		`SELECT path FROM library_roots WHERE enabled ORDER BY path LIMIT 64`); err == nil {
		var roots []string
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && strings.HasPrefix(p, "/") {
				roots = append(roots, strings.TrimRight(p, "/"))
			}
		}
		rows.Close()
		if len(roots) > 0 {
			defaults["file_manager_root"] = commonPathPrefix(roots)
		}
	}
	// STRM source paths look like /media/115open/... or
	// /CloudNAS/光鸭云盘/... — the mount prefix is the first
	// two segments. Sample newest rows only (bounded).
	if rows, err := pool.Query(ctx, `
SELECT source_path FROM items
WHERE is_strm AND source_path LIKE '/%'
ORDER BY id DESC LIMIT 4000`); err == nil {
		counts := map[string]int{}
		for rows.Next() {
			var p string
			if rows.Scan(&p) != nil {
				continue
			}
			segs := strings.Split(strings.Trim(p, "/"), "/")
			if len(segs) >= 2 {
				counts["/"+segs[0]+"/"+segs[1]]++
			}
		}
		rows.Close()
		best := func(match string) string {
			bestKey, bestN := "", 0
			for k, n := range counts {
				if strings.Contains(k, match) && n > bestN {
					bestKey, bestN = k, n
				}
			}
			return bestKey
		}
		if v := best("115open"); v != "" {
			defaults["media_p115_mount_prefix"] = v
		}
		if v := best("光鸭"); v != "" {
			defaults["media_guangya_mount_prefix"] = v
		}
	}
}

func commonPathPrefix(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	segs := strings.Split(strings.Trim(paths[0], "/"), "/")
	for _, p := range paths[1:] {
		other := strings.Split(strings.Trim(p, "/"), "/")
		n := 0
		for n < len(segs) && n < len(other) && segs[n] == other[n] {
			n++
		}
		segs = segs[:n]
		if n == 0 {
			break
		}
	}
	if len(segs) == 0 {
		return "/"
	}
	return "/" + strings.Join(segs, "/")
}

type probeResult struct {
	OK        bool          `json:"ok"`
	State     string        `json:"state"` // ok|expired|unconfigured|unknown|found|not_found
	Message   string        `json:"message"`
	ChatID    int64         `json:"chat_id,omitempty"`
	AdminID   int64         `json:"admin_id,omitempty"`
	FromName  string        `json:"from_name,omitempty"`
	BotName   string        `json:"bot_name,omitempty"`
	Channel   string        `json:"channel,omitempty"`
	Title     string        `json:"title,omitempty"`
	Candidate []qbCandidate `json:"candidates,omitempty"`
	Balance   *int          `json:"balance,omitempty"`
	Models    []string      `json:"models,omitempty"`
	// Cache bookkeeping for ext-status rows (C2).
	LastOKAt            string `json:"last_ok_at,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
}

type qbCandidate struct {
	URL     string `json:"url"`
	State   string `json:"state"` // open|needs_login|unreachable
	Message string `json:"message"`
}

// ProbeHandler serves POST /api/settings/probe.
func ProbeHandler(settings *store.Settings) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Kind  string `json:"kind"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		get := func(key string) string {
			if settings == nil {
				return ""
			}
			v, _ := settings.Get(ctx, key, "")
			return strings.TrimSpace(v)
		}
		var res probeResult
		switch body.Kind {
		case "qb_detect":
			res = probeQBDetect(ctx, qbCandidateURLs(r, get("qb_url")))
		case "qb":
			res = probeQB(ctx, get)
		case "tg":
			res = probeTG(ctx, get)
		case "tg_bind":
			res = probeTGBind(ctx, get)
		case "tmdb":
			res = probeTMDB(ctx, get)
		case "ai":
			res = probeAI(ctx, get)
		case "hdhaven":
			res = cachedProbe("hdhaven", true, func() probeResult {
				return probeHDHavenProfile(ctx, get)
			})
		case "jying":
			res = cachedProbe("jying", true, func() probeResult {
				return probeJyingProfile(ctx, settings, get)
			})
		case "ai_models":
			res = probeAIModels(ctx, get)
		case "self_url":
			res = probeSelfURL(ctx, r, get, body.Value)
		case "radar_channel":
			res = probeRadarChannel(ctx, body.Value)
		default:
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "未知探活类型"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, res)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func doReq(ctx context.Context, client *http.Client, method, rawURL string,
	headers map[string]string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, data, nil
}

// --- qB -----------------------------------------------------------------

// qbCandidateURLs: saved address first, then the usual spots
// (same host the admin browsed to, container host gateway,
// loopback). Fixed port 8080 (qB default WebUI).
func qbCandidateURLs(r *http.Request, saved string) []string {
	_, host := requestOrigin(r)
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	seen := map[string]bool{}
	var out []string
	add := func(u string) {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	add(saved)
	if hostname != "" && hostname != "localhost" && hostname != "127.0.0.1" {
		h := hostname
		if strings.Contains(h, ":") {
			h = "[" + h + "]"
		}
		add("http://" + h + ":8080")
	}
	add("http://host.docker.internal:8080")
	add("http://127.0.0.1:8080")
	return out
}

func probeQBDetect(ctx context.Context, urls []string) probeResult {
	cands := make([]qbCandidate, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			// No credentials: qB answers 200+version when the
			// WebUI is open to this client, 403 when it exists
			// but needs login. Anything else is not qB.
			status, data, err := doReq(cctx, probeHTTP(3*time.Second),
				http.MethodGet, u+"/api/v2/app/version",
				map[string]string{"Referer": u}, nil)
			switch {
			case err != nil:
				cands[i] = qbCandidate{u, "unreachable", "连不上"}
			case status == http.StatusOK && strings.HasPrefix(strings.TrimSpace(string(data)), "v"):
				cands[i] = qbCandidate{u, "open", "qBittorrent " + strings.TrimSpace(string(data))}
			case status == http.StatusForbidden:
				cands[i] = qbCandidate{u, "needs_login", "疑似 qBittorrent（需登录验证）"}
			default:
				cands[i] = qbCandidate{u, "unreachable", fmt.Sprintf("非 qB 响应（HTTP %d）", status)}
			}
		}(i, u)
	}
	wg.Wait()
	found := 0
	for _, c := range cands {
		if c.State != "unreachable" {
			found++
		}
	}
	return probeResult{OK: found > 0, State: map[bool]string{true: "found", false: "not_found"}[found > 0],
		Message:   fmt.Sprintf("探测 %d 个候选地址，发现 %d 个", len(cands), found),
		Candidate: cands}
}

func probeQB(ctx context.Context, get func(string) string) probeResult {
	base := strings.TrimRight(get("qb_url"), "/")
	if base == "" {
		return probeResult{State: "unconfigured", Message: "qB 地址未设置，可先点「探测 qB 地址」"}
	}
	jar, _ := cookiejar.New(nil)
	client := httpx.NewClientWithJar(8*time.Second, jar)
	form := url.Values{"username": {get("qb_username")}, "password": {get("qb_password")}}
	status, data, err := doReq(ctx, client, http.MethodPost, base+"/api/v2/auth/login",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Referer": base},
		strings.NewReader(form.Encode()))
	if err != nil {
		return probeResult{State: "unknown", Message: "qB 连不上（地址或网络问题）"}
	}
	text := strings.TrimSpace(string(data))
	if status == http.StatusForbidden {
		return probeResult{State: "expired", Message: "qB 登录被拒绝（账号密码不对或 IP 被临时封禁）"}
	}
	if status >= 400 || (text != "Ok." && text != "") {
		return probeResult{State: "expired", Message: "qB 登录失败，请检查用户名/密码"}
	}
	status, data, err = doReq(ctx, client, http.MethodGet, base+"/api/v2/app/version",
		map[string]string{"Referer": base}, nil)
	if err != nil || status != http.StatusOK {
		return probeResult{State: "unknown", Message: "qB 登录成功但版本接口异常"}
	}
	return probeResult{OK: true, State: "ok",
		Message: "qBittorrent " + strings.TrimSpace(string(data)) + " 登录正常"}
}

// --- Telegram -------------------------------------------------------------

func tgCall(ctx context.Context, token, method string, payload any) (int, json.RawMessage, error) {
	raw, _ := json.Marshal(payload)
	status, data, err := doReq(ctx, probeHTTP(10*time.Second), http.MethodPost,
		probeTGBase+"/bot"+token+"/"+method,
		map[string]string{"Content-Type": "application/json"}, strings.NewReader(string(raw)))
	if err != nil {
		return 0, nil, err
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(data, &env) != nil || !env.OK {
		return status, nil, fmt.Errorf("tg %s http %d", method, status)
	}
	return status, env.Result, nil
}

func probeTG(ctx context.Context, get func(string) string) probeResult {
	token := get("tg_bot_token")
	if token == "" {
		return probeResult{State: "unconfigured", Message: "Bot Token 未设置"}
	}
	status, result, err := tgCall(ctx, token, "getMe", map[string]any{})
	if err != nil {
		if status == http.StatusUnauthorized {
			return probeResult{State: "expired", Message: "Bot Token 已失效（401）"}
		}
		return probeResult{State: "unknown", Message: "Telegram 接口连不上"}
	}
	var me struct {
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
	}
	_ = json.Unmarshal(result, &me)
	name := me.FirstName
	if me.Username != "" {
		name += " @" + me.Username
	}
	return probeResult{OK: true, State: "ok", BotName: strings.TrimSpace(name),
		Message: "机器人可用：" + strings.TrimSpace(name)}
}

// probeTGBind reads pending updates WITHOUT confirming them
// (no offset advance), so the poller still sees them later.
// Refuses while tg_poll_enabled: a second getUpdates consumer
// 409s against the long-poll and can steal updates.
func probeTGBind(ctx context.Context, get func(string) string) probeResult {
	token := get("tg_bot_token")
	if token == "" {
		return probeResult{State: "unconfigured", Message: "先填 Bot Token 并保存"}
	}
	if v := strings.ToLower(get("tg_poll_enabled")); v == "1" || v == "true" || v == "on" || v == "yes" {
		return probeResult{State: "unknown",
			Message: "收链接机器人轮询已开启，绑定读取会与轮询冲突；请先关掉轮询再绑定，或在下方手填 ID"}
	}
	status, result, err := tgCall(ctx, token, "getUpdates",
		map[string]any{"timeout": 0, "allowed_updates": []string{"message"}})
	if err != nil {
		if status == http.StatusUnauthorized {
			return probeResult{State: "expired", Message: "Bot Token 已失效（401）"}
		}
		if status == http.StatusConflict {
			return probeResult{State: "unknown", Message: "已有其他实例在轮询该机器人（409），无法读取绑定消息"}
		}
		return probeResult{State: "unknown", Message: "Telegram 接口连不上"}
	}
	var updates []struct {
		Message *struct {
			From *struct {
				ID        int64  `json:"id"`
				FirstName string `json:"first_name"`
				Username  string `json:"username"`
			} `json:"from"`
			Chat struct {
				ID   int64  `json:"id"`
				Type string `json:"type"`
			} `json:"chat"`
		} `json:"message"`
	}
	_ = json.Unmarshal(result, &updates)
	for i := len(updates) - 1; i >= 0; i-- {
		m := updates[i].Message
		if m == nil || m.From == nil || m.Chat.Type != "private" {
			continue
		}
		name := m.From.FirstName
		if m.From.Username != "" {
			name += " @" + m.From.Username
		}
		return probeResult{OK: true, State: "ok", ChatID: m.Chat.ID,
			AdminID: m.From.ID, FromName: strings.TrimSpace(name),
			Message: "读到最近私聊消息，确认是本人后回填"}
	}
	return probeResult{State: "not_found",
		Message: "还没读到私聊消息：先在 Telegram 里给机器人发一条消息（如 /start），再点绑定"}
}

// --- TMDB / AI / reachability ----------------------------------------------

func probeTMDB(ctx context.Context, get func(string) string) probeResult {
	key := get("tmdb_api_key")
	if key == "" {
		return probeResult{State: "unconfigured", Message: "TMDB API Key 未设置"}
	}
	base := strings.TrimRight(firstNonEmpty(get("tmdb_base_url"), defaultTMDBBase), "/")
	status, _, err := doReq(ctx, probeHTTP(10*time.Second), http.MethodGet,
		base+"/configuration?api_key="+url.QueryEscape(key), nil, nil)
	switch {
	case err != nil:
		return probeResult{State: "unknown", Message: "TMDB 接口连不上"}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return probeResult{State: "expired", Message: "TMDB API Key 无效（" + strconv.Itoa(status) + "）"}
	case status == http.StatusOK:
		return probeResult{OK: true, State: "ok", Message: "TMDB API Key 可用"}
	default:
		return probeResult{State: "unknown", Message: fmt.Sprintf("TMDB 接口异常（HTTP %d）", status)}
	}
}

func probeAI(ctx context.Context, get func(string) string) probeResult {
	base := strings.TrimRight(get("ai_base_url"), "/")
	if base == "" {
		return probeResult{State: "unconfigured", Message: "AI 接口地址未设置"}
	}
	headers := map[string]string{}
	if k := get("ai_api_key"); k != "" {
		headers["Authorization"] = "Bearer " + k
	}
	status, data, err := doReq(ctx, probeHTTP(10*time.Second), http.MethodGet,
		base+"/models", headers, nil)
	switch {
	case err != nil:
		return probeResult{State: "unknown", Message: "AI 接口连不上"}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return probeResult{State: "expired", Message: "AI API Key 无效（" + strconv.Itoa(status) + "）"}
	case status != http.StatusOK:
		return probeResult{State: "unknown", Message: fmt.Sprintf("AI 接口异常（HTTP %d）", status)}
	}
	model := get("ai_model")
	if model != "" && !strings.Contains(string(data), strconv.Quote(model)) {
		return probeResult{OK: true, State: "unknown",
			Message: "AI 接口可达，但模型列表里没有「" + model + "」（本地 Ollama 需先拉取）"}
	}
	return probeResult{OK: true, State: "ok", Message: "AI 接口可用" +
		map[bool]string{true: "，模型 " + model + " 在列表中", false: ""}[model != ""]}
}

// --- radar channel verify ---------------------------------------------------

var radarNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{3,64}$`)
var ogTitleRe = regexp.MustCompile(`(?is)<meta[^>]+property="og:title"[^>]+content="([^"]*)"`)

func normalizeRadarName(raw string) string {
	s := strings.TrimSpace(raw)
	for _, p := range []string{"https://t.me/s/", "http://t.me/s/", "https://t.me/",
		"http://t.me/", "t.me/s/", "t.me/", "@"} {
		s = strings.TrimPrefix(s, p)
	}
	return strings.Trim(s, "/")
}

// probeRadarChannel verifies a public preview page exists.
// There is no public Telegram channel directory API, so
// "search" here is honestly name/link validation + preview
// check, not keyword discovery.
func probeRadarChannel(ctx context.Context, raw string) probeResult {
	name := normalizeRadarName(raw)
	if !radarNameRe.MatchString(name) {
		return probeResult{State: "not_found",
			Message: "频道名不合法（字母/数字/下划线 3-64 位，或贴 t.me 链接）"}
	}
	client := probeHTTP(10 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	status, data, err := doReq(ctx, client, http.MethodGet,
		probeRadarBase+"/s/"+name, map[string]string{"User-Agent": "Mozilla/5.0"}, nil)
	if err != nil {
		return probeResult{State: "unknown", Channel: name, Message: "t.me 连不上，稍后再试"}
	}
	body := string(data)
	if status == http.StatusOK &&
		(strings.Contains(body, "tgme_channel_info") || strings.Contains(body, "tgme_widget_message")) {
		title := name
		if m := ogTitleRe.FindStringSubmatch(body); m != nil {
			title = html.UnescapeString(m[1])
		}
		return probeResult{OK: true, State: "ok", Channel: name, Title: title,
			Message: "公开预览可用：" + title}
	}
	return probeResult{State: "not_found", Channel: name,
		Message: fmt.Sprintf("没有公开预览（HTTP %d）：频道不存在或未开放 t.me/s 预览，雷达抓不到", status)}
}

// probeSelfURL tests public_url: the saved override
// when set, otherwise the value derived from this request's
// origin (same derivation DiscoverHandler suggests).
func probeSelfURL(ctx context.Context, r *http.Request, get func(string) string, key string) probeResult {
	scheme, host := requestOrigin(r)
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	_ = hostname
	var derived string
	switch key {
	case "public_url":
		derived = scheme + "://" + host
	default:
		return probeResult{State: "unknown", Message: "未知地址项"}
	}
	target := firstNonEmpty(get(key), derived)
	src := "推导值"
	if get(key) != "" {
		src = "手填值"
	}
	status, _, err := doReq(ctx, probeHTTP(6*time.Second), http.MethodGet,
		strings.TrimRight(target, "/")+"/healthz", nil, nil)
	if err != nil || status >= 500 {
		// Media web may not expose /healthz on every build;
		// any HTTP answer from / still proves reachability.
		status, _, err = doReq(ctx, probeHTTP(6*time.Second), http.MethodGet,
			strings.TrimRight(target, "/")+"/", nil, nil)
	}
	if err != nil {
		return probeResult{State: "unknown", Message: src + " " + target + " 连不上"}
	}
	return probeResult{OK: status < 500, State: map[bool]string{true: "ok", false: "unknown"}[status < 500],
		Message: fmt.Sprintf("%s %s 可达（HTTP %d）", src, target, status)}
}

// probeAIModels lists models from the saved AI base URL
// (GET /models) for the settings dropdown (D2). Key optional
// (local Ollama). Never echoes the key.
func probeAIModels(ctx context.Context, get func(string) string) probeResult {
	base := strings.TrimRight(get("ai_base_url"), "/")
	if base == "" {
		return probeResult{State: "unconfigured", Message: "AI 接口地址未设置"}
	}
	headers := map[string]string{}
	if k := get("ai_api_key"); k != "" {
		headers["Authorization"] = "Bearer " + k
	}
	status, data, err := doReq(ctx, probeHTTP(10*time.Second), http.MethodGet,
		base+"/models", headers, nil)
	switch {
	case err != nil:
		return probeResult{State: "unknown", Message: "AI 接口连不上"}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return probeResult{State: "expired", Message: "AI API Key 无效"}
	case status != http.StatusOK:
		return probeResult{State: "unknown", Message: fmt.Sprintf("AI 接口异常（HTTP %d）", status)}
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	_ = json.Unmarshal(data, &payload)
	var models []string
	for _, m := range payload.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	for _, m := range payload.Models {
		if m.Name != "" {
			models = append(models, m.Name)
		}
	}
	if len(models) == 0 {
		return probeResult{State: "unknown", Message: "AI 接口可达，但模型列表为空"}
	}
	if len(models) > 200 {
		models = models[:200]
	}
	return probeResult{OK: true, State: "ok", Models: models,
		Message: fmt.Sprintf("读到 %d 个模型", len(models))}
}
