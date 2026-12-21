package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAPIKeyGate(t *testing.T) {
	// No settings wired: key empty -> disabled, never open.
	d := Deps{}
	mux := http.NewServeMux()
	d.registerOpenAPI(mux)
	for _, path := range []string{"/api/open/v1/summary", "/api/open/v1/diagnose"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: got %d, want 403 disabled", path, rec.Code)
		}
	}
}
