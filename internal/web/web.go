// Package web is Tesea's Web UI (batch 5): embed templates +
// vanilla JS, no build step. Pages are server-rendered shells; data
// comes from the existing admin APIs plus the small read APIs in
// api.go. Mobile-first compact cards, local time formats, no
// explanatory paragraphs. Batch 6 adds the AI assistant and backup
// pages plus PWA (manifest + service worker + icons).
package web

import (
	"bytes"
	"context"
	"embed"
	"html/template"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/ai"
	"github.com/cpx8906115/Tesee/internal/archiveexec"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/backup"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/tools"
)

//go:embed templates static
var assets embed.FS

// Deps are the web UI dependencies.
type Deps struct {
	Store    *store.Store
	Settings *store.Settings
	Auth     *auth.Service
	Media    *mediaserver.Service
	// Scheduler backs GET /api/scheduler; nil = empty list.
	Scheduler *scheduler.Scheduler
	Version   string
	Started   time.Time
	// AI and Backup are optional: when nil they are constructed
	// here from Store/Settings so server wiring needs no change.
	AI     *ai.Service
	Backup *backup.Service
	// Tools is the subtitle-completion + 115 rapid-upload backend;
	// nil constructs the production service from Store/Settings.
	Tools *tools.Service
	// BackupDir overrides the default backup location
	// ($TESEA_DATA_DIR/backups, else ./data/backups).
	BackupDir string
	// status caches the DB-derived system-status payload
	// (singleflight, short TTL); set by Register.
	status *statusCache
	// disc caches TMDB trending results; set by Register.
	disc *discoverCache
}

var pages = map[string]string{
	"/":          "仪表盘",
	"/login":     "登录",
	"/setup":     "首次设置",
	"/discover":  "发现订阅",
	"/media":     "媒体库",
	"/item":      "详情",
	"/play":      "播放",
	"/libraries": "媒体库管理",
	"/subs":      "发现订阅",
	"/pt":        "PT",
	"/checkin":   "签到",
	"/tasks":     "归档任务",
	"/downloads": "下载",
	"/subtitles": "字幕补全",
	"/recognize": "识别测试",
	"/cache":     "直链缓存",
	"/rapid":     "115 秒传",
	"/records":   "记录",
	"/logs":      "全局日志",
	"/ai":        "AI 助手",
	"/backup":    "备份",
	"/settings":  "设置",
}

// jsAssets are the Web UI scripts in load order (split from the
// single app.js by page/function, 2026-12-15). They are classic
// scripts sharing one global scope: core (helpers/nav/shell/auth)
// first, router last; concatenation in this order equals the old
// app.js. shell.html, the asset fingerprint, precompression and
// the service-worker precache all derive from this one list.
var jsAssets = []string{
	"app-core.js", "app-dashboard.js", "app-media.js", "app-subs.js",
	"app-records.js", "app-settings.js", "app-tools.js", "app-router.js",
}

// fingerprintAssets are hashed (in this order — the order is
// part of the fingerprint) into the asset version so a redeploy
// busts browser + service-worker caches (stale nav bug,
// 2026-12-14). Icons + manifest included (2026-12-15 A组): they
// are referenced with ?v=<fingerprint> everywhere (shell,
// manifest, SW precache, JS brand/auth imgs), so an icon change
// must bust the immutable cache too. The fingerprint /
// precompression / ETag mechanics are shared with the media web
// UI in core/httpx (StaticAssets).
func fingerprintAssets() []string {
	out := make([]string, 0, len(jsAssets)+8)
	for _, name := range jsAssets {
		out = append(out, "static/"+name)
	}
	return append(out, "static/app.css", "static/sw.js", "templates/shell.html",
		"static/manifest.webmanifest", "static/icons/favicon-32.png",
		"static/icons/apple-touch-icon.png", "static/icons/icon-192.png",
		"static/icons/icon-512.png", "static/icons/icon-maskable-512.png")
}

