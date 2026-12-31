package web_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/web"
)

// The unified 待处理 list aggregates every operator-attention
// source with a direct link, and the topbar pending_total uses
// the same口径 (badge == list total).
func TestPendingAggregatesAllSources(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	_ = settings.Set(ctx, "pt_enabled", "1")
	_ = settings.Set(ctx, "checkin_enabled", "1")
	mux := http.NewServeMux()
	authSvc := auth.New(st, false)
	mux.HandleFunc("POST /api/auth/setup", authSvc.HandleSetup)
	web.Register(mux, web.Deps{Store: st, Settings: settings, Auth: authSvc,
		Version: "test", Started: time.Now()})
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

	pool := st.Pool()
	seed := []string{
		`INSERT INTO archive_records(source,drive,title,target_path,status,detail)
		 VALUES('115','p115','失败的剧','/lib/失败的剧','failed','{"detail":"匹配失败"}'::jsonb)`,
		`INSERT INTO archive_orphans(kind,drive,source_path,target_path,status)
		 VALUES('move','p115','/src/a','/lib/a','open')`,
		`INSERT INTO archive_orphans(kind,drive,source_path,target_path,status,updated_at)
		 VALUES('move','guangya','/src/b','/lib/b','inflight',now()-interval '2 hours')`,
		`INSERT INTO qb_archive_state(hash,name,status,attempts)
		 VALUES('abc','qB 失败任务','failed',3)`,
		`INSERT INTO transfer_records(source,drive,title,target_path,status)
		 VALUES('hdhaven','p115','待转存的剧','最近接收','pending')`,
		`INSERT INTO unlock_ledger(source,resource_key,title,points,status)
		 VALUES('hdhaven','k1','待解锁的剧',5,'charged_no_link')`,
		`INSERT INTO checkin_records(source,date,success,attempts,detail)
		 VALUES('hdhaven',(now() AT TIME ZONE 'Asia/Shanghai')::date,false,1,'签到接口报错')`,
		// History from the removed 影巢/RE0 source: today's
		// failed check-in must not nag in 待处理 (or logs).
		`INSERT INTO checkin_records(source,date,success,attempts,detail)
		 VALUES('re0',(now() AT TIME ZONE 'Asia/Shanghai')::date,false,3,'历史签到失败')`,
		`INSERT INTO pt_sites(name,base_url) VALUES('测试站','https://example.invalid')`,
		`INSERT INTO job_runs(job,status,started_at,finished_at,error)
		 VALUES('recycle-clean','failed',now(),now(),'115 清空回收站：安全密钥错误')`,
	}
	for _, q := range seed {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q[:40], err)
		}
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO pt_checkins(site_id,date,success,detail)
SELECT id,(now() AT TIME ZONE 'Asia/Shanghai')::date,false,
       '{"message":"签到未确认成功","attempts":1}'
