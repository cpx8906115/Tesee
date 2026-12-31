package imagex

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Audit B: a dead TMDB poster is negative-cached so the poster
// wall does not re-fetch (and wait) on every render.
func TestTMDBNegativeCache(t *testing.T) {
	t.Setenv("TESEA_IMAGE_ALLOW_PRIVATE", "1") // httptest origin is 127.0.0.1 (D4 guard)
	testImageCache(t)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.NotFound(w, r)
		}))
	defer upstream.Close()
	oldBase := tmdbImageBase
	tmdbImageBase = upstream.URL + "/t/p/"
	defer func() { tmdbImageBase = oldBase }()

	for i := 0; i < 3; i++ {
		rec := serve(t, "/dead.jpg", "?w=342", nil)
		if rec.Code != http.StatusFound {
			t.Fatalf("request %d: code=%d, want redirect fallback", i, rec.Code)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1 (negative cache)", hits.Load())
	}
}
