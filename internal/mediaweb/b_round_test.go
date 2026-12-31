package mediaweb

// B轮四端衔接 (2026-12-30) static guards: cross-end deep
// links must ride the query string, never a cross-port hash
// (Feiniu in-app browser encodes a cross-port # as %23 and
// the server 404s); all three web ends share one endBase
// rule; 8360 login carries remember-me/TOTP/error reason/
// logout and its state rides the URL.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readStatic(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func webStatic(t *testing.T, name string) string {
	t.Helper()
	return readStatic(t, filepath.Join("..", "web", "static", name))
}

// B1: no cross-port hash deep links anywhere in shipped JS.
// Same-port hash routing (8320 #/item/..., 8220
// /settings#settings-group-...) stays legal; what is banned
// is building another end's URL with a # in it.
func TestBRoundNoCrossPortHash(t *testing.T) {
	files := map[string]string{
		"app-core.js":  webStatic(t, "app-core.js"),
		"app-media.js": webStatic(t, "app-media.js"),
		"app.js":       readStatic(t, "static/app.js"),
		"music.html":   readStatic(t, "static/music.html"),
	}
	banned := []*regexp.Regexp{
		// base + '/#/route' style cross-end construction
		regexp.MustCompile(`\+\s*'/#/|"\s*/#/'|\+"/#/`),
		// endBase/mediaBase/adminURL immediately followed by #
		regexp.MustCompile(`(endBase|mediaBase|adminURL|adminBase)\([^)]*\)\s*\+?\s*['"]#`),
		// hard-coded sibling port with a hash
		regexp.MustCompile(`:(8220|8320|8360|8420)/#`),
	}
	for name, src := range files {
		for _, re := range banned {
			if m := re.FindString(src); m != "" {
				t.Errorf("%s: cross-port hash deep link %q (B1: use ?route=)", name, m)
			}
		}
	}
	// The query protocol itself must exist on both sides.
	if !strings.Contains(files["app-core.js"], "?route=") ||
		!strings.Contains(files["app-core.js"], "gotoMediaRoute('/item/'") {
		t.Error("8220 deep link must use ?route=/item/{id}")
	}
	if !strings.Contains(files["app-media.js"], "gotoMediaRoute('/rules')") {
		t.Error("8220 rules deep link must use ?route=/rules")
	}
	if !strings.Contains(files["app.js"], "intakeQueryRoute") ||
		!strings.Contains(files["app.js"], "q.get('route')") {
		t.Error("8320 must intake ?route= into its hash router")
	}
}

// B2: one endBase rule on all three ends, keyed on the own
// canonical port + injected public_url.
func TestBRoundEndBaseUnified(t *testing.T) {
	ends := []struct{ name, src, own string }{
		{"8220", webStatic(t, "app-core.js"), "8220"},
		{"8320", readStatic(t, "static/app.js"), "8320"},
		{"8360", readStatic(t, "static/music.html"), "8360"},
	}
	for _, e := range ends {
		for _, want := range []string{
			"function endBase(port)",
			"location.port", "'" + e.own + "'",
			"window.__teseaAdminURL",
			"u.origin",
			"endBase(8220)", // settings/admin jumps go through it
		} {
			// 8220's own admin jump is the active pill; its
			// sibling jumps are 8320/8360.
			if e.own == "8220" && want == "endBase(8220)" {
				want = "endBase(8360)"
			}
			if !strings.Contains(e.src, want) {
				t.Errorf("%s endBase missing %q", e.name, want)
			}
		}
		// Exactly the two derivations inside endBase itself
		// (direct port + no-public_url fallback).
		if n := strings.Count(e.src, "location.hostname}:${port}"); n != 2 {
			t.Errorf("%s: %d naive hostname:port derivations, want 2 (inside endBase)", e.name, n)
		}
	}
	// 8220 shell carries the injection placeholder.
	shell := readStatic(t, filepath.Join("..", "web", "templates", "shell.html"))
	if !strings.Contains(shell, `window.__teseaAdminURL="";`) {
		t.Error("8220 shell must carry __teseaAdminURL placeholder")
	}
}

// B3+B5+B6 (8360): remember-me 30d, TOTP step, server error
// reason, logout, offline-not-login, state URL, end pills on
// the login page too.
func TestBRoundMusicLoginAndState(t *testing.T) {
	src := readStatic(t, "static/music.html")
	for _, want := range []string{
		"记住我（30 天）", "remember:$('#remember').checked",
		"totp_code", "totp_required", "二次验证码",
		"e.data.totp_required", "loginErr",
		"已退出登录", "logoutBtn", "/api/auth/logout",
		"renderBootError", "err.network=true",
		"readStateURL", "syncStateURL", "popstate",
		"albumId", "endSwitchHTML()", "bindEndPills",
		"打开管理端设置中心（音乐组）",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("music.html missing %q", want)
		}
	}
	if strings.Contains(src, "textContent='登录失败'}") {
		t.Error("generic 登录失败 must not swallow the server reason")
	}
}

// B5 (8220): session expiry carries next, login returns
// there, open-redirect guard present.
func TestBRoundAdminNextReturn(t *testing.T) {
	src := webStatic(t, "app-core.js")
	for _, want := range []string{
		"/login?next=", "function safeNext()",
		"location.href=safeNext()", "记住我（30 天）",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app-core.js missing %q", want)
		}
	}
}

// B6: end pills visible on 8320 for non-admins too, and the
// settings landing copy names the 8220 settings centre.
func TestBRoundEndPillsAndSettingsCopy(t *testing.T) {
	src := readStatic(t, "static/app.js")
	if strings.Contains(src, "slot.hidden = !me.is_admin") {
		t.Error("8320 end pills must stay visible for non-admins (B6)")
	}
	for _, want := range []string{
		"设置中心（管理端 8220）",
		"打开管理端设置中心（常规设置组）",
		"settings?group=general",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
}
