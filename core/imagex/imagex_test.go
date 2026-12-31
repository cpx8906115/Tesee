package imagex

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeJPEG creates a blocky-noise w×h JPEG (keeps the original
// large, like the 778KB production poster, without per-pixel
// entropy making every test decode crawl) and returns its bytes.
func writeJPEG(t *testing.T, path string, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(42))
	for by := 0; by < h; by += 8 {
		for bx := 0; bx < w; bx += 8 {
			c := color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)),
				uint8(rng.Intn(256)), 255}
			for y := by; y < min(by+8, h); y++ {
				for x := bx; x < min(bx+8, w); x++ {
					img.SetRGBA(x, y, c)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// testImageCache points the thumbnail cache at a temp dir.
// (TESEA_ prefix.)
func testImageCache(t *testing.T) {
	t.Helper()
	t.Setenv("TESEA_IMAGE_CACHE_DIR", t.TempDir())
}

func serve(t *testing.T, storedPath, query string,
	headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/poster"+query, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	ServeFile(rec, req, storedPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return rec
}

func decodeDims(t *testing.T, body []byte) (int, int, string) {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return cfg.Width, cfg.Height, format
}

func TestServeImageThumbnailVariants(t *testing.T) {
	testImageCache(t)
	poster := filepath.Join(t.TempDir(), "poster.jpg")
	orig := writeJPEG(t, poster, 1000, 1500)

	// No size: original bytes, 1d cache, ETag present.
	rec := serve(t, poster, "", nil)
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), orig) {
		t.Fatalf("original: code=%d bytes=%d want %d", rec.Code, rec.Body.Len(), len(orig))
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=86400") {
		t.Fatalf("original cache-control = %q", cc)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("original missing ETag")
	}
	rec = serve(t, poster, "", map[string]string{"If-None-Match": etag})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("revalidate = %d, want 304", rec.Code)
	}

	// w=342: JPEG thumbnail, aspect kept, much smaller, 7d cache.
	rec = serve(t, poster, "?w=342", nil)
	w, h, format := decodeDims(t, rec.Body.Bytes())
	if rec.Code != 200 || format != "jpeg" || w != 342 || h != 513 {
		t.Fatalf("thumb: code=%d format=%s %dx%d", rec.Code, format, w, h)
	}
	if rec.Body.Len() >= len(orig)/2 {
		t.Fatalf("thumb %d bytes not much smaller than original %d",
			rec.Body.Len(), len(orig))
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=604800") {
		t.Fatalf("thumb cache-control = %q", cc)
	}
	thumbETag := rec.Header().Get("ETag")
	// Cache hit: same ETag, and If-None-Match revalidates.
	rec2 := serve(t, poster, "?w=342", nil)
	if rec2.Header().Get("ETag") != thumbETag ||
		!bytes.Equal(rec2.Body.Bytes(), rec.Body.Bytes()) {
		t.Fatal("thumbnail cache hit mismatch")
	}
	rec = serve(t, poster, "?w=342", map[string]string{"If-None-Match": thumbETag})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("thumb revalidate = %d, want 304", rec.Code)
	}

	// w snaps up to a tier; Emby maxWidth spelling works.
	rec = serve(t, poster, "?w=300", nil)
	if w, _, _ := decodeDims(t, rec.Body.Bytes()); w != 342 {
		t.Fatalf("w=300 snapped to %d, want 342", w)
	}
	rec = serve(t, poster, "?maxWidth=185", nil)
	if w, h, _ := decodeDims(t, rec.Body.Bytes()); w != 185 || h != 278 {
		t.Fatalf("maxWidth=185 -> %dx%d, want 185x278", w, h)
	}
	// Box fit: exact inside w+h.
	rec = serve(t, poster, "?w=400&h=400", nil)
	if w, h, _ := decodeDims(t, rec.Body.Bytes()); w != 267 || h != 400 {
		t.Fatalf("box 400x400 -> %dx%d, want 267x400", w, h)
	}
	// Never upscale: request above original serves original bytes.
	rec = serve(t, poster, "?w=2000", nil)
	if !bytes.Equal(rec.Body.Bytes(), orig) {
		t.Fatal("upscale request should serve original")
	}
	// format=png; format=webp falls back to JPEG (no stdlib encoder).
	rec = serve(t, poster, "?w=185&format=png", nil)
	if _, _, format := decodeDims(t, rec.Body.Bytes()); format != "png" {
		t.Fatalf("format=png -> %s", format)
	}
	rec = serve(t, poster, "?w=185&format=webp", nil)
	if _, _, format := decodeDims(t, rec.Body.Bytes()); format != "jpeg" {
		t.Fatalf("format=webp -> %s, want jpeg fallback", format)
	}
}

