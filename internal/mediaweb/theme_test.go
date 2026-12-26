package mediaweb

import (
	"context"
	"strings"
	"testing"
)

// 8320 follows the appearance theme saved on :8220: defaults
// when settings are unavailable, and the static shell carries
// the injection placeholder plus light/deepblue/vivid CSS.
func TestThemeSettingsDefaults(t *testing.T) {
	mode, dark, color := Deps{}.themeSettings(context.Background())
	if mode != "dark" || dark != "deepblack" || color != "amber" {
		t.Fatalf("defaults = %s/%s/%s", mode, dark, color)
	}
}

func TestThemeStaticShell(t *testing.T) {
	index, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/*__TESEA_THEME__*/", `data-theme="dark"`, "tesea-theme"} {
		if !strings.Contains(string(index), want) {
			t.Errorf("index.html missing %q", want)
		}
	}
	css, err := staticFS.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`html[data-theme="light"]`,
		`html[data-theme="dark"][data-dark-style="deepblue"]`,
		`html[data-color-style="vivid"]`,
	} {
		if !strings.Contains(string(css), want) {
			t.Errorf("app.css missing %q", want)
		}
	}
	js, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), "/api/theme") {
		t.Error("app.js missing theme refresh")
	}
}

// UI 美化 A+B+C (2026-12-26): amber tokens + radius tiers are
// shared by 8320/8360, 8360 follows the 8320 theme via the
// same injection placeholder, and no backdrop blur sneaks in
// (Feiniu WKWebView ghosting).
func TestBeautyTokensAndMusicTheme(t *testing.T) {
	css, err := staticFS.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"--accent:#f2a93b", "--r-sm:12px", "--r-md:16px",
		"--r-lg:20px", "--r-pill:999px", "--fs-title:28px",
		".tab-indicator", ".back-top", ".filter-more-btn",
	} {
		if !strings.Contains(string(css), want) {
			t.Errorf("8320 app.css missing %q", want)
		}
	}
	if strings.Contains(string(css), "backdrop-filter:blur") {
		t.Error("8320 app.css must not use backdrop-filter blur")
	}
	music, err := staticFS.ReadFile("static/music.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"/*__TESEA_THEME__*/", "/api/theme", "--accent:#f2a93b",
		"--r-sm:12px", "--r-pill:999px", `id="tabbar"`,
		"now-cover", "confirmSheet",
	} {
		if !strings.Contains(string(music), want) {
			t.Errorf("music.html missing %q", want)
		}
	}
	if strings.Contains(string(music), "backdrop-filter:blur") {
		t.Error("music.html must not use backdrop-filter")
	}
}
