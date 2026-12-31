package imagex

// ServeRemote: origin fetched once, then disk-cache served;
// oversized/non-image bodies rejected and negative-cached.
import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestServeRemoteCachesAndLimits(t *testing.T) {
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "1") // httptest origin is 127.0.0.1 (D4 guard)
	t.Setenv("TESEA_IMAGE_CACHE_DIR", t.TempDir())
	imageCacheDirCache.Lock()
	imageCacheDirCache.env, imageCacheDirCache.dir = "", ""
	imageCacheDirCache.Unlock()

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)

	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/big.jpg" {
			_, _ = w.Write(make([]byte, remoteCoverMaxBytes+1))
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(buf.Bytes())
	}))
	defer origin.Close()

	serve := func(url string) (*httptest.ResponseRecorder, bool) {
		r := httptest.NewRequest("GET", "/rest/getCoverArt?id=al-1", nil)
		w := httptest.NewRecorder()
		return w, ServeRemote(w, r, url, nil)
	}
	w, ok := serve(origin.URL + "/cover.png")
	if !ok || w.Code != 200 || w.Body.Len() == 0 {
		t.Fatalf("first serve ok=%v code=%d", ok, w.Code)
	}
	if _, ok := serve(origin.URL + "/cover.png"); !ok {
		t.Fatal("cached serve failed")
	}
	if hits.Load() != 1 {
		t.Fatalf("origin hits=%d want 1 (disk cache)", hits.Load())
	}
	if _, ok := serve(origin.URL + "/big.jpg"); ok {
		t.Fatal("oversized body must be rejected")
	}
	if _, ok := serve("ftp://example.com/x.jpg"); ok {
		t.Fatal("non-http scheme must be rejected")
	}
}
