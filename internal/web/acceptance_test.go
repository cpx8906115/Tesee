package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlaybackAcceptanceValidation(t *testing.T) {
	d := Deps{}
	for _, body := range []string{
		`{}`, `{"item_id":1,"cache_key":"115|x|abc"}`,
		`{"item_id":0,"cache_key":""}`, `not-json`,
	} {
		req := httptest.NewRequest("POST", "/api/playback/acceptance",
			strings.NewReader(body))
		rec := httptest.NewRecorder()
		d.playbackAcceptance(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: code %d want 400 (%s)", body, rec.Code, rec.Body.String())
		}
	}
	// Valid shape but no media service wired: 503, not a panic.
	req := httptest.NewRequest("POST", "/api/playback/acceptance",
		strings.NewReader(`{"item_id":1}`))
	rec := httptest.NewRecorder()
	d.playbackAcceptance(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no-media code %d want 503", rec.Code)
	}
}
