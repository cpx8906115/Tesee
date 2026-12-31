package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func req(host, path, accept string) *http.Request {
	r := httptest.NewRequest("GET", "http://"+host+path, nil)
	r.Host = host
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	return r
}

// B2: direct canonical port swaps the port; reverse-proxy
// host falls back to the public_url origin's hostname.
func TestEndOrigin(t *testing.T) {
	if got := EndOrigin(req("nas.example:8360", "/", ""), "http://nas.example:8220", 8320); got != "http://nas.example:8320" {
		t.Fatalf("direct: %s", got)
	}
	r := req("music.example", "/", "")
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := EndOrigin(r, "http://nas.example:8220", 8320); got != "http://nas.example:8320" {
		t.Fatalf("proxy media: %s", got)
	}
	if got := EndOrigin(r, "http://nas.example:8220", 8220); got != "http://nas.example:8220" {
		t.Fatalf("proxy admin: %s", got)
	}
	if got := EndOrigin(r, "", 8420); got != "https://music.example:8420" {
		t.Fatalf("proxy no admin: %s", got)
	}
}

func TestParseAdminOrigin(t *testing.T) {
	if got := ParseAdminOrigin(" http://nas.example:8220/path "); got != "http://nas.example:8220" {
		t.Fatalf("origin: %q", got)
	}
	for _, bad := range []string{"", "nas.example:8220", "ftp://x", "http://"} {
		if got := ParseAdminOrigin(bad); got != "" {
			t.Fatalf("bad %q -> %q", bad, got)
		}
	}
}

// B4: unified 404 — HTML for browsers with end switcher,
// JSON for API paths.
func TestNotFoundUnified(t *testing.T) {
	h := NotFound("媒体 8320", 8320, nil)
	rec := httptest.NewRecorder()
	h(rec, req("nas.example:8320", "/nope", "text/html"))
	if rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), "页面不存在") ||
		!strings.Contains(rec.Body.String(), "http://nas.example:8220/") ||
		!strings.Contains(rec.Body.String(), "http://nas.example:8360/") {
		t.Fatalf("html 404: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h(rec, req("nas.example:8320", "/api/nope", "application/json"))
	if rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), `"error":"页面不存在"`) {
		t.Fatalf("json 404: %d %s", rec.Code, rec.Body.String())
	}
}

// B4: 8240 landing explains itself and jumps to 8320.
func TestEmbyLanding(t *testing.T) {
	rec := httptest.NewRecorder()
	EmbyLanding(nil)(rec, req("nas.example:8240", "/", "text/html"))
	body := rec.Body.String()
	if rec.Code != http.StatusOK ||
		!strings.Contains(body, "播放器接口") ||
		!strings.Contains(body, `href="http://nas.example:8320/"`) {
		t.Fatalf("landing: %d %s", rec.Code, body)
	}
}
