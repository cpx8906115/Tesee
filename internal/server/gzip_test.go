package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/httpx"
)

func TestGzipMiddleware(t *testing.T) {
	body := strings.Repeat(`{"name":"黑镜","year":2011},`, 200)
	h := httpx.Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	req := httptest.NewRequest("GET", "/api/items", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("no gzip encoding: %v", rec.Header())
	}
	if rec.Body.Len() >= len(body) {
		t.Fatalf("not compressed: %d >= %d", rec.Body.Len(), len(body))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(zr)
	if string(out) != body {
		t.Fatalf("roundtrip mismatch")
	}

	// Range requests and non-gzip clients pass through untouched.
	for _, hdrs := range []map[string]string{
		{"Accept-Encoding": "gzip", "Range": "bytes=0-9"},
		{},
	} {
		req = httptest.NewRequest("GET", "/stream", nil)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != body {
			t.Fatalf("passthrough broken for %v", hdrs)
		}
	}
}
