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
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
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
	// douban is the shared Douban rexxar client (rate limit +
	// caches); set by Register.
	douban *doubanClient
}

var pages = map[string]string{
	"/":                 "仪表盘",
	"/login":            "登录",
	"/setup":            "首次设置",
	"/discover":         "发现",
	"/media":            "媒体库",
	"/item":             "详情",
	"/play":             "播放",
	"/libraries":        "媒体库管理",
	"/subs":             "订阅",
	"/pt":               "PT",
	"/checkin":          "签到",
	"/tasks":            "归档刮削",
	"/downloads":        "下载",
	"/subtitles":        "字幕补全",
	"/recognize":        "识别测试",
	"/cache":            "永久缓存",
	"/plugins":          "插件",
	"/search":           "搜索",
	"/meta-weight":      "权重洗版",
	"/archive-settings": "归档配置",
	"/files":            "文件管理",
	"/rapid":            "115 秒传",
	"/records":          "记录",
	"/logs":             "日志",
	"/ai":               "AI 助手",
	"/backup":           "备份",
	"/settings":         "设置",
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

// pageScripts maps each page to the page files it needs between
// core and router (per-page loading, 2026-12-20 A组6: every shell
// used to load all 8 files, ~290K raw / ~98K gzip, even /login).
// Cross-file dependencies were audited per page function:
//   - app-subs pages (subs/pt/checkin) call settingRow /
//     saveSettingsIn / parseBoolSetting from app-settings.js.
//   - app-tools plugins/meta-weight/archive-settings call
//     parseBoolSetting from app-settings.js; the other tools
//     pages only need core.
//   - settings/extensionsStatusCard and authPage live in
//     app-settings.js / app-core.js respectively; discover is
//     a redirect-only page in app-tools.js, /extensions is a
//     server-side redirect (Register) with no shell at all.
//
// When in doubt a page carries one file too many rather than
// white-screening; unknown pages fall back to the full set.
// The service worker still precaches every file (sw.js SHELL),
// so page switches and offline use keep working; app.css stays
// one file (immutable-cached, ~22K gzip once — splitting risks
// cascade order for negligible gain).
var pageScripts = map[string][]string{
	"/":                 {"app-dashboard.js"},
	"/login":            {},
	"/setup":            {},
	"/discover":         {"app-tools.js"},
	"/media":            {"app-media.js"},
	"/item":             {"app-media.js"},
	"/play":             {"app-media.js"},
	"/libraries":        {"app-media.js"},
	"/subs":             {"app-subs.js", "app-settings.js"},
	"/pt":               {"app-subs.js", "app-settings.js"},
	"/checkin":          {"app-subs.js", "app-settings.js"},
	"/tasks":            {"app-tools.js"},
	"/downloads":        {"app-records.js"},
	"/subtitles":        {"app-tools.js"},
	"/recognize":        {"app-tools.js"},
	"/cache":            {"app-tools.js"},
	"/plugins":          {"app-settings.js", "app-tools.js"},
	"/search":           {"app-tools.js"},
	"/meta-weight":      {"app-settings.js", "app-tools.js"},
	"/archive-settings": {"app-settings.js", "app-tools.js"},
	"/files":            {"app-tools.js"},
	"/rapid":            {"app-tools.js"},
	"/records":          {"app-records.js"},
	"/logs":             {"app-records.js"},
	"/ai":               {"app-tools.js"},
	"/backup":           {"app-tools.js"},
	"/settings":         {"app-settings.js"},
}

// scriptsForPage returns the shell scripts for path in jsAssets
// load order: core first, router last. Unknown pages get the
// full set (never a subset that might miss the page function).
func scriptsForPage(path string) []string {
	extra, ok := pageScripts[path]
	if !ok {
		return append([]string{}, jsAssets...)
	}
	want := map[string]bool{"app-core.js": true, "app-router.js": true}
	for _, name := range extra {
		want[name] = true
	}
	out := make([]string, 0, len(extra)+2)
	for _, name := range jsAssets {
		if want[name] {
			out = append(out, name)
		}
	}
	return out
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
	// A6: /extensions was a dead shell (no nav entry, JS-only
	// redirect to the settings 内置扩展 card). Keep old links
	// working with a plain server redirect, no page/scripts.
	mux.HandleFunc("GET /extensions", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/settings?group=extensions", http.StatusFound)
	})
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
			"Version": d.Version, "AssetV": assetV, "Scripts": scriptsForPage(p),
		})
		shellBytes := shell.Bytes()
		shellETag := staticAssets.ETag("shell" + p)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// B2: inject the public_url origin (__teseaAdminURL)
			// so endBase() can derive sibling ends behind a
			// reverse proxy, same as the 8320/8360 shells.
			// ETag varies with it; settings reads are cached.
			origin := ""
			if d.Settings != nil {
				v, _ := d.Settings.Get(r.Context(), "public_url", "")
				origin = httpx.ParseAdminOrigin(v)
			}
			if origin == "" {
				httpx.ServeETagged(w, r, shellETag,
					"text/html; charset=utf-8", "no-cache", shellBytes)
				return
			}
			originJSON, _ := json.Marshal(origin)
			body := bytes.Replace(shellBytes,
				[]byte(`window.__teseaAdminURL="";`),
				[]byte("window.__teseaAdminURL="+string(originJSON)+";"), 1)
			sum := sha256.Sum256([]byte(origin))
			etag := strings.TrimSuffix(shellETag, `"`) + "-" +
				hex.EncodeToString(sum[:])[:8] + `"`
			httpx.ServeETagged(w, r, etag,
				"text/html; charset=utf-8", "no-cache", body)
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
				// C3: icon version unified ?v=<Version> on
				// 8220/8320/8360 (JS/CSS keep the asset fingerprint).
				raw = []byte(strings.ReplaceAll(string(raw),
					"__TESEA_VERSION__", d.Version))
			}
			if name == "manifest.webmanifest" {
				raw = []byte(strings.ReplaceAll(string(raw),
					".png\"", ".png?v="+d.Version+"\""))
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
	if d.douban == nil {
		d.douban = newDoubanClient()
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
