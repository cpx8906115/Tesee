// Package server wires the HTTP servers: admin (web UI + API) and
// media (Emby-compatible). Standard library
// net/http with method patterns; no web framework.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/cloudsvc"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/radar"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/settingsapi"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/web"
)

var startedAt = time.Now()

// Version is stamped at build time via -ldflags.
var Version = "0.8.24-dev"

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

	// Settings: admin-only whitelist surface shared with :8320
	// (internal/settingsapi).
	mux.Handle("GET /api/settings", d.Auth.RequireAdmin(settingsapi.ListHandler(d.Settings)))
	mux.Handle("PUT /api/settings/{key}", d.Auth.RequireAdmin(settingsapi.PutHandler(d.Settings)))

	if d.Media != nil {
		d.Media.RegisterAdmin(mux, d.Auth.RequireAuth, d.Auth.RequireAdmin)
		d.Media.RegisterDryRunAdmin(mux, d.Auth.RequireAdmin)
	}
	if d.Radar != nil {
		d.Radar.RegisterAdmin(mux, d.Auth.RequireAdmin)
	}
	if d.Cloud != nil {
		d.Cloud.RegisterAdmin(mux, d.Auth.RequireAdmin)
	}
	if d.Subs != nil {
		d.Subs.RegisterAdmin(mux, d.Auth.RequireAdmin)
	}
	if d.PT != nil {
		d.PT.RegisterAdmin(mux, d.Auth.RequireAdmin)
	}
	if d.Checkin != nil {
		mux.Handle("GET /api/checkin/records", d.Auth.RequireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	// Web UI: page shells + static + read APIs.
	web.Register(mux, web.Deps{
		Store: d.Store, Settings: d.Settings, Auth: d.Auth,
		Media: d.Media, Scheduler: d.Scheduler,
		Version: Version, Started: startedAt,
	})

	return httpx.Chain(d.Log, mux)
}

// MediaHandler builds the Emby-compatible media mux (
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
	return httpx.Chain(d.Log, mux)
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
