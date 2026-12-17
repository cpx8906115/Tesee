package httpx

// Shared HTTP middleware: content-type-aware gzip, panic
// recovery, baseline security headers and the access log.
// One copy in core so all four listeners behave identically.

import (
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SecurityHeaders sets baseline hardening headers on every
// response. No CSP/HSTS: the UI ships inline boot script/styles
// and is served over plain HTTP on the LAN, so a strict CSP would
// break pages and HSTS would be meaningless; nosniff + frame +
// referrer + permissions still close the cheap holes.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ReadFrom preserves io.ReaderFrom (sendfile) for local-file
// streaming through the access-log wrapper.
func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}

// AccessLog logs errors and slow requests (>=1s) at Info,
// routine traffic at Debug; health probes, static assets and
// routine poster/favicon 404s stay out of the Info log.
func AccessLog(log *slog.Logger, next http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
			return
		}
		ms := time.Since(start).Milliseconds()
		routine404 := sw.status == http.StatusNotFound &&
			(strings.HasSuffix(r.URL.Path, "/poster") ||
				r.URL.Path == "/favicon.ico")
		if (sw.status >= 400 && !routine404) || ms >= 1000 {
			log.Info("http", "method", r.Method, "path", r.URL.Path,
				"status", sw.status, "ms", ms)
		} else {
			log.Debug("http", "method", r.Method, "path", r.URL.Path,
				"status", sw.status, "ms", ms)
		}
	})
}

// Recover turns a handler panic into a logged 500 instead of a
// dropped connection (net/http's per-connection recovery kills
// the request silently from the client's view and, for hijacked/
// streamed responses, can wedge the handler goroutine's cleanup).
// If headers already went out the status cannot change; the panic
// is still logged and the connection ends cleanly.
func Recover(log *slog.Logger, next http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if rec := recover(); rec != nil {
				log.Error("http handler panic",
					"method", r.Method, "path", r.URL.Path,
					"panic", rec, "stack", string(debug.Stack()))
				if !sw.wroteHeader {
					WriteJSON(sw, http.StatusInternalServerError,
						map[string]string{"error": "internal"})
				}
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

// gzipMinBody: bodies smaller than this are not worth the CPU or
// the header bytes; they pass through identity.
const gzipMinBody = 1024

var gzipPool = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
	return w
}}

type gzipWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	skip        bool
	buf         []byte
}

func compressible(ct string) bool {
	ct = strings.ToLower(ct)
	for _, p := range []string{"application/json", "text/html",
		"text/css", "text/javascript", "application/javascript",
		"text/plain", "application/manifest+json", "image/svg+xml",
		"application/xml", "text/xml"} {
		if strings.HasPrefix(ct, p) {
			return true
		}
	}
	return false
}

func (w *gzipWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	ct := w.Header().Get("Content-Type")
	// Skip: non-200 (errors/redirects/304), already encoded,
	// range responses, incompressible types (images, streams),
	// and known-small bodies.
	if code != http.StatusOK || w.Header().Get("Content-Encoding") != "" ||
		w.Header().Get("Content-Range") != "" || !compressible(ct) {
		w.skip = true
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if cl := w.Header().Get("Content-Length"); cl != "" {
		if n, err := strconv.Atoi(cl); err == nil && n < gzipMinBody {
			w.skip = true
			w.ResponseWriter.WriteHeader(code)
			return
		}
	}
	// Headers are held until the first flush decision: if the
	// whole body turns out small we must not have claimed gzip.
	// WriteHeader is deferred to start()/finish().
}

func (w *gzipWriter) startGzip() error {
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	w.ResponseWriter.WriteHeader(http.StatusOK)
	w.gz = gzipPool.Get().(*gzip.Writer)
	w.gz.Reset(w.ResponseWriter)
	if len(w.buf) > 0 {
		_, err := w.gz.Write(w.buf)
		w.buf = nil
		return err
	}
	return nil
}

func (w *gzipWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.skip {
		return w.ResponseWriter.Write(b)
	}
	if w.gz == nil {
		w.buf = append(w.buf, b...)
		if len(w.buf) < gzipMinBody {
			return len(b), nil
		}
		if err := w.startGzip(); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	return w.gz.Write(b)
}

func (w *gzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush forces buffered bytes out (progressive NDJSON / SSE-style
// handlers): starting gzip first so the encoding header is honest.
func (w *gzipWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.skip && w.gz == nil {
		// Even with an empty buffer: flushing sends headers, so
		// the gzip claim must be made (or not) right now.
		_ = w.startGzip()
	}
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *gzipWriter) finish() {
	if w.gz != nil {
		_ = w.gz.Close()
		gzipPool.Put(w.gz)
		w.gz = nil
		return
	}
	if !w.skip && w.wroteHeader {
		// Small body, headers held back: send identity with the
		// original Content-Length (still intact) — no gzip claim.
		w.ResponseWriter.WriteHeader(http.StatusOK)
		if len(w.buf) > 0 {
			_, _ = w.ResponseWriter.Write(w.buf)
			w.buf = nil
		}
	}
}

// Gzip compresses compressible text/JSON responses when the
// client accepts gzip. Range requests (media streaming) and
// already-encoded/incompressible responses pass through; small
// bodies stay identity. Content-Type decides, not the path, so
// Emby Items JSON compresses while poster/stream bytes do not.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") ||
			r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		next.ServeHTTP(gw, r)
		gw.finish()
	})
}

// Chain is the standard listener stack shared by all four
// ports: Recover(SecurityHeaders(AccessLog(Gzip(mux)))).
// Extracted so the four call sites cannot drift apart.
func Chain(log *slog.Logger, next http.Handler) http.Handler {
	return Recover(log, SecurityHeaders(AccessLog(log, Gzip(next))))
}
