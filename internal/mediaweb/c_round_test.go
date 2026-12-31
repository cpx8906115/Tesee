package mediaweb

// C轮 UI 一致性 (2026-12-30, 0.11.2-dev) guards:
// C1 8360 icons are the same SVG set as 8320, no Unicode
// symbol glyphs; C2 empty/error states carry guidance and
// never mislabel (403 vs network, lyrics error vs empty);
// C3 PWA icons/manifest/theme/icon-version unified across
// 8220/8320/8360; C4 8320/8360 explanations behind the i
// toggle (risk copy stays visible); C5 cross-end pills on
// all three ends (390px audit covers rendering).

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// C1: no Unicode icon glyphs left in the music shell, and the
// shared paths match 8320's ICONS verbatim for the overlap.
func TestCRoundMusicSVGIcons(t *testing.T) {
	music := readStatic(t, "static/music.html")
	for _, glyph := range []string{"♪", "⇄", "⏮", "▶", "⏭", "↻", "☰",
		"⌂", "▦", "◎", "♥", "♡", "⚙", "⏻", "⏸", "‹", "↑"} {
		if strings.Contains(music, glyph) {
			t.Errorf("music.html still uses Unicode icon %q (C1: SVG set)", glyph)
		}
	}
	app := readStatic(t, "static/app.js") +
		readStatic(t, "static/index.html")
	for _, path := range []string{
		"M9 18V5l12-2v13",                  // music note
		"M12 20.5s-7.5-4.6-9.3-9",          // heart
		"M8 5.5v13l11-6.5z",                // play
		"M6 5h2v14H6zM20 5.5v13L9.5 12z",   // prev
		"M16 5h2v14h-2zM4 5.5v13L14.5 12z", // next
		"M3 10.5 12 3l9 7.5",               // home
	} {
		if !strings.Contains(music, path) || !strings.Contains(app, path) {
			t.Errorf("shared icon path %q missing on 8320 or 8360", path)
		}
	}
	for _, want := range []string{"const ICONS={", "'heartFill'",
		"icon('pause')", "icon('repeat')", "icon('gear')", "icon('power')"} {
		if !strings.Contains(music, want) {
			t.Errorf("music.html missing %q", want)
		}
	}
}

// C2: guidance + no mislabels.
func TestCRoundEmptyErrorGuidance(t *testing.T) {
	music := readStatic(t, "static/music.html")
	for _, want := range []string{
		"'还没有收藏单曲'", "emptyState('暂无专辑'",
		"e.status===403", "仅管理员可看音乐设置",
		"歌词加载失败，稍后重开歌词重试", "暂无歌词",
		"播放列表是空的", "收藏失败：",
	} {
		if !strings.Contains(music, want) {
			t.Errorf("music.html missing C2 copy %q", want)
		}
	}
	if strings.Contains(music, "'<div class=\"empty\">无结果</div>'") ||
		strings.Contains(music, "box.innerHTML='<div>无歌词</div>'") {
		t.Error("music.html still has bare/mislabelled empty state")
	}
	app := readStatic(t, "static/app.js") +
		readStatic(t, "static/index.html")
	if strings.Contains(app, "emptyHTML('合集是空的', '')") ||
		strings.Contains(app, "emptyHTML(emptyTitle, '')") {
		t.Error("8320 empty state without guidance remains")
	}
	core := webStatic(t, "app-core.js")
	if !strings.Contains(core, "empty-state-sub") {
		t.Error("8220 emptyState must support a guidance sub-line")
	}
}

