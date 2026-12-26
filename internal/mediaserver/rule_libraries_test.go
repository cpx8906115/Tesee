package mediaserver

// Rule libraries （规则动态分库， schema v32): spec validation,
// buildListQueries rule conditions + distinct-count exclusion,
// seed rows, admin CRUD, and the Emby Views/Items/Latest
// wiring. DB tests use a minimal direct-insert fixture (no
// scanner/TMDB): items are rows with controlled
// path/year/rating/genres, which is exactly what rules match.

import (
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
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestRuleSpecValidation(t *testing.T) {
	valid := []string{
		`{}`,
		`null`,
		`{"types":["movie","series"],"year_min":2026}`,
		`{"types":["series"],"path_contains_any":["国产","华语"],"path_excludes_any":["国漫","动漫","动画"],"genres_exclude_any":["动画","Animation"]}`,
		`{"types":["movie"],"rating_min":8}`,
		`{"year_min":1990,"year_max":1999,"rating_min":0,"genres_any":["剧情"],"library_ids":[1,2]}`,
		`{"types":["album","audiobook","video"]}`,
	}
	for _, raw := range valid {
		if _, err := ParseRuleSpec(json.RawMessage(raw)); err != nil {
			t.Errorf("ParseRuleSpec(%s) = %v, want ok", raw, err)
		}
	}
	invalid := []string{
		`{"year_mim":2026}`,                 // unknown field
		`{"types":["episode"]}`,             // leaf type
		`{"types":["season"]}`,              // leaf type
		`{"types":["audio"]}`,               // leaf type
		`{"types":[""]}`,                    // empty type
		`{"rating_min":10.5}`,               // rating range
		`{"rating_min":-1}`,                 // rating range
		`{"year_min":1800}`,                 // year range
		`{"year_max":2200}`,                 // year range
		`{"year_min":2026,"year_max":2020}`, // inverted range
		`{"genres_any":[""]}`,               // empty entry
		`{"path_contains_any":["  "]}`,      // blank entry
		`{"path_excludes_any":[""]}`,        // empty exclude entry
		`{"genres_exclude_any":["  "]}`,     // blank exclude entry
		`{"library_ids":[0]}`,               // non-positive id
		`{"library_ids":[-3]}`,              // non-positive id
		`{"types":["movie"]} {"types":[]}`,  // trailing data
		`{"path_contains_all":["` + strings.Repeat("长", 129) + `"]}`, // too long
		`["movie"]`, // not an object
	}
	for _, raw := range invalid {
		if _, err := ParseRuleSpec(json.RawMessage(raw)); err == nil {
			t.Errorf("ParseRuleSpec(%s) = ok, want error", raw)
		}
	}
	// Normalization trims + dedupes.
	spec, err := ParseRuleSpec(json.RawMessage(
		`{"types":[" Movie ","movie"],"genres_any":[" 剧情 ","剧情"],"library_ids":[2,2,1]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Types) != 1 || spec.Types[0] != ItemMovie ||
		len(spec.GenresAny) != 1 || len(spec.LibraryIDs) != 2 {
		t.Fatalf("normalized spec = %+v", spec)
	}
}

func TestBuildListQueriesRule(t *testing.T) {
	spec := RuleSpec{
		Types:            []string{ItemMovie},
		YearMin:          2020,
		YearMax:          2026,
		RatingMin:        8,
		GenresAny:        []string{"剧情"},
		GenresExcludeAny: []string{"动画"},
		PathContainsAny:  []string{`100%_x\`, "国产"},
		PathContainsAll:  []string{"华语"},
		PathExcludesAny:  []string{"国漫"},
		LibraryIDs:       []int64{3, 4},
	}
	countSQL, pageSQL, countArgs, _, err := buildListQueries(ItemFilter{
		UserID: 7, Types: []string{ItemMovie, ItemSeries},
		Rule: &spec, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rule conditions are not copy-invariant: the distinct-key
	// count must be off even though no other filter blocks it.
	// (Marker is the presentation-key alias; the canonical-
	// shell predicate's own-episode subquery also contains
	// SELECT DISTINCT.)
	if strings.Contains(countSQL, "AS k FROM items i") {
		t.Fatalf("rule count used distinct-key fold:\n%s", countSQL)
	}
	for _, want := range []string{
		"i.type = ANY(", // f.Types and rule types (intersection)
		"i.year >= $",
		"i.year > 0 AND i.year <= $",
		"i.community_rating >= $",
		"i.genres ?| $",
		"NOT (i.genres ?| $",
		"NOT ((i.path ILIKE",
		"i.library_id = ANY($",
		"i.path ILIKE",
		"i.source_path ILIKE",
		"ESCAPE '\\'",
	} {
		if !strings.Contains(countSQL, want) || !strings.Contains(pageSQL, want) {
			t.Errorf("queries missing %q\ncount: %s\npage: %s", want, countSQL, pageSQL)
		}
	}
	if n := strings.Count(countSQL, "i.type = ANY("); n != 2 {
		t.Errorf("type predicates = %d, want 2 (request ∩ rule)", n)
	}
	// Path keyword wildcards are escaped in the bound arg.
	found := false
	for _, a := range countArgs {
		if s, ok := a.(string); ok && s == `100\%\_x\\` {
			found = true
		}
	}
	if !found {
		t.Errorf("escaped path arg not found in %v", countArgs)
	}

	// Empty rule Types = all eligible top-level types, so a
	// rating-only rule cannot surface episodes/tracks.
	ratingOnly := RuleSpec{RatingMin: 8}
	_, _, args, _, err := buildListQueries(ItemFilter{
		UserID: 7, Rule: &ratingOnly, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, a := range args {
		if types, ok := a.([]string); ok && len(types) == len(ruleItemTypes) {
			found = true
		}
	}
	if !found {
		t.Errorf("empty rule types did not expand to top-level set: %v", args)
	}
}

// Rule-library routes sit behind auth (per-viewer permissions
// inside); only chart refresh is admin-wrapped.
func TestRegisterAdminRuleLibraryRoutes(t *testing.T) {
	mux := http.NewServeMux()
	marker := func(name string) func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Route", name)
				w.WriteHeader(http.StatusTeapot)
			})
		}
	}
	(&Service{}).RegisterAdmin(mux, marker("auth"), marker("admin"))
	for _, rt := range []struct{ method, path, want string }{
		{"GET", "/api/media/rule-libraries", "auth"},
		{"POST", "/api/media/rule-libraries", "auth"},
		{"PUT", "/api/media/rule-libraries/1", "auth"},
		{"DELETE", "/api/media/rule-libraries/1", "auth"},
		{"GET", "/api/media/rule-libraries/1/items", "auth"},
		{"POST", "/api/media/rule-libraries/preview", "auth"},
		{"GET", "/api/media/rule-templates", "auth"},
		{"POST", "/api/media/rule-libraries/from-template", "auth"},
		{"POST", "/api/media/charts/refresh", "admin"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusTeapot || rec.Header().Get("X-Route") != rt.want {
			t.Errorf("%s %s: %d route=%q, want %s",
				rt.method, rt.path, rec.Code, rec.Header().Get("X-Route"), rt.want)
		}
	}
}

type ruleFixture struct {
	svc    *Service
	store  *store.Store
	emby   *httptest.Server
	admin  *httptest.Server
	token  string
	userID int64
}

func newRuleFixture(t *testing.T) *ruleFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.disableChartAutoRefresh = true
	user, err := st.CreateUser(ctx, "admin", "unused-hash")
	if err != nil {
		t.Fatal(err)
	}
	token, err := st.CreateSession(ctx, user.ID, time.Hour, "rule-test")
	if err != nil {
		t.Fatal(err)
	}
	emby := httptest.NewServer(svc.EmbyHandler())
	t.Cleanup(emby.Close)
	mux := http.NewServeMux()
	identity := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		})
	}
	svc.RegisterAdmin(mux, identity, identity)
	admin := httptest.NewServer(mux)
	t.Cleanup(admin.Close)
	return &ruleFixture{svc: svc, store: st, emby: emby, admin: admin,
		token: token, userID: user.ID}
}

func (f *ruleFixture) insertLibrary(t *testing.T, name, typ string) int64 {
	t.Helper()
	var id int64
	err := f.store.Pool().QueryRow(context.Background(),
		`INSERT INTO libraries (name, type) VALUES ($1,$2) RETURNING id`,
		name, typ).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *ruleFixture) insertItem(t *testing.T, libID int64, typ, name string,
	year int, rating float64, genres, path string) int64 {
	t.Helper()
	var id int64
	err := f.store.Pool().QueryRow(context.Background(), `
INSERT INTO items (library_id, type, name, sort_name, year, path,
                   community_rating, genres)
VALUES ($1,$2,$3,$3,$4,$5,$6,$7::jsonb) RETURNING id`,
		libID, typ, name, year, path, rating, genres).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	if typ == ItemSeries {
		// A series with no episodes is an empty shell and
		// never surfaces in lists; give it one episode.
		if _, err := f.store.Pool().Exec(context.Background(), `
INSERT INTO items (library_id, parent_id, series_id, type, name,
                   sort_name, season_no, episode_no, path)
VALUES ($1,$2,$2,'episode',$3,$3,1,1,$4)`,
			libID, id, name+" S01E01", path+"/S01E01.mkv"); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (f *ruleFixture) embyGet(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", f.emby.URL+path, nil)
	req.Header.Set("X-Emby-Token", f.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("GET %s: decode %v (%s)", path, err, body)
	}
	return resp.StatusCode, out
}

func embyItemNames(dto map[string]any) []string {
	raw, _ := dto["Items"].([]any)
	names := make([]string, 0, len(raw))
	for _, v := range raw {
		names = append(names, fmt.Sprint(v.(map[string]any)["Name"]))
	}
	return names
}

func (f *ruleFixture) adminDo(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, f.admin.URL+path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestRuleLibrariesSeedCRUDAndEmby(t *testing.T) {
	f := newRuleFixture(t)
	ctx := context.Background()

	// Seed rows from the v32 migration (empty table only).
	seeds, err := f.svc.ListRuleLibraries(ctx, f.userID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(seeds) != 3 {
		t.Fatalf("seeds = %+v, want 3", seeds)
	}
	wantSeeds := []struct{ name, typ string }{
		{"国产剧", LibraryTVShows}, {"2026新片", LibraryMixed}, {"高分电影", LibraryMovies},
	}
	seedByName := map[string]RuleLibrary{}
	for i, want := range wantSeeds {
		if seeds[i].Name != want.name || seeds[i].Type != want.typ ||
			!seeds[i].Enabled || seeds[i].SortOrder != i || seeds[i].ItemCount != 0 {
			t.Fatalf("seed %d = %+v, want %s/%s", i, seeds[i], want.name, want.typ)
		}
		seedByName[seeds[i].Name] = seeds[i]
	}
	if got := seedByName["国产剧"].Rules; len(got.Types) != 1 ||
		got.Types[0] != ItemSeries || len(got.PathContainsAny) != 2 ||
		len(got.PathExcludesAny) != 3 || len(got.GenresExcludeAny) != 2 {
		t.Fatalf("国产剧 rules = %+v", got)
	}
	if got := seedByName["2026新片"].Rules; got.YearMin != 2026 {
		t.Fatalf("2026新片 rules = %+v", got)
	}
	if got := seedByName["高分电影"].Rules; got.RatingMin != 8 {
		t.Fatalf("高分电影 rules = %+v", got)
	}

	// Library content the seeds should slice three ways.
	libMovies := f.insertLibrary(t, "电影", LibraryMovies)
	libTV := f.insertLibrary(t, "剧集", LibraryTVShows)
	f.insertItem(t, libMovies, ItemMovie, "高分新片", 2026, 9.1,
		`["剧情"]`, "/media/电影/高分新片 (2026).strm")
	f.insertItem(t, libMovies, ItemMovie, "低分旧片", 2020, 6.0,
		`["喜剧"]`, "/media/电影/低分旧片 (2020).strm")
	f.insertItem(t, libMovies, ItemMovie, "华语高分", 2024, 8.5,
		`["剧情"]`, "/media/华语电影/华语高分 (2024).strm")
	f.insertItem(t, libTV, ItemSeries, "国产剧A", 2026, 8.8,
		`["剧情"]`, "/media/国产剧/国产剧A")
	f.insertItem(t, libTV, ItemSeries, "美剧B", 2026, 7.0,
		`["剧情"]`, "/media/美剧/美剧B")
	f.insertItem(t, libTV, ItemSeries, "国漫C", 2023, 8.2,
		`["动画"]`, "/media/国漫/国漫C")
	// Anime archived under the 国产剧 folder: path keyword
	// hits, genre exclusion must still keep it out.
	f.insertItem(t, libTV, ItemSeries, "国产动画D", 2024, 7.5,
		`["动画","剧情"]`, "/media/国产剧/国产动画D")

	counts := map[string]int{}
	libs, err := f.svc.ListRuleLibraries(ctx, f.userID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rl := range libs {
		counts[rl.Name] = rl.ItemCount
	}
	// 国产剧： only 国产剧A （国漫C path-excluded, 国产动画D
	// genre-excluded, 华语高分 is a movie — type gate).
	// 2026新片： 高分新片+国产剧A+美剧B. 高分电影： 高分新片+华语高分.
	if counts["国产剧"] != 1 || counts["2026新片"] != 3 || counts["高分电影"] != 2 {
		t.Fatalf("seed counts = %v, want 国产剧1/2026新片3/高分电影2", counts)
	}
	guochan := seedByName["国产剧"]
	xinpian := seedByName["2026新片"]

	// --- Emby Views: physical + enabled rule folders. ---
	code, views := f.embyGet(t, fmt.Sprintf("/Users/%d/Views", f.userID))
	if code != 200 {
		t.Fatalf("Views = %d", code)
	}
	viewByID := map[string]map[string]any{}
	for _, v := range views["Items"].([]any) {
		m := v.(map[string]any)
		viewByID[fmt.Sprint(m["Id"])] = m
	}
	ruleView, ok := viewByID[ruleViewID(guochan.ID)]
	if !ok || ruleView["Type"] != "CollectionFolder" ||
		ruleView["CollectionType"] != LibraryTVShows ||
		ruleView["ChildCount"] != float64(1) {
		t.Fatalf("国产剧 view = %v (all %v)", ruleView, viewByID)
	}
	if _, ok := viewByID[libraryViewID(libMovies)]; !ok {
		t.Fatalf("physical library view missing: %v", viewByID)
	}

	// --- Emby Items under ParentId=rule-{id}. ---
	itemsPath := func(q string) string {
		return fmt.Sprintf("/Users/%d/Items?ParentId=%s%s", f.userID, ruleViewID(guochan.ID), q)
	}
	_, dto := f.embyGet(t, itemsPath(""))
	if names := embyItemNames(dto); len(names) != 1 || names[0] != "国产剧A" ||
		dto["TotalRecordCount"] != float64(1) {
		t.Fatalf("rule items = %v total %v", names, dto["TotalRecordCount"])
	}
	// IncludeItemTypes intersects with rule types: Movie ∩
	// series-rule = empty, never unfiltered.
	_, dto = f.embyGet(t, itemsPath("&IncludeItemTypes=Movie"))
	if names := embyItemNames(dto); len(names) != 0 {
		t.Fatalf("rule∩Movie = %v, want empty", names)
	}
	// SearchTerm + paging + sort ride on top of the rule.
	_, dto = f.embyGet(t, itemsPath("&SearchTerm=国漫"))
	if names := embyItemNames(dto); len(names) != 0 {
		t.Fatalf("rule search = %v", names)
	}
	_, dto = f.embyGet(t, itemsPath("&Limit=1"))
	if names := embyItemNames(dto); len(names) != 1 ||
		dto["TotalRecordCount"] != float64(1) {
		t.Fatalf("rule page = %v total %v", names, dto["TotalRecordCount"])
	}
	_, dto = f.embyGet(t, fmt.Sprintf(
		"/Users/%d/Items?ParentId=%s&SortBy=CommunityRating&SortOrder=Descending",
		f.userID, ruleViewID(xinpian.ID)))
	if names := embyItemNames(dto); len(names) != 3 || names[0] != "高分新片" {
		t.Fatalf("rule sorted = %v, want 高分新片 first", names)
	}
	// BoxSet inside a rule library: empty, not global collections.
	_, dto = f.embyGet(t, itemsPath("&IncludeItemTypes=BoxSet"))
	if names := embyItemNames(dto); len(names) != 0 {
		t.Fatalf("rule BoxSet = %v, want empty", names)
	}
	// Invalid/absent rule ParentId: empty, never whole library.
	for _, parent := range []string{"rule-999999", "rule-abc", "rule-0", "rule--1"} {
		_, dto = f.embyGet(t, fmt.Sprintf("/Users/%d/Items?ParentId=%s", f.userID, parent))
		if names := embyItemNames(dto); len(names) != 0 {
			t.Fatalf("ParentId=%s = %v, want empty", parent, names)
		}
	}
	// Detail + Ids resolve the rule folder.
	code, dto = f.embyGet(t, "/Items/"+ruleViewID(guochan.ID))
	if code != 200 || dto["Type"] != "CollectionFolder" ||
		dto["ChildCount"] != float64(1) {
		t.Fatalf("rule detail = %d %v", code, dto)
	}
	_, dto = f.embyGet(t, "/Users/"+fmt.Sprint(f.userID)+"/Items?Ids="+ruleViewID(guochan.ID))
	if names := embyItemNames(dto); len(names) != 1 || names[0] != "国产剧" {
		t.Fatalf("Ids=rule = %v", names)
	}

	// --- Latest inside a rule library. ---
	req, _ := http.NewRequest("GET", fmt.Sprintf(
		"%s/Users/%d/Items/Latest?ParentId=%s&Limit=20",
		f.emby.URL, f.userID, ruleViewID(xinpian.ID)), nil)
	req.Header.Set("X-Emby-Token", f.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var latest []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&latest); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(latest) != 3 {
		t.Fatalf("rule Latest = %v, want 3", latest)
	}
	req, _ = http.NewRequest("GET", fmt.Sprintf(
		"%s/Users/%d/Items/Latest?ParentId=rule-999999", f.emby.URL, f.userID), nil)
	req.Header.Set("X-Emby-Token", f.token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	latest = nil
	if err := json.NewDecoder(resp.Body).Decode(&latest); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(latest) != 0 {
		t.Fatalf("invalid rule Latest = %v, want empty", latest)
	}

	// --- Admin CRUD. ---
	code, body := f.adminDo(t, "POST", "/api/media/rule-libraries",
		`{"name":"剧情高分","type":"movies","rules":{"types":["movie"],"rating_min":8,"genres_any":["剧情"]},"sort_order":10}`)
	if code != 201 {
		t.Fatalf("create = %d %s", code, body)
	}
	var created RuleLibrary
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.ItemCount != 2 || !created.Enabled {
		t.Fatalf("created = %+v, want count 2 enabled", created)
	}
	// Unknown rule field / unknown outer field / bad type: 400.
	for _, bad := range []string{
		`{"name":"x","rules":{"year_mim":2026}}`,
		`{"name":"x","bogus":1}`,
		`{"name":"x","type":"bogus"}`,
		`{"name":"","rules":{}}`,
		`{"name":"x","rules":{"types":["episode"]}}`,
	} {
		if code, body := f.adminDo(t, "POST", "/api/media/rule-libraries", bad); code != 400 {
			t.Errorf("create %s = %d %s, want 400", bad, code, body)
		}
	}
	// Merge update: toggle enabled only, spec/name survive.
	code, body = f.adminDo(t, "PUT",
		fmt.Sprintf("/api/media/rule-libraries/%d", created.ID),
		`{"enabled":false}`)
	if code != 200 {
		t.Fatalf("put = %d %s", code, body)
	}
	var updated RuleLibrary
	if err := json.Unmarshal(body, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Enabled || updated.Name != "剧情高分" ||
		updated.Rules.RatingMin != 8 || updated.ItemCount != 2 {
		t.Fatalf("updated = %+v", updated)
	}
	// Disabled: hidden from Emby Views/Items, still listed and
	// previewable in admin.
	_, views = f.embyGet(t, fmt.Sprintf("/Users/%d/Views", f.userID))
	for _, v := range views["Items"].([]any) {
		if fmt.Sprint(v.(map[string]any)["Id"]) == ruleViewID(created.ID) {
			t.Fatalf("disabled rule leaked into Views")
		}
	}
	_, dto = f.embyGet(t, fmt.Sprintf("/Users/%d/Items?ParentId=%s",
		f.userID, ruleViewID(created.ID)))
	if names := embyItemNames(dto); len(names) != 0 {
		t.Fatalf("disabled rule items = %v, want empty", names)
	}
	code, body = f.adminDo(t, "GET",
		fmt.Sprintf("/api/media/rule-libraries/%d/items?limit=1", created.ID), "")
	if code != 200 {
		t.Fatalf("admin preview = %d %s", code, body)
	}
	var preview struct {
		Items []Item      `json:"items"`
		Total int         `json:"total"`
		Rule  RuleLibrary `json:"rule_library"`
	}
	if err := json.Unmarshal(body, &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Total != 2 || len(preview.Items) != 1 ||
		preview.Rule.ID != created.ID {
		t.Fatalf("preview = %+v", preview)
	}
	// List shows all (seeds + created, disabled included).
	code, body = f.adminDo(t, "GET", "/api/media/rule-libraries", "")
	if code != 200 {
		t.Fatalf("list = %d %s", code, body)
	}
	var listed []RuleLibrary
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 4 || listed[3].ID != created.ID {
		t.Fatalf("listed = %+v", listed)
	}
	// Delete removes only the rule; physical data untouched.
	code, _ = f.adminDo(t, "DELETE",
		fmt.Sprintf("/api/media/rule-libraries/%d", created.ID), "")
	if code != 200 {
		t.Fatalf("delete = %d", code)
	}
	code, _ = f.adminDo(t, "DELETE",
		fmt.Sprintf("/api/media/rule-libraries/%d", created.ID), "")
	if code != 404 {
		t.Fatalf("re-delete = %d, want 404", code)
	}
	code, _ = f.adminDo(t, "GET",
		fmt.Sprintf("/api/media/rule-libraries/%d/items", created.ID), "")
	if code != 404 {
		t.Fatalf("deleted preview = %d, want 404", code)
	}
	var itemRows, libRows int
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT (SELECT count(*) FROM items), (SELECT count(*) FROM libraries)`).
		Scan(&itemRows, &libRows); err != nil {
		t.Fatal(err)
	}
	if itemRows != 11 || libRows != 2 {
		t.Fatalf("physical rows after rule delete: items %d libs %d, want 11/2",
			itemRows, libRows)
	}
}

// TestQualityCondIndexFriendlyShape pins the 2026-12-21
// rule-templates timeout fix: quality conditions must stay
// two EXISTS branches (PK self probe + series-index episode
// probe with a UNION group lookup), never the single-EXISTS
// OR form that seq-scanned all items per title (>90s for the
// 4K HDR template count on NAS).
func TestQualityCondIndexFriendlyShape(t *testing.T) {
	for name, cond := range map[string]string{
		"resolution": resolutionCond(2160),
		"hdr":        hdrCond(),
	} {
		for _, want := range []string{
			"q.id = i.id",
			"UNION SELECT i.id",
			"q.type IN ('movie','series','video','album','audiobook')",
		} {
			if !strings.Contains(cond, want) {
				t.Errorf("%s cond missing %q:\n%s", name, want, cond)
			}
		}
		if strings.Contains(cond, "OR (i.tmdb_id = 0 AND g.id = i.id)") {
			t.Errorf("%s cond regressed to OR group lookup:\n%s", name, cond)
		}
	}
}
