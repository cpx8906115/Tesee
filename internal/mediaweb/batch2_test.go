package mediaweb_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/mediaweb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Batch 2 backend, rescued from the old Teseo repo
// (internal/server/batch2_test.go) after the 2026-12-16 merge
// into Tesea: multi-user watch gating, people pages, similar
// items, TMDB collection auto-generation, library update,
// settings whitelist. Real PostgreSQL via testdb (skips without
// TESEA_TEST_DATABASE_URL). Since the FBZ A+B核心 round
// management routes (users/settings/api-keys/library
// CRUD/scan/scrape/rule-libraries/backfills) are back on
// :8320 behind admin/per-viewer permissions; collection
// auto-generate and cloud binding stay :8220-only (404 here).
// Some flows still seed state directly (users via the store,
// the TMDB key via settings, generation via the service).

type batch2Env struct {
	web      *httptest.Server
	media    *httptest.Server
	store    *store.Store
	settings *store.Settings
	svc      *mediaserver.Service
	libID    int64
	rootID   int64
	tmdbFail map[int64]bool
}

type batch2Client struct {
	env    *batch2Env
	cookie string
}

func newBatch2Env(t *testing.T) *batch2Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	// Person-poster serving probes the TMDB image cache;
	// keep it in the test temp dir, not ./data in the repo.
	t.Setenv("TESEA_IMAGE_CACHE_DIR", filepath.Join(dir, "image-cache"))
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := mediaserver.New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetChartAutoRefreshEnabled(false)
	authSvc := auth.New(st, false)
	deps := mediaweb.Deps{
		Store: st, Settings: settings,
		Auth: authSvc, Media: svc,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	env := &batch2Env{store: st, settings: settings, svc: svc, tmdbFail: map[int64]bool{}}
	env.web = httptest.NewServer(mediaweb.WebHandler(deps))
	t.Cleanup(env.web.Close)
	env.media = httptest.NewServer(mediaweb.MediaHandler(deps))
	t.Cleanup(env.media.Close)

	lib, err := svc.CreateLibrary(ctx, "电影", mediaserver.LibraryMovies)
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.AddRoot(ctx, lib.ID, filepath.Join(dir, "movies"))
	if err != nil {
		t.Fatal(err)
	}
	env.libID, env.rootID = lib.ID, root.ID
	return env
}

// fakeTMDB serves movie details: 101/102/105 belong to collection
// 9001, 103/104 to none; ids in env.tmdbFail return 500.
func (e *batch2Env) startFakeTMDB(t *testing.T) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/", func(w http.ResponseWriter, r *http.Request) {
		var id int64
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/movie/"), "%d", &id)
		if e.tmdbFail[id] {
			http.Error(w, "boom", 500)
			return
		}
		coll := "null"
		if id == 101 || id == 102 || id == 105 {
			coll = `{"id":9001,"name":"测试系列","poster_path":"/coll.jpg"}`
		}
		fmt.Fprintf(w, `{"id":%d,"title":"片%d","overview":"简介","release_date":"2020-01-01",`+
			`"vote_average":8.0,"poster_path":"/p%d.jpg","runtime":100,`+
			`"genres":[{"name":"动作"}],"belongs_to_collection":%s}`, id, id, id, coll)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	_ = e.settings.Set(ctx, "tmdb_base_url", srv.URL)
	_ = e.settings.Set(ctx, "tmdb_rate_ms", "0")
}

func (e *batch2Env) insertItem(t *testing.T, typ, name string, year int, tmdbID int64, genres string, rating float64) int64 {
	t.Helper()
	var id int64
	err := e.store.Pool().QueryRow(context.Background(), `
INSERT INTO items(library_id, root_id, type, name, sort_name, year, tmdb_id,
  genres, community_rating, poster_path, path)
VALUES($1,$2,$3,$4,$4,$5,$6,$7::jsonb,$8,'/poster.jpg',$9) RETURNING id`,
		e.libID, e.rootID, typ, name, year, tmdbID, genres, rating,
		"/movies/"+name+".mkv").Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (c *batch2Client) do(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, c.env.web.URL+path, rd)
	req.Header.Set("X-Tesea-Request", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	for _, ck := range resp.Cookies() {
		if ck.Name == auth.CookieName && ck.Value != "" {
			c.cookie = ck.Name + "=" + ck.Value
		}
	}
	return resp.StatusCode, data
}

func batch2Decode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return out
}