// Register mounts static assets, page shells and web APIs on mux.
func Register(mux *http.ServeMux, d Deps) {
	// Shared static layer (core/httpx): fingerprint +
	// precompressed gzip variants of the big text assets (built
	// once here instead of recompressing per request) + ETag/304.
	staticAssets := httpx.NewStaticAssets(assets, fingerprintAssets(),
		append(append([]string{}, jsAssets...), "app.css"))
	assetV := staticAssets.Version
	tmpl := template.Must(template.ParseFS(assets, "templates/shell.html"))
	mux.Handle("GET /static/", staticAssets.Handler())
	for path, title := range pages {
		p := path
		pattern := "GET " + p
		if p == "/" {
			pattern = "GET /{$}"
		}
		// Pre-render the shell once: it depends only on
		// title/page/version/asset fingerprint.
		var shell bytes.Buffer
		_ = tmpl.Execute(&shell, map[string]any{
			"Title": title, "Page": strings.TrimPrefix(p, "/"),
			"Version": d.Version, "AssetV": assetV, "Scripts": jsAssets,
		})
		shellBytes := shell.Bytes()
		shellETag := staticAssets.ETag("shell" + p)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			httpx.ServeETagged(w, r, shellETag,
				"text/html; charset=utf-8", "no-cache", shellBytes)
		})
	}
	// PWA: manifest and service worker at root scope (the worker
	// must sit at / to control the whole origin).
	serveAsset := func(name, contentType, cache string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, err := assets.ReadFile("static/" + name)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Cache-Control", cache)
			if name == "sw.js" {
				w.Header().Set("Service-Worker-Allowed", "/")
				raw = []byte(strings.ReplaceAll(string(raw), "__ASSET_V__", assetV))
			}
			if name == "manifest.webmanifest" {
				raw = []byte(strings.ReplaceAll(string(raw),
					".png\"", ".png?v="+assetV+"\""))
			}
			_, _ = w.Write(raw)
		}
	}
	mux.HandleFunc("GET /manifest.webmanifest",
		serveAsset("manifest.webmanifest", "application/manifest+json", "public, max-age=3600"))
	mux.HandleFunc("GET /sw.js",
		serveAsset("sw.js", "text/javascript; charset=utf-8", "no-cache"))

	if d.status == nil {
		d.status = &statusCache{}
	}
	if d.disc == nil {
		d.disc = &discoverCache{}
	}
	d.registerAPI(mux)

	// AI assistant + backup APIs (batch 6): admin-only, like
	// the rest of the :8220 management surface.
	if d.Store != nil && d.Settings != nil && d.Auth != nil {
		// Archive orphan reconciliation (repair/cleanup/dismiss).
		archiveexec.RegisterOrphanAdmin(mux, d.Auth.RequireAdmin,
			d.Store, d.Settings)
		aiSvc := d.AI
		if aiSvc == nil {
			opts := ai.Options{}
			if d.Media != nil {
				media := d.Media
				opts.ScanLibrary = func(ctx context.Context, libraryID int64) error {
					go func() {
						defer logx.Recover(nil, "ai-scan-library")
						scanCtx, cancel := context.WithTimeout(
							context.Background(), 30*time.Minute)
						defer cancel()
						_, _ = media.ScanLibrary(scanCtx, libraryID,
							mediaserver.ScanOptions{Scrape: true})
					}()
					return nil
				}
			}
			aiSvc = ai.New(d.Store, d.Settings, opts)
		}
		aiSvc.RegisterAdmin(mux, d.Auth.RequireAdmin)

		backupSvc := d.Backup
		if backupSvc == nil {
			dir := d.BackupDir
			if dir == "" {
				dataDir := os.Getenv("TESEA_DATA_DIR")
				if dataDir == "" {
					dataDir = "./data"
				}
				dir = filepath.Join(dataDir, "backups")
			}
			backupSvc = backup.New(d.Store, d.Settings, backup.Options{
				Dir: dir, Version: d.Version,
			})
		}
		backupSvc.RegisterAdmin(mux, d.Auth.RequireAdmin)

		// Subtitle completion + 115 rapid upload execution backend
		// (write-gated inside; see internal/tools).
		toolsSvc := d.Tools
		if toolsSvc == nil {
			toolsSvc = tools.New(d.Store, d.Settings, tools.Options{})
		}
		toolsSvc.RegisterAdmin(mux, d.Auth.RequireAdmin)
	}
}
