package archiveexec

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func opsCall(t *testing.T, h http.HandlerFunc, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/x", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("status %d body %s: %v", rec.Code, rec.Body.String(), err)
	}
	return rec.Code, out
}

func TestNamingPreviewEndpoint(t *testing.T) {
	s := &orphanService{}
	code, out := opsCall(t, s.namingPreview, `{}`)
	if code != 200 || out["valid"] != true || out["equivalent_to_default"] != true {
		t.Fatalf("default preview: %d %+v", code, out)
	}
	if out["relpath"] != "电视剧/示例剧 (2024) {tmdb-42}/Season 1/示例剧.S01E01.mkv" {
		t.Fatalf("relpath %v", out["relpath"])
	}
	if out["persistence"] != "archive_tasks" {
		t.Fatalf("persistence marker missing: %+v", out)
	}
	code, out = opsCall(t, s.namingPreview,
		`{"templates":{"folder":"{title} {bogus}"},"title":"示例电影","media_type":"movie","year":2023,"tmdb_id":202}`)
	if code != 200 || out["valid"] != false {
		t.Fatalf("invalid preview must report, not 500: %d %+v", code, out)
	}
	errs, _ := out["errors"].([]any)
	if len(errs) == 0 {
		t.Fatalf("errors empty: %+v", out)
	}
}

// Recognize-preview must reuse the archive chain: same fake TMDB
// the poll tests use, fixed-mapping route included, and the draft
// templates shape the planned landing path.
func TestRecognizePreviewEndpoint(t *testing.T) {
	s := &orphanService{cfgOverride: testConfig(nil, showTMDB())}
	code, out := opsCall(t, s.recognizePreview,
		`{"name":"示例剧 S01E05 1080p.mkv","target_root":"/媒体","strm_root":"/strm"}`)
	if code != 200 || out["matched"] != true {
		t.Fatalf("recognize: %d %+v", code, out)
	}
	plan, _ := out["plan"].(map[string]any)
	if plan["relpath"] != "国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E05.mkv" {
		t.Fatalf("plan %+v", plan)
	}
	if plan["strm_path"] != "/strm/国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E05.strm" {
		t.Fatalf("strm plan %+v", plan)
	}
	// Draft templates shape the plan; invalid ones are reported
	// and the plan falls back to default naming.
	code, out = opsCall(t, s.recognizePreview,
		`{"name":"示例剧 S01E05.mkv","target_root":"/媒体",`+
			`"templates":{"season":"S{season2}","tv_file":"{title} - {season_episode}{ext}"}}`)
	plan, _ = out["plan"].(map[string]any)
	if code != 200 || plan["relpath"] != "国产剧/示例剧 (2024) {tmdb-101}/S01/示例剧 - S01E05.mkv" {
		t.Fatalf("templated plan: %d %+v", code, plan)
	}
	// Fixed mapping: garbled name, pinned work.
	code, out = opsCall(t, s.recognizePreview,
		`{"name":"24.mp4","target_root":"/媒体","fixed_tmdb_id":101,"fixed_media_type":"tv","fixed_season":2}`)
	plan, _ = out["plan"].(map[string]any)
	if code != 200 || out["matched"] != true ||
		plan["relpath"] != "电视剧/示例剧 (2024) {tmdb-101}/Season 2/示例剧.S02E24.mp4" {
		t.Fatalf("fixed plan: %d %+v plan %+v", code, out, plan)
	}
	// Unmatched stays unmatched with a note, never a guessed plan.
	code, out = opsCall(t, s.recognizePreview, `{"name":"完全不存在 XYZ.mkv"}`)
	if code != 200 || out["matched"] != false {
		t.Fatalf("unmatched: %d %+v", code, out)
	}
	if code, _ := opsCall(t, s.recognizePreview, `{"name":""}`); code != 400 {
		t.Fatalf("empty name code %d", code)
	}
}

func TestClassifyFailureReason(t *testing.T) {
	cases := []struct{ status, detail, want string }{
		{"unmatched", "置信度过低", "识别未命中"},
		{"skipped_conflict", "目标已存在", "目标冲突"},
		{"failed", "请重新登录", "登录失效"},
		{"failed", "429 请求过于频繁", "风控限流"},
		{"failed", "STRM 写入失败", "STRM 写入"},
		{"failed", "connection timeout", "网络异常"},
		{"failed", "boom", "其他失败"},
	}
	for _, tc := range cases {
		if got := classifyFailureReason(tc.status, tc.detail); got != tc.want {
			t.Errorf("%s/%s: got %s want %s", tc.status, tc.detail, got, tc.want)
		}
	}
}

