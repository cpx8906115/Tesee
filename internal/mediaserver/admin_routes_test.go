package mediaserver

// Characterisation test for RegisterAdmin (stage-3 B split):
// ordinary media reads stay behind auth, library/scan/scrape
// writes and scan-run history behind the admin wrapper;
// unknown paths 404.

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegisterAdminRoutes(t *testing.T) {
	mux := http.NewServeMux()
	marker := func(name string) func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Route", name)
				w.WriteHeader(http.StatusTeapot)
			})
		}
	}
	(&Service{}).RegisterAdmin(mux, marker("auth"), marker("admin"))
	routes := []struct{ method, path, want string }{
		{"GET", "/api/libraries", "auth"},
		{"POST", "/api/libraries", "admin"},
		{"DELETE", "/api/libraries/1", "admin"},
		{"POST", "/api/libraries/1/roots", "admin"},
		{"POST", "/api/libraries/1/scan", "admin"},
		{"GET", "/api/scan-runs", "admin"},
		{"GET", "/api/media/items", "auth"},
		{"GET", "/api/media/items/1", "auth"},
		{"GET", "/api/media/items/1/poster", "auth"},
		{"POST", "/api/media/items/1/scrape", "admin"},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusTeapot || rec.Header().Get("X-Route") != rt.want {
			t.Errorf("%s %s: %d route=%q, want %q", rt.method, rt.path,
				rec.Code, rec.Header().Get("X-Route"), rt.want)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown route: %d", rec.Code)
	}
}
