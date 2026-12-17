package web_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/web"
)

func newWebServer(t *testing.T) (*httptest.Server, *http.Client, *mediaserver.Service) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	media := mediaserver.New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	authSvc := auth.New(st, false)
	mux.HandleFunc("POST /api/auth/setup", authSvc.HandleSetup)
	mux.Handle("GET /api/auth/me", authSvc.RequireAuth(http.HandlerFunc(authSvc.HandleMe)))
	media.RegisterAdmin(mux, authSvc.RequireAuth, authSvc.RequireAdmin)
	web.Register(mux, web.Deps{Store: st, Settings: settings, Auth: authSvc,
		Media: media, Version: server.Version, Started: time.Now()})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Post(srv.URL+"/api/auth/setup", "application/json",
		strings.NewReader(`{"username":"admin","password":"correct horse","remember":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("setup: %d", resp.StatusCode)
	}
	return srv, client, media
}

func getJSON(t *testing.T, c *http.Client, url string, v any) int {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if v != nil {
		_ = json.NewDecoder(resp.Body).Decode(v)
	}
	return resp.StatusCode
}

// jsSplitFiles mirrors web.jsAssets load order (app.js split by
// page/function, 2026-12-15): core first, router last.
var jsSplitFiles = []string{
	"app-core.js", "app-dashboard.js", "app-media.js", "app-subs.js",
	"app-records.js", "app-settings.js", "app-tools.js", "app-router.js",
}

// Classic scripts share one global scope: a duplicate top-level
// function definition silently overwrites the earlier one
// (discover's posterCard clobbered the media posterCard, making
// the dashboard wall render undefined cards, 2026-12-17).
func TestNoDuplicateJSFunctionDefs(t *testing.T) {
	re := regexp.MustCompile(`(?m)^(?:async )?function ([A-Za-z_$][A-Za-z0-9_$]*)`)
	seen := map[string]string{}
	for _, f := range jsSplitFiles {
		b, err := os.ReadFile(filepath.Join("static", f))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllSubmatch(b, -1) {
			name := string(m[1])
			if prev, dup := seen[name]; dup {
				t.Errorf("function %s defined in both %s and %s", name, prev, f)
			}
			seen[name] = f
		}
	}
}

func TestPagesAndStatic(t *testing.T) {
	srv, client, _ := newWebServer(t)
	for _, p := range []string{"/", "/login", "/setup", "/media", "/item", "/play",
		"/libraries", "/subs", "/pt", "/checkin", "/downloads", "/records",
		"/discover", "/tasks", "/subtitles", "/recognize", "/cache", "/rapid",
		"/logs", "/settings", "/static/app.css",
		"/static/app-core.js", "/static/app-dashboard.js",
		"/static/app-media.js", "/static/app-subs.js",
		"/static/app-records.js", "/static/app-settings.js",
		"/static/app-tools.js", "/static/app-router.js"} {
		resp, err := client.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(body) == 0 {
			t.Errorf("%s: %d, %d bytes", p, resp.StatusCode, len(body))
		}
	}
	// Sidebar 媒体库 jumps same-page to the media web UI (same
	// host, :8320 — in-app webviews swallow window.open('_blank'),
	// and the host-scoped session cookie carries the login);
	// library management stays reachable via 媒体库管理 (/libraries).
	resp2, err := client.Get(srv.URL + "/static/app-core.js")
	if err != nil {
		t.Fatal(err)
	}
	core, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	for _, want := range []string{"'media','媒体库','media:'",
		"'libraries','媒体库管理','/libraries'", ":8320", "location.assign(base+'/')"} {
		if !strings.Contains(string(core), want) {
			t.Errorf("app-core.js missing %q", want)
		}
	}
	if strings.Contains(string(core), "Tesea 播放") ||
		strings.Contains(string(core), "window.open('about:blank'") ||
		strings.Contains(string(core), "'media','媒体库','/media'") {
		t.Errorf("app-core.js still has the old media/Tesea nav entries")
	}
	// /media itself jumps to Tesea (媒体库换 Tesea): no local
	// wall with empty 今日推荐/合集/继续观看 placeholders —
	// collections/resume data lives in Tesea only.
	resp3, err := client.Get(srv.URL + "/static/app-media.js")
	if err != nil {
		t.Fatal(err)
	}
	mediaJS, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if !strings.Contains(string(mediaJS), "gotoMedia()") {
		t.Errorf("app-media.js mediaPage does not jump to Tesea")
	}
	for _, gone := range []string{"暂无合集", "暂无推荐", "暂无继续观看"} {
		if strings.Contains(string(mediaJS), gone) {
			t.Errorf("app-media.js still has empty placeholder %q", gone)
		}
	}
	// Unauthenticated API access is refused.
	resp, err := http.Get(srv.URL + "/api/system-status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("system-status unauth: %d", resp.StatusCode)
	}
}

func TestWebAPIs(t *testing.T) {
	srv, client, media := newWebServer(t)
	ctx := context.Background()

	// Seed a small library: one movie (two versions), one series.
	root := t.TempDir()
	for name, content := range map[string]string{
		"Film (2020) {tmdb-42}.mp4":       "movie-bytes-v1",
		"Film (2020) {tmdb-42} 2160p.mp4": "movie-bytes-v2-longer",
		"Show/Season 1/Show S01E01.mp4":   "ep1",
		"Show/Season 1/Show S01E02.mp4":   "ep2",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := media.CreateLibrary(ctx, "电影", mediaserver.LibraryMixed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := media.AddRoot(ctx, lib.ID, root); err != nil {
		t.Fatal(err)
	}
	if _, err := media.ScanLibrary(ctx, lib.ID, mediaserver.ScanOptions{}); err != nil {
		t.Fatal(err)
	}

	var status map[string]any
	if code := getJSON(t, client, srv.URL+"/api/system-status", &status); code != 200 {
		t.Fatalf("system-status: %d", code)
	}
	if status["version"] == nil || status["items"] == nil {
		t.Fatalf("system-status payload: %v", status)
	}
	// Topbar badges （今日播放/待处理） ride on system-status.
	if status["today_play"] == nil || status["pending_total"] == nil {
		t.Fatalf("system-status badge fields: %v", status)
	}
	for _, p := range []string{"/api/records", "/api/records?kind=unlock",
		"/api/logs", "/api/downloads"} {
		var rows []any
		if code := getJSON(t, client, srv.URL+p, &rows); code != 200 {
			t.Errorf("%s: %d", p, code)
		}
	}

	// Find movie + episodes through the poster-wall API.
	var wall struct {
		Items []mediaserver.Item `json:"items"`
		Total int                `json:"total"`
	}
	getJSON(t, client, srv.URL+"/api/media/items?limit=50", &wall)
	var movie, series *mediaserver.Item
	for i := range wall.Items {
		switch wall.Items[i].Type {
		case mediaserver.ItemMovie:
			if movie == nil {
				movie = &wall.Items[i]
			}
		case mediaserver.ItemSeries:
			series = &wall.Items[i]
		}
	}
	if movie == nil || series == nil {
		t.Fatalf("wall items: %+v", wall.Items)
	}
	if series.EpisodeCount != 2 || series.UnplayedCount != 2 {
		t.Errorf("badge counts: ep=%d unplayed=%d", series.EpisodeCount, series.UnplayedCount)
	}

	var versions []mediaserver.Item
	url := srv.URL + "/api/media/items/" + itoa(movie.ID) + "/versions"
	if code := getJSON(t, client, url, &versions); code != 200 || len(versions) != 2 {
		t.Fatalf("versions: %d, %d entries", code, len(versions))
	}

	// Stream with Range, then progress + played.
	req, _ := http.NewRequest("GET", srv.URL+"/api/media/items/"+itoa(movie.ID)+"/stream", nil)
	req.Header.Set("Range", "bytes=0-3")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || len(body) != 4 {
		t.Fatalf("stream range: %d, %q", resp.StatusCode, body)
	}
	resp, err = client.Post(srv.URL+"/api/media/items/"+itoa(movie.ID)+"/progress",
		"application/json", strings.NewReader(`{"position_ticks":50000000,"event":"start"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("progress: %d", resp.StatusCode)
	}

	// Play-record clear: dry-run count, then clear (not gated on
	// cloud_write_enabled, which is unset/off in this test).
	var dry struct {
		Count int64 `json:"count"`
	}
	resp, err = client.Post(srv.URL+"/api/records/clear?kind=play&dry_run=1",
		"application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&dry)
	resp.Body.Close()
	if resp.StatusCode != 200 || dry.Count < 1 {
		t.Fatalf("clear dry-run: %d count=%d", resp.StatusCode, dry.Count)
	}
	var cleared struct {
		Cleared int64 `json:"cleared"`
	}
	resp, err = client.Post(srv.URL+"/api/records/clear?kind=play",
		"application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&cleared)
	resp.Body.Close()
	if resp.StatusCode != 200 || cleared.Cleared != dry.Count {
		t.Fatalf("clear play: %d cleared=%d want %d",
			resp.StatusCode, cleared.Cleared, dry.Count)
	}
	var playRows []any
	if code := getJSON(t, client, srv.URL+"/api/records?kind=play", &playRows); code != 200 || len(playRows) != 0 {
		t.Fatalf("play records after clear: %d rows=%d", code, len(playRows))
	}
	resp, err = client.Post(srv.URL+"/api/records/clear?kind=bogus",
		"application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("clear bogus kind: %d", resp.StatusCode)
	}

	// Next episode chain.
	var eps struct {
		Items []mediaserver.Item `json:"items"`
	}
	getJSON(t, client, srv.URL+"/api/media/items?type=episode&limit=10&sort=episode", &eps)
	if len(eps.Items) != 2 {
		t.Fatalf("episodes: %d", len(eps.Items))
	}
	var next mediaserver.Item
	if code := getJSON(t, client,
		srv.URL+"/api/media/items/"+itoa(eps.Items[0].ID)+"/next", &next); code != 200 ||
		next.EpisodeNo != 2 {
		t.Fatalf("next: %d %+v", code, next)
	}
	if code := getJSON(t, client,
		srv.URL+"/api/media/items/"+itoa(eps.Items[1].ID)+"/next", nil); code != 404 {
		t.Fatalf("next at end: %d", code)
	}
}

// Nav parity with Tesee (5 groups + standalone 设置， topbar
// search/theme/今日播放/待处理） in the 0.7.27 shell (desktop
// topnav + mobile tab bar/drawer), and no points anywhere
// (removed at the operator's request; must not come back).
func TestUIParityAssets(t *testing.T) {
	srv, client, _ := newWebServer(t)
	fetch := func(p string) string {
		resp, err := client.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	// Concatenated split scripts in load order = the old app.js;
	// shell must reference each with the asset fingerprint, in
	// order, so cache busting and global-scope order hold.
	var jsBuilder strings.Builder
	for _, name := range jsSplitFiles {
		jsBuilder.WriteString(fetch("/static/" + name))
	}
	js := jsBuilder.String()
	shell := fetch("/")
	lastScript := -1
	for _, name := range jsSplitFiles {
		i := strings.Index(shell, "/static/"+name+"?v=")
		if i < 0 || i < lastScript {
			t.Errorf("shell script %s missing, unfingerprinted, or out of order", name)
		}
		lastScript = i
	}
	if strings.Contains(shell, "/static/app.js") {
		t.Error("shell must not reference the retired single app.js")
	}
	groups := []string{"'概览'", "'追更'", "'归档'", "'播放'", "'工具'"}
	last := -1
	for _, g := range groups {
		i := strings.Index(js, g)
		if i < 0 || i < last {
			t.Errorf("nav group %s missing or out of order", g)
		}
		last = i
	}
	// Full Tesee nav entry set, in order.
	entries := []string{"仪表盘", "媒体库", "发现订阅", "PT", "签到", "记录",
		"归档任务", "历史", "下载", "字幕补全", "识别测试", "播放记录",
		"直链缓存", "媒体库管理", "115 秒传", "助手", "全局日志"}
	navStart := strings.Index(js, "const NAV=")
	navEnd := strings.Index(js[navStart:], "];") + navStart
	nav := js[navStart:navEnd]
	last = -1
	for _, e := range entries {
		i := strings.Index(nav, "'"+e+"'")
		if i < 0 || i < last {
			t.Errorf("nav entry %s missing or out of order", e)
		}
		last = i
	}
	if strings.Contains(nav, "'备份'") {
		t.Error("备份 must not be a nav entry (Tesee parity)")
	}
	for _, want := range []string{"nav-standalone", "设置", "今日播放", "待处理",
		"global-search", "theme-toggle", "drawer-status", "poster-wall-grid",
		"当前系统情况", "业务概览", "nav-icon", "data-group-dot",
		"discoverPage", "tasksPage", "subtitlesPage", "recognizePage",
		"cachePage", "rapidPage",
		// secondary menus + content parity with Tesee
		"SUBS_TABS", "发现订阅", "我的订阅", "renderDiscover", "/subs?tab=discover", "缺集扫描", "雷达", "追更设置", "PT_TABS", "站点设置",
		"RECORDS_TABS", "解锁记录", "RAPID_TABS", "秒传任务", "115 账号",
		"全库缺集扫描", "频道雷达", "订阅规则", "手动转存",
		"添加下载", "任务列表", "服务状态", "播放活动",
		"gotoMedia", "正在打开媒体库…",
		"补全记录", "一、规则解析结果", "二、TMDB 匹配结果",
		// settings centre form parity
		"settings-anchor-bar", "网盘账号", "115 网盘", "光鸭云盘", "123 云盘",
		"粘贴令牌", "测试连接", "已登录", "保存", "TMDB API Key",
		"每日解锁上限（0 暂停）", "机器人管理员 ID", "qB 地址", "saveSettingsIn", "管理员用户名", "当前密码", "确认新密码", "保存账户设置", "/api/auth/credentials"} {
		if !strings.Contains(js, want) {
			t.Errorf("split JS missing %q", want)
		}
	}
	for _, dead := range []string{"秒传码", "元数据回填", "扫码登录", "短信登录", "三、TMDB 匹配结果"} {
		if strings.Contains(js, dead) {
			t.Errorf("split JS still carries removed placeholder %q", dead)
		}
	}
	css := fetch("/static/app.css")
	for _, want := range []string{"single-layer stylesheet", ".topnav .nav a.active",
		".tabbar", "html[data-theme=\"light\"]",
		".biz-num{", "font-size:44px", ".poster-wall-grid",
		".toast-error", "body.drawer-open .sidebar"} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing %q", want)
		}
	}
	for _, dead := range []string{".media-grid", ".media-lib-card", ".nav-ext"} {
		if strings.Contains(css, dead) {
			t.Errorf("app.css still carries dead %s", dead)
		}
	}
	for name, body := range map[string]string{"js": js, "app.css": css, "shell": shell} {
		if strings.Contains(body, "栖"+"影") {
			t.Errorf("%s must not contain points UI", name)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
