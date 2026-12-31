package mediaweb

// B组: :8320/:8360 shell + static gzip/ETag/304 and theme
// revalidation. Deps{} has no Settings, so themeSettings
// yields the dark/deepblack/amber defaults throughout.

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cpx8906115/Tesee/core/httpx"
)

func shellReq(h http.HandlerFunc, method string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func gunzip(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Both real shells: precompressed variant is materially
// smaller, carries the injected theme, revalidates to a
// bodyless 304, and Range / non-gzip clients get identity.
func TestThemedShellServe(t *testing.T) {
	for _, tc := range []struct{ name, file string }{
		{"8320", "static/index.html"},
		{"8360", "static/music.html"},
	} {
		body, err := staticFS.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		shell := newThemedShell(tc.name, "", body)
		serve := func(w http.ResponseWriter, r *http.Request) {
			shell.serve(w, r, Deps{})
		}

		rec := shellReq(serve, "GET", map[string]string{"Accept-Encoding": "gzip"})
		etag := rec.Header().Get("ETag")
		if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" ||
			rec.Header().Get("Cache-Control") != "no-cache" ||
			!strings.HasPrefix(etag, `"`+tc.name+"-") ||
			!strings.Contains(etag, `-dark-deepblack-amber-`) {
			t.Fatalf("%s shell: code=%d headers=%v", tc.name, rec.Code, rec.Header())
		}
		if rec.Body.Len() >= len(body)/2 {
			t.Fatalf("%s shell gzip %d not < half of raw %d",
				tc.name, rec.Body.Len(), len(body))
		}
		gzLen := rec.Body.Len()
		html := gunzip(t, rec)
		if !strings.Contains(html,
			`window.__teseaTheme={mode:"dark",darkStyle:"deepblack",colorStyle:"amber"};window.__teseaAdminURL="";`) ||
			strings.Contains(html, themePlaceholder) {
			t.Fatalf("%s shell theme injection broken", tc.name)
		}
		t.Logf("%s shell raw=%d gzip=%d etag=%s",
			tc.name, len(body), gzLen, etag)

		// Revalidation: 304, no body; stale validator: 200.
		rec = shellReq(serve, "GET", map[string]string{
			"Accept-Encoding": "gzip", "If-None-Match": etag})
		if rec.Code != 304 || rec.Body.Len() != 0 ||
			rec.Header().Get("ETag") != etag {
			t.Fatalf("%s revalidate: code=%d body=%d", tc.name, rec.Code, rec.Body.Len())
		}
		if rec := shellReq(serve, "GET", map[string]string{
			"If-None-Match": `"stale"`}); rec.Code != 200 {
			t.Fatalf("%s stale etag code=%d, want 200", tc.name, rec.Code)
		}

		// Identity for non-gzip and Range clients (full body,
		// never gzip bytes under a Range request).
		for name, hdrs := range map[string]map[string]string{
			"identity": {},
			"range":    {"Accept-Encoding": "gzip", "Range": "bytes=0-99"},
			"q0":       {"Accept-Encoding": "gzip;q=0"},
		} {
			rec := shellReq(serve, "GET", hdrs)
			if rec.Header().Get("Content-Encoding") != "" ||
				!strings.Contains(rec.Body.String(), "__teseaTheme") {
				t.Fatalf("%s %s: enc=%q body=%d", tc.name, name,
					rec.Header().Get("Content-Encoding"), rec.Body.Len())
			}
		}

		// HEAD: gzip headers, no body.
		rec = shellReq(serve, "HEAD", map[string]string{"Accept-Encoding": "gzip"})
		if rec.Code != 200 || rec.Body.Len() != 0 ||
			rec.Header().Get("Content-Encoding") != "gzip" ||
			rec.Header().Get("Content-Length") == "" {
			t.Fatalf("%s HEAD: code=%d headers=%v body=%d",
				tc.name, rec.Code, rec.Header(), rec.Body.Len())
		}
	}
}

// Variants are built once per theme combination and reused;
// a different theme is a different variant with a different
// ETag (a theme change can never 304 against the old shell).
func TestThemedShellVariantCache(t *testing.T) {
	body, _ := staticFS.ReadFile("static/music.html")
	shell := newThemedShell("8360", "", body)
	a := shell.variant("dark", "deepblack", "amber", "")
	b := shell.variant("dark", "deepblack", "amber", "")
	if a != b {
		t.Fatal("same theme must reuse the cached variant")
	}
	light := shell.variant("light", "deepblack", "amber", "")
	if light == a || light.etag == a.etag ||
		!strings.Contains(string(light.raw), `mode:"light"`) {
		t.Fatal("theme change must produce a distinct variant/ETag")
	}
	if len(shell.variants) != 2 {
		t.Fatalf("variants = %d, want 2", len(shell.variants))
	}
	// Fingerprint is content-derived: same body, same ETag;
	// changed body, changed ETag.
	if newThemedShell("8360", "", body).variant("dark", "deepblack", "amber", "").etag != a.etag {
		t.Fatal("same shell body must keep its ETag across restarts")
	}
	changed := newThemedShell("8360", "", append(body, ' '))
	if changed.variant("dark", "deepblack", "amber", "").etag == a.etag {
		t.Fatal("changed shell body must change its ETag")
	}

	// Concurrent first hits build one variant, race-free.
	fresh := newThemedShell("8360", "", body)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := shellReq(func(w http.ResponseWriter, r *http.Request) {
				fresh.serve(w, r, Deps{})
			}, "GET", map[string]string{"Accept-Encoding": "gzip"})
			if rec.Code != 200 {
				t.Errorf("concurrent shell code=%d", rec.Code)
			}
		}()
	}
	wg.Wait()
	if len(fresh.variants) != 1 {
		t.Fatalf("concurrent variants = %d, want 1", len(fresh.variants))
	}
}