func (e *batch2Env) setupAdmin(t *testing.T) *batch2Client {
	t.Helper()
	c := &batch2Client{env: e}
	code, body := c.do(t, "POST", "/api/auth/setup",
		map[string]any{"username": "admin", "password": "admin-password"})
	if code != 200 || c.cookie == "" {
		t.Fatalf("setup: %d %s", code, body)
	}
	return c
}

func (e *batch2Env) login(t *testing.T, username, password string) *batch2Client {
	t.Helper()
	c := &batch2Client{env: e}
	code, body := c.do(t, "POST", "/api/auth/login",
		map[string]any{"username": username, "password": password})
	if code != 200 || c.cookie == "" {
		t.Fatalf("login %s: %d %s", username, code, body)
	}
	return c
}

// createUser seeds an account directly (user-management HTTP
// tests live in accountadmin).
func (e *batch2Env) createUser(t *testing.T, username, password string, isAdmin bool) int64 {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.store.CreateUserWithRole(context.Background(), username, hash, isAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestBatch2MultiUserAndGating(t *testing.T) {
	env := newBatch2Env(t)
	admin := env.setupAdmin(t)
	movieID := env.insertItem(t, "movie", "目标片", 2020, 555, `["动作"]`, 8)
	viewerID := env.createUser(t, "viewer", "viewer-password", false)
	adminUser, err := env.store.UserByName(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	adminID := adminUser.ID

	// Normal user: browse/play/favourite allowed.
	vc := env.login(t, "viewer", "viewer-password")
	for _, path := range []string{"/api/home", "/api/libraries",
		fmt.Sprintf("/api/media/items/%d", movieID),
		fmt.Sprintf("/api/media/items/%d/similar", movieID),
		fmt.Sprintf("/api/media/items/%d/versions", movieID),
		"/api/collections", "/api/auth/me"} {
		if code, body := vc.do(t, "GET", path, nil); code != 200 {
			t.Fatalf("viewer GET %s: %d %s", path, code, body)
		}
	}
	code, body := vc.do(t, "GET", "/api/libraries", nil)
	if code != 200 || strings.Contains(string(body), `"roots"`) ||
		strings.Contains(string(body), "/movies") {
		t.Fatalf("viewer libraries leaked root paths: %d %s", code, body)
	}
	code, body = vc.do(t, "GET", fmt.Sprintf("/api/media/items/%d", movieID), nil)
	viewerItem := batch2Decode(t, body)
	if code != 200 || viewerItem["path"] != "目标片.mkv" {
		t.Fatalf("viewer item path not desensitised: %d %s", code, body)
	}
	if _, leaked := viewerItem["source_path"]; leaked {
		t.Fatalf("viewer item leaked source_path: %s", body)
	}
	if code, body := vc.do(t, "POST", fmt.Sprintf("/api/media/items/%d/favorite", movieID),
		map[string]any{"favorite": true}); code != 200 {
		t.Fatalf("viewer favorite: %d %s", code, body)
	}

	// Management is back on :8320 (FBZ A+B核心） behind
	// permissions: admin-only routes 403 for the viewer and
	// work for the admin; the rule-library API is per-viewer
	// (viewer creates a personal library, cannot touch the
	// public seeds); collection auto-generate stays :8220.
	adminOnly := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/libraries", map[string]any{"name": "x"}},
		{"PUT", fmt.Sprintf("/api/libraries/%d", env.libID), map[string]any{"name": "x"}},
		{"DELETE", fmt.Sprintf("/api/libraries/%d", env.libID), nil},
		{"POST", fmt.Sprintf("/api/libraries/%d/roots", env.libID), map[string]any{"path": "/x"}},
		{"DELETE", fmt.Sprintf("/api/libraries/%d/roots/%d", env.libID, env.rootID), nil},
		{"POST", fmt.Sprintf("/api/libraries/%d/scan", env.libID), map[string]any{}},
		{"GET", "/api/scan-runs", nil},
		{"POST", fmt.Sprintf("/api/media/items/%d/scrape", movieID), nil},
		{"GET", fmt.Sprintf("/api/media/items/%d/scrape/candidates", movieID), nil},
		{"POST", fmt.Sprintf("/api/media/items/%d/scrape/manual", movieID), map[string]any{}},
		{"GET", "/api/media/runtime-backfill", nil},
		{"POST", "/api/media/runtime-backfill", map[string]any{}},
		{"GET", "/api/media/people-backfill", nil},
		{"POST", "/api/media/people-backfill", map[string]any{}},
		{"POST", "/api/media/charts/refresh", nil},
		{"GET", "/api/settings", nil},
		{"PUT", "/api/settings/server_name", map[string]any{"value": "x"}},
		{"GET", "/api/users", nil},
		{"POST", "/api/users", map[string]any{"username": "evil", "password": "evil-password", "is_admin": true}},
		{"PUT", fmt.Sprintf("/api/users/%d", viewerID), map[string]any{"is_admin": true}},
		{"DELETE", fmt.Sprintf("/api/users/%d", adminID), nil},
		{"GET", "/api/api-keys", nil},
		{"POST", "/api/api-keys", map[string]any{"app_name": "x"}},
		{"DELETE", "/api/api-keys/1", nil},
		{"GET", "/api/logs", nil},
	}
	for _, f := range adminOnly {
		if code, body := vc.do(t, f.method, f.path, f.body); code != 403 {
			t.Fatalf("viewer %s %s: %d %s, want 403 (admin-only on 8320)",
				f.method, f.path, code, body)
		}
	}
	// Admin reads on the same surface succeed (destructive
	// admin routes are route-shape covered in mediaserver
	// marker tests; not exercised against this fixture).
	for _, path := range []string{
		"/api/scan-runs", "/api/media/runtime-backfill",
		"/api/media/people-backfill", "/api/settings",
		"/api/users", "/api/api-keys", "/api/logs",
		"/api/media/rule-libraries", "/api/media/rule-templates",
	} {
		if code, body := admin.do(t, "GET", path, nil); code != 200 {
			t.Fatalf("admin GET %s: %d %s, want 200", path, code, body)
		}
	}
	// Rule libraries per-viewer: viewer list = public seeds,
	// create lands personal, public seed PUT/DELETE 403.
	code, body = vc.do(t, "GET", "/api/media/rule-libraries", nil)
	if code != 200 {
		t.Fatalf("viewer rule list: %d %s", code, body)
	}
	var viewerRules []map[string]any
	if err := json.Unmarshal(body, &viewerRules); err != nil || len(viewerRules) != 3 {
		t.Fatalf("viewer rules = %s err=%v, want 3 public seeds", body, err)
	}
	seedID := int64(viewerRules[0]["id"].(float64))
	if code, body := vc.do(t, "PUT",
		fmt.Sprintf("/api/media/rule-libraries/%d", seedID),
		map[string]any{"enabled": false}); code != 403 {
		t.Fatalf("viewer PUT public rule: %d %s, want 403", code, body)
	}
	if code, body := vc.do(t, "DELETE",
		fmt.Sprintf("/api/media/rule-libraries/%d", seedID), nil); code != 403 {
		t.Fatalf("viewer DELETE public rule: %d %s, want 403", code, body)
	}
	code, body = vc.do(t, "POST", "/api/media/rule-libraries",
		map[string]any{"name": "我的私藏", "rules": map[string]any{
			"types": []string{"movie"}}})
	if code != 201 {
		t.Fatalf("viewer create rule: %d %s", code, body)
	}
	created := batch2Decode(t, body)
	if int64(created["owner_id"].(float64)) != viewerID {
		t.Fatalf("viewer rule owner = %v, want %d (personal)", created["owner_id"], viewerID)
	}
	// Collection auto-generate is still :8220-only.
	for name, c := range map[string]*batch2Client{"viewer": vc, "admin": admin} {
		if code, body := c.do(t, "POST", "/api/collections/auto-generate",
			map[string]any{}); code != 404 {
			t.Fatalf("%s auto-generate: %d %s, want 404", name, code, body)
		}
	}
	// Unauthenticated: reads and management alike 401.
	anon := &batch2Client{env: env}
	if code, _ := anon.do(t, "GET", "/api/home", nil); code != 401 {
		t.Fatalf("anon home: %d, want 401", code)
	}
	if code, _ := anon.do(t, "GET", "/api/users", nil); code != 401 {
		t.Fatalf("anon users: %d, want 401", code)
	}

	// Emby login for a normal user (multi-user client path).
	env.createUser(t, "kid", "kid-password", false)
	resp, err := http.Post(env.media.URL+"/Users/AuthenticateByName", "application/json",
		strings.NewReader(`{"Username":"kid","Pw":"kid-password"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	authResp := batch2Decode(t, data)
	userObj, _ := authResp["User"].(map[string]any)
	policy, _ := userObj["Policy"].(map[string]any)
	if resp.StatusCode != 200 || authResp["AccessToken"] == "" ||
		policy["IsAdministrator"] != false {
		t.Fatalf("emby login normal user: %d %s", resp.StatusCode, data)
	}
	req, _ := http.NewRequest("GET",
		env.media.URL+"/Users/"+userObj["Id"].(string)+"/Views", nil)
	req.Header.Set("X-Emby-Token", authResp["AccessToken"].(string))
	vresp, err := http.DefaultClient.Do(req)
	if err != nil || vresp.StatusCode != 200 {
		t.Fatalf("emby views normal user: %v %v", vresp, err)
	}
	vresp.Body.Close()
}

func TestBatch2PeopleAndSimilar(t *testing.T) {
	env := newBatch2Env(t)
	admin := env.setupAdmin(t)
	ctx := context.Background()

	target := env.insertItem(t, "movie", "目标片", 2020, 555, `["动作","科幻"]`, 8)
	sameBoth := env.insertItem(t, "movie", "同类片", 2021, 556, `["动作","科幻"]`, 7)
	oneGenre := env.insertItem(t, "movie", "一类片", 2019, 557, `["动作"]`, 9)
	unrelated := env.insertItem(t, "movie", "无关片", 2020, 558, `["爱情"]`, 10)
	dupCopy := env.insertItem(t, "movie", "目标片副本", 2020, 555, `["动作","科幻"]`, 8)
	series := env.insertItem(t, "series", "剧集", 2020, 559, `["动作","科幻"]`, 9)

	var personID int64
	if err := env.store.Pool().QueryRow(ctx, `
INSERT INTO people(tmdb_id,name,overview,poster_path)
VALUES(777,'某演员','演员简介','/actor.jpg') RETURNING id`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	for _, link := range []struct {
		item int64
		role string
	}{{target, "主角"}, {sameBoth, "配角"}, {series, "客串"}} {
		if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO item_people(item_id,person_id,role,kind,sort_order)
VALUES($1,$2,$3,'Actor',0)`, link.item, personID, link.role); err != nil {
			t.Fatal(err)
		}
	}

	// Person page shape.
	code, body := admin.do(t, "GET", fmt.Sprintf("/api/people/%d", personID), nil)
	if code != 200 {
		t.Fatalf("person detail: %d %s", code, body)
	}
	out := batch2Decode(t, body)
	person, _ := out["person"].(map[string]any)
	if person["name"] != "某演员" || person["tmdb_id"] != float64(777) ||
		person["poster_url"] != fmt.Sprintf("/api/people/%d/poster?w=342", personID) {
		t.Fatalf("person dto: %v", person)
	}
	works, _ := out["items"].([]any)
	if len(works) != 3 {
		t.Fatalf("person works: %v", works)
	}
	foundRole := false
	for _, w := range works {
		work := w.(map[string]any)
		if work["poster_url"] == "" || work["kind"] != "Actor" {
			t.Fatalf("work missing poster/kind: %v", work)
		}
		if int64(work["id"].(float64)) == target && work["role"] == "主角" {
			foundRole = true
		}
	}
	if !foundRole {
		t.Fatalf("target work role missing: %v", works)
	}
	if code, _ := admin.do(t, "GET", "/api/people/999999", nil); code != 404 {
		t.Fatalf("missing person: %d, want 404", code)
	}
	// Person poster redirects to TMDB image CDN.
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/people/%d/poster?w=185", env.web.URL, personID), nil)
	req.Header.Set("Cookie", admin.cookie)
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 || !strings.Contains(resp.Header.Get("Location"), "image.tmdb.org/t/p/w185/actor.jpg") {
		t.Fatalf("person poster: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Item detail carries people[].
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/media/items/%d", target), nil)
	detail := batch2Decode(t, body)
	people, _ := detail["people"].([]any)
	if code != 200 || len(people) != 1 {
		t.Fatalf("item detail people: %d %s", code, body)
	}
	p0 := people[0].(map[string]any)
	if int64(p0["id"].(float64)) != personID || p0["role"] != "主角" ||
		p0["kind"] != "Actor" || p0["poster_url"] == "" {
		t.Fatalf("detail person: %v", p0)
	}

	// Similar: shared-people+genres first, one-genre before
	// unrelated, self/duplicate-tmdb/series excluded.
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/media/items/%d/similar?limit=10", target), nil)
	if code != 200 {
		t.Fatalf("similar: %d %s", code, body)
	}
	sim := batch2Decode(t, body)["items"].([]any)
	var order []int64
	for _, it := range sim {
		m := it.(map[string]any)
		order = append(order, int64(m["id"].(float64)))
		if m["poster_url"] == "" || m["type"] != "movie" {
			t.Fatalf("similar item shape: %v", m)
		}
	}
	if len(order) < 3 || order[0] != sameBoth {
		t.Fatalf("similar order: %v, want %d first", order, sameBoth)
	}
	pos := map[int64]int{}
	for i, id := range order {
		pos[id] = i
	}
	if pos[oneGenre] > pos[unrelated] {
		t.Fatalf("one-genre should outrank unrelated: %v", order)
	}
	for _, excluded := range []int64{target, dupCopy, series} {
		if _, ok := pos[excluded]; ok {
			t.Fatalf("similar must exclude %d: %v", excluded, order)
		}
	}
	if code, _ := admin.do(t, "GET", "/api/media/items/999999/similar", nil); code != 404 {
		t.Fatalf("similar missing item: %d, want 404", code)
	}

	// Version picker (B组 watch surface): bare array, self
	// first, the same-TMDB copy included, paths reduced to
	// file names (no source_path leak).
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/media/items/%d/versions", target), nil)
	if code != 200 {
		t.Fatalf("versions: %d %s", code, body)
	}
	var versions []map[string]any
	if err := json.Unmarshal(body, &versions); err != nil || len(versions) != 2 {
		t.Fatalf("versions shape: %d %s", code, body)
	}
	if int64(versions[0]["id"].(float64)) != target ||
		int64(versions[1]["id"].(float64)) != dupCopy {
		t.Fatalf("versions order: %v, want [%d %d]", versions, target, dupCopy)
	}
	for _, v := range versions {
		if strings.Contains(fmt.Sprint(v["path"]), "/") {
			t.Fatalf("version path not desensitised: %v", v)
		}
		if _, leaked := v["source_path"]; leaked {
			t.Fatalf("version leaked source_path: %v", v)
		}
	}
	if code, _ := admin.do(t, "GET", "/api/media/items/999999/versions", nil); code != 404 {
		t.Fatalf("versions missing item: %d, want 404", code)
	}
}

func TestBatch2CollectionsAutoGenerate(t *testing.T) {
	env := newBatch2Env(t)
	admin := env.setupAdmin(t)
	ctx := context.Background()
	env.startFakeTMDB(t)

	m101 := env.insertItem(t, "movie", "系列一", 2018, 101, `["动作"]`, 8)
	m102 := env.insertItem(t, "movie", "系列二", 2020, 102, `["动作"]`, 8)
	env.insertItem(t, "movie", "独立片", 2021, 103, `["剧情"]`, 8)
	env.insertItem(t, "movie", "失败片", 2022, 104, `["剧情"]`, 8)
	m105 := env.insertItem(t, "movie", "系列三", 2023, 105, `["动作"]`, 8)
	// 105 already checked + grouped (e.g. by an earlier scrape).
	if _, err := env.store.Pool().Exec(ctx, `
UPDATE items SET tmdb_collection_id=9001, tmdb_collection_name='测试系列',
  tmdb_collection_checked_at=now() WHERE id=$1`, m105); err != nil {
		t.Fatal(err)
	}
	env.tmdbFail[104] = true

	// Manual collection (seeded directly; the manual-CRUD API had
	// no UI and was removed) must survive auto-generation untouched.
	var manualID int64
	if err := env.store.Pool().QueryRow(ctx,
		`INSERT INTO collections(name) VALUES('手动合集') RETURNING id`).Scan(&manualID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pool().Exec(ctx,
		`INSERT INTO collection_items(collection_id, item_id) VALUES($1,$2)`,
		manualID, m101); err != nil {
		t.Fatal(err)
	}
	// The trigger stays :8220 management (HTTP contract incl.
	// the all-failed 502 is tested in internal/server); here
	// generation runs through the service and :8320 only
	// serves the collection reads.
	if code, body := admin.do(t, "POST", "/api/collections/auto-generate",
		map[string]any{"limit": 200}); code != 404 {
		t.Fatalf("auto-generate on 8320: %d %s, want 404", code, body)
	}

	// No TMDB key yet: explicit error, nothing fabricated.
	if _, err := env.svc.AutoGenerateCollections(ctx, 200); err == nil ||
		!strings.Contains(err.Error(), "tmdb api key not configured") {
		t.Fatalf("auto-generate without key: %v, want not-configured error", err)
	}
	var collCount int
	_ = env.store.Pool().QueryRow(ctx,
		`SELECT COUNT(*) FROM collections WHERE source='tmdb'`).Scan(&collCount)
	if collCount != 0 {
		t.Fatalf("fabricated %d tmdb collections without key", collCount)
	}

	// Configure the key directly (settings masking tests live
	// with settingsapi).
	if err := env.settings.SetSecret(ctx, "tmdb_api_key", "test-key"); err != nil {
		t.Fatal(err)
	}

	// First run: 101/102/103 checked, 104 fails, group of 3 syncs.
	res, err := env.svc.AutoGenerateCollections(ctx, 200)
	if err != nil {
		t.Fatalf("auto-generate: %v", err)
	}
	if res.Checked != 3 || res.Failed != 1 || res.Created != 1 ||
		res.Updated != 0 || res.Collections != 1 || res.Members != 3 ||
		res.Remaining != 1 {
		t.Fatalf("auto-generate result: %+v", res)
	}
	// Member order by year: 101(2018), 102(2020), 105(2023).
	code, body := admin.do(t, "GET", "/api/collections?limit=60", nil)
	var collPage struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(body, &collPage); err != nil ||
		len(collPage.Items) != 2 || collPage.Total != 2 {
		t.Fatalf("list collections: %d %s", code, body)
	}
	colls := collPage.Items
	// Paging: limit/offset slice the same ordered list, total
	// stays the full count (509 collections must not render at
	// once on the phone).
	code, body = admin.do(t, "GET", "/api/collections?limit=1&offset=1", nil)
	collPage.Items, collPage.Total = nil, 0
	if err := json.Unmarshal(body, &collPage); err != nil ||
		len(collPage.Items) != 1 || collPage.Total != 2 ||
		collPage.Items[0]["id"] != colls[1]["id"] {
		t.Fatalf("paged collections: %d %s", code, body)
	}
	// Legacy shape: no limit/offset (a page still open across
	// the pagination deploy) gets the plain array, not the
	// paged object it would render as 「暂无合集」.
	code, body = admin.do(t, "GET", "/api/collections", nil)
	var legacy []map[string]any
	if err := json.Unmarshal(body, &legacy); err != nil || len(legacy) != 2 {
		t.Fatalf("legacy collections: %d %s", code, body)
	}
	var autoID int64
	for _, c := range colls {
		if c["source"] == "tmdb" {
			autoID = int64(c["id"].(float64))
			if c["name"] != "测试系列" || c["tmdb_collection_id"] != float64(9001) ||
				c["item_count"] != float64(3) {
				t.Fatalf("auto collection dto: %v", c)
			}
		}
	}
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/collections/%d", autoID), nil)
	if code != 200 {
		t.Fatalf("GET code = %d body %s", code, body)
	}
	items := batch2Decode(t, body)["items"].([]any)
	var memberOrder []int64
	for _, it := range items {
		memberOrder = append(memberOrder, int64(it.(map[string]any)["id"].(float64)))
	}
	if fmt.Sprint(memberOrder) != fmt.Sprint([]int64{m101, m102, m105}) {
		t.Fatalf("member order %v, want [%d %d %d]", memberOrder, m101, m102, m105)
	}
	// Manual collection still has its member.
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/collections/%d", manualID), nil)
	if code != 200 {
		t.Fatalf("GET code = %d body %s", code, body)
	}
	if batch2Decode(t, body)["item_count"] != float64(1) {
		t.Fatalf("manual collection disturbed: %s", body)
	}

	// Idempotent re-run: only the failing movie retries, and
	// every fetch failing is visible in the counts (the :8220
	// handler maps checked=0/failed>0 to 502; partial failure
	// above stayed a success).
	res, err = env.svc.AutoGenerateCollections(ctx, 0)
	if err != nil {
		t.Fatalf("idempotent re-run: %v", err)
	}
	if res.Checked != 0 || res.Failed != 1 || res.Created != 0 ||
		res.Updated != 0 || res.Remaining != 1 {
		t.Fatalf("idempotent re-run: %+v", res)
	}
	// Failure fixed: last movie checks (no collection), remaining 0.
	env.tmdbFail[104] = false
	res, err = env.svc.AutoGenerateCollections(ctx, 5)
	if err != nil {
		t.Fatalf("final run: %v", err)
	}
	if res.Checked != 1 || res.Remaining != 0 ||
		res.Collections != 1 || res.Members != 3 {
		t.Fatalf("final run: %+v", res)
	}
	// Item detail exposes collection membership.
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/media/items/%d", m101), nil)
	if code != 200 {
		t.Fatalf("GET code = %d body %s", code, body)
	}
	detail := batch2Decode(t, body)
	if detail["tmdb_collection_id"] != float64(9001) ||
		detail["tmdb_collection_name"] != "测试系列" {
		t.Fatalf("item collection fields: %v", detail)
	}
}

// A regular scrape must stamp the TMDB collection columns (and
// the checked marker) from belongs_to_collection, like the
// manual-scrape path already does; otherwise every scraped
// movie stays "unchecked" and the collection backfill has to
// re-fetch its TMDB detail. This was Teseo's behaviour.
func TestBatch2ScrapeFillsCollection(t *testing.T) {
	env := newBatch2Env(t)
	env.setupAdmin(t)
	env.startFakeTMDB(t)
	_ = env.settings.SetSecret(context.Background(), "tmdb_api_key", "test-key")
	movieID := env.insertItem(t, "movie", "系列一", 2018, 101, `[]`, 0)
	if err := env.svc.ScrapeItem(context.Background(), movieID); err != nil {
		t.Fatal(err)
	}
	it, err := env.svc.GetItem(context.Background(), movieID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if it.TmdbCollectionID != 9001 || it.TmdbCollectionName != "测试系列" {
		t.Fatalf("scrape collection: %+v", it)
	}
	var checked bool
	_ = env.store.Pool().QueryRow(context.Background(),
		`SELECT tmdb_collection_checked_at IS NOT NULL FROM items WHERE id=$1`,
		movieID).Scan(&checked)
	if !checked {
		t.Fatal("scrape did not stamp collection checked marker")
	}
}

// Library update / scan-run history / settings whitelist
// behaviour is covered by mediaserver/settingsapi/internal/
// server tests; on :8320 their permission gating is asserted
// in TestBatch2MultiUserAndGating.
