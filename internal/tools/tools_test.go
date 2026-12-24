package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

// --- harness ----------------------------------------------------------

type harness struct {
	srv      *httptest.Server
	client   *http.Client
	st       *store.Store
	settings *store.Settings
	dir      string
}

func newHarness(t *testing.T, opts Options) *harness {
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
	if opts.DataDir == "" {
		opts.DataDir = filepath.Join(dir, "subtitles")
	}
	authSvc := auth.New(st, false)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/setup", authSvc.HandleSetup)
	New(st, settings, opts).RegisterAdmin(mux, authSvc.RequireAuth)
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
	return &harness{srv: srv, client: client, st: st, settings: settings, dir: dir}
}

func (h *harness) do(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (h *harness) set(t *testing.T, key, value string) {
	t.Helper()
	if err := h.settings.Set(context.Background(), key, value); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) setSecret(t *testing.T, key, value string) {
	t.Helper()
	if err := h.settings.SetSecret(context.Background(), key, value); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) seedLibrary(t *testing.T) int64 {
	t.Helper()
	var id int64
	err := h.st.Pool().QueryRow(context.Background(),
		`INSERT INTO libraries(name,type) VALUES('库','mixed') RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (h *harness) seedItem(t *testing.T, libID int64, typ, name, path string,
	tmdbID int64, seriesID int64, season, episode int) int64 {
	t.Helper()
	var id int64
	err := h.st.Pool().QueryRow(context.Background(), `
INSERT INTO items(library_id,series_id,type,name,path,source_path,tmdb_id,season_no,episode_no)
VALUES($1,NULLIF($2,0),$3,$4,$5,$5,$6,$7,$8) RETURNING id`,
		libID, seriesID, typ, name, path, tmdbID, season, episode).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// --- fake OpenSubtitles -----------------------------------------------

type fakeOS struct {
	mu          sync.Mutex
	apiKeys     []string
	usernames   []string
	queries     []map[string]any
	downloadIDs []float64
	empty       bool
	download401 bool
}

func (f *fakeOS) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var rpc struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &rpc)
		f.mu.Lock()
		f.apiKeys = append(f.apiKeys, r.Header.Get("Api-Key"))
		f.usernames = append(f.usernames, r.Header.Get("X-OpenSubtitles-Username"))
		empty, unauth := f.empty, f.download401
		if rpc.Params.Name == "search_subtitles" {
			f.queries = append(f.queries, rpc.Params.Arguments)
		}
		if rpc.Params.Name == "download_subtitle" {
			if id, ok := rpc.Params.Arguments["file_id"].(float64); ok {
				f.downloadIDs = append(f.downloadIDs, id)
			}
		}
		f.mu.Unlock()
		switch rpc.Params.Name {
		case "search_subtitles":
			if empty {
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"total_count":0,"results":[]}}}`)
				return
			}
			season, _ := rpc.Params.Arguments["season_number"].(float64)
			episode, _ := rpc.Params.Arguments["episode_number"].(float64)
			query, _ := rpc.Params.Arguments["query"].(string)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"total_count":1,"results":[{"file_id":12345,"language":"zh-CN","release":%q,"download_count":42,"files":[{"file_name":"sub.chi.srt"}],"feature":{"title":%q,"season_number":%d,"episode_number":%d}}]}}}`,
				query, query, int(season), int(episode))
		case "download_subtitle":
			if unauth {
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"login required: unauthorized"}]}}`)
				return
			}
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"content":"1\n00:00:01,000 --> 00:00:02,000\n你好\n","format":"srt","quota":{"remaining":19}}}}`)
		default:
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{}}}`)
		}
	})
}

// --- subtitles --------------------------------------------------------