// GET /api/theme: private+no-cache with an ETag over the
// theme values; revalidation is a bodyless 304.
func TestServeThemeETag(t *testing.T) {
	d := Deps{}
	rec := shellReq(d.serveTheme, "GET", nil)
	etag := rec.Header().Get("ETag")
	if rec.Code != 200 || etag != `"theme-dark-deepblack-amber"` ||
		rec.Header().Get("Cache-Control") != "private, no-cache" ||
		!strings.Contains(rec.Body.String(), `"mode":"dark"`) {
		t.Fatalf("theme: code=%d headers=%v body=%s",
			rec.Code, rec.Header(), rec.Body)
	}
	rec = shellReq(d.serveTheme, "GET", map[string]string{"If-None-Match": etag})
	if rec.Code != 304 || rec.Body.Len() != 0 ||
		rec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("theme revalidate: code=%d body=%d headers=%v",
			rec.Code, rec.Body.Len(), rec.Header())
	}
	if rec := shellReq(d.serveTheme, "GET", map[string]string{
		"If-None-Match": `"theme-light-deepblack-amber"`}); rec.Code != 200 {
		t.Fatalf("theme stale etag code=%d, want 200", rec.Code)
	}
}

// The :8320 static layer precompresses both shells too, so
// direct /static/*.html hits gzip + ETag/304 like app.js/css,
// and fingerprinted requests stay immutable.
func TestWebStaticShellsPrecompressed(t *testing.T) {
	assets := httpx.NewStaticAssets(staticFS,
		webStaticFingerprint, webStaticPrecompress)
	h := assets.Handler()
	for _, name := range []string{"index.html", "music.html", "app.js", "app.css"} {
		req := httptest.NewRequest("GET", "/static/"+name, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		raw, _ := staticFS.ReadFile("static/" + name)
		if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" ||
			rec.Header().Get("ETag") != assets.ETag(name) ||
			rec.Header().Get("Cache-Control") != "no-cache" ||
			rec.Body.Len() >= len(raw) {
			t.Fatalf("/static/%s: code=%d headers=%v body=%d raw=%d",
				name, rec.Code, rec.Header(), rec.Body.Len(), len(raw))
		}
		gzLen := rec.Body.Len()
		if got := gunzip(t, rec); got != string(raw) {
			t.Fatalf("/static/%s gzip does not round-trip", name)
		}
		t.Logf("/static/%s raw=%d gzip=%d", name, len(raw), gzLen)

		req = httptest.NewRequest("GET", "/static/"+name, nil)
		req.Header.Set("If-None-Match", assets.ETag(name))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 304 || rec.Body.Len() != 0 {
			t.Fatalf("/static/%s revalidate: code=%d body=%d",
				name, rec.Code, rec.Body.Len())
		}

		req = httptest.NewRequest("GET", "/static/"+name+"?v="+assets.Version, nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("/static/%s fingerprinted cache-control = %q", name, cc)
		}
	}
}

// Through the real listener stack (httpx.Chain: gzip
// middleware included) the precompressed shell is not
// double-gzipped, revalidation stays a bodyless 304, and a
// gzip;q=0 refusal is honored end to end.
func TestThemedShellThroughChain(t *testing.T) {
	body, _ := staticFS.ReadFile("static/music.html")
	shell := newThemedShell("8360", "", body)
	h := httpx.Chain(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shell.serve(w, r, Deps{})
	}))
	do := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do(map[string]string{"Accept-Encoding": "gzip"})
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("chain shell enc=%q", rec.Header().Get("Content-Encoding"))
	}
	if html := gunzip(t, rec); !strings.Contains(html, "__teseaTheme") ||
		strings.Contains(html, themePlaceholder) {
		t.Fatal("chain shell is not a single gzip layer over the themed shell")
	}
	etag := rec.Header().Get("ETag")
	if rec := do(map[string]string{
		"Accept-Encoding": "gzip", "If-None-Match": etag}); rec.Code != 304 ||
		rec.Body.Len() != 0 {
		t.Fatalf("chain revalidate: code=%d body=%d", rec.Code, rec.Body.Len())
	}
	if rec := do(map[string]string{"Accept-Encoding": "gzip;q=0"}); rec.Header().
		Get("Content-Encoding") != "" ||
		!strings.Contains(rec.Body.String(), "__teseaTheme") {
		t.Fatalf("chain q=0 must stay identity: enc=%q",
			rec.Header().Get("Content-Encoding"))
	}
	if rec := do(map[string]string{
		"Accept-Encoding": "gzip", "Range": "bytes=0-99"}); rec.Header().
		Get("Content-Encoding") != "" {
		t.Fatalf("chain Range must stay identity: enc=%q",
			rec.Header().Get("Content-Encoding"))
	}
}
