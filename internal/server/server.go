// Package server wires the HTTP servers: admin (web UI + API) and
// media (Emby-compatible, filled in from batch 2). Standard library
// net/http with method patterns; no web framework.
package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/boolx"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/cloudsvc"
	"github.com/cpx8906115/Tesee/internal/httpx"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/radar"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/web"
)

var startedAt = time.Now()

// boolSettingKeys are normalized to canonical "1"/"0" on save so
// every reader (boolx) and the settings UI agree on the value.
var boolSettingKeys = map[string]bool{
	"cloud_write_enabled": true, "auto_unlock": true,
	"tg_poll_enabled": true, "scan_warm_guangya_cache": true,
	"qb_archive_enabled": true, "checkin_enabled": true,
	"p115_checkin_enabled": true, "re0_checkin_enabled": true,
	"pt_free_first": true, "prefetch_next_episode": true,
	"archive_api_115": true, "archive_api_guangya": true,
	"tg_link_bot_enabled": true, "tg_notify_enabled": true,
	"tg_notify_daily_briefing": true, "tg_notify_fail_302": true,
	"tg_notify_proxy_start": true, "scheduler_autostart": true,
}

// Version is stamped at build time via -ldflags.
var Version = "0.7.20-dev"

// Deps are the server dependencies.
type Deps struct {
	Store    *store.Store
	Settings *store.Settings
	Auth     *auth.Service
	Media    *mediaserver.Service
	Cloud    *cloudsvc.Service
	Subs     *subs.Engine
	Radar    *radar.Service
	PT       *pt.Service
	Checkin  *checkin.Engine
	// Scheduler backs GET /api/scheduler (logs-page job status).
	Scheduler *scheduler.Scheduler
	// Links is the manual-transfer chain (tgbot.LinkService,
	// the same unlock/transfer code as the TG bot).
	Links ManualLinkHandler
	// QBAdder adds downloads; nil builds a settings-fresh
	// pt.SettingsQBAdder per request.
	QBAdder pt.QBAdder
	Log     *slog.Logger
}