func TestSubtitleGateAndMissingKey(t *testing.T) {
	h := newHarness(t, Options{})

	// Unauthenticated is refused.
	resp, err := http.Get(h.srv.URL + "/api/subtitles/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}

	// Write gate closed: execution refused with 423, scan allowed.
	if code, raw := h.do(t, "POST", "/api/subtitles/fill-batch", `{}`); code != 423 {
		t.Fatalf("fill-batch gated = %d %s, want 423", code, raw)
	}
	if code, _ := h.do(t, "POST", "/api/subtitles/scan", ""); code != 200 {
		t.Fatalf("scan ungated = %d, want 200", code)
	}

	// Gate open, no account/key: download needs login, explicit
	// 422 before any attempt or record.
	h.set(t, KeyWriteEnabled, "1")
	code, raw := h.do(t, "POST", "/api/subtitles/fill-batch", `{}`)
	if code != 422 || !strings.Contains(string(raw), "账号登录") {
		t.Fatalf("no-login batch = %d %s, want 422 账号登录", code, raw)
	}
	var n int
	if err := h.st.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM subtitle_completion_records`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("records after missing-key refusal = %d err=%v, want 0", n, err)
	}
	code, raw = h.do(t, "GET", "/api/subtitles/status", "")
	if code != 200 || !strings.Contains(string(raw), `"configured":false`) ||
		!strings.Contains(string(raw), `"anonymous_daily":5`) {
		t.Fatalf("status = %d %s", code, raw)
	}
}

func TestSubtitleScanAndFillBatch(t *testing.T) {
	fake := &fakeOS{}
	osSrv := httptest.NewServer(fake.handler())
	t.Cleanup(osSrv.Close)
	h := newHarness(t, Options{OpenSubtitlesMCPURL: osSrv.URL})
	ctx := context.Background()
	lib := h.seedLibrary(t)
	mediaDir := filepath.Join(h.dir, "media")

	moviePath := filepath.Join(mediaDir, "Film (2020).mkv")
	writeFile(t, moviePath, "movie")
	movieID := h.seedItem(t, lib, "movie", "Film", moviePath, 42, 0, 0, 0)

	seriesID := h.seedItem(t, lib, "series", "Show", filepath.Join(mediaDir, "Show"), 99, 0, 0, 0)
	epPath := filepath.Join(mediaDir, "Show", "Show S01E01.mkv")
	writeFile(t, epPath, "ep")
	epID := h.seedItem(t, lib, "episode", "第一集", epPath, 0, seriesID, 1, 1)

	// Has chi sidecar: not missing.
	sidePath := filepath.Join(mediaDir, "Side (2021).mkv")
	writeFile(t, sidePath, "x")
	writeFile(t, filepath.Join(mediaDir, "Side (2021).chi.srt"), "sub")
	h.seedItem(t, lib, "movie", "Side", sidePath, 43, 0, 0, 0)
	// Embedded chi stream: not missing.
	embPath := filepath.Join(mediaDir, "Emb (2022).mkv")
	writeFile(t, embPath, "x")
	embID := h.seedItem(t, lib, "movie", "Emb", embPath, 44, 0, 0, 0)
	if _, err := h.st.Pool().Exec(ctx, `
INSERT INTO media_streams(item_id,streams)
VALUES($1,'[{"Type":"Subtitle","Language":"chi"}]'::jsonb)`, embID); err != nil {
		t.Fatal(err)
	}
	// Unknown-language sidecar: not missing.
	unkPath := filepath.Join(mediaDir, "Unk (2023).mkv")
	writeFile(t, unkPath, "x")
	writeFile(t, filepath.Join(mediaDir, "Unk (2023).srt"), "sub")
	h.seedItem(t, lib, "movie", "Unk", unkPath, 45, 0, 0, 0)

	code, raw := h.do(t, "POST", "/api/subtitles/scan?limit=100", "")
	var scan struct {
		Scanned int           `json:"scanned"`
		Missing int           `json:"missing"`
		Items   []missingItem `json:"items"`
	}
	if code != 200 || json.Unmarshal(raw, &scan) != nil {
		t.Fatalf("scan = %d %s", code, raw)
	}
	if scan.Scanned != 5 || scan.Missing != 2 {
		t.Fatalf("scan scanned=%d missing=%d, want 5/2 (%s)", scan.Scanned, scan.Missing, raw)
	}

	h.set(t, KeyWriteEnabled, "1")
	h.set(t, KeySubtitleIntervalSec, "0")
	h.setSecret(t, KeyOpenSubtitlesAPIKey, "test-key")
	h.set(t, KeyOpenSubtitlesUser, "user1")
	h.setSecret(t, KeyOpenSubtitlesPass, "pass1")

	// limit above the hard cap clamps to 20.
	code, raw = h.do(t, "POST", "/api/subtitles/fill-batch", `{"limit":99}`)
	var batch struct {
		Limit     int          `json:"limit"`
		Attempted int          `json:"attempted"`
		Filled    int          `json:"filled"`
		Failed    int          `json:"failed"`
		Results   []fillResult `json:"results"`
	}
	if code != 200 || json.Unmarshal(raw, &batch) != nil {
		t.Fatalf("fill-batch = %d %s", code, raw)
	}
	if batch.Limit != MaxSubtitleBatch || batch.Attempted != 2 || batch.Filled != 2 || batch.Failed != 0 {
		t.Fatalf("batch = %+v, want limit20 attempted2 filled2", batch)
	}
	for _, p := range []string{
		filepath.Join(mediaDir, "Film (2020).chi.srt"),
		filepath.Join(mediaDir, "Show", "Show S01E01.chi.srt"),
	} {
		content, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(content), "你好") {
			t.Fatalf("saved subtitle %s: %v %q", p, err, content)
		}
	}
	var indexed, records int
	_ = h.st.Pool().QueryRow(ctx, `SELECT count(*) FROM item_subtitles`).Scan(&indexed)
	_ = h.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM subtitle_completion_records WHERE status='ok'`).Scan(&records)
	if indexed != 2 || records != 2 {
		t.Fatalf("item_subtitles=%d ok records=%d, want 2/2", indexed, records)
	}
	// Provider saw the secret key + tmdb/season/episode params and
	// the login token on download; the key never leaks in status.
	fake.mu.Lock()
	if len(fake.apiKeys) == 0 || fake.apiKeys[0] != "test-key" {
		t.Fatalf("api keys seen = %v", fake.apiKeys)
	}
	sawTMDB, sawEpisode := false, false
	for _, q := range fake.queries {
		if q["tmdb_id"] == float64(42) {
			sawTMDB = true
		}
		if q["season_number"] == float64(1) && q["episode_number"] == float64(1) && q["tmdb_id"] == float64(99) {
			sawEpisode = true
		}
	}
	if !sawTMDB || !sawEpisode {
		t.Fatalf("search queries = %v", fake.queries)
	}
	if len(fake.downloadIDs) == 0 || fake.downloadIDs[0] != 12345 ||
		len(fake.usernames) == 0 || fake.usernames[0] != "user1" {
		t.Fatalf("download ids/usernames = %v / %v", fake.downloadIDs, fake.usernames)
	}
	fake.mu.Unlock()
	_, raw = h.do(t, "GET", "/api/subtitles/status", "")
	if strings.Contains(string(raw), "test-key") || strings.Contains(string(raw), "pass1") {
		t.Fatalf("status leaks credentials: %s", raw)
	}
	if !strings.Contains(string(raw), `"filled_today":2`) {
		t.Fatalf("status filled_today: %s", raw)
	}
	_ = movieID
	_ = epID

	// Second batch: nothing missing any more.
	code, raw = h.do(t, "POST", "/api/subtitles/fill-batch", `{}`)
	if code != 200 || !strings.Contains(string(raw), `"attempted":0`) {
		t.Fatalf("second batch = %d %s", code, raw)
	}
	// Fill records landed in the ledger table.
	var recCount int
	if err := h.st.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM subtitle_completion_records WHERE status='ok'`).Scan(&recCount); err != nil || recCount != 2 {
		t.Fatalf("records count = %d err=%v", recCount, err)
	}
}

func TestSubtitleNotFoundDailyCapAndDownload401(t *testing.T) {
	fake := &fakeOS{empty: true}
	osSrv := httptest.NewServer(fake.handler())
	t.Cleanup(osSrv.Close)
	h := newHarness(t, Options{OpenSubtitlesMCPURL: osSrv.URL})
	lib := h.seedLibrary(t)
	p := filepath.Join(h.dir, "media", "None (2020).mkv")
	writeFile(t, p, "x")
	id := h.seedItem(t, lib, "movie", "None", p, 7, 0, 0, 0)
	h.set(t, KeyWriteEnabled, "1")
	h.set(t, KeySubtitleIntervalSec, "0")
	h.setSecret(t, KeyOpenSubtitlesAPIKey, "k")

	// not_found is recorded, not faked as success.
	code, raw := h.do(t, "POST", "/api/subtitles/fill",
		fmt.Sprintf(`{"item_id":%d}`, id))
	var res fillResult
	if code != 200 || json.Unmarshal(raw, &res) != nil ||
		res.OK || res.Status != "not_found" || res.RecordID == 0 {
		t.Fatalf("fill not_found = %d %s", code, raw)
	}
	// Unknown item / not-missing item are explicit errors.
	if code, _ := h.do(t, "POST", "/api/subtitles/fill", `{"item_id":999999}`); code != 404 {
		t.Fatalf("fill unknown = %d, want 404", code)
	}

	// Daily cap 0 pauses the batch.
	h.set(t, KeySubtitleDailyMax, "0")
	if code, raw := h.do(t, "POST", "/api/subtitles/fill-batch", `{}`); code != 409 {
		t.Fatalf("daily_max=0 batch = %d %s, want 409", code, raw)
	}
	h.set(t, KeySubtitleDailyMax, "20")

	// Download 401 (no account configured) records a failed attempt
	// with the explicit login hint.
	fake.mu.Lock()
	fake.empty, fake.download401 = false, true
	fake.mu.Unlock()
	code, raw = h.do(t, "POST", "/api/subtitles/fill",
		fmt.Sprintf(`{"item_id":%d}`, id))
	if code != 200 || json.Unmarshal(raw, &res) != nil ||
		res.OK || res.Status != "failed" || !strings.Contains(res.Error, "账号登录") {
		t.Fatalf("fill download401 = %d %s", code, raw)
	}
	var statuses []string
	rows, err := h.st.Pool().Query(context.Background(),
		`SELECT status FROM subtitle_completion_records ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		statuses = append(statuses, s)
	}
	if fmt.Sprint(statuses) != "[not_found failed]" {
		t.Fatalf("record statuses = %v", statuses)
	}
}

