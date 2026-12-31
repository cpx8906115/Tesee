// Package server wires the HTTP servers: admin (web UI + API) and
// media (Emby-compatible). Standard library
// net/http with method patterns; no web framework.
package server

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/accountadmin"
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
	"github.com/cpx8906115/Tesee/internal/tgwatch"
	"github.com/cpx8906115/Tesee/internal/web"
)

var startedAt = time.Now()

// Version is stamped at build time via -ldflags.
// Fallback is a plain dev placeholder: release builds stamp
// the real version via -ldflags (Makefile/Dockerfile ARG).
// A stale literal here once made bare builds report an old
// version number.
var Version = "dev"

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
	// TGWatch is the TG user-account group watcher admin API.
	TGWatch *tgwatch.Service
	// QBAdder adds downloads; nil builds a settings-fresh
	// pt.SettingsQBAdder per request.
	QBAdder pt.QBAdder
	Log     *slog.Logger
	// DataDir + listen addresses feed the environment check
	// (disk headroom, four port roles). Empty = defaults.
	DataDir   string
	AdminAddr string
	MediaAddr string
	WebAddr   string
	MusicAddr string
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
	// Shared guest guard (auth.ChangeCredentialsHandler): the
	// guest account cannot rename itself / rotate its password
	// on either port.
	mux.Handle("POST /api/auth/credentials", d.Auth.RequireAuth(
		auth.ChangeCredentialsHandler(d.Settings, d.Auth)))
	mux.Handle("GET /api/auth/me", d.Auth.RequireAuth(http.HandlerFunc(d.Auth.HandleMe)))

	// Settings: admin-only whitelist surface (internal/settingsapi;
	// :8320 is pure-watch and mounts no settings since B组）.
	// Guest pair reconciliation is
	// inside the shared handler (settingsapi/guest.go), so a
	// generic guest_enabled=0 here deletes the guest account
	// instead of stranding it able to log in.
	mux.Handle("GET /api/settings", d.Auth.RequireAdmin(settingsapi.ListHandler(d.Settings)))
	mux.Handle("PUT /api/settings/{key}", d.Auth.RequireAdmin(
		settingsapi.PutHandler(d.Settings, auth.GuestDisabler(d.Auth))))
	// B4/B7: derived-value suggestions + saved-credential
	// probes (settingsapi/discover.go), admin-only.
	{
		var pool *pgxpool.Pool
		if d.Store != nil {
			pool = d.Store.Pool()
		}
		mux.Handle("GET /api/settings/discover", d.Auth.RequireAdmin(
			settingsapi.DiscoverHandler(d.Settings, pool)))
		mux.Handle("POST /api/settings/probe", d.Auth.RequireAdmin(
			settingsapi.ProbeHandler(d.Settings)))
		// C组 ext-status + D3 portability (2026-12-26).
		var driveHealth settingsapi.DriveHealthFunc
		if d.Cloud != nil {
			driveHealth = func(ctx context.Context) map[string]settingsapi.DriveHealth {
				out := map[string]settingsapi.DriveHealth{}
				for k, v := range d.Cloud.ProbeDriveHealth(ctx) {
					out[k] = settingsapi.DriveHealth{
						State: v.State, Message: v.Message,
						ConsecutiveFailures: v.ConsecutiveFailures,
						LastOKAt:            v.LastOKAt, UsedBytes: v.UsedBytes,
						TotalBytes: v.TotalBytes}
				}
				return out
			}
		}
		mux.Handle("GET /api/settings/ext-status", d.Auth.RequireAdmin(
			settingsapi.ExtStatusHandler(d.Settings, pool, driveHealth)))
		mux.Handle("POST /api/settings/export", d.Auth.RequireAdmin(
			settingsapi.ExportHandler(d.Settings)))
		mux.Handle("POST /api/settings/import", d.Auth.RequireAdmin(
			settingsapi.ImportHandler(d.Settings)))
		mux.Handle("POST /api/settings/reset-group", d.Auth.RequireAdmin(
			settingsapi.ResetGroupHandler(d.Settings)))
	}

	// Account management (users + API keys, admin-only) lives
	// here on :8220 since the 8320 B组 split (:8320 is a pure
	// watch surface now).
	if d.Store != nil {
		accountadmin.Deps{Store: d.Store}.Register(mux, d.Auth.RequireAdmin)
	}

	if d.Media != nil {
		d.Media.RegisterAdmin(mux, d.Auth.RequireAuth, d.Auth.RequireAdmin)
		d.Media.RegisterDryRunAdmin(mux, d.Auth.RequireAdmin)
		// Collection auto-generate: management write, admin
		// only (moved from :8320 in the B组 pure-watch split).
		mux.Handle("POST /api/collections/auto-generate",
			d.Auth.RequireAdmin(http.HandlerFunc(d.autoGenerateCollections)))
	}
	if d.Radar != nil {
		d.Radar.RegisterAdmin(mux, d.Auth.RequireAdmin)
	}
	if d.TGWatch != nil {
		d.TGWatch.RegisterAdmin(mux, d.Auth.RequireAdmin)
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

	// Environment check (read-only diagnostics, admin).
	d.registerEnvCheck(mux)

	// On-demand slow-query sampling (E3, default off, admin).
	d.registerSlowQueries(mux)

	// Settings parity: notify test / guest / TOTP (admin).
	d.registerSettingsParity(mux)

	// HDHaven OAuth one-click rebind (admin).
	d.registerHDHavenOAuth(mux)

	// Open API (key-authenticated, disabled until open_api_key set).
	d.registerOpenAPI(mux)

	// Web UI: page shells + static + read APIs.
	web.Register(mux, web.Deps{
		Store: d.Store, Settings: d.Settings, Auth: d.Auth,
		Media: d.Media, Scheduler: d.Scheduler,
		Version: Version, Started: startedAt,
	})

	// B4 unified 404 (browsers get the end switcher, API
	// paths keep JSON). Registered last; specific patterns win.
	mux.Handle("/", httpx.NotFound("管理 8220", 8220, d.adminOrigin))

	// CSRF: cookie-session writes need X-Tesea-Request: 1
	// (Open API key calls carry no session cookie / carry
	// X-API-Key and pass through).
	return httpx.Chain(d.Log, httpx.CSRFGuard(auth.CookieName, mux))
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

// adminOrigin is the public_url origin for cross-end links
// (B2/B4); "" when unset, callers fall back to host+port.
func (d Deps) adminOrigin(r *http.Request) string {
	if d.Settings == nil {
		return ""
	}
	v, _ := d.Settings.Get(r.Context(), "public_url", "")
	return httpx.ParseAdminOrigin(v)
}
