package httpx

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func gzipReq(h http.Handler, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGzipCompressesLargeJSON(t *testing.T) {
	body := strings.Repeat(`{"name":"电影"}`, 200)
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}))
	rec := gzipReq(h, nil)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("no gzip: %v", rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(zr)
	if string(out) != body {
		t.Fatal("roundtrip mismatch")
	}
}

func TestGzipSkipsSmallImageRangeAndErrors(t *testing.T) {
	small := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	rec := gzipReq(small, nil)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("small body must stay identity: %v %q", rec.Header(), rec.Body)
	}
	img := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(make([]byte, 4096))
	}))
	if rec := gzipReq(img, nil); rec.Header().Get("Content-Encoding") != "" {
		t.Fatal("image must not gzip")
	}
	big := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Repeat("x", 4096))
	}))
	if rec := gzipReq(big, map[string]string{"Range": "bytes=0-9"}); rec.Header().Get("Content-Encoding") != "" {
		t.Fatal("range must not gzip")
	}
	errH := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(500)
		_, _ = io.WriteString(w, strings.Repeat("x", 4096))
	}))
	rec = gzipReq(errH, nil)
	if rec.Code != 500 || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("error passthrough: %d %v", rec.Code, rec.Header())
	}
}

func TestRecoverAndSecurityHeaders(t *testing.T) {
	h := Recover(nil, SecurityHeaders(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { panic("boom") })))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "internal") {
		t.Fatalf("recover: %d %q", rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" ||
		rec.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("security headers: %v", rec.Header())
	}
	// Panic after headers: status stands, no double WriteHeader.
	h2 := Recover(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		panic("late")
	}))
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != 201 {
		t.Fatalf("late panic status: %d", rec.Code)
	}
}