func TestPickCandidateVetoesWrongEpisode(t *testing.T) {
	season, ep1, ep2 := 1, 1, 2
	it := missingItem{Title: "第一集", SeriesTitle: "Show",
		Season: &season, Episode: &ep1, TMDBID: 99}
	cands := []subtitleCandidate{
		{FileID: "1", Language: "zh-cn", FeatureTitle: "Show",
			Season: &season, Episode: &ep2, DownloadCount: 9999},
		{FileID: "2", Language: "en", FeatureTitle: "Show",
			Season: &season, Episode: &ep1, DownloadCount: 1},
		{FileID: "3", Language: "zh-tw", Release: "Show.S01E01.1080p",
			DownloadCount: 5},
	}
	best := pickCandidate(cands, it, []string{"zh-CN", "zh-TW", "en"})
	if best == nil || best.FileID != "3" {
		t.Fatalf("pick = %+v, want file 3 (zh-TW, right episode)", best)
	}
	if normalizeLanguage("chi") != "zh-CN" || normalizeLanguage("CHT") != "zh-TW" {
		t.Fatal("language aliases broken")
	}
}

// --- rapid ------------------------------------------------------------

type fakeRapid struct {
	mu        sync.Mutex
	cookie    string
	loginOK   bool
	listings  map[string][]drives.Entry
	mkdirLog  []string
	uploads   []fakeUpload
	modes     map[string]string // filename -> rapid/need_upload/failed
	uploadErr map[string]error
}

