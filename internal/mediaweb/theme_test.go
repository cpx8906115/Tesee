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