func TestServeImageTMDBProxiedAndCached(t *testing.T) {
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "1") // httptest origin is 127.0.0.1 (D4 guard)
	testImageCache(t)
	poster := filepath.Join(t.TempDir(), "abc.jpg")
	orig := writeJPEG(t, poster, 342, 513)
	var hits int
	var gotPaths []string
	upstream := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			hits++
			gotPaths = append(gotPaths, r.URL.Path)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(orig)
		}))
	oldBase := tmdbImageBase
	tmdbImageBase = upstream.URL + "/t/p/"
	defer func() { tmdbImageBase = oldBase }()

	cases := []struct{ query, wantPath string }{
		{"", "/t/p/w500/abc.jpg"},
		{"?w=342", "/t/p/w342/abc.jpg"},
		{"?w=300", "/t/p/w342/abc.jpg"}, // same tier: cache hit
		{"?maxWidth=92", "/t/p/w92/abc.jpg"},
		{"?w=780", "/t/p/w780/abc.jpg"},
		{"?w=1280", "/t/p/w1280/abc.jpg"},
		{"?w=1920", "/t/p/original/abc.jpg"},
	}
	for _, c := range cases {
		rec := serve(t, "/abc.jpg", c.query, nil)
		if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), orig) {
			t.Errorf("query %s: code=%d bytes=%d want 200/%d",
				c.query, rec.Code, rec.Body.Len(), len(orig))
		}
		if rec.Header().Get("Location") != "" {
			t.Errorf("query %s: unexpected redirect %q",
				c.query, rec.Header().Get("Location"))
		}
	}
	// 7 requests, 6 distinct tiers: the w300 repeat hit cache.
	if hits != 6 {
		t.Fatalf("upstream hits = %d, want 6 (paths %v)", hits, gotPaths)
	}
	for i, want := range []string{"/t/p/w500/abc.jpg",
		"/t/p/w342/abc.jpg", "/t/p/w92/abc.jpg",
		"/t/p/w780/abc.jpg", "/t/p/w1280/abc.jpg",
		"/t/p/original/abc.jpg"} {
		if gotPaths[i] != want {
			t.Errorf("upstream path %d = %q, want %q", i, gotPaths[i], want)
		}
	}

	// Upstream failure falls back to the TMDB redirect.
	tmdbImageBase = upstream.URL + "/gone/"
	upstream.Close()
	rec := serve(t, "/xyz.jpg", "?w=342", nil)
	if rec.Code != http.StatusFound ||
		!strings.HasSuffix(rec.Header().Get("Location"), "/gone/w342/xyz.jpg") {
		t.Fatalf("fallback: code=%d location=%q",
			rec.Code, rec.Header().Get("Location"))
	}

	// External URLs redirect unchanged (never proxied/resized).
	rec = serve(t, "https://cdn.example.com/p.jpg", "?w=342", nil)
	if rec.Header().Get("Location") != "https://cdn.example.com/p.jpg" {
		t.Fatalf("external redirect = %q", rec.Header().Get("Location"))
	}
	// A local absolute path is not mistaken for a TMDB path.
	if isTMDBPath("/data/media-images/a.jpg") || isTMDBPath("/../x.jpg") ||
		isTMDBPath("/x.txt") || !isTMDBPath("/abc-1_2.jpg") {
		t.Fatal("isTMDBPath classification wrong")
	}
}

func TestServeImageTraversalAndSniffGuards(t *testing.T) {
	testImageCache(t)
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.jpg")
	writeJPEG(t, secret, 10, 10)

	// Relative traversal refused even though the file exists.
	if rec := serve(t, "../secret.jpg", "", nil); rec.Code != 404 {
		t.Fatalf("traversal = %d, want 404", rec.Code)
	}
	if rec := serve(t, "media-images/../../secret.jpg", "?w=92", nil); rec.Code != 404 {
		t.Fatalf("nested traversal = %d, want 404", rec.Code)
	}
	// Symlink named .jpg pointing at a text file: sniff refuses.
	text := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(text, []byte("not an image at all"), 0o644)
	link := filepath.Join(dir, "poster.jpg")
	if err := os.Symlink(text, link); err == nil {
		if rec := serve(t, link, "", nil); rec.Code != 404 {
			t.Fatalf("symlink-to-text = %d, want 404", rec.Code)
		}
	}
	// Non-image extension refused outright.
	if rec := serve(t, text, "", nil); rec.Code != 404 {
		t.Fatalf("txt = %d, want 404", rec.Code)
	}
	// Missing file 404s.
	if rec := serve(t, filepath.Join(dir, "nope.jpg"), "?w=342", nil); rec.Code != 404 {
		t.Fatalf("missing = %d, want 404", rec.Code)
	}
}