type fakeUpload struct {
	path      string
	pid       string
	rapidOnly bool
	sha1      string
	preid     string
}

func (f *fakeRapid) CheckLogin(context.Context) (drives.AccountStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.loginOK {
		return drives.AccountStatus{Configured: true, NeedsLogin: true,
			Message: "登录过期"}, nil
	}
	return drives.AccountStatus{OK: true, Configured: true}, nil
}

func (f *fakeRapid) ListDir(_ context.Context, cid string) ([]drives.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]drives.Entry{}, f.listings[cid]...), nil
}

func (f *fakeRapid) Mkdir(_ context.Context, pid, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mkdirLog = append(f.mkdirLog, pid+"/"+name)
	cid := "dir-" + name
	if _, ok := f.listings[cid]; !ok {
		f.listings[cid] = nil
	}
	f.listings[pid] = append(f.listings[pid],
		drives.Entry{ID: cid, Name: name, IsDir: true})
	return cid, nil
}

func (f *fakeRapid) UploadFile(_ context.Context, path, pid string,
	opts drives.UploadOptions) (drives.UploadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := opts.Filename
	if name == "" {
		name = filepath.Base(path)
	}
	sha1, preid := "", ""
	if opts.Hashed != nil {
		sha1, preid = opts.Hashed.SHA1, opts.Hashed.PreID
	}
	f.uploads = append(f.uploads, fakeUpload{path: path, pid: pid,
		rapidOnly: opts.RapidOnly, sha1: sha1, preid: preid})
	if err := f.uploadErr[name]; err != nil {
		return drives.UploadResult{}, err
	}
	mode := f.modes[name]
	if mode == "" {
		mode = "rapid"
	}
	if mode == "need_upload" && !opts.RapidOnly {
		mode = "uploaded" // OSS fallback lands it
	}
	return drives.UploadResult{Mode: mode, Pickcode: "pc-" + name,
		SHA1: sha1, PreID: preid, Size: 1}, nil
}