func TestArchiveFailureRetryKeyValidation(t *testing.T) {
	s := &orphanService{}
	for _, body := range []string{`{"key":""}`, `{"key":"bogus"}`, `{"key":"nope:1"}`} {
		if code, _ := opsCall(t, s.archiveFailureRetry, body); code != 400 {
			t.Errorf("body %s code %d want 400", body, code)
		}
	}
}

// DB-backed failure inbox: aggregation across records /
// stability / qb, exact-key retry semantics per kind, and the
// record key's unique-match rule (ambiguous/missing refuses).
func TestArchiveFailuresAggregateAndRetry(t *testing.T) {
	s := openOrphanService(t, testConfig(nil, showTMDB()))
	pool := s.st.Pool()
	bg := t.Context()
	seed := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(bg, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO archive_records(source,drive,title,target_path,status,detail)
	      VALUES('poll','p115','示例剧 S01E01.mkv','/媒体/x.mkv','unmatched','{"detail":"置信度过低"}'::jsonb)`)
	seed(`INSERT INTO archive_records(source,drive,title,target_path,status,detail)
	      VALUES('poll','p115','孤片.mkv','','failed','{"detail":"请重新登录"}'::jsonb)`)
	seed(`INSERT INTO archive_stability(watch_key,signature,seen_count)
	      VALUES('/CloudNAS/115open/sylink/示例剧 S01E01.mkv',
	             '{"size":100,"fail_count":3,"last_error":"置信度过低"}',2)`)
	seed(`INSERT INTO qb_archive_state(hash,name,status,detail,attempts)
	      VALUES('abc123','种子一','failed',to_jsonb('网络超时'::text),5)`)

	code, out := opsCall(t, s.archiveFailures, `{}`)
	// GET handler ignores body; opsCall posts but handler is direct.
	if code != 200 {
		t.Fatalf("failures code %d %+v", code, out)
	}
	if out["total"].(float64) != 4 || out["shown"].(float64) != 4 {
		t.Fatalf("aggregate total/shown %+v", out)
	}
	byKind, _ := out["by_kind"].(map[string]any)
	if byKind["record"].(float64) != 2 || byKind["stability"].(float64) != 1 ||
		byKind["qb"].(float64) != 1 {
		t.Fatalf("by_kind %+v", byKind)
	}
	items, _ := out["items"].([]any)
	var recordKey string
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		if it["kind"] == "record" && it["title"] == "示例剧 S01E01.mkv" {
			recordKey, _ = it["key"].(string)
		}
		if it["reason"] == "" || it["key"] == "" {
			t.Fatalf("item missing reason/key %+v", it)
		}
	}
	if recordKey == "" {
		t.Fatalf("record key not found in %+v", items)
	}
	// Record retry resolves via the unique stability match and
	// clears only that file's throttle.
	code, out = opsCall(t, s.archiveFailureRetry, `{"key":"`+recordKey+`"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("record retry %d %+v", code, out)
	}
	st, found, err := s.pg.GetState(bg, "/CloudNAS/115open/sylink/示例剧 S01E01.mkv")
	if err != nil || !found || st.FailCount != 0 {
		t.Fatalf("stability after retry %+v found=%v err=%v", st, found, err)
	}
	// The other record has no stability match: precise refusal.
	var orphanRecordID int64
	if err := pool.QueryRow(bg,
		`SELECT id FROM archive_records WHERE title='孤片.mkv'`).Scan(&orphanRecordID); err != nil {
		t.Fatal(err)
	}
	code, out = opsCall(t, s.archiveFailureRetry,
		`{"key":"record:`+itoa(orphanRecordID)+`"}`)
	if code != 409 {
		t.Fatalf("unmatched record retry code %d %+v", code, out)
	}
	// qB retry resets exactly that hash.
	code, out = opsCall(t, s.archiveFailureRetry, `{"key":"qb:abc123"}`)
	if code != 200 {
		t.Fatalf("qb retry %d %+v", code, out)
	}
	var status string
	var attempts int
	if err := pool.QueryRow(bg,
		`SELECT status, attempts FROM qb_archive_state WHERE hash='abc123'`).
		Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || attempts != 0 {
		t.Fatalf("qb state %s/%d", status, attempts)
	}
	// Second qb retry: no longer failed, refuses.
	if code, _ := opsCall(t, s.archiveFailureRetry, `{"key":"qb:abc123"}`); code != 409 {
		t.Fatalf("qb re-retry code %d", code)
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// v55 provenance: a record with source_path retries exactly
// that watch_key even when another failing file shares the
// basename (the legacy unique-match would refuse as ambiguous),
// and a qB record resolves to its unique failed torrent.
func TestArchiveFailureRetryPreciseSourcePath(t *testing.T) {
	s := openOrphanService(t, testConfig(nil, showTMDB()))
	pool := s.st.Pool()
	bg := t.Context()
	seed := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(bg, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO archive_tasks(name,drive,watch_dir,target_root)
	      VALUES('t1','p115','/w','/t')`)
	var taskID int64
	if err := pool.QueryRow(bg, `SELECT id FROM archive_tasks`).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/a", "/b"} {
		seed(`INSERT INTO archive_stability(watch_key,signature,seen_count)
		      VALUES($1,'{"size":100,"fail_count":3,"last_error":"boom"}',2)`,
			dir+"/同名.mkv")
	}
	var recID int64
	if err := pool.QueryRow(bg, `
INSERT INTO archive_records(source,drive,title,status,detail,source_path,task_id)
VALUES('poll','p115','同名.mkv','failed','{"detail":"boom"}'::jsonb,'/b/同名.mkv',$1)
RETURNING id`, taskID).Scan(&recID); err != nil {
		t.Fatal(err)
	}
	// Failures list carries the provenance.
	code, out := opsCall(t, s.archiveFailures, `{}`)
	if code != 200 {
		t.Fatalf("failures %d %+v", code, out)
	}
	if _, pending := out["schema_pending"]; pending {
		t.Fatalf("schema_pending must be gone: %+v", out)
	}
	found := false
	for _, raw := range out["items"].([]any) {
		it := raw.(map[string]any)
		if it["key"] == "record:"+itoa(recID) {
			found = true
			if it["source_path"] != "/b/同名.mkv" ||
				it["task_id"].(float64) != float64(taskID) {
				t.Fatalf("provenance not surfaced: %+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("record item missing: %+v", out["items"])
	}
	code, out = opsCall(t, s.archiveFailureRetry,
		`{"key":"record:`+itoa(recID)+`"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("precise retry %d %+v", code, out)
	}
	stB, _, _ := s.pg.GetState(bg, "/b/同名.mkv")
	stA, _, _ := s.pg.GetState(bg, "/a/同名.mkv")
	if stB.FailCount != 0 || stA.FailCount != 3 {
		t.Fatalf("only /b cleared: a=%d b=%d", stA.FailCount, stB.FailCount)
	}
	// qB record: source_path = content path, title = torrent name.
	seed(`INSERT INTO qb_archive_state(hash,name,status,detail,attempts)
	      VALUES('hash9','种子九','failed',to_jsonb('boom'::text),5)`)
	var qbRecID int64
	if err := pool.QueryRow(bg, `
INSERT INTO archive_records(source,drive,title,status,detail,source_path,task_id)
VALUES('qb','qb','种子九','failed','{"detail":"boom"}'::jsonb,'/downloads/种子九',$1)
RETURNING id`, taskID).Scan(&qbRecID); err != nil {
		t.Fatal(err)
	}
	code, out = opsCall(t, s.archiveFailureRetry,
		`{"key":"record:`+itoa(qbRecID)+`"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("qb record retry %d %+v", code, out)
	}
	var status string
	if err := pool.QueryRow(bg,
		`SELECT status FROM qb_archive_state WHERE hash='hash9'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("qb state %s want pending", status)
	}
	// loadTasks fills NamingTemplates from the v55 column.
	seed(`UPDATE archive_tasks SET naming_templates='{"season":"S{season2}"}'::jsonb`)
	tasks, err := loadTasks(bg, pool, false)
	if err != nil || len(tasks) != 1 ||
		tasks[0].NamingTemplates.Season != "S{season2}" {
		t.Fatalf("loadTasks naming: %+v err=%v", tasks, err)
	}
}