FROM pt_sites WHERE name='测试站'`); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(2 * time.Hour).Format(time.RFC3339)
	fp := subs.NewUnlockClients(ctx, settings).SourceHash("hdhaven")
	if err := settings.Set(ctx, "source_cooldown_until_hdhaven",
		until+"|"+fp+"|操作行为异常，已暂时限制"); err != nil {
		t.Fatal(err)
	}
	// A stale cooldown row for the removed source is ignored.
	if err := settings.Set(ctx, "source_cooldown_until_re0",
		until+"|fp|历史冷却"); err != nil {
		t.Fatal(err)
	}
	// An auto-recovering personal-Key cooldown needs no operator
	// action and must not count as 待处理 (total below unchanged).
	if err := settings.Set(ctx, "source_cooldown_until_jying",
		until+"|fp|聚影个人 API Key 冷静期：短时间内请求过于密集"); err != nil {
		t.Fatal(err)
	}
	drives.ResetLoginHealth("p115")
	drives.RecordAuthFailure("p115", errors.New("登录超时，请重新登录"))
	drives.RecordAuthFailure("p115", errors.New("登录超时，请重新登录"))
	t.Cleanup(func() { drives.ResetLoginHealth("p115") })

	var report struct {
		Items []struct {
			Type   string `json:"type"`
			Title  string `json:"title"`
			Detail string `json:"detail"`
			Link   string `json:"link"`
		} `json:"items"`
		Total  int            `json:"total"`
		Counts map[string]int `json:"counts"`
	}
	if code := getJSON(t, client, srv.URL+"/api/pending", &report); code != 200 {
		t.Fatalf("GET /api/pending: %d", code)
	}
	byType := map[string][]string{} // type -> links
	for _, it := range report.Items {
		if strings.Contains(it.Title+it.Detail, "影巢") ||
			strings.Contains(it.Title+it.Detail, "历史") {
			t.Errorf("removed-source history must not nag: %+v", it)
		}
		byType[it.Type] = append(byType[it.Type], it.Link)
		if it.Title == "" || it.Link == "" {
			t.Errorf("pending item missing title/link: %+v", it)
		}
	}
	want := map[string]string{
		"login_expired":    "/settings?pan=p115",
		"cooldown":         "/settings#settings-group-5",
		"recycle_failed":   "/settings?pan=p115",
		"archive_failed":   "/records?kind=archive",
		"archive_orphan":   "/records?kind=archive",
		"archive_stuck":    "/records?kind=archive",
		"qb_failed":        "/downloads",
		"transfer_pending": "/records?kind=transfer",
		"unlock_pending":   "/records?kind=unlock",
	}
	for typ, link := range want {
		links := byType[typ]
		if len(links) != 1 || links[0] != link {
			t.Errorf("type %s: links %v, want [%s]", typ, links, link)
		}
	}
	if got := len(byType["checkin_failed"]); got != 2 {
		t.Errorf("checkin_failed items = %d, want 2 (cloud + PT)", got)
	}
	// 9 singletons + 2 check-in failures.
	if report.Total != 11 || len(report.Items) != 11 {
		t.Errorf("total/items = %d/%d, want 11/11 (counts %v)",
			report.Total, len(report.Items), report.Counts)
	}

	var status map[string]any
	if code := getJSON(t, client, srv.URL+"/api/system-status", &status); code != 200 {
		t.Fatalf("system-status: %d", code)
	}
	if got := int(status["pending_total"].(float64)); got != report.Total {
		t.Errorf("pending_total = %d, want list total %d", got, report.Total)
	}
}

// Settings search index is generated from the definitions, not a
// hand-written cross-page word list: a new labeled/grouped/stored
// key must be searchable without touching a second table.
func TestSettingsSearchIndexAutoGenerated(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("static", "app-settings.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "CROSS_PAGE_SETTINGS") {
		t.Error("hand-written CROSS_PAGE_SETTINGS is back; index must be generated")
	}
	for _, want := range []string{
		"function buildSettingsSearchIndex(entries)",
		"...Object.keys(FIELD_LABELS)", "...SUBS_KEYS",
		"key.startsWith('candidate_')",   // 权重洗版 auto-classified
		"#settings-group-general-config", // 通用配置 B1 进设置组，DOM 行覆盖
		"search_rules_cron:'规则自动更新 Cron 表达式'",
		"buildSettingsSearchIndex(entries).forEach",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app-settings.js missing %q", want)
		}
	}
	if n := strings.Count(src, "const SUBS_KEYS"); n != 1 {
		t.Errorf("SUBS_KEYS defined %d times, want 1 (hoisted)", n)
	}
	// Pending frontend: topbar view renders the unified card.
	rb, err := os.ReadFile(filepath.Join("static", "app-records.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"api('/api/pending')", "PENDING_LABEL",
		"qs.get('view')==='pending'"} {
		if !strings.Contains(string(rb), want) {
			t.Errorf("app-records.js missing %q", want)
		}
	}
}