func TestRapidTaskLifecycleAndRetry(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a.mkv"), "aaaa")
	writeFile(t, filepath.Join(src, "c.mkv"), "cccccc")
	writeFile(t, filepath.Join(src, "sub", "b.mkv"), "bb")
	writeFile(t, filepath.Join(src, "empty.mkv"), "")
	writeFile(t, filepath.Join(src, ".hidden.mkv"), "h")

	fake := &fakeRapid{
		loginOK: true,
		listings: map[string][]drives.Entry{
			// c.mkv already landed with the same size.
			"0": {{ID: "f1", Name: "c.mkv", Size: 6, Pickcode: "pc-c"}},
		},
		modes: map[string]string{"a.mkv": "rapid", "b.mkv": "need_upload"},
	}
	h := newHarness(t, Options{
		RunRapidSync: true,
		RapidClientFactory: func(cookie string) (RapidClient, error) {
			fake.mu.Lock()
			fake.cookie = cookie
			fake.mu.Unlock()
			if cookie == "" {
				return nil, errP115NotLoggedIn
			}
			return fake, nil
		},
	})
	h.setSecret(t, KeyP115Cookie, "UID=fake")

	// run_immediately while gated: 423 and nothing created.
	code, raw := h.do(t, "POST", "/api/rapid/tasks", fmt.Sprintf(
		`{"name":"t","source_dir":%q,"run_immediately":true}`, src))
	if code != 423 {
		t.Fatalf("gated create+run = %d %s, want 423", code, raw)
	}
	code, raw = h.do(t, "GET", "/api/rapid/tasks", "")
	if code != 200 || !strings.Contains(string(raw), `"tasks":[]`) {
		t.Fatalf("tasks after gated create = %d %s", code, raw)
	}

	// Create (defaults: dry-run, no fallback), run gated -> 423.
	code, raw = h.do(t, "POST", "/api/rapid/tasks", fmt.Sprintf(
		`{"name":"影片","source_dir":%q,"target_cid":"0","target_path":"/媒体"}`, src))
	var created struct {
		Task rapidTask `json:"task"`
	}
	if code != 201 || json.Unmarshal(raw, &created) != nil {
		t.Fatalf("create = %d %s", code, raw)
	}
	task := created.Task
	if !task.DryRun || task.UploadFallback || task.Enabled {
		t.Fatalf("task defaults = %+v, want dry-run/no-fallback/disabled", task)
	}
	if code, _ := h.do(t, "POST",
		fmt.Sprintf("/api/rapid/tasks/%d/run", task.ID), `{}`); code != 423 {
		t.Fatalf("gated run = %d, want 423", code)
	}

	h.set(t, KeyWriteEnabled, "1")
	run := func(path, body string) rapidRun {
		t.Helper()
		code, raw := h.do(t, "POST", path, body)
		var out struct {
			Task rapidTask `json:"task"`
			Run  rapidRun  `json:"run"`
		}
		if code != 202 || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("POST %s = %d %s, want 202", path, code, raw)
		}
		return out.Run
	}

	// Dry run: a=dry_hit, b=dry_miss, c=dry_exists, empty=failed.
	r1 := run(fmt.Sprintf("/api/rapid/tasks/%d/run", task.ID), `{}`)
	if r1.Status != "completed" || r1.Total != 4 || r1.RapidOK != 1 ||
		r1.NeedUpload != 1 || r1.Skipped != 1 || r1.Failed != 1 {
		t.Fatalf("dry run = %+v", r1)
	}
	fake.mu.Lock()
	if len(fake.mkdirLog) != 0 {
		t.Fatalf("dry run created remote dirs: %v", fake.mkdirLog)
	}
	for _, u := range fake.uploads {
		if !u.rapidOnly {
			t.Fatalf("dry upload not RapidOnly: %+v", u)
		}
		if u.sha1 == "" || u.preid == "" {
			t.Fatalf("upload missing hash triple: %+v", u)
		}
	}
	if fake.cookie != "UID=fake" {
		t.Fatalf("factory cookie = %q, want secret value passed through", fake.cookie)
	}
	fake.mu.Unlock()

	// Retry as real run without fallback: a lands rapid_ok (dry_hit
	// is not an incremental success), b need_upload, c skipped_exists,
	// empty failed again; subdir is created remotely.
	r2 := run(fmt.Sprintf("/api/rapid/tasks/%d/retry", task.ID),
		`{"dry_run":false,"upload_fallback":false}`)
	if r2.RapidOK != 1 || r2.NeedUpload != 1 || r2.Skipped != 1 || r2.Failed != 1 {
		t.Fatalf("retry1 = %+v", r2)
	}
	fake.mu.Lock()
	if len(fake.mkdirLog) != 1 || fake.mkdirLog[0] != "0/sub" {
		t.Fatalf("mkdir log = %v, want [0/sub]", fake.mkdirLog)
	}
	fake.mu.Unlock()

	// Retry with OSS fallback: a+c incremental-skipped (no history),
	// b uploaded, empty failed.
	r3 := run(fmt.Sprintf("/api/rapid/tasks/%d/retry", task.ID),
		`{"upload_fallback":true}`)
	if r3.Uploaded != 1 || r3.Skipped != 2 || r3.Failed != 1 || r3.RapidOK != 0 {
		t.Fatalf("retry2 = %+v", r3)
	}

	// Task list carries latest run; history rows in the ledger.
	code, raw = h.do(t, "GET", "/api/rapid/tasks", "")
	var listed struct {
		Tasks []rapidTask `json:"tasks"`
	}
	if code != 200 || json.Unmarshal(raw, &listed) != nil || len(listed.Tasks) != 1 ||
		listed.Tasks[0].LatestRun == nil || listed.Tasks[0].LatestRun.ID != r3.ID || listed.Tasks[0].Running {
		t.Fatalf("list tasks = %d %s", code, raw)
	}
	var runCount int
	if err := h.st.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM rapid_runs WHERE task_id=$1`, task.ID).Scan(&runCount); err != nil || runCount != 3 {
		t.Fatalf("runs count = %d err=%v", runCount, err)
	}
	var histRel, histSHA, histPre, histTarget string
	if err := h.st.Pool().QueryRow(context.Background(), `
