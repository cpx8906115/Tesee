package httpx

// Shared static layer for both frontends: fingerprint
// stability, immutable vs revalidate caching, ETag/304 (exact,
// weak and list forms), precompressed gzip variants, and the
// file-server fallback for non-precompressed assets.

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func staticFixture() fstest.MapFS {
	return fstest.MapFS{
		"static/app.js":       {Data: []byte(strings.Repeat("console.log(1);\n", 200))},
		"static/app.css":      {Data: []byte(strings.Repeat("body{margin:0}\n", 200))},
		"static/icons/x.png":  {Data: []byte("\x89PNG\r\n\x1a\nfake")},
		"static/manifest.txt": {Data: []byte("not precompressed")},
	}
}

func TestStaticAssetsFingerprintStableAndContentSensitive(t *testing.T) {
	a := NewStaticAssets(staticFixture(),
		[]string{"static/app.js", "static/app.css"}, []string{"app.js", "app.css"})
	b := NewStaticAssets(staticFixture(),
		[]string{"static/app.js", "static/app.css"}, []string{"app.js", "app.css"})
	if len(a.Version) != 10 || a.Version != b.Version {
		t.Fatalf("version %q vs %q, want stable 10-hex", a.Version, b.Version)
	}
	changed := staticFixture()
	changed["static/app.js"] = &fstest.MapFile{Data: []byte("console.log(2);")}
	c := NewStaticAssets(changed,
		[]string{"static/app.js", "static/app.css"}, []string{"app.js"})
	if c.Version == a.Version {
		t.Fatal("content change must change the fingerprint")
	}
	if got, want := a.ETag("app.js"), `"`+a.Version+`-app.js"`; got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
}

