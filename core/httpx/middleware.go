package httpx

// Shared HTTP middleware: content-type-aware gzip, panic
// recovery, baseline security headers and the access log.
// One copy in core so all four listeners behave identically.

import (
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ContentSecurityPolicy is the single policy for all four
// surfaces (8220 admin / 8240 Emby / 8320 media / 8360
// music; native Emby/Subsonic clients ignore it). It is as
// strict as the shipped UI allows, audited against the
// embedded pages/scripts:
//
//   - script-src/style-src keep 'unsafe-inline': every shell
//     has an inline theme-boot script, 8360 is one inline
//     <style>+<script> page, and the UIs generate inline
//     style=/onerror=/onload= attributes via innerHTML
//     throughout. Removing it needs a nonce/hash migration
//     of all three UIs, not a header change. No eval /
//     new Function anywhere, so no 'unsafe-eval'.
//   - img-src allows https: + data: besides 'self': poster/
//     backdrop/person endpoints 302 to image.tmdb.org, manual
//     -scrape candidates and artist avatars (Deezer/
//     Wikipedia) are direct https URLs, the TG-login QR and
//     the 8320 favicon are data: images. QR-code endpoints
//     for the drives are same-origin.
//   - media-src allows http:+https:: stream endpoints 302 to
//     cloud direct links (115/光鸭 https) and user STRM
//     targets may be plain http; CSP checks redirect targets,
//     so 'self' alone would break playback.
//   - connect-src 'self' only: all fetch/XHR is same-origin
//     and no surface opens a WebSocket/EventSource (cross-
//     port jumps are navigations, not fetches).
//   - font-src 'self' data: (system fonts only today),
//     worker-src/manifest-src 'self' (8220 PWA), no frames
//     or plugins anywhere (frame-src/object-src 'none'),
//     form-action/base-uri 'self', frame-ancestors 'self'
//     matching X-Frame-Options SAMEORIGIN.
//   - No upgrade-insecure-requests / HSTS: the app is served
//     over plain HTTP on the LAN by design; either would
//     break the http://host:port entry points.
const ContentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: https:; " +
	"media-src 'self' http: https:; " +
	"connect-src 'self'; " +
	"font-src 'self' data:; " +
	"worker-src 'self'; " +
	"manifest-src 'self'; " +
	"frame-src 'none'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'self'"

// SecurityHeaders sets baseline hardening headers (incl.
// the CSP above) on every response, errors and 302s
// included: it runs before the handler, so panics recovered
// by the outer Recover still carry them.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", ContentSecurityPolicy)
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
		if r.Method == http.MethodHead || !AcceptsGzip(r) ||
			r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		next.ServeHTTP(gw, r)
		gw.finish()
	})
}

// FragmentRedirect rescues deep links whose #fragment was
// percent-encoded into the path (%23) by the Feiniu in-app
// browser on cross-port location.assign (2026-12-30: 8360
// 「打开管理端·音乐组」 arrived as GET
// /settings%23settings-group-media and 404'd on :8220).
// A literal # can never be part of a real route here, so a
// GET whose decoded path contains one redirects to the clean
// path, translating the settings-group fragment into the
// ?group= form the settings page parses. Cross-surface links
// now emit ?group= directly; this covers cached old shells
// and any other hash link the browser mangles.
func FragmentRedirect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			// The mangled # lands in the path, or in the query
			// when the link already had one
			// (/settings?hdhaven=ok%23settings-group-sources).
			path, rawQuery := r.URL.Path, r.URL.RawQuery
			if i := strings.Index(rawQuery, "%23"); i >= 0 &&
				!strings.Contains(path, "#") {
				path += "#" + rawQuery[i+3:]
				rawQuery = rawQuery[:i]
			}
			if i := strings.Index(path, "#"); i >= 0 {
				clean, frag := path[:i], path[i+1:]
				if clean == "" {
					clean = "/"
				}
				q, _ := url.ParseQuery(rawQuery)
				switch {
				case strings.HasPrefix(frag, "settings-group-"):
					q.Set("group", strings.TrimPrefix(frag, "settings-group-"))
				case frag == "settings-extensions":
					q.Set("group", "extensions")
				case frag == "settings-danger":
					q.Set("group", "danger")
				}
				target := clean
				if enc := q.Encode(); enc != "" {
					target += "?" + enc
				}
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Chain is the standard listener stack shared by all four
// ports: Recover(SecurityHeaders(AccessLog(Gzip(mux)))).
// Extracted so the four call sites cannot drift apart.
func Chain(log *slog.Logger, next http.Handler) http.Handler {
	return Recover(log, SecurityHeaders(AccessLog(log,
		FragmentRedirect(Gzip(next)))))
}