func TestServeImageCorruptAndPNGSource(t *testing.T) {
	testImageCache(t)
	dir := t.TempDir()

	// JPEG magic + garbage: sniff passes, decode fails, original
	// bytes are served instead of an error.
	corrupt := filepath.Join(dir, "corrupt.jpg")
	raw := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{7}, 200)...)
	_ = os.WriteFile(corrupt, raw, 0o644)
	rec := serve(t, corrupt, "?w=342", nil)
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("corrupt fallback: code=%d len=%d", rec.Code, rec.Body.Len())
	}

	// Transparent PNG source -> JPEG thumbnail (flattened).
	pngPath := filepath.Join(dir, "poster.png")
	img := image.NewNRGBA(image.Rect(0, 0, 800, 1200))
	for y := 0; y < 1200; y++ {
		for x := 0; x < 800; x++ {
			img.SetNRGBA(x, y, color.NRGBA{200, 30, 30, 128})
		}
	}
	f, err := os.Create(pngPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	f.Close()
	rec = serve(t, pngPath, "?w=342", nil)
	w, h, format := decodeDims(t, rec.Body.Bytes())
	if format != "jpeg" || w != 342 || h != 513 {
		t.Fatalf("png thumb: format=%s %dx%d", format, w, h)
	}
}

func TestParseImageSizeAndTargetDims(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/p?w=99999&quality=200", nil)
	got := ParseSize(req)
	if got.W != MaxThumbDim || got.Quality != 95 {
		t.Fatalf("clamp: %+v", got)
	}
	req = httptest.NewRequest(http.MethodGet, "/p?w=abc&h=-5", nil)
	if got := ParseSize(req); got.Active() {
		t.Fatalf("invalid params should be inactive: %+v", got)
	}
	if tw, th := TargetDims(1000, 1500, SizeReq{W: 342}); tw != 342 || th != 513 {
		t.Fatalf("targetDims = %dx%d", tw, th)
	}
	if tw, th := TargetDims(100, 50, SizeReq{W: 342}); tw != 100 || th != 50 {
		t.Fatalf("no-upscale targetDims = %dx%d", tw, th)
	}
}

func TestResolvePathRelative(t *testing.T) {
	dir := t.TempDir()
	imgDir := filepath.Join(dir, "media-images")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(imgDir, "emby-x-poster.jpg")
	if err := os.WriteFile(want, []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TESEA_IMAGE_DIR", dir)
	if got := ResolvePath("media-images/emby-x-poster.jpg"); got != want {
		t.Fatalf("resolve = %q want %q", got, want)
	}
	if got := ResolvePath("../etc/passwd"); got != "../etc/passwd" {
		t.Fatalf("traversal must not resolve: %q", got)
	}
	if got := ResolvePath("/abs/poster.jpg"); got != "/abs/poster.jpg" {
		t.Fatalf("abs passthrough: %q", got)
	}
}

// B4 (2026-12-25): cache prune is true LRU by last access
// (touchCacheFile refreshes mtime), enforces the size cap and
// the 90-day TTL, and Warm pre-generates local thumbnails
// while skipping arbitrary remote URLs.
func TestPruneThumbCacheLRUAndTTL(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	write := func(name string, size int, mod time.Time) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := write("old.jpg", 100, now.Add(-2*time.Hour))
	recent := write("recent.jpg", 100, now.Add(-time.Hour))
	expired := write("expired.jpg", 100, now.Add(-91*24*time.Hour))

	// Accessing the older file makes it most-recently-used;
	// prune to 100 bytes must then evict the other live file,
	// and the 91-day file goes by TTL regardless.
	touchCacheFile(old)
	if fi, err := os.Stat(old); err != nil ||
		time.Since(fi.ModTime()) > time.Minute {
		t.Fatalf("touchCacheFile did not refresh mtime: %v %v", fi, err)
	}
	pruneThumbCache(dir, 100)
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("recently-accessed file evicted: %v", err)
	}
	if _, err := os.Stat(recent); !os.IsNotExist(err) {
		t.Fatalf("LRU file survived cap prune: %v", err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatalf("expired file survived TTL prune: %v", err)
	}
	if got := thumbCacheMaxBytes(); got != 512<<20 {
		t.Fatalf("default cache cap = %d, want 512MB", got)
	}
	if pruneInterval != time.Hour {
		t.Fatalf("prune interval = %v, want 1h", pruneInterval)
	}
}

func TestWarmLocalThumbnailAndRemoteSkip(t *testing.T) {
	testImageCache(t)
	src := filepath.Join(t.TempDir(), "poster.jpg")
	writeJPEG(t, src, 800, 1200)
	Warm(context.Background(), src, SizeReq{W: 342, Quality: 82, Format: "jpg"}, nil)
	entries, err := os.ReadDir(imageCacheDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("warm cache entries = %d, want 1 thumbnail", len(entries))
	}
	// Warming again is a stat-only no-op (same single entry).
	Warm(context.Background(), src, SizeReq{W: 342, Quality: 82, Format: "jpg"}, nil)
	// Arbitrary remote URLs are never fetched by Warm.
	Warm(context.Background(), "https://example.com/x.jpg",
		SizeReq{W: 342, Quality: 82, Format: "jpg"}, nil)
	Warm(context.Background(), "", SizeReq{W: 342}, nil)
	entries, err = os.ReadDir(imageCacheDir())
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache entries after re-warm/remote = %d err %v", len(entries), err)
	}
}
