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
	srv, client, media, _ := newWebServerStore(t)
	return srv, client, media
}

func newWebServerStore(t *testing.T) (*httptest.Server, *http.Client, *mediaserver.Service, *store.Store) {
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
	return srv, client, media, st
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

// Channel pages: the scan action is 更新资源 (not 保存设置 — it
// triggers a radar run, it saves nothing), and the read-only
// 频道库 page carries no 导入/导出/更新 buttons (2026-12-20).
func TestChannelPageButtons(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("static", "app-subs.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "scanBtn('保存设置')") {
		t.Errorf("app-subs.js still labels the radar scan 保存设置")
	}
	if !strings.Contains(src, "}else{\n    const row=el('div','btn-row');") {
		t.Errorf("app-subs.js channel-library button row is not gated to non-library")
	}
	if !strings.Contains(src, "/api/radar/channels/import") {
		t.Errorf("app-subs.js missing channel file import")
	}
}

// Subscription poster cards must respond to poster/title clicks
// (2026-12-26: 点海报没反应 — subPosterCard had no click binding
// at all, only the icon buttons worked).
func TestSubPosterCardClickOpensDetail(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("static", "app-subs.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{
		"posterWrap.onclick=()=>openSubDetail(s)",
		"c.querySelector('.media-card-title').onclick=()=>openSubDetail(s)",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app-subs.js missing %q", want)
		}
	}
}

