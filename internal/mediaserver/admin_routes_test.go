package mediaserver

// Characterisation test for RegisterAdmin/RegisterWeb:
// ordinary media reads and the per-viewer rule-library API
// stay behind auth, library/scan/scrape writes, scan-run
// history and chart refresh behind the admin wrapper;
// unknown paths 404. RegisterWeb (:8320, FBZ A+B核心） mounts
// the same management surface plus the version picker.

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
		{"POST", "/api/media/items/1/scrape/preview", "admin"},
		{"POST", "/api/media/items/1/scrape/manual", "admin"},
		{"POST", "/api/strm/audit/run", "admin"},
		{"POST", "/api/strm/audit/fix", "admin"},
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

// TestRegisterWebRoutes: the :8320 surface carries management
// again (FBZ A+B核心）: reads + rule-library API behind auth,
// library CRUD/roots/scan/scan-runs/scrape/manual-scrape/
// backfills/chart-refresh behind admin, version picker behind
// auth. Cloud binding is not part of this surface at all.
func TestRegisterWebRoutes(t *testing.T) {
	mux := http.NewServeMux()
	marker := func(name string) func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Route", name)
				w.WriteHeader(http.StatusTeapot)
			})
		}
	}
	(&Service{}).RegisterWeb(mux, marker("auth"), marker("admin"))
	routes := []struct{ method, path, want string }{
		{"GET", "/api/libraries", "auth"},
		{"POST", "/api/libraries", "admin"},
		{"PUT", "/api/libraries/1", "admin"},
		{"DELETE", "/api/libraries/1", "admin"},
		{"POST", "/api/libraries/1/roots", "admin"},
		{"DELETE", "/api/libraries/1/roots/2", "admin"},
		{"POST", "/api/libraries/1/scan", "admin"},
		{"GET", "/api/scan-runs", "admin"},
		{"GET", "/api/media/items", "auth"},
		{"GET", "/api/media/items/1", "auth"},
		{"GET", "/api/media/items/1/similar", "auth"},
		{"GET", "/api/media/items/1/versions", "auth"},
		{"GET", "/api/media/items/1/next", "auth"},
		{"GET", "/api/media/items/1/poster", "auth"},
		{"GET", "/api/media/items/1/backdrop", "auth"},
		{"GET", "/api/people/1", "auth"},
		{"POST", "/api/media/items/1/scrape", "admin"},
		{"GET", "/api/media/items/1/scrape/candidates", "admin"},
		{"POST", "/api/media/items/1/scrape/manual", "admin"},
		{"POST", "/api/media/items/1/scrape/preview", "admin"},
		{"POST", "/api/strm/audit/run", "admin"},
		{"POST", "/api/strm/audit/fix", "admin"},
		{"GET", "/api/media/rule-libraries", "auth"},
		{"POST", "/api/media/rule-libraries", "auth"},
		{"PUT", "/api/media/rule-libraries/1", "auth"},
		{"DELETE", "/api/media/rule-libraries/1", "auth"},
		{"GET", "/api/media/rule-libraries/1/items", "auth"},
		{"POST", "/api/media/rule-libraries/preview", "auth"},
		{"GET", "/api/media/rule-templates", "auth"},
		{"POST", "/api/media/rule-libraries/from-template", "auth"},
		{"POST", "/api/media/charts/refresh", "admin"},
		{"GET", "/api/media/runtime-backfill", "admin"},
		{"POST", "/api/media/runtime-backfill", "admin"},
		{"GET", "/api/media/people-backfill", "admin"},
		{"POST", "/api/media/people-backfill", "admin"},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusTeapot || rec.Header().Get("X-Route") != rt.want {
			t.Errorf("%s %s: %d route=%q, want %q", rt.method, rt.path,
				rec.Code, rec.Header().Get("X-Route"), rt.want)
		}
	}
}
