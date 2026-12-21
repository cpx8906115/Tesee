package httpx

// Shared outbound HTTP client with environment-proxy support
// (Symedia parity, 2026-12-20).
//
// Before this, every package built &http.Client{Timeout: ...}
// with a nil Transport, i.e. http.DefaultTransport, whose
// ProxyFromEnvironment already honoured HTTP_PROXY/HTTPS_PROXY
// and NO_PROXY — but only with Go's built-in loopback bypass.
// The Docker bridge gateway (172.17.0.1, where host services
// such as qBittorrent are reached from inside the container)
// is not loopback, so setting HTTP_PROXY silently routed
// qB/LAN calls through the proxy and broke them.
//
// NewClient/Transport therefore use ProxyFromEnvironment
// below: same env vars as Go (plus ALL_PROXY as a fallback,
// like Python httpx), with the effective NO_PROXY always
// containing DefaultNoProxy merged over whatever the user set
// (user entries are respected, never dropped; the defaults
// only add bypasses for loopback + the Docker gateway).
// The environment is re-read when it changes, so tests and a
// compose env change need no process-wide cache flush.

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultNoProxy entries always bypass the proxy: loopback in
// its three spellings plus the Docker bridge gateway.
var DefaultNoProxy = []string{"localhost", "127.0.0.1", "::1", "172.17.0.1"}

// Web-settings proxy override (http_proxy_url, Symedia parity
// 2026-12-20): when set it wins over HTTP_PROXY/HTTPS_PROXY/
// ALL_PROXY for both schemes; NO_PROXY merging is unchanged, so
// loopback/LAN still never go through it. Empty clears the
// override and falls back to the environment. The value may
// carry credentials — it is never logged or displayed raw.
var proxyOverride struct {
	sync.RWMutex
	parsed *url.URL // nil = no override
}

// SetProxyOverride installs (or, with "", clears) the
// web-settings proxy. An unparseable value clears any previous
// override, logs a warning (without the value) and returns the
// parse error, so callers can surface it while traffic falls
// back to the environment instead of crashing.
func SetProxyOverride(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		proxyOverride.Lock()
		proxyOverride.parsed = nil
		proxyOverride.Unlock()
		return nil
	}
	u, err := parseProxyURL(raw)
	if err != nil {
		proxyOverride.Lock()
		proxyOverride.parsed = nil
		proxyOverride.Unlock()
		slog.Warn("httpx: 网页设置代理地址无效，回退环境变量代理")
		return err
	}
	proxyOverride.Lock()
	proxyOverride.parsed = u
	proxyOverride.Unlock()
	return nil
}

func currentProxyOverride() *url.URL {
	proxyOverride.RLock()
	defer proxyOverride.RUnlock()
	return proxyOverride.parsed
}

