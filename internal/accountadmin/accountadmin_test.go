package accountadmin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Moved from mediaweb audit A-group: bad id is 400 without
// touching the store; create without a user in context is 401,
// never a panic / user-0 key.
func TestAPIKeyDefenses(t *testing.T) {
	d := Deps{}
	req := httptest.NewRequest("DELETE", "/api/api-keys/abc", nil)
	req.SetPathValue("id", "abc")
	rec := httptest.NewRecorder()
	d.deleteAPIKey(rec, req)
	if rec.Code != 400 {
		t.Fatalf("delete bad id = %d, want 400", rec.Code)
	}
	req = httptest.NewRequest("POST", "/api/api-keys",
		strings.NewReader(`{"app_name":"x"}`))
	rec = httptest.NewRecorder()
	d.createAPIKey(rec, req)
	if rec.Code != 401 {
		t.Fatalf("create without user = %d, want 401", rec.Code)
	}
	// Invalid scope / expires_days are 400 before any store use
	// (user check comes after validation, store is nil here).
	for _, body := range []string{
		`{"app_name":"x","scope":"write"}`,
		`{"app_name":"x","scope":"read","expires_days":7}`,
		`{"app_name":"x","expires_days":-30}`,
	} {
		req = httptest.NewRequest("POST", "/api/api-keys", strings.NewReader(body))
		rec = httptest.NewRecorder()
		d.createAPIKey(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("create %s = %d, want 400", body, rec.Code)
		}
	}
}
