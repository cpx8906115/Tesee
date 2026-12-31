package mediaweb

// C3 PWA 三端统一（0.11.2-dev）：8320/8360 与 8220 同一套
// 图标（static/icons 与 internal/web/static/icons 字节一致，
// c_round_test 断言防漂移）、同 manifest 形状、同主题色
// #0a0c10、图标版本统一 ?v=<Version>（8220 同规则）。
// 此前 8320 只有 data: SVG favicon、8360 无图标/manifest，
// 加到主屏幕三端长得不一样。无 service worker：8320/8360
// 是观看面，离线缓存媒体壳收益低且有陈旧壳风险，只做
// 可安装图标（manifest display standalone）。

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// pwaManifest builds the per-surface manifest. name differs
// （媒体/音乐） so home-screen icons are tellable apart; icons,
// theme and version query are identical across the three ends.
func (d Deps) pwaManifest(name, description string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := d.Version
		if v == "" {
			v = "dev"
		}
		icon := func(file, sizes, purpose string) map[string]string {
			return map[string]string{
				"src":   "/static/icons/" + file + "?v=" + v,
				"sizes": sizes, "type": "image/png", "purpose": purpose,
			}
		}
		body, _ := json.Marshal(map[string]any{
			"name": name, "short_name": name,
			"description": description, "lang": "zh-CN",
			"start_url": "/", "scope": "/", "display": "standalone",
			"orientation":      "any",
			"background_color": "#0a0c10", "theme_color": "#0a0c10",
			"icons": []map[string]string{
				icon("icon-192.png", "192x192", "any"),
				icon("icon-512.png", "512x512", "any"),
				icon("icon-maskable-512.png", "512x512", "maskable"),
			},
		})
		w.Header().Set("Content-Type", "application/manifest+json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(body)
	}
}

// pwaIcons serves the shared icon set on :8360 (which has no
// /static/ tree of its own; :8320 serves the same files via
// its static layer). Whitelist only — no directory walking.
var pwaIconNames = map[string]bool{
	"favicon-32.png": true, "apple-touch-icon.png": true,
	"icon-192.png": true, "icon-512.png": true,
	"icon-maskable-512.png": true,
}

func (d Deps) pwaIcon(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !pwaIconNames[name] {
		d.notFound("音乐 8360", 8360)(w, r)
		return
	}
	raw, err := staticFS.ReadFile("static/icons/" + name)
	if err != nil {
		// Clean checkouts ship icons as .b64 only (binary-safe
		// snapshot); Docker decodes them at build time, but a
		// source run must not 404 the PWA icons.
		enc, encErr := staticFS.ReadFile("static/icons/" + name + ".b64")
		if encErr != nil {
			http.NotFound(w, r)
			return
		}
		raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(enc)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", "image/png")
	if strings.TrimSpace(r.URL.Query().Get("v")) != "" {
		// Versioned URL (?v=<Version>, same on all three ends):
		// immutable until the next version bump.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	_, _ = w.Write(raw)
}
