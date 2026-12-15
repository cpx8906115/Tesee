package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteAndDecode(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, 201, map[string]bool{"ok": true})
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("write: %d %s", rec.Code, rec.Body)
	}
	var v struct{ A int }
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"A":3}`))
	if !DecodeJSON(httptest.NewRecorder(), req, &v) || v.A != 3 {
		t.Fatalf("decode: %+v", v)
	}
	req = httptest.NewRequest("POST", "/", strings.NewReader(`{bad`))
	rec = httptest.NewRecorder()
	if DecodeJSON(rec, req, &v) || rec.Code != http.StatusBadRequest {
		t.Fatalf("bad decode: %d", rec.Code)
	}
	req = httptest.NewRequest("POST", "/", strings.NewReader(``))
	if !DecodeJSONOptional(httptest.NewRecorder(), req, &v) {
		t.Fatal("optional empty body should succeed")
	}
}
