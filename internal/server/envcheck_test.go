package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/cloudsvc"
)

func TestEnvCheckPaths(t *testing.T) {
	dir := t.TempDir()
	it := checkPaths("x", "x", []string{dir}, 0x4, "empty", "hint")
	if it.Status != checkOK {
		t.Fatalf("readable dir: %+v", it)
	}
	it = checkPaths("x", "x", []string{filepath.Join(dir, "nope")}, 0x2, "empty", "hint")
	if it.Status != checkError || it.Hint != "hint" {
		t.Fatalf("missing dir: %+v", it)
	}
	it = checkPaths("x", "x", nil, 0x2, "未配置", "hint")
	if it.Status != checkWarn || it.Detail != "未配置" {
		t.Fatalf("empty: %+v", it)
	}
	// A regular file is not a directory.
	f := filepath.Join(dir, "f.strm")
	if err := os.WriteFile(f, []byte("http://x/y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	it = checkPaths("x", "x", []string{f}, 0x4, "empty", "hint")
	if it.Status != checkError {
		t.Fatalf("file as root: %+v", it)
	}
}

func TestEnvCheckProxyItem(t *testing.T) {
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY",
		"https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	it := checkProxy()
	if it.Status != checkOK || !strings.Contains(it.Detail, "未设置代理") {
		t.Fatalf("no proxy: %+v", it)
	}
	t.Setenv("HTTP_PROXY", "http://user:secret@proxy.example:7890")
	it = checkProxy()
	if it.Status != checkOK || strings.Contains(it.Detail, "secret") ||
		!strings.Contains(it.Detail, "172.17.0.1") {
		t.Fatalf("proxy item: %+v", it)
	}
	t.Setenv("HTTP_PROXY", "://bad")
	it = checkProxy()
	if it.Status != checkError {
		t.Fatalf("invalid proxy: %+v", it)
	}
}

func TestEnvCheckPorts(t *testing.T) {
	old := dialPort
	defer func() { dialPort = old }()
	dialPort = func(string) error { return nil }
	d := Deps{AdminAddr: ":8220", MediaAddr: ":8240",
		WebAddr: ":8320", MusicAddr: ":8360"}
	it := d.checkPorts()
	if it.Status != checkOK || !strings.Contains(it.Detail, "管理 :8220") {
		t.Fatalf("ports ok: %+v", it)
	}
	dialPort = func(addr string) error {
		if strings.HasSuffix(addr, ":8320") {
			return errors.New("refused")
		}
		return nil
	}
	it = d.checkPorts()
	if it.Status != checkWarn || !strings.Contains(it.Detail, "媒体网页 :8320 未监听") {
		t.Fatalf("ports warn: %+v", it)
	}
	d.MusicAddr = ":8220" // duplicate
	it = d.checkPorts()
	if !strings.Contains(it.Detail, "同为 8220 端口") {
		t.Fatalf("ports dup: %+v", it)
	}
}

func TestEnvCheckDriveItem(t *testing.T) {
	cases := []struct {
		state string
		want  string
	}{
		{"ok", checkOK}, {"expired", checkError},
		{"unconfigured", checkWarn}, {"degraded", checkWarn},
	}
	for _, c := range cases {
		it := driveCheckItem("drive_p115", "115 登录",
			cloudsvc.DriveHealthView{State: c.state, Message: "m"})
		if it.Status != c.want {
			t.Errorf("state %s: status %s, want %s", c.state, it.Status, c.want)
		}
	}
	it := driveCheckItem("drive_p115", "115 登录", cloudsvc.DriveHealthView{
		State: "degraded", Message: "115 需要人工安全验证（911），归档源已暂停"})
	if !strings.Contains(it.Hint, "验证码") {
		t.Fatalf("manual hint: %+v", it)
	}
}

// Full report shape with no DB wired: every item present,
// Chinese names, overall is the worst status, counts add up.
func TestEnvCheckReportShape(t *testing.T) {
	old := dialPort
	defer func() { dialPort = old }()
	dialPort = func(string) error { return nil }
	d := Deps{DataDir: t.TempDir()}
	rep := d.envCheck(context.Background())
	if len(rep.Items) != 13 { // 11 + D2 backup_freshness/secret_key
		t.Fatalf("items=%d, want 13: %+v", len(rep.Items), rep.Items)
	}
	sum := 0
	for _, n := range rep.Counts {
		sum += n
	}
	if sum != len(rep.Items) {
		t.Fatalf("counts %v sum != items", rep.Counts)
	}
	// No database => red overall.
	if rep.Overall != checkError {
		t.Fatalf("overall=%s, want error without DB", rep.Overall)
	}
	ids := map[string]bool{}
	for _, it := range rep.Items {
		ids[it.ID] = true
		if it.Name == "" || it.Detail == "" {
			t.Errorf("item %+v missing name/detail", it)
		}
	}
	for _, want := range []string{"database", "library_roots",
		"strm_writable", "strm_sample", "drive_p115",
		"drive_guangya", "system_time", "disk", "ports",
		"proxy", "media_coverage"} {
		if !ids[want] {
			t.Errorf("missing check item %s", want)
		}
	}
}

func TestOpenAPIHealthAndTasksAliases(t *testing.T) {
	// Disabled by default (no open_api_key): both aliases 403.
	d := Deps{}
	mux := http.NewServeMux()
	d.registerOpenAPI(mux)
	for _, path := range []string{"/api/open/v1/health",
		"/api/open/v1/tasks/status"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: got %d, want 403 disabled", path, rec.Code)
		}
	}
	// Handlers themselves: version + status fields present.
	rec := httptest.NewRecorder()
	d.openHealth(rec, httptest.NewRequest("GET", "/api/open/v1/health", nil))
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health["version"] != Version || health["status"] != "error" ||
		health["db_ok"] != false {
		t.Fatalf("health = %v", health)
	}
	rec = httptest.NewRecorder()
	d.openTasksStatus(rec,
		httptest.NewRequest("GET", "/api/open/v1/tasks/status", nil))
	var tasks map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &tasks); err != nil {
		t.Fatal(err)
	}
	if tasks["version"] != Version || tasks["total"] != float64(0) {
		t.Fatalf("tasks = %v", tasks)
	}
}