// ProxyOverrideDisplay returns the override reduced to
// scheme://host ("" when unset), safe for display/logging.
func ProxyOverrideDisplay() string {
	if u := currentProxyOverride(); u != nil {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

// proxyEnv is one snapshot of the proxy-related environment.
type proxyEnv struct {
	httpProxy  string
	httpsProxy string
	allProxy   string
	noProxy    string
	// override is the web-settings proxy snapshot; non-nil
	// wins over the env vars above (NO_PROXY still applies).
	override *url.URL
	// requestMethod mirrors Go's CGI guard: when set (CGI
	// environment), HTTP_PROXY is ignored because a client
	// could inject it as the Proxy: header.
	requestMethod string
}

func readProxyEnv() proxyEnv {
	get := func(upper, lower string) string {
		if v, ok := os.LookupEnv(upper); ok {
			return v
		}
		return os.Getenv(lower)
	}
	return proxyEnv{
		httpProxy:     get("HTTP_PROXY", "http_proxy"),
		httpsProxy:    get("HTTPS_PROXY", "https_proxy"),
		allProxy:      get("ALL_PROXY", "all_proxy"),
		noProxy:       get("NO_PROXY", "no_proxy"),
		requestMethod: os.Getenv("REQUEST_METHOD"),
	}
}

// EffectiveNoProxy returns the user's NO_PROXY entries merged
// with DefaultNoProxy (deduplicated, user order first).
func EffectiveNoProxy(user string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(e string) {
		e = strings.TrimSpace(e)
		if e == "" || seen[strings.ToLower(e)] {
			return
		}
		seen[strings.ToLower(e)] = true
		out = append(out, e)
	}
	for _, e := range splitNoProxy(user) {
		add(e)
	}
	for _, e := range DefaultNoProxy {
		add(e)
	}
	return out
}

func splitNoProxy(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
}

// ProxyConfig is a display-safe summary of the proxy
// environment for the environment check: proxy endpoints are
// reduced to scheme://host (credentials never shown).
type ProxyConfig struct {
	// Override is the web-settings proxy (scheme://host only);
	// when set it takes precedence over the env vars below.
	Override   string   `json:"override,omitempty"`
	HTTPProxy  string   `json:"http_proxy,omitempty"`
	HTTPSProxy string   `json:"https_proxy,omitempty"`
	AllProxy   string   `json:"all_proxy,omitempty"`
	NoProxy    []string `json:"no_proxy"`
	// UserNoProxy is what the operator actually set ("" = unset).
	UserNoProxy string `json:"user_no_proxy,omitempty"`
	// Invalid names the env vars whose value is not a usable
	// proxy URL.
	Invalid []string `json:"invalid,omitempty"`
}

// Configured reports whether any proxy is set.
func (c ProxyConfig) Configured() bool {
	return c.Override != "" || c.HTTPProxy != "" ||
		c.HTTPSProxy != "" || c.AllProxy != ""
}

// CurrentProxyConfig summarises the live environment.
func CurrentProxyConfig() ProxyConfig {
	env := readProxyEnv()
	cfg := ProxyConfig{
		Override:    ProxyOverrideDisplay(),
		NoProxy:     EffectiveNoProxy(env.noProxy),
		UserNoProxy: strings.TrimSpace(env.noProxy),
	}
	for _, kv := range []struct {
		name string
		raw  string
		dst  *string
	}{
		{"HTTP_PROXY", env.httpProxy, &cfg.HTTPProxy},
		{"HTTPS_PROXY", env.httpsProxy, &cfg.HTTPSProxy},
		{"ALL_PROXY", env.allProxy, &cfg.AllProxy},
	} {
		raw := strings.TrimSpace(kv.raw)
		if raw == "" {
			continue
		}
		u, err := parseProxyURL(raw)
		if err != nil {
			cfg.Invalid = append(cfg.Invalid, kv.name)
			*kv.dst = "(无效)"
			continue
		}
		*kv.dst = u.Scheme + "://" + u.Host
	}
	return cfg
}

func parseProxyURL(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL")
	}
	return u, nil
}

// proxyFor resolves the proxy for one request URL under env.
// A nil URL means "direct".
func (env proxyEnv) proxyFor(reqURL *url.URL) (*url.URL, error) {
	if reqURL == nil {
		return nil, nil
	}
	host := reqURL.Hostname()
	port := reqURL.Port()
	if port == "" {
		switch strings.ToLower(reqURL.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if noProxyMatch(EffectiveNoProxy(env.noProxy), host, port) {
		return nil, nil
	}
	if env.override != nil {
		return env.override, nil
	}
	raw := ""
	switch strings.ToLower(reqURL.Scheme) {
	case "https":
		raw = env.httpsProxy
	case "http":
		if env.requestMethod == "" {
			raw = env.httpProxy
		}
	}
	if strings.TrimSpace(raw) == "" {
		raw = env.allProxy
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	return parseProxyURL(raw)
}

// noProxyMatch reports whether host[:port] is covered by any
// NO_PROXY entry: "*" (all), an exact IP, a CIDR range, a
// domain (matches the domain and its subdomains, leading dot
// optional), optionally pinned to one port ("host:port" /
// "[::1]:port" / "10.0.0.0/8:port" is not supported, as in Go).
func noProxyMatch(entries []string, host, port string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if e == "*" {
			return true
		}
		entryHost := e
		// Port pin: split host:port unless the entry is a bare
		// IPv6 address (many colons, no brackets) or CIDR.
		if h, p, err := net.SplitHostPort(e); err == nil {
			if port != "" && p != port {
				continue
			}
			if port == "" {
				// Request URL had no explicit port; a pinned
				// entry only matches its own port, which we
				// cannot confirm — do not bypass.
				continue
			}
			entryHost = strings.Trim(h, "[]")
		}
		if entryHost == host {
			return true
		}
		if _, cidr, err := net.ParseCIDR(entryHost); err == nil {
			if ip := net.ParseIP(host); ip != nil && cidr.Contains(ip) {
				return true
			}
			continue
		}
		// Domain suffix match (not for IP hosts).
		if net.ParseIP(host) == nil {
			domain := strings.TrimPrefix(entryHost, ".")
			if host == domain || strings.HasSuffix(host, "."+domain) {
				return true
			}
		}
	}
	return false
}

// ProxyFromEnvironment is the http.Transport.Proxy function:
// environment proxy with the merged NO_PROXY defaults. The
// environment snapshot is cached and refreshed when it
// changes (unlike the stdlib's read-once cache).
func ProxyFromEnvironment(req *http.Request) (*url.URL, error) {
	return currentProxyEnv().proxyFor(req.URL)
}

var proxyEnvCache struct {
	sync.Mutex
	env proxyEnv
	set bool
}

func currentProxyEnv() proxyEnv {
	env := readProxyEnv()
	env.override = currentProxyOverride()
	proxyEnvCache.Lock()
	defer proxyEnvCache.Unlock()
	if !proxyEnvCache.set || proxyEnvCache.env != env {
		proxyEnvCache.env = env
		proxyEnvCache.set = true
	}
	return proxyEnvCache.env
}

// sharedTransport is the process-wide outbound transport:
// DefaultTransport's dial/TLS settings with our proxy func
// and a larger idle pool (drive wave paging + poster fetches
// churned TLS handshakes at the default 2 idle/host).
var sharedTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = ProxyFromEnvironment
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.ForceAttemptHTTP2 = true
	return tr
}()

// Transport returns the shared outbound transport.
func Transport() *http.Transport { return sharedTransport }

// NewClient returns an http.Client on the shared transport
// (environment proxy + NO_PROXY defaults).
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: sharedTransport}
}

// NewClientWithJar is NewClient with a cookie jar (qB login).
func NewClientWithJar(timeout time.Duration, jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: timeout, Transport: sharedTransport, Jar: jar}
}

// ProxyForURL exposes the resolution for tests/diagnostics:
// the proxy URL that would be used for rawURL, nil = direct.
func ProxyForURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	return currentProxyEnv().proxyFor(u)
}