// WebKit nulls ev.currentTarget once the click dispatch ends, so
// an async handler must capture the button synchronously before
// any await — reading ev.currentTarget after await api() threw
// "null is not an object (evaluating 'ev.currentTarget.dataset')"
// on the subscribe-search 订阅 button (2026-12-23).
func TestNoCurrentTargetAfterAwait(t *testing.T) {
	for _, f := range jsSplitFiles {
		b, err := os.ReadFile(filepath.Join("static", f))
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		for _, bad := range []string{
			"ev.currentTarget.dataset", "ev.currentTarget.textContent",
			"e.currentTarget.dataset", "e.currentTarget.textContent",
		} {
			if strings.Contains(src, bad) {
				t.Errorf("%s reads %s directly; capture const btn=ev.currentTarget before await", f, bad)
			}
		}
	}
	b, err := os.ReadFile(filepath.Join("static", "app-subs.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	clearAll := strings.Index(src, "clearBtn.onclick")
	capture := strings.Index(src[clearAll:], "const btn=ev.currentTarget")
	confirm := strings.Index(src[clearAll:], "await confirmModal")
	if clearAll < 0 || capture < 0 || confirm < 0 || capture > confirm {
		t.Errorf("clear-all handler must capture ev.currentTarget before awaiting confirmModal")
	}
}

func TestPagesAndStatic(t *testing.T) {
	srv, client, _ := newWebServer(t)
	for _, p := range []string{"/", "/login", "/setup", "/media", "/item", "/play",
		"/libraries", "/subs", "/pt", "/checkin", "/downloads", "/records",
		"/discover", "/tasks", "/subtitles", "/recognize", "/cache", "/rapid",
		"/logs", "/settings", "/plugins", "/extensions", "/search", "/meta-weight", "/archive-settings", "/files", "/static/app.css",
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
	for _, want := range []string{"'plugins','插件','/plugins'",
		"'libraries-sync','链接同步','/libraries?mode=sync'", "endBase(8320)", "location.assign(base+'/')"} {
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

	// Global-log one-click clear: dry-run counts finished
	// job/scan runs (the scan above left scan_runs), clear
	// removes exactly those, second dry-run is zero.
	var logDry struct {
		JobRuns  int64 `json:"job_runs"`
		ScanRuns int64 `json:"scan_runs"`
		Total    int64 `json:"total"`
	}
	resp, err = client.Post(srv.URL+"/api/logs/clear?dry_run=1",
		"application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&logDry)
	resp.Body.Close()
	if resp.StatusCode != 200 || logDry.ScanRuns < 1 ||
		logDry.Total != logDry.JobRuns+logDry.ScanRuns {
		t.Fatalf("logs clear dry-run: %d %+v", resp.StatusCode, logDry)
	}
	var logCleared struct {
		Total int64 `json:"total"`
	}
	resp, err = client.Post(srv.URL+"/api/logs/clear",
		"application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&logCleared)
	resp.Body.Close()
	if resp.StatusCode != 200 || logCleared.Total != logDry.Total {
		t.Fatalf("logs clear: %d total=%d want %d",
			resp.StatusCode, logCleared.Total, logDry.Total)
	}
	logDry = struct {
		JobRuns  int64 `json:"job_runs"`
		ScanRuns int64 `json:"scan_runs"`
		Total    int64 `json:"total"`
	}{}
	resp, err = client.Post(srv.URL+"/api/logs/clear?dry_run=1",
		"application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&logDry)
	resp.Body.Close()
	if resp.StatusCode != 200 || logDry.Total != 0 {
		t.Fatalf("logs clear second dry-run: %d %+v", resp.StatusCode, logDry)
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
	// Per-page loading (2026-12-20 A组6): the dashboard shell
	// carries core+dashboard+router only, fingerprinted, in
	// load order; the SW precache still lists every file.
	lastScript := -1
	for _, name := range []string{"app-core.js", "app-dashboard.js", "app-router.js"} {
		i := strings.Index(shell, "/static/"+name+"?v=")
		if i < 0 || i < lastScript {
			t.Errorf("shell script %s missing, unfingerprinted, or out of order", name)
		}
		lastScript = i
	}
	for _, name := range []string{"app-media.js", "app-subs.js",
		"app-records.js", "app-settings.js", "app-tools.js"} {
		if strings.Contains(shell, "/static/"+name) {
			t.Errorf("dashboard shell must not load %s (per-page scripts)", name)
		}
	}
	sw := fetch("/sw.js")
	for _, name := range jsSplitFiles {
		if !strings.Contains(sw, "/static/"+name+"?v=") {
			t.Errorf("sw.js precache missing %s", name)
		}
	}
	if strings.Contains(shell, "/static/app.js") {
		t.Error("shell must not reference the retired single app.js")
	}
	groups := []string{"'总览'", "'订阅'", "'链接'", "'归档'", "'系统'"}
	last := -1
	for _, g := range groups {
		i := strings.Index(js, g)
		if i < 0 || i < last {
			t.Errorf("nav group %s missing or out of order", g)
		}
		last = i
	}
	// Full nav entry set in Symedia group order （总览/订阅/链接/归档/系统）.
	// A1 (2026-12-26): 插件杂物间拆分——AI助手进总览、PT 进
	// 订阅（关闭时隐藏）、签到/备份进系统。
	// A2/A6/C1 (2026-12-26): 发现/电影/电视剧合并为发现一项
	// (电影/电视剧为发现页内 tab), 权重洗版/永久缓存降二级
	// (插件工具卡), 8220 通用配置改名归档配置.
	entries := []string{"仪表盘", "媒体库", "音乐", "AI助手", "插件", "日志",
		"发现", "搜索", "订阅日历", "我的订阅", "PT",
		"链接同步", "115网盘", "光鸭云盘", "添加同步",
		"归档刮削", "归档配置", "历史记录", "文件管理",
		"签到", "备份", "设置"}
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
	if strings.Contains(nav, "'扩展'") {
		t.Error("扩展 must not be a nav entry (merged into 设置)")
	}
	for _, gone := range []string{"subs-movie", "subs-tv", "'meta-weight'", "'cache'"} {
		if strings.Contains(nav, gone) {
			t.Errorf("nav must not carry %s as a primary entry (A2/A6)", gone)
		}
	}
	// 二级入口: 权重洗版/永久缓存 live on as plugin tool cards.
	for _, want := range []string{"['权重洗版','候选评分权重", "['永久缓存','播放永久缓存"} {
		if !strings.Contains(js, want) {
			t.Errorf("plugin secondary entry missing %q", want)
		}
	}
	// 归档配置搜索设置（分词/相似度/TMDB 持久化/阈值/缓存/
	// Cron 真接线）B1 (2026-12-26) 收进设置中心「归档配置」
	// 组一个编辑入口，功能页只留快捷跳锚点。C1: 8220 归档
	// 配置 / 8320 通用设置.
	// 手动同步 2026-12-20 按 用户 要求删除；115/光鸭登录
	// 入口恢复到侧栏+插件，深链设置网盘账号扫码区。
	for _, want := range []string{"'pan-p115','115网盘','/settings?pan=p115'",
		"'pan-guangya','光鸭云盘','/settings?pan=guangya'",
		"'archive-settings','归档配置','/archive-settings'"} {
		if !strings.Contains(nav, want) {
			t.Errorf("nav entry %s missing (Symedia sidebar screenshot)", want)
		}
	}
	for _, want := range []string{"启用分词搜索", "启用相似度匹配",
		"启用 TMDB 信息持久化", "相似度阈值", "缓存有效期",
		"规则自动更新 Cron 表达式", "search_rules_cron",
		"search_tmdb_persist", "archiveSettingsPage",
		"/settings#settings-group-general-config"} {
		if !strings.Contains(js, want) {
			t.Errorf("归档配置搜索设置 missing %q", want)
		}
	}
	// 阈值键只在设置中心分组编辑一次（一个编辑入口，B1/B2);
	// D1 COMMON_KEYS 层级引用 + 设置摘要 val() 只读引用不是
	// 编辑入口（0.10.79 摘要行起共 4 处引用）。
	if n := strings.Count(js, "'archive_confidence_threshold'"); n != 4 {
		t.Errorf("archive_confidence_threshold referenced %d times, want 4 （分组+常用层+摘要只读）", n)
	}
	// B2: emby_hide_music_library 只渲染一处（音乐组）。
	if n := strings.Count(js, ",'emby_hide_music_library']],"); n != 1 {
		t.Errorf("emby_hide_music_library referenced %d times, want 1", n)
	}
	// A3 端切换胶囊 + A1 PT 关闭隐藏 + B3 前端不写死默认。
	for _, want := range []string{"buildEndSwitch", "end-pill",
		"location.assign(a.href)", "ptEnabledState",
		"settingDefaults", "dangerMessage"} {
		if !strings.Contains(js, want) {
			t.Errorf("配置导航优化 missing %q", want)
		}
	}
	for _, gone := range []string{"FIELD_DEFAULTS", "BOOL_DEFAULT_ON"} {
		if strings.Contains(js, gone) {
			t.Errorf("%s must stay deleted (B3 服务端单一下发默认)", gone)
		}
	}
	// 设置折叠进顶部导航：点导航只显示该组（showPanel），
	// 不再整页堆叠靠锚点滚动；搜索跨组展开。
	for _, want := range []string{"showPanel", "activePanel", "is-active"} {
		if !strings.Contains(js, want) {
			t.Errorf("设置折叠导航 missing %q", want)
		}
	}
	// 设置扩展状态卡去「定位」按钮：本页分组靠锚点栏到达。
	if strings.Contains(js, "['定位'") {
		t.Error("扩展状态卡定位按钮 must stay removed (用户 2026-12-20)")
	}
	if strings.Contains(js, "手动同步") || strings.Contains(js, "mode=manual") {
		t.Error("手动同步 entry must stay deleted (用户 2026-12-20)")
	}
	for _, want := range []string{"'115网盘登录'", "'光鸭云盘登录'",
		"/settings?pan=p115", "/settings?pan=guangya", "'pan-'+drive"} {
		if !strings.Contains(js, want) {
			t.Errorf("网盘登录入口 missing %q", want)
		}
	}
	// 插件与设置去重：其余配置类入口只在设置。
	for _, dup := range []string{"'115助手'", "'123助手'", "'光鸭助手'",
		"'自定义通知模板'", "'115扫码获取Cookies'"} {
		if strings.Contains(js, dup) {
			t.Errorf("plugin entry %s duplicates 设置 and must be merged away", dup)
		}
	}
	// 123 网盘已整体移除：顶栏/设置/插件不得再出现其入口。
	for _, gone := range []string{"123 云盘", "p123_token", "p123_target_dir"} {
		if strings.Contains(js, gone) {
			t.Errorf("123 drive entry %q must stay removed", gone)
		}
	}
	// 影巢/RE0/HDHive 已整体移除（2026-12-20 用户：不行移除
	// 影巢）：设置卡/扩展状态/登录态/来源标签/权重洗版来源/
	// 签到开关/OpenAPI 授权入口不得回来，键名也不得残留。
	for _, gone := range []string{"影巢", "re0_", "hdhive", "/api/hdhive",
		"present.re0", "re0:'", "'re0'", "hdhaven,re0"} {
		if strings.Contains(js, gone) {
			t.Errorf("removed source entry %q must stay removed", gone)
		}
	}
	if strings.Contains(shell, "影巢") {
		t.Error("shell must not mention the removed source")
	}
	// 权重洗版来源只剩现存三源，存量优先级加载时清洗。
	for _, want := range []string{"cleanWashPriority",
		"'hdhaven','jying','radar'"} {
		if !strings.Contains(js, want) {
			t.Errorf("wash source priority cleanup missing %q", want)
		}
	}
	// PT 三页去重：总开关与关闭说明合一卡，不再有独立横幅卡。
	if strings.Contains(js, "<h2>PT 已关闭</h2>") {
		t.Error("PT 已关闭 banner card must stay merged into the PT 总开关 card")
	}
	for _, want := range []string{"data-drive-dot", "设置", "今日播放", "待处理",
		"内置扩展", "settings-extensions", "extensionsStatusCard",
		"disc-source-tabs", "豆瓣榜单", "豆瓣片单", "加载片单", "更多筛选", "disc-detail", "disc-detail-stars", "/api/discover/detail",
		"榜单", "热播", "今日趋势", "本周趋势", "高分榜", "正在上映", "热播中", "即将上映", "今日播出",
		"/api/discover/douban", "/api/discover/douban/detail", "/api/discover/douban/resolve",
		"global-search", "theme-toggle", "drawer-status", "poster-wall-grid",
		"系统占用", "查看详情", "探索更多",
		"实时日志", "全局日志", "订阅日志", "异常日志", "清空日志", "查看全部", "log-level-filter", "nav-icon", "data-group-dot",
		"discoverPage", "tasksPage", "subtitlesPage", "recognizePage",
		"cachePage", "rapidPage",
		// secondary menus + content parity with Tesee
		"SUBS_TABS", "发现", "我的订阅", "renderDiscover", "/subs?tab=discover", "缺集扫描", "雷达", "追更设置", "PT_TABS", "站点设置",
		"RECORDS_TABS", "解锁记录", "RAPID_TABS", "秒传任务", "115 账号",
		"全库缺集扫描", "频道雷达", "订阅规则", "手动转存",
		"添加下载", "任务列表", "服务状态", "播放活动", "全部手动扫描",
		// Discover infinite scroll: sentinel + observer, TMDB/Douban shared.
		"maybeAutoLoad", "IntersectionObserver", "上滑加载更多", "disc-load-status",
		"gotoMedia", "正在打开媒体库…",
		"补全记录", "一、规则解析结果", "识别候选", "库内匹配结果", "手机号登录",
		// settings centre form parity
		"settings-list-row", "settings-back-btn", "网盘账号", "115 网盘", "光鸭云盘",
		"粘贴令牌", "测试连接", "已登录", "保存", "TMDB API Key",
		// 115 QR login (2026-12-18): settings pan block button +
		// server-side session endpoints.
		"扫码登录", "/qr/start", "/qr/status",
		"每日解锁上限（0 暂停）", "机器人管理员 ID", "qB 地址", "saveSettingsIn", "管理员用户名", "当前密码", "确认新密码", "保存账号设置", "/api/auth/credentials",
		// 环境体检入口（设置→系统，只读逐项红黄绿）。
		"环境体检", "/api/system/env-check", "envCheckBlock",
		// E3 慢查询采样（默认关）+ E2 车道等待时长。
		"慢查询采样（默认关）", "/api/system/slow-queries/start", "slowQueryBlock",
		"排队等了", "wait_sec"} {
		if !strings.Contains(js, want) {
			t.Errorf("split JS missing %q", want)
		}
	}
	for _, dead := range []string{"秒传码", "元数据回填", "三、TMDB 匹配结果", "豆瓣数据源暂未接入",
		// Carousel must scroll only its strip, never the page.
		"active.scrollIntoView"} {
		if strings.Contains(js, dead) {
			t.Errorf("split JS still carries removed placeholder %q", dead)
		}
	}
	css := fetch("/static/app.css")
	for _, want := range []string{"single-layer stylesheet",
		".tabbar", "html[data-theme=\"light\"]",
		".poster-wall-grid",
		// Discover poster img must be positioned: the fallback
		// layer is absolute+opaque, a static img paints under it
		// and the wall shows placeholder glyphs (2026-12-18).
		".disc-poster img{position:absolute;inset:0",
		".toast-error", "body.drawer-open .sidebar",
		// Scroll ghosting: bars opaque, no backdrop blur (2026-12-18).
		".topbar,.tabbar{backdrop-filter:none",
		// Carousel page-jump: hero height pinned, strip anchored,
		// discover badges unblurred (2026-12-18).
		".dash-hero{height:420px", ".disc-badge{backdrop-filter:none"} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing %q", want)
		}
	}
	for _, dead := range []string{".media-grid", ".media-lib-card", ".nav-ext",
		// 2026-12-20 冗余清理: old topnav/biz/sys dashboard sets.
		".topnav", ".biz-", ".sys-", ".plugin-manage-btn"} {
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

// Regression (2026-12-20): SETTING_GROUPS named the section
// 账号与安全 while the render branch compared sname to
// 账户与安全， so guest/TOTP/admin-rename never rendered.
// Assert the two name sets agree, not mere string presence:
// every sname==='…' branch must name a real group section,
// and every empty-keys section (rendered only by its branch)
// must have a branch.
func TestSettingsSectionBranchesMatchGroups(t *testing.T) {
	raw, err := os.ReadFile("static/app-settings.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	groupsStart := strings.Index(js, "const SETTING_GROUPS=[")
	groupsEnd := strings.Index(js[groupsStart:], "]]]];")
	if groupsStart < 0 || groupsEnd < 0 {
		t.Fatal("SETTING_GROUPS not found")
	}
	groups := js[groupsStart : groupsStart+groupsEnd]
	sectionRe := regexp.MustCompile(`\['([^']+)',\[`)
	sections := map[string]bool{}
	for _, m := range sectionRe.FindAllStringSubmatch(groups, -1) {
		sections[m[1]] = true
	}
	branchRe := regexp.MustCompile(`sname==='([^']+)'`)
	branches := map[string]bool{}
	for _, m := range branchRe.FindAllStringSubmatch(js, -1) {
		branches[m[1]] = true
		if !sections[m[1]] {
			t.Errorf("sname branch %q has no SETTING_GROUPS section (dead branch)", m[1])
		}
	}
	emptyRe := regexp.MustCompile(`\['([^']+)',\[\]\]`)
	for _, m := range emptyRe.FindAllStringSubmatch(groups, -1) {
		if !branches[m[1]] {
			t.Errorf("empty-keys section %q has no sname branch (renders empty card)", m[1])
		}
	}
	if !sections["账号与安全"] || !branches["账号与安全"] {
		t.Error("账号与安全 must be both a group section and a render branch")
	}
}

// 影巢/RE0/HDHive removed 2026-12-20 (用户: 不行移除影巢):
// no settings card, extension row, login state, source label,
// wash source, check-in toggle or OpenAPI auth entry may come
// back in any static script or the shell. File-reading only, so
// it runs without a database (unlike the served-assets parity
// test above, which also asserts this).
func TestRemovedSourceEntriesStayRemoved(t *testing.T) {
	entries, err := os.ReadDir("static")
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		b, err := os.ReadFile(filepath.Join("static", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	shell, err := os.ReadFile(filepath.Join("templates", "shell.html"))
	if err != nil {
		t.Fatal(err)
	}
	all.Write(shell)
	js := all.String()
	for _, gone := range []string{"影巢", "re0_", "hdhive", "/api/hdhive",
		"present.re0", "re0:'", "'re0'", "hdhaven,re0"} {
		if strings.Contains(js, gone) {
			t.Errorf("removed source entry %q must stay removed", gone)
		}
	}
	if !strings.Contains(js, "cleanWashPriority") {
		t.Error("wash source priority cleanup missing")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Per-page script loading (2026-12-20 A组6): every shell loads
// core first + router last + only its page file(s) — including
// the audited cross-file deps (subs/pt/checkin and
// plugins/meta-weight/archive-settings also carry app-settings
// for settingRow/saveSettingsIn/parseBoolSetting). Login is
// the minimum: core+router.
func TestPageScriptSubsets(t *testing.T) {
	srv, client, _ := newWebServer(t)
	scriptRe := regexp.MustCompile(`/static/(app-[a-z-]+\.js)\?v=`)
	want := map[string][]string{
		"/":                 {"app-core.js", "app-dashboard.js", "app-router.js"},
		"/login":            {"app-core.js", "app-router.js"},
		"/setup":            {"app-core.js", "app-router.js"},
		"/discover":         {"app-core.js", "app-tools.js", "app-router.js"},
		"/media":            {"app-core.js", "app-media.js", "app-router.js"},
		"/item":             {"app-core.js", "app-media.js", "app-router.js"},
		"/play":             {"app-core.js", "app-media.js", "app-router.js"},
		"/libraries":        {"app-core.js", "app-media.js", "app-router.js"},
		"/subs":             {"app-core.js", "app-subs.js", "app-settings.js", "app-router.js"},
		"/pt":               {"app-core.js", "app-subs.js", "app-settings.js", "app-router.js"},
		"/checkin":          {"app-core.js", "app-subs.js", "app-settings.js", "app-router.js"},
		"/tasks":            {"app-core.js", "app-tools.js", "app-router.js"},
		"/downloads":        {"app-core.js", "app-records.js", "app-router.js"},
		"/subtitles":        {"app-core.js", "app-tools.js", "app-router.js"},
		"/recognize":        {"app-core.js", "app-tools.js", "app-router.js"},
		"/cache":            {"app-core.js", "app-tools.js", "app-router.js"},
		"/plugins":          {"app-core.js", "app-settings.js", "app-tools.js", "app-router.js"},
		"/search":           {"app-core.js", "app-tools.js", "app-router.js"},
		"/meta-weight":      {"app-core.js", "app-settings.js", "app-tools.js", "app-router.js"},
		"/archive-settings": {"app-core.js", "app-settings.js", "app-tools.js", "app-router.js"},
		"/files":            {"app-core.js", "app-tools.js", "app-router.js"},
		"/rapid":            {"app-core.js", "app-tools.js", "app-router.js"},
		"/records":          {"app-core.js", "app-records.js", "app-router.js"},
		"/logs":             {"app-core.js", "app-records.js", "app-router.js"},
		"/ai":               {"app-core.js", "app-tools.js", "app-router.js"},
		"/backup":           {"app-core.js", "app-tools.js", "app-router.js"},
		"/settings":         {"app-core.js", "app-settings.js", "app-router.js"},
	}
	for path, scripts := range want {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var got []string
		for _, m := range scriptRe.FindAllStringSubmatch(string(body), -1) {
			got = append(got, m[1])
		}
		if strings.Join(got, ",") != strings.Join(scripts, ",") {
			t.Errorf("%s scripts = %v, want %v", path, got, scripts)
		}
	}
}

// A6: /extensions is a dead shell no more — old links get a
// plain server redirect to the settings 内置扩展 card.
func TestExtensionsRedirect(t *testing.T) {
	srv, _, _ := newWebServer(t)
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(srv.URL + "/extensions")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("/extensions: %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/settings?group=extensions" {
		t.Errorf("/extensions Location = %q", loc)
	}
}