// C3: identical icon bytes, unified theme + icon version.
func TestCRoundPWAUnified(t *testing.T) {
	for _, name := range []string{"favicon-32.png", "apple-touch-icon.png",
		"icon-192.png", "icon-512.png", "icon-maskable-512.png"} {
		a := iconBytes(t, filepath.Join("static", "icons", name))
		b := iconBytes(t, filepath.Join("..", "web", "static", "icons", name))
		if !bytes.Equal(a, b) {
			t.Errorf("icon %s differs between 8220 and 8320/8360", name)
		}
	}
	// Manifest handlers: same shape/theme/version, per-end name.
	d := Deps{Version: "0.11.2-dev"}
	for _, tc := range []struct{ name, desc string }{
		{"Tesea 媒体", "电影、剧集与合集观看"},
		{"Tesea 音乐", "专辑、歌手与单曲播放"},
	} {
		rec := httptest.NewRecorder()
		d.pwaManifest(tc.name, tc.desc)(rec,
			httptest.NewRequest("GET", "/manifest.webmanifest", nil))
		if rec.Code != 200 {
			t.Fatalf("%s manifest: %d", tc.name, rec.Code)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if raw["name"] != tc.name || raw["theme_color"] != "#0a0c10" ||
			raw["background_color"] != "#0a0c10" || raw["display"] != "standalone" {
			t.Errorf("%s manifest = %v", tc.name, raw)
		}
		icons, _ := raw["icons"].([]any)
		if len(icons) != 3 {
			t.Fatalf("%s icons = %v", tc.name, icons)
		}
		for _, ic := range icons {
			src, _ := ic.(map[string]any)["src"].(string)
			if !strings.HasSuffix(src, "?v=0.11.2-dev") {
				t.Errorf("%s icon src %q not version-unified", tc.name, src)
			}
		}
	}
	// 8360 icon route: whitelist + immutable when versioned.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /static/icons/{name}", d.pwaIcon)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/static/icons/icon-192.png?v=0.11.2-dev")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 ||
		!strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("8360 icon: %d %q", resp.StatusCode,
			resp.Header.Get("Cache-Control"))
	}
	resp, err = http.Get(srv.URL + "/static/icons/evil.png")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Error("8360 icon whitelist bypassed")
	}
	// Shells + 8220 references all carry the unified version.
	for _, f := range []string{"static/index.html", "static/music.html"} {
		src := readStatic(t, f)
		for _, want := range []string{`rel="manifest"`,
			"favicon-32.png?v=__TESEA_VERSION__",
			"apple-touch-icon.png?v=__TESEA_VERSION__",
			"apple-mobile-web-app-title"} {
			if !strings.Contains(src, want) {
				t.Errorf("%s missing PWA %q", f, want)
			}
		}
	}
	shell := readStatic(t, filepath.Join("..", "web", "templates", "shell.html"))
	if !strings.Contains(shell, "favicon-32.png?v={{.Version}}") {
		t.Error("8220 shell icon version must be {{.Version}} (C3)")
	}
	manifest := webStatic(t, "manifest.webmanifest")
	if !strings.Contains(manifest, `"theme_color":"#0a0c10"`) ||
		strings.Contains(manifest, "#0b1220") {
		t.Error("8220 manifest theme not unified to #0a0c10")
	}
	// Themed shell substitutes the version placeholder.
	s := newThemedShell("8360", "", []byte("x?v=__TESEA_VERSION__"))
	s.version = "0.11.2-dev"
	v := s.variant("dark", "deepblack", "amber", "")
	if !strings.Contains(string(v.raw), "x?v=0.11.2-dev") ||
		!strings.Contains(v.etag, "0.11.2-dev") {
		t.Errorf("shell version substitution: %s etag %s", v.raw, v.etag)
	}
}

// C4: explanations behind i on 8320/8360; risk copy visible.
func TestCRoundInfoToggle(t *testing.T) {
	app := readStatic(t, "static/app.js") +
		readStatic(t, "static/index.html")
	music := readStatic(t, "static/music.html")
	for _, src := range []string{app, music} {
		if !strings.Contains(src, "info-btn") ||
			!strings.Contains(src, "infoNote(") {
			t.Error("info toggle missing on 8320 or 8360")
		}
	}
	// Long explanatory paragraphs no longer render bare.
	for _, gone := range []string{
		`<p class="set-note">本地选择优先于管理端主题`,
		`<p class="set-note">订阅、归档、网盘等完整管理仍在`,
		"这里只做巡检展示。补集请到 Tesea 管理（8220）的订阅里处理，本页不会自动订阅。</p>",
	} {
		if strings.Contains(app, gone) {
			t.Errorf("8320 explanation not folded into i: %q", gone[:40])
		}
	}
	if strings.Contains(music, `<div class="meta">已收进管理端设置中心`) {
		t.Error("8360 settings explanation not folded into i")
	}
	// Risk copy stays visible (not behind i).
	if !strings.Contains(app, "明文只在创建时显示一次，请立即复制保存。") {
		t.Error("API key one-time-plaintext warning must stay visible")
	}
}

// C5 (static half): end pills present on all three ends with
// same-page assign; the 390px audit asserts rendering/links.
func TestCRoundCrossEndPills(t *testing.T) {
	ends := map[string]string{
		"8220": webStatic(t, "app-core.js"),
		"8320": readStatic(t, "static/app.js"),
		"8360": readStatic(t, "static/music.html"),
	}
	for name, src := range ends {
		for _, port := range []string{"8220", "8320", "8360", "8420"} {
			if !strings.Contains(src, port) {
				t.Errorf("%s end switch missing port %s", name, port)
			}
		}
		if !strings.Contains(src, "location.assign") {
			t.Errorf("%s end switch must same-page assign", name)
		}
		if strings.Contains(src, "end-pill") &&
			strings.Contains(src, `target="_blank"`) &&
			strings.Contains(src, "data-end-port") {
			t.Errorf("%s end pills must not open new tabs", name)
		}
	}
}

// iconBytes reads an icon PNG, falling back to the .b64 copy
// that clean checkouts ship (icons are binary; the snapshot
// push only carries UTF-8, Docker decodes at build time).
func iconBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err == nil {
		return raw
	}
	enc, err := os.ReadFile(path + ".b64")
	if err != nil {
		t.Fatal(err)
	}
	raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(enc)))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
