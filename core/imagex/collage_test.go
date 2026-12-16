package imagex

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestServeCollageMosaic(t *testing.T) {
	testImageCache(t)
	dir := t.TempDir()
	paths := []string{}
	for i := 0; i < 4; i++ {
		p := filepath.Join(dir, string(rune('a'+i))+".jpg")
		writeJPEG(t, p, 500, 750)
		paths = append(paths, p)
	}
	req := httptest.NewRequest(http.MethodGet, "/lib?maxWidth=640", nil)
	rec := httptest.NewRecorder()
	if !ServeCollage(rec, req, paths, nil) {
		t.Fatal("collage not served")
	}
	w, h, format := decodeDims(t, rec.Body.Bytes())
	if rec.Code != 200 || format != "jpeg" || w != 780 || h != 438 {
		t.Fatalf("collage: code=%d format=%s %dx%d", rec.Code, format, w, h)
	}
	// Cached second serve, same ETag.
	rec2 := httptest.NewRecorder()
	if !ServeCollage(rec2, req, paths, nil) ||
		rec2.Header().Get("ETag") != rec.Header().Get("ETag") {
		t.Fatal("collage cache hit mismatch")
	}
	// No loadable path -> false for caller fallback.
	rec3 := httptest.NewRecorder()
	if ServeCollage(rec3, req, []string{"https://example.com/x.jpg"}, nil) {
		t.Fatal("remote URL must not be fetched for collage")
	}
}
