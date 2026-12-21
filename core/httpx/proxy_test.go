package httpx

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func setProxyEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY",
		"https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
		"REQUEST_METHOD"} {
		t.Setenv(k, kv[k])
	}
}

// Internal addresses must never go through the proxy even when
// the operator set HTTP_PROXY without any NO_PROXY (the qB on
// the Docker gateway case).
func TestProxyInternalBypassByDefault(t *testing.T) {
	setProxyEnv(t, map[string]string{
		"HTTP_PROXY":  "http://proxy.example:7890",
		"HTTPS_PROXY": "http://proxy.example:7890",
	})
	for _, raw := range []string{
		"http://localhost:9090/api/v2/torrents/info",
		"http://127.0.0.1:8220/healthz",
		"http://[::1]:8220/healthz",
		"http://172.17.0.1:9090/api/v2/torrents/info",
		"https://172.17.0.1:9090/",
	} {
		u, err := ProxyForURL(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if u != nil {
			t.Errorf("%s went via proxy %s, want direct", raw, u)
		}
	}
	// External traffic does use the proxy.
	u, err := ProxyForURL("https://api.themoviedb.org/3/movie/1")
	if err != nil || u == nil || u.Host != "proxy.example:7890" {
		t.Fatalf("external: u=%v err=%v", u, err)
	}
	// The shared transport/client carry the proxy func.
	if Transport().Proxy == nil {
		t.Fatal("shared transport has no proxy func")
	}
	req, _ := http.NewRequest("GET", "http://172.17.0.1:9090/", nil)
	if u, err := Transport().Proxy(req); err != nil || u != nil {
		t.Fatalf("transport proxy for gateway: u=%v err=%v", u, err)
	}
	if NewClient(time.Second).Transport != Transport() {
		t.Fatal("NewClient must use the shared transport")
	}
}

// A user NO_PROXY is respected (its entries kept) and merged
// with the internal defaults, not replaced by them.
func TestProxyUserNoProxyRespectedAndMerged(t *testing.T) {
	setProxyEnv(t, map[string]string{
		"HTTP_PROXY": "http://proxy.example:7890",
		"NO_PROXY":   "192.168.1.10,.lan.example,10.0.0.0/8",
	})
	for _, raw := range []string{
		"http://192.168.1.10:3000/",    // user exact IP
		"http://nas.lan.example:5666/", // user domain suffix
		"http://10.20.30.40:8080/",     // user CIDR
		"http://172.17.0.1:9090/",      // default still added
		"http://localhost:8220/",       // default still added
	} {
		if u, err := ProxyForURL(raw); err != nil || u != nil {
			t.Errorf("%s: u=%v err=%v, want direct", raw, u, err)
		}
	}
	if u, _ := ProxyForURL("http://example.com/"); u == nil {
		t.Error("example.com should use the proxy")
	}
	eff := EffectiveNoProxy("192.168.1.10,.lan.example")
	for _, want := range []string{"192.168.1.10", ".lan.example",
		"localhost", "127.0.0.1", "::1", "172.17.0.1"} {
		found := false
		for _, e := range eff {
			if e == want {
				found = true
			}
		}
		if !found {
			t.Errorf("EffectiveNoProxy missing %q in %v", want, eff)
		}
	}
}

func TestProxySchemeSelectionAndAllProxy(t *testing.T) {
	setProxyEnv(t, map[string]string{
		"HTTP_PROXY":  "http://http-proxy.example:8080",
		"HTTPS_PROXY": "http://https-proxy.example:8443",
	})
	if u, _ := ProxyForURL("http://example.com/"); u == nil ||
		u.Host != "http-proxy.example:8080" {
		t.Fatalf("http proxy = %v", u)
	}
	if u, _ := ProxyForURL("https://example.com/"); u == nil ||
		u.Host != "https-proxy.example:8443" {
		t.Fatalf("https proxy = %v", u)
	}
	setProxyEnv(t, map[string]string{
		"ALL_PROXY": "socks5://all-proxy.example:1080",
	})
	if u, _ := ProxyForURL("https://example.com/"); u == nil ||
		u.Scheme != "socks5" {
		t.Fatalf("all proxy = %v", u)
	}
	// No proxy configured: everything direct.
	setProxyEnv(t, map[string]string{})
	if u, err := ProxyForURL("https://example.com/"); err != nil || u != nil {
		t.Fatalf("no proxy: u=%v err=%v", u, err)
	}
	if CurrentProxyConfig().Configured() {
		t.Fatal("empty env must report not configured")
	}
}

// Proxy credentials must never surface in the display config.
func TestProxyConfigMasksCredentials(t *testing.T) {
	setProxyEnv(t, map[string]string{
		"HTTP_PROXY": "http://user:s3cret@proxy.example:7890",
		"NO_PROXY":   "example.org",
	})
	cfg := CurrentProxyConfig()
	if cfg.HTTPProxy != "http://proxy.example:7890" {
		t.Fatalf("masked proxy = %q", cfg.HTTPProxy)
	}
	if strings.Contains(cfg.HTTPProxy, "s3cret") {
		t.Fatal("credential leaked into proxy config")
	}
	setProxyEnv(t, map[string]string{"HTTP_PROXY": "://bad url"})
	cfg = CurrentProxyConfig()
	if len(cfg.Invalid) != 1 || cfg.Invalid[0] != "HTTP_PROXY" {
		t.Fatalf("invalid = %v", cfg.Invalid)
	}
}

// Web-settings override (http_proxy_url) beats the environment
// for both schemes; NO_PROXY defaults still bypass it; clearing
// falls back to the environment.
func TestProxyOverridePrecedence(t *testing.T) {
	setProxyEnv(t, map[string]string{
		"HTTP_PROXY":  "http://env-proxy.example:8080",
		"HTTPS_PROXY": "http://env-proxy.example:8443",
		"NO_PROXY":    "nas.local",
	})
	t.Cleanup(func() { _ = SetProxyOverride("") })
	if err := SetProxyOverride("http://user:s3cret@web-proxy.example:7890"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"http://example.com/", "https://example.com/"} {
		u, err := ProxyForURL(raw)
		if err != nil || u == nil || u.Host != "web-proxy.example:7890" {
			t.Fatalf("%s via %v err=%v, want web override", raw, u, err)
		}
	}
	// NO_PROXY (user + defaults) still bypasses the override.
	for _, raw := range []string{
		"http://localhost:9090/", "http://127.0.0.1:8220/healthz",
		"http://172.17.0.1:9090/", "http://nas.local:8095/",
	} {
		if u, err := ProxyForURL(raw); err != nil || u != nil {
			t.Fatalf("%s via %v err=%v, want direct", raw, u, err)
		}
	}
	// Display config shows the override without credentials.
	cfg := CurrentProxyConfig()
	if cfg.Override != "http://web-proxy.example:7890" || !cfg.Configured() {
		t.Fatalf("override display = %q configured=%v", cfg.Override, cfg.Configured())
	}
	if strings.Contains(cfg.Override, "s3cret") {
		t.Fatal("credential leaked into override display")
	}
	// Clearing falls back to the environment.
	if err := SetProxyOverride(""); err != nil {
		t.Fatal(err)
	}
	if u, _ := ProxyForURL("https://example.com/"); u == nil ||
		u.Host != "env-proxy.example:8443" {
		t.Fatalf("after clear https proxy = %v, want env", u)
	}
	if ProxyOverrideDisplay() != "" {
		t.Fatal("override display must be empty after clear")
	}
}

// A bad override value falls back to the environment (and drops
// any previous override) instead of breaking outbound traffic.
func TestProxyOverrideInvalidFallsBack(t *testing.T) {
	setProxyEnv(t, map[string]string{
		"HTTP_PROXY": "http://env-proxy.example:8080",
	})
	t.Cleanup(func() { _ = SetProxyOverride("") })
	if err := SetProxyOverride("http://web-proxy.example:7890"); err != nil {
		t.Fatal(err)
	}
	if err := SetProxyOverride("://bad url"); err == nil {
		t.Fatal("bad override must return an error")
	}
	if u, err := ProxyForURL("http://example.com/"); err != nil ||
		u == nil || u.Host != "env-proxy.example:8080" {
		t.Fatalf("bad override: u=%v err=%v, want env fallback", u, err)
	}
	if ProxyOverrideDisplay() != "" {
		t.Fatal("bad override must not stay installed")
	}
	// Schemeless host:port is accepted like the env form.
	if err := SetProxyOverride("web-proxy.example:7890"); err != nil {
		t.Fatal(err)
	}
	if u, _ := ProxyForURL("http://example.com/"); u == nil ||
		u.Host != "web-proxy.example:7890" {
		t.Fatalf("schemeless override = %v", u)
	}
}
