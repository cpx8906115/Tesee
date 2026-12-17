package httpx

// Shared static layer for both frontends: fingerprint
// stability, immutable vs revalidate caching, ETag/304 (exact,
// weak and list forms), precompressed gzip variants, and the
// file-server fallback for non-precompressed assets.

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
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
