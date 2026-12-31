package httpx

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func parseCSP(t *testing.T, v string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, part := range strings.Split(v, ";") {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) == 0 {
			continue
		}
		out[fields[0]] = fields[1:]
	}
	return out
}

// C: the policy must keep the shipped UIs/playback working
// (inline boot scripts + innerHTML handlers, TMDB-redirect
// posters, cloud-302 media) while closing everything else.
func TestContentSecurityPolicyShape(t *testing.T) {
	d := parseCSP(t, ContentSecurityPolicy)
	want := map[string][]string{
		"default-src":     {"'self'"},
		"script-src":      {"'self'", "'unsafe-inline'"},
		"style-src":       {"'self'", "'unsafe-inline'"},
		"img-src":         {"'self'", "data:", "https:"},
		"media-src":       {"'self'", "http:", "https:"},
		"connect-src":     {"'self'"},
		"font-src":        {"'self'", "data:"},
		"worker-src":      {"'self'"},
		"manifest-src":    {"'self'"},
		"frame-src":       {"'none'"},
		"object-src":      {"'none'"},
		"base-uri":        {"'self'"},
		"form-action":     {"'self'"},
		"frame-ancestors": {"'self'"},
	}
	for name, vals := range want {
		got := strings.Join(d[name], " ")
		if got != strings.Join(vals, " ") {
			t.Errorf("%s = %q, want %q", name, got, strings.Join(vals, " "))
		}
	}
	if len(d) != len(want) {
		t.Errorf("directives = %v, want exactly %d", d, len(want))
	}
	// No eval, no wildcard, no LAN-breaking upgrades.
	for _, banned := range []string{"'unsafe-eval'", "*", "upgrade-insecure-requests", "ws:", "wss:"} {
		if strings.Contains(ContentSecurityPolicy, banned) {
			t.Errorf("policy must not contain %q: %s", banned, ContentSecurityPolicy)
		}
	}
}

// CSP rides error/panic responses too (SecurityHeaders runs
// before the handler; Recover is outside it), and applies
// to probe paths like /healthz.
func TestCSPOnPanicAnd404(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Chain(log, http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/boom/12345", nil))
	if rec.Code != 500 {
		t.Fatalf("panic status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") != ContentSecurityPolicy {
		t.Fatal("CSP missing on panic 500")
	}
	h = Chain(log, http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Header().Get("Content-Security-Policy") != ContentSecurityPolicy {
		t.Fatal("CSP missing on /healthz")
	}
}
