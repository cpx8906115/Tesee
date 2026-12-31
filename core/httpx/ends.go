package httpx

// B轮四端衔接 (2026-12-30): one end-address rule + one 404
// page for all four surfaces (8220 管理 / 8240 Emby /
// 8320 媒体 / 8360 音乐, plus 8420 容器 in the switcher).
// The JS ends implement the same endBase(port) rule; this is
// the server-side twin for the 8240 landing page and the
// unified 404, which are rendered without JS.
//
// Address rule: when the request arrived on a canonical end
// port, sibling ends are the same protocol+hostname with the
// port swapped. Behind a reverse proxy (music.example.com:443
// etc.) hostname:port is a dead link, so the configured
// public_url origin (the :8220 admin address) supplies the
// protocol+hostname instead; port 8220 is that origin itself.

import (
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// End is one surface in the end switcher.
type End struct {
	Label string
	Port  int
}

// Ends is the switcher order shared by every surface.
var Ends = []End{
	{"管理", 8220}, {"媒体", 8320}, {"音乐", 8360}, {"容器", 8420},
}

// canonicalPorts are the ports a request may legitimately
// arrive on directly (8420 is Tesen, not served here, but a
// proxied link target all the same).
var canonicalPorts = map[string]bool{
	"8220": true, "8240": true, "8320": true, "8360": true, "8420": true,
}

// AdminOriginFunc returns the configured public_url origin
// (scheme://host[:port], no path) or "" when unset/invalid.
type AdminOriginFunc func(r *http.Request) string

// ParseAdminOrigin validates a public_url setting value and
// returns its origin, or "" when empty/invalid.
func ParseAdminOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// EndOrigin resolves the origin (no trailing slash) of the
// end on port for a request that arrived as r. adminOrigin
// is the public_url origin ("" when unset).
func EndOrigin(r *http.Request, adminOrigin string, port int) string {
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	if fp := r.Header.Get("X-Forwarded-Proto"); fp != "" {
		if i := strings.IndexByte(fp, ','); i >= 0 {
			fp = fp[:i]
		}
		if p := strings.ToLower(strings.TrimSpace(fp)); p == "http" || p == "https" {
			proto = p
		}
	}
	host, reqPort, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, reqPort = r.Host, ""
	}
	if canonicalPorts[reqPort] {
		return proto + "://" + net.JoinHostPort(host, strconv.Itoa(port))
	}
	if adminOrigin != "" {
		if port == 8220 {
			return adminOrigin
		}
		if u, err := url.Parse(adminOrigin); err == nil && u.Hostname() != "" {
			return u.Scheme + "://" +
				net.JoinHostPort(u.Hostname(), strconv.Itoa(port))
		}
	}
	return proto + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func endPillsHTML(r *http.Request, adminOrigin string, currentPort int) string {
	var b strings.Builder
	b.WriteString(`<nav class="ends" aria-label="端切换">`)
	for _, e := range Ends {
		cls := "pill"
		cur := ""
		if e.Port == currentPort {
			cls += " is-active"
			cur = ` aria-current="page"`
		}
		fmt.Fprintf(&b, `<a class="%s" href="%s/" title="%s %d"%s>%s<span>%d</span></a>`,
			cls, html.EscapeString(EndOrigin(r, adminOrigin, e.Port)),
			e.Label, e.Port, cur, e.Label, e.Port)
	}
	b.WriteString(`</nav>`)
	return b.String()
}

const endPageCSS = `body{margin:0;font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;background:#0a0c10;color:#e8e4da;display:flex;min-height:100vh;align-items:center;justify-content:center;padding:20px;box-sizing:border-box}` +
	`.card{max-width:430px;width:100%;background:#14171d;border:1px solid #262b35;border-radius:16px;padding:26px 22px}` +
	`h1{font-size:20px;margin:0 0 8px}p{color:#a49e92;font-size:14px;line-height:1.65;margin:0 0 14px}` +
	`.ends{display:flex;gap:6px;flex-wrap:wrap;margin:16px 0 4px}` +
	`.pill{display:inline-flex;gap:4px;align-items:center;min-height:36px;padding:6px 12px;border:1px solid #2c333f;border-radius:999px;color:#a49e92;font-size:12.5px;font-weight:700;text-decoration:none}` +
	`.pill span{font-size:11px;opacity:.75}.pill.is-active{background:#f2a93b;border-color:transparent;color:#241503}` +
	`.go{display:block;text-align:center;background:#f2a93b;color:#241503;font-weight:800;border-radius:12px;padding:13px;text-decoration:none;margin-top:16px}` +
	`.code{font-size:12px;color:#6f6a5f;letter-spacing:.08em}`

func writeEndPage(w http.ResponseWriter, status int, title, bodyHTML string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">`+
		`<meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>%s · Tesea</title><style>%s</style></head><body>`+
		`<main class="card">%s</main></body></html>`,
		html.EscapeString(title), endPageCSS, bodyHTML)
}

// wantsHTML reports whether the client is a browser expecting
// a page (API clients keep the JSON error shape).
func wantsHTML(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") ||
		strings.HasPrefix(r.URL.Path, "/rest/") {
		return false
	}
	accept := r.Header.Get("Accept")
	return accept == "" || strings.Contains(accept, "text/html") ||
		strings.Contains(accept, "*/*")
}

// NotFound is the unified four-end 404: browsers get a page
// naming the surface with the end switcher and a way home;
// API paths / non-HTML clients keep {"error":"页面不存在"}.
func NotFound(surface string, currentPort int, admin AdminOriginFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !wantsHTML(r) {
			WriteJSON(w, http.StatusNotFound, map[string]string{
				"error": "页面不存在", "surface": surface})
			return
		}
		origin := ""
		if admin != nil {
			origin = admin(r)
		}
		body := `<p class="code">404 · ` + html.EscapeString(surface) + `</p>` +
			`<h1>页面不存在</h1>` +
			`<p>这个地址在` + html.EscapeString(surface) +
			`端不存在，可能链接已失效或端口走错了。下面四端任选一处继续。</p>` +
			endPillsHTML(r, origin, currentPort) +
			`<a class="go" href="/">回到本端首页</a>`
		writeEndPage(w, http.StatusNotFound, "页面不存在", body)
	}
}

// EmbyLanding is the :8240 browser landing page. 8240 is the
// Emby-compatible API for players (SenPlayer/Infuse); a
// browser landing there used to get a bare 404 and no hint
// that watching lives on :8320.
func EmbyLanding(admin AdminOriginFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := ""
		if admin != nil {
			origin = admin(r)
		}
		media := EndOrigin(r, origin, 8320)
		body := `<p class="code">8240 · Emby 接口端</p>` +
			`<h1>这是播放器接口，不是网页</h1>` +
			`<p>8240 是给 SenPlayer、Infuse 等 Emby 客户端填的服务器地址，浏览器里没有可看的页面。` +
			`在浏览器里看片请去媒体端 8320；管理在 8220，音乐在 8360。</p>` +
			endPillsHTML(r, origin, 0) +
			`<a class="go" href="` + html.EscapeString(media) +
			`/">打开媒体端（8320）看片</a>`
		writeEndPage(w, http.StatusOK, "Emby 接口端", body)
	}
}