// AdminHandler builds the admin/web mux.
func AdminHandler(d Deps) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := d.Store.Ping(ctx); err != nil {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
			return
		}
		v, _ := d.Store.SchemaVersion(ctx)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "schema": v})
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"name": "Tesea", "version": Version})
	})

	// Auth
	mux.HandleFunc("GET /api/auth/status", d.Auth.HandleStatus)
	mux.HandleFunc("POST /api/auth/setup", d.Auth.HandleSetup)
	mux.HandleFunc("POST /api/auth/login", d.Auth.HandleLogin)
	mux.HandleFunc("POST /api/auth/logout", d.Auth.HandleLogout)
	mux.Handle("POST /api/auth/credentials", d.Auth.RequireAuth(http.HandlerFunc(d.Auth.HandleChangeCredentials)))
	mux.Handle("GET /api/auth/me", d.Auth.RequireAuth(http.HandlerFunc(d.Auth.HandleMe)))
	// SSO one-time tokens: mint for Teseo, consume Teseo's.
	mux.Handle("POST /api/auth/sso-token", d.Auth.RequireAuth(http.HandlerFunc(d.Auth.HandleSSOToken)))
	mux.HandleFunc("GET /sso", d.Auth.HandleSSOConsume)

	// Settings (secrets masked on read; write path lands with the
	// settings centre UI in a later batch, store API already exists).
	mux.Handle("GET /api/settings", d.Auth.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entries, err := d.Settings.List(r.Context())
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		if entries == nil {
			entries = []store.Entry{}
		}
		httpx.WriteJSON(w, http.StatusOK, entries)
	})))

	mux.Handle("PUT /api/settings/{key}", d.Auth.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Value  string `json:"value"`
			Secret bool   `json:"secret"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		key := r.PathValue("key")
		body.Value = strings.TrimSpace(body.Value)
		var err error
		switch {
		case body.Secret && body.Value == "":
			// Empty secret = leave unchanged; never wipe a token
			// because a settings form was saved untouched.
		case !body.Secret && body.Value == "":
			// Empty plain value deletes the key so the built-in
			// default applies again (storing "" broke e.g.
			// tmdb_base_url, whose default only applies when unset).
			err = d.Settings.Delete(r.Context(), key)
		case body.Secret:
			err = d.Settings.SetSecret(r.Context(), key, body.Value)
		default:
			if boolSettingKeys[key] {
				if boolx.Parse(body.Value, false) {
					body.Value = "1"
				} else {
					body.Value = "0"
				}
			}
			err = d.Settings.Set(r.Context(), key, body.Value)
		}
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})))

	if d.Media != nil {
		d.Media.RegisterAdmin(mux, d.Auth.RequireAuth)
		d.Media.RegisterDryRunAdmin(mux, d.Auth.RequireAuth)
	}
	if d.Radar != nil {
		d.Radar.RegisterAdmin(mux, d.Auth.RequireAuth)
	}
	if d.Cloud != nil {
		d.Cloud.RegisterAdmin(mux, d.Auth.RequireAuth)
	}
	if d.Subs != nil {
		d.Subs.RegisterAdmin(mux, d.Auth.RequireAuth)
	}
	if d.PT != nil {
		d.PT.RegisterAdmin(mux, d.Auth.RequireAuth)
	}
	if d.Checkin != nil {
		mux.Handle("GET /api/checkin/records", d.Auth.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recs, err := d.Checkin.Records(r.Context())
			if err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
				return
			}
			httpx.WriteJSON(w, http.StatusOK, recs)
		})))
	}

	// Manual write endpoints (P2): check-in run / download add /
	// link transfer, auth + cloud_write gate inside.
	d.registerManual(mux)

	// Web UI (batch 5): page shells + static + read APIs.
	web.Register(mux, web.Deps{
		Store: d.Store, Settings: d.Settings, Auth: d.Auth,
		Media: d.Media, Scheduler: d.Scheduler,
		Version: Version, Started: startedAt,
	})

	return accessLog(d.Log, gzipMiddleware(mux))
}

// MediaHandler builds the Emby-compatible media mux (batch 2:
// system/auth/views/items/playback/stream, dual-mounted at / and
// /emby), plus healthz.
func MediaHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version, "service": "media"})
	})
	if d.Media != nil {
		mux.Handle("/", d.Media.EmbyHandler())
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteJSON(w, http.StatusNotImplemented,
				map[string]string{"error": "media server not configured"})
		})
	}
	return accessLog(d.Log, gzipMiddleware(mux))
}

// gzipMiddleware compresses text/JSON responses (poster-wall and
// Emby Items payloads, app.js/css). Streaming routes are excluded:
// Range/media, images, NDJSON progressive search, and anything
// already encoded. Small bodies pass through uncompressed.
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

func (w *gzipWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	ct := w.Header().Get("Content-Type")
	if code != http.StatusOK || w.Header().Get("Content-Encoding") != "" ||
		w.Header().Get("Content-Range") != "" || !compressible(ct) {
		w.skip = true
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	w.ResponseWriter.WriteHeader(code)
}

func compressible(ct string) bool {
	ct = strings.ToLower(ct)
	for _, p := range []string{"application/json", "text/html",
		"text/css", "text/javascript", "application/javascript",
		"text/plain", "application/manifest+json", "image/svg+xml"} {
		if strings.HasPrefix(ct, p) {
			return true
		}
	}
	return false
}

func (w *gzipWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.skip {
		return w.ResponseWriter.Write(b)
	}
	if w.gz == nil {
		// Buffer until we know the body is worth compressing.
		w.buf = append(w.buf, b...)
		if len(w.buf) < 1024 {
			return len(b), nil
		}
		w.gz = gzipPool.Get().(*gzip.Writer)
		w.gz.Reset(w.ResponseWriter)
		if _, err := w.gz.Write(w.buf); err != nil {
			return 0, err
		}
		w.buf = nil
		return len(b), nil
	}
	return w.gz.Write(b)
}

func (w *gzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipWriter) Flush() {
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
		// Small body: headers already claim gzip, so compress it.
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		_, _ = gz.Write(w.buf)
		_ = gz.Close()
		gzipPool.Put(gz)
		w.buf = nil
	}
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") ||
			r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		next.ServeHTTP(gw, r)
		gw.finish()
	})
}

// NewHTTPServer applies conservative timeouts. Streaming/302 playback
// routes will get their own no-write-timeout handling in batch 2.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap/Flush/ReadFrom preserve the underlying writer's optional
// interfaces: NDJSON progressive search needs http.Flusher, and
// http.ServeContent needs io.ReaderFrom for sendfile on local files.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}

func accessLog(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
			return // keep probe/static noise out of the log
		}
		// Routine fast 2xx/3xx at Debug; only errors and slow
		// requests (>=1s) reach the Info log.
		ms := time.Since(start).Milliseconds()
		// Missing posters are routine (fallback letter in UI),
		// not an error worth an Info line per card.
		routine404 := sw.status == http.StatusNotFound &&
			(strings.HasSuffix(r.URL.Path, "/poster") ||
				r.URL.Path == "/favicon.ico")
		if (sw.status >= 400 && !routine404) || ms >= 1000 {
			log.Info("http",
				"method", r.Method, "path", r.URL.Path,
				"status", sw.status, "ms", ms)
		} else {
			log.Debug("http",
				"method", r.Method, "path", r.URL.Path,
				"status", sw.status, "ms", ms)
		}
	})
}
