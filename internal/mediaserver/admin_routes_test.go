package mediaserver

// Characterisation test for RegisterAdmin (stage-3 B split):
// every route stays registered behind auth; unknown paths 404.

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegisterAdminRoutes(t *testing.T) {
	mux := http.NewServeMux()
	marker := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Route", "auth")
			w.WriteHeader(http.StatusTeapot)
		})
	}
	(&Service{}).RegisterAdmin(mux, marker)
	routes := []struct{ method, path string }{
		{"GET", "/api/libraries"}, {"POST", "/api/libraries"},
		{"GET", "/api/libraries/1"}, {"DELETE", "/api/libraries/1"},
		{"POST", "/api/libraries/1/roots"},
		{"DELETE", "/api/libraries/1/roots/2"},
		{"POST", "/api/libraries/1/scan"},
		{"GET", "/api/scan-runs"},
		{"GET", "/api/media/items"}, {"GET", "/api/media/items/1"},
		{"GET", "/api/media/items/1/poster"},
		{"POST", "/api/media/items/1/scrape"},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusTeapot || rec.Header().Get("X-Route") != "auth" {
			t.Errorf("%s %s: %d route=%q", rt.method, rt.path,
				rec.Code, rec.Header().Get("X-Route"))
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown route: %d", rec.Code)
	}
}