func TestStaticHandlerCacheETagAndGzip(t *testing.T) {
	s := NewStaticAssets(staticFixture(),
		[]string{"static/app.js", "static/app.css"}, []string{"app.js", "app.css"})
	h := s.Handler()
	get := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Fingerprinted: immutable; unversioned: no-cache + ETag.
	rec := get("/static/app.js?v="+s.Version, nil)
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("fingerprinted cache-control = %q", cc)
	}
	rec = get("/static/app.js", nil)
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("unversioned cache-control = %q", cc)
	}
	etag := rec.Header().Get("ETag")
	if etag != s.ETag("app.js") || rec.Code != 200 {
		t.Fatalf("etag=%q code=%d", etag, rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Fatalf("content-type = %q", ct)
	}
	// 304 for exact, weak and list If-None-Match; 200 otherwise.
	for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
		if rec := get("/static/app.js", map[string]string{"If-None-Match": inm}); rec.Code != 304 || rec.Body.Len() != 0 {
			t.Fatalf("If-None-Match %q: code=%d body=%d", inm, rec.Code, rec.Body.Len())
		}
	}
	if rec := get("/static/app.js", map[string]string{"If-None-Match": `"stale"`}); rec.Code != 200 {
		t.Fatalf("stale etag code=%d, want 200", rec.Code)
	}

	// Precompressed gzip variant round-trips to the raw asset.
	rec = get("/static/app.css", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("no gzip variant: %v", rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	if string(raw) != string(staticFixture()["static/app.css"].Data) {
		t.Fatal("gzip variant does not round-trip")
	}
	if rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("vary = %q", rec.Header().Get("Vary"))
	}

	// Non-precompressed assets fall through to the file server,
	// still carrying cache policy + ETag; missing files 404.
	rec = get("/static/icons/x.png", nil)
	if rec.Code != 200 || rec.Header().Get("ETag") != s.ETag("icons/x.png") {
		t.Fatalf("icon: code=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	if rec := get("/static/nope.js", nil); rec.Code != 404 {
		t.Fatalf("missing asset code=%d, want 404", rec.Code)
	}
}

func TestServeETagged(t *testing.T) {
	body := []byte("<html>index</html>")
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeETagged(w, r, `"v1-index"`, "text/html; charset=utf-8", "no-cache", body)
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != string(body) ||
		rec.Header().Get("ETag") != `"v1-index"` {
		t.Fatalf("serve: code=%d etag=%q body=%q", rec.Code,
			rec.Header().Get("ETag"), rec.Body.String())
	}
	req.Header.Set("If-None-Match", `"v1-index"`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 304 || rec.Body.Len() != 0 {
		t.Fatalf("revalidate: code=%d body=%d", rec.Code, rec.Body.Len())
	}
}

// B组: precompressed shell serving — gzip variant, identity
// fallbacks (no Accept-Encoding, gzip;q=0, Range), ETag/304,
// HEAD headers-only, and a gzip variant that is not smaller
// than identity never being sent.
func TestServeETaggedGzip(t *testing.T) {
	raw := []byte(strings.Repeat("<html>shell</html>\n", 200))
	gz := gzipBytes(t, raw)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeETaggedGzip(w, r, `"8320-abc-dark"`,
			"text/html; charset=utf-8", "no-cache", raw, gz)
	})
	get := func(method string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := get("GET", map[string]string{"Accept-Encoding": "gzip, deflate"})
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" ||
		rec.Header().Get("ETag") != `"8320-abc-dark"` ||
		rec.Header().Get("Cache-Control") != "no-cache" ||
		rec.Header().Get("Vary") != "Accept-Encoding" ||
		rec.Body.Len() != len(gz) {
		t.Fatalf("gzip shell: code=%d headers=%v body=%d want %d",
			rec.Code, rec.Header(), rec.Body.Len(), len(gz))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(zr)
	if string(out) != string(raw) {
		t.Fatal("gzip shell does not round-trip")
	}

	// Identity fallbacks: no AE, explicit refusal, Range.
	for name, hdrs := range map[string]map[string]string{
		"no-ae":   {},
		"q0":      {"Accept-Encoding": "gzip;q=0"},
		"range":   {"Accept-Encoding": "gzip", "Range": "bytes=0-99"},
		"deflate": {"Accept-Encoding": "deflate"},
	} {
		rec := get("GET", hdrs)
		if rec.Header().Get("Content-Encoding") != "" ||
			rec.Body.String() != string(raw) {
			t.Fatalf("%s: must serve identity, enc=%q body=%d",
				name, rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
	}

	// Revalidation: 304 with validators, no body, no encoding.
	rec = get("GET", map[string]string{
		"Accept-Encoding": "gzip", "If-None-Match": `"8320-abc-dark"`})
	if rec.Code != 304 || rec.Body.Len() != 0 ||
		rec.Header().Get("ETag") != `"8320-abc-dark"` ||
		rec.Header().Get("Cache-Control") != "no-cache" ||
		rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("304: code=%d headers=%v body=%d",
			rec.Code, rec.Header(), rec.Body.Len())
	}
	if rec := get("GET", map[string]string{
		"If-None-Match": `"stale"`}); rec.Code != 200 {
		t.Fatalf("stale etag code=%d, want 200", rec.Code)
	}

	// HEAD: same headers as GET (gzip length), no body.
	rec = get("HEAD", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Code != 200 || rec.Body.Len() != 0 ||
		rec.Header().Get("Content-Encoding") != "gzip" ||
		rec.Header().Get("Content-Length") != strconv.Itoa(len(gz)) {
		t.Fatalf("HEAD: code=%d headers=%v body=%d",
			rec.Code, rec.Header(), rec.Body.Len())
	}

	// A gzip variant no smaller than identity is never sent.
	tiny := []byte("hi")
	h2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeETaggedGzip(w, r, `"x"`, "text/html", "no-cache",
			tiny, gzipBytes(t, tiny))
	})
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req)
	if rec2.Header().Get("Content-Encoding") != "" ||
		rec2.Body.String() != "hi" {
		t.Fatalf("tiny body must stay identity: %v %q",
			rec2.Header(), rec2.Body)
	}
}

func TestAcceptsGzip(t *testing.T) {
	for ae, want := range map[string]bool{
		"gzip":                true,
		"gzip, deflate, br":   true,
		"deflate, gzip;q=0.5": true,
		"*":                   true,
		"br, *;q=0.5":         true,
		"":                    false,
		"deflate":             false,
		"gzip;q=0":            false,
		"gzip;q=0, *;q=1":     false,
		"*;q=0":               false,
		"xgzip":               false,
		"GZIP":                true,
	} {
		req := httptest.NewRequest("GET", "/", nil)
		if ae != "" {
			req.Header.Set("Accept-Encoding", ae)
		}
		if got := AcceptsGzip(req); got != want {
			t.Errorf("Accept-Encoding %q: got %v want %v", ae, got, want)
		}
	}
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
