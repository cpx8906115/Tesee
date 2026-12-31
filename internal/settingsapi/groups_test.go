package settingsapi

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// D3: server SettingGroups (reset/export) must name the same
// keys as the 8220 page groups, or reset would miss/extra keys.
func TestSettingGroupsMatchFrontend(t *testing.T) {
	raw, err := os.ReadFile("../web/static/app-settings.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	start := strings.Index(js, "const SETTING_GROUPS=[")
	end := strings.Index(js[start:], "];")
	if start < 0 || end < 0 {
		t.Fatal("SETTING_GROUPS not found")
	}
	block := js[start : start+end]
	keyRe := regexp.MustCompile(`'([a-z][a-z0-9_]+)'`)
	frontend := map[string]bool{}
	for _, m := range keyRe.FindAllStringSubmatch(block, -1) {
		frontend[m[1]] = true
	}
	// Slugs/section names are not keys; drop known non-keys.
	for _, nonKey := range []string{"general", "notify", "appearance",
		"media", "cloud", "sources", "subs", "wash", "general-config",
		"checkin-pt", "system"} {
		delete(frontend, nonKey)
	}
	// SUBS_KEYS (wash page) + special-rendered keys.
	if i := strings.Index(js, "const SUBS_KEYS=new Set(["); i >= 0 {
		j := strings.Index(js[i:], "]);")
		for _, m := range keyRe.FindAllStringSubmatch(js[i:i+j], -1) {
			frontend[m[1]] = true
		}
	}
	for _, k := range []string{"p115_cookie", "guangya_session",
		"ui_theme", "ui_dark_style", "ui_color_style",
		"guest_enabled", "guest_username"} {
		frontend[k] = true
	}
	server := map[string]bool{}
	for slug, keys := range SettingGroups {
		for _, k := range keys {
			if server[k] {
				t.Errorf("key %s in two server groups", k)
			}
			server[k] = true
			if _, ok := lookup(k); !ok {
				t.Errorf("group %s key %s not in whitelist", slug, k)
			}
		}
	}
	for k := range frontend {
		if !server[k] {
			t.Errorf("frontend key %s missing from server groups", k)
		}
	}
	for k := range server {
		if !frontend[k] {
			t.Errorf("server group key %s not on frontend", k)
		}
	}
}