SELECT rel_path, sha1, preid, target_path FROM rapid_history
WHERE task_id=$1 AND status='uploaded'`, task.ID).Scan(&histRel, &histSHA, &histPre, &histTarget); err != nil ||
		histRel != "sub/b.mkv" || histSHA == "" || histTarget != "/媒体/sub/b.mkv" {
		t.Fatalf("history uploaded = %s %s %s err=%v", histRel, histSHA, histTarget, err)
	}
	// Hash in history is the real file hash.
	wantHash, err := drives.HashFile(filepath.Join(src, "sub", "b.mkv"), nil)
	if err != nil || histSHA != wantHash.SHA1 || histPre != wantHash.PreID {
		t.Fatalf("history hash = %s/%s, want %s/%s",
			histSHA, histPre, wantHash.SHA1, wantHash.PreID)
	}
}

func TestRapidLoginFailureIsRetryable(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "a.mkv"), "aaaa")
	fake := &fakeRapid{loginOK: false,
		listings: map[string][]drives.Entry{"0": nil},
		modes:    map[string]string{}}
	h := newHarness(t, Options{
		RunRapidSync: true,
		RapidClientFactory: func(cookie string) (RapidClient, error) {
			if cookie == "" {
				return nil, errP115NotLoggedIn
			}
			return fake, nil
		},
	})
	h.set(t, KeyWriteEnabled, "1")
	h.setSecret(t, KeyP115Cookie, "UID=fake")
	code, raw := h.do(t, "POST", "/api/rapid/tasks", fmt.Sprintf(
		`{"name":"t","source_dir":%q,"dry_run":false,"run_immediately":true}`, src))
	var out struct {
		Task rapidTask `json:"task"`
		Run  rapidRun  `json:"run"`
	}
	if code != 202 || json.Unmarshal(raw, &out) != nil {
		t.Fatalf("create+run = %d %s", code, raw)
	}
	if out.Run.Status != "failed" || !strings.Contains(out.Run.Message, "登录过期") {
		t.Fatalf("login-failed run = %+v", out.Run)
	}
	// Retry with a healthy login succeeds.
	fake.mu.Lock()
	fake.loginOK = true
	fake.mu.Unlock()
	code, raw = h.do(t, "POST",
		fmt.Sprintf("/api/rapid/tasks/%d/retry", out.Task.ID), `{}`)
	if code != 202 || json.Unmarshal(raw, &out) != nil ||
		out.Run.Status != "completed" || out.Run.RapidOK != 1 {
		t.Fatalf("retry after login fix = %d %s", code, raw)
	}
	// Nothing left to retry: explicit 409.
	if code, _ := h.do(t, "POST",
		fmt.Sprintf("/api/rapid/tasks/%d/retry", out.Task.ID), `{}`); code != 409 {
		t.Fatalf("retry with nothing pending = %d, want 409", code)
	}
	// Unknown task: 404 on run/retry.
	if code, _ := h.do(t, "POST", "/api/rapid/tasks/999999/run", `{}`); code != 404 {
		t.Fatalf("run unknown = %d, want 404", code)
	}
}
