package mediaserver

// FBZ A+B核心 backend (schema v35): RuleSpec new dimensions
// (countries/resolution/HDR/unplayed/chart), personal rule
// library permissions, preview/templates/from-template, and
// chart membership refresh against fake TMDB/Douban servers.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestRuleSpecNewDimensionsValidation(t *testing.T) {
	valid := []string{
		`{"countries_any":["CN","HK","TW"]}`,
		`{"resolution_min":2160,"hdr_only":true}`,
		`{"resolution_min":480}`,
		`{"unplayed_only":true,"rating_min":7.5}`,
		`{"chart":"douban_top250"}`,
		`{"chart":"netflix"}`,
		`{"chart":"cn_now_playing"}`,
	}
	for _, raw := range valid {
		if _, err := ParseRuleSpec(json.RawMessage(raw)); err != nil {
			t.Errorf("ParseRuleSpec(%s) = %v, want ok", raw, err)
		}
	}
	invalid := []string{
		`{"countries_any":["CHN"]}`,
		`{"countries_any":["C"]}`,
		`{"countries_any":["C1"]}`,
		`{"countries_any":[""]}`,
		`{"resolution_min":1000}`,
		`{"resolution_min":-720}`,
		`{"chart":"imdb_top250"}`,
		`{"chart":""}`,
		`{"hdr_only":"yes"}`,
	}
	for _, raw := range invalid[:len(invalid)-2] {
		if _, err := ParseRuleSpec(json.RawMessage(raw)); err == nil {
			t.Errorf("ParseRuleSpec(%s) = ok, want error", raw)
		}
	}
	// chart:"" is the unset zero value (omitted on marshal);
	// hdr_only as a string is a type error.
	if _, err := ParseRuleSpec(json.RawMessage(`{"hdr_only":"yes"}`)); err == nil {
		t.Errorf("hdr_only string = ok, want error")
	}
	// Countries normalize to upper-case, de-duplicated.
	spec, err := ParseRuleSpec(json.RawMessage(
		`{"countries_any":["cn"," CN ","hk"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.CountriesAny) != 2 || spec.CountriesAny[0] != "CN" ||
		spec.CountriesAny[1] != "HK" {
		t.Fatalf("countries normalized = %v", spec.CountriesAny)
	}
}

func TestBuildListQueriesRuleNewDimensions(t *testing.T) {
	spec := RuleSpec{
		Types:         []string{ItemMovie, ItemSeries},
		CountriesAny:  []string{"CN", "HK"},
		ResolutionMin: 2160,
		HDROnly:       true,
		UnplayedOnly:  true,
		Chart:         ChartDoubanTop250,
	}
	countSQL, pageSQL, countArgs, _, err := buildListQueries(ItemFilter{
		UserID: 7, Rule: &spec, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"i.countries ?| $",
		"chart_memberships",
		"media_streams",
		"jsonb_array_elements",
		"2160p",
		"hdr",
		"NOT (EXISTS (SELECT 1 FROM play_states",
	} {
		if !strings.Contains(countSQL, want) || !strings.Contains(pageSQL, want) {
			t.Errorf("queries missing %q\ncount: %s", want, countSQL)
		}
	}
	if strings.Contains(countSQL, " AS k FROM items i") {
		t.Errorf("rule count used distinct-key fold:\n%s", countSQL)
	}
	foundChart := false
	for _, a := range countArgs {
		if s, ok := a.(string); ok && s == ChartDoubanTop250 {
			foundChart = true
		}
	}
	if !foundChart {
		t.Errorf("chart arg not bound: %v", countArgs)
	}

	// ItemFilter-level dimensions (8320 library page) share
	// the same predicates and also disable the distinct fold.
	countSQL, pageSQL, _, _, err = buildListQueries(ItemFilter{
		UserID: 7, YearMin: 1990, YearMax: 1999,
		CountriesAny: []string{"HK"}, UnplayedOnly: true, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"i.year >= $", "i.year > 0 AND i.year <= $",
		"i.countries ?| $", "NOT (EXISTS (SELECT 1 FROM play_states",
	} {
		if !strings.Contains(countSQL, want) || !strings.Contains(pageSQL, want) {
			t.Errorf("filter queries missing %q\ncount: %s", want, countSQL)
		}
	}
	if strings.Contains(countSQL, " AS k FROM items i") {
		t.Errorf("filter count used distinct-key fold:\n%s", countSQL)
	}
}

func TestRuleViewerPermissions(t *testing.T) {
	admin := RuleViewer{UserID: 1, IsAdmin: true}
	user := RuleViewer{UserID: 2}
	guest := RuleViewer{UserID: 3, IsGuest: true}
	public := &RuleLibrary{OwnerID: 0}
	own := &RuleLibrary{OwnerID: 2}
	other := &RuleLibrary{OwnerID: 9}
	cases := []struct {
		v    RuleViewer
		rl   *RuleLibrary
		view bool
		edit bool
	}{
		{admin, public, true, true},
		{admin, other, true, true},
		{user, public, true, false},
		{user, own, true, true},
		{user, other, false, false},
		{guest, public, true, false},
		{guest, own, true, false}, // owner_id==guest id still not editable
		{guest, other, false, false},
	}
	// Guest viewing a library owned by the guest id: canView
	// is public-only for guests, so fix that expectation.
	cases[6].view = false
	for i, c := range cases {
		if c.v.canView(c.rl) != c.view || c.v.canEdit(c.rl) != c.edit {
			t.Errorf("case %d: view=%v edit=%v, want %v/%v",
				i, c.v.canView(c.rl), c.v.canEdit(c.rl), c.view, c.edit)
		}
	}
	if owner, ok := admin.createOwner(false); !ok || owner != 0 {
		t.Errorf("admin public create owner=%d ok=%v", owner, ok)
	}
	if owner, ok := admin.createOwner(true); !ok || owner != 1 {
		t.Errorf("admin personal create owner=%d ok=%v", owner, ok)
	}
	if owner, ok := user.createOwner(false); !ok || owner != 2 {
		t.Errorf("user create owner=%d ok=%v, want personal", owner, ok)
	}
	if _, ok := guest.createOwner(true); ok {
		t.Errorf("guest create allowed, want forbidden")
	}
}

// --- DB: permissions + preview/templates + charts ---------------------

type fbzClient struct {
	srv *httptest.Server
}

func (c fbzClient) do(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, c.srv.URL+path, rdr)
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

func TestRuleLibrariesPersonalPermissionsTemplates(t *testing.T) {
	f := newRuleFixture(t)
	ctx := context.Background()
	// Guest identity via settings (same口径 as production).
	_ = f.svc.settings.Set(ctx, "guest_enabled", "1")
	_ = f.svc.settings.Set(ctx, "guest_username", "guest")
	user, err := f.store.CreateUserWithRole(ctx, "viewer", "unused-hash", false)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := f.store.CreateUserWithRole(ctx, "guest", "unused-hash", false)
	if err != nil {
		t.Fatal(err)
	}
	adminUser, err := f.store.UserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	clientFor := func(u *store.User) fbzClient {
		mux := http.NewServeMux()
		wrap := func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
			})
		}
		f.svc.RegisterAdmin(mux, wrap, wrap)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return fbzClient{srv}
	}
	admin := clientFor(adminUser)
	viewer := clientFor(user)
	guestC := clientFor(guest)

	// Content: CN 4K HDR high-rated movie (played by viewer),
	// US movie, HK series.
	lib := f.insertLibrary(t, "电影", LibraryMovies)
	cnMovie := f.insertItem(t, lib, ItemMovie, "华语大片", 2024, 9.0,
		`["剧情"]`, "/media/华语大片.2024.2160p.HDR.mkv")
	usMovie := f.insertItem(t, lib, ItemMovie, "美片", 2024, 8.0,
		`["动作"]`, "/media/美片.2024.1080p.mkv")
	hkSeries := f.insertItem(t, lib, ItemSeries, "港剧", 2023, 8.6,
		`["剧情"]`, "/media/港剧")
	for id, countries := range map[int64]string{
		cnMovie: `["CN"]`, usMovie: `["US"]`, hkSeries: `["HK"]`,
	} {
		if _, err := f.store.Pool().Exec(ctx,
			`UPDATE items SET countries=$2::jsonb WHERE id=$1`,
			id, countries); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.Pool().Exec(ctx, `
INSERT INTO play_states (user_id, item_id, played, last_played_at)
VALUES ($1,$2,TRUE,now())`, user.ID, cnMovie); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Pool().Exec(ctx, `
INSERT INTO chart_memberships (chart, item_id, rank)
VALUES ('douban_top250',$1,1)`, cnMovie); err != nil {
		t.Fatal(err)
	}

	// Preview: countries / 4K HDR / chart / unplayed.
	previewCount := func(c fbzClient, rules string) int {
		code, body := c.do(t, "POST", "/api/media/rule-libraries/preview",
			`{"rules":`+rules+`}`)
		if code != 200 {
			t.Fatalf("preview %s = %d %s", rules, code, body)
		}
		var out struct {
			Count int    `json:"count"`
			Items []Item `json:"items"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Items) > 12 {
			t.Fatalf("preview sample = %d, want <=12", len(out.Items))
		}
		return out.Count
	}
	if n := previewCount(viewer, `{"types":["movie","series"],"countries_any":["CN","HK","TW"]}`); n != 2 {
		t.Errorf("huayu preview = %d, want 2", n)
	}
	if n := previewCount(viewer, `{"types":["movie","series"],"resolution_min":2160,"hdr_only":true}`); n != 1 {
		t.Errorf("4khdr preview = %d, want 1", n)
	}
	if n := previewCount(viewer, `{"types":["movie"],"chart":"douban_top250"}`); n != 1 {
		t.Errorf("douban preview = %d, want 1", n)
	}
	// High-rated unplayed for viewer: US movie + HK series
	// (CN movie played). For admin (nothing played): all 3.
	if n := previewCount(viewer, `{"types":["movie","series"],"rating_min":7.5,"unplayed_only":true}`); n != 2 {
		t.Errorf("viewer unplayed preview = %d, want 2", n)
	}
	if n := previewCount(admin, `{"types":["movie","series"],"rating_min":7.5,"unplayed_only":true}`); n != 3 {
		t.Errorf("admin unplayed preview = %d, want 3", n)
	}
	if code, _ := viewer.do(t, "POST", "/api/media/rule-libraries/preview",
		`{"rules":{"chart":"bogus"}}`); code != 400 {
		t.Errorf("bad chart preview = %d, want 400", code)
	}

	// Templates with live counts.
	code, body := viewer.do(t, "GET", "/api/media/rule-templates", "")
	if code != 200 {
		t.Fatalf("templates = %d %s", code, body)
	}
	var templates []RuleTemplate
	if err := json.Unmarshal(body, &templates); err != nil {
		t.Fatal(err)
	}
	if len(templates) != 7 {
		t.Fatalf("templates = %d, want 7", len(templates))
	}
	counts := map[string]int{}
	for _, tpl := range templates {
		counts[tpl.Key] = tpl.Count
	}
	if counts["huayu"] != 2 || counts["4khdr"] != 1 ||
		counts["douban_top250"] != 1 || counts["high_unwatched"] != 2 {
		t.Errorf("template counts = %v", counts)
	}

	// From-template: admin huayu = public, second call existed.
	code, body = admin.do(t, "POST", "/api/media/rule-libraries/from-template",
		`{"key":"huayu"}`)
	if code != 201 {
		t.Fatalf("from-template huayu = %d %s", code, body)
	}
	var created struct {
		RuleLibrary
		Existed bool `json:"existed"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.OwnerID != 0 || created.Existed || created.ItemCount != 2 {
		t.Fatalf("huayu created = %+v", created)
	}
	code, body = admin.do(t, "POST", "/api/media/rule-libraries/from-template",
		`{"key":"huayu"}`)
	if code != 200 {
		t.Fatalf("from-template again = %d %s", code, body)
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if !created.Existed {
		t.Fatalf("second from-template existed=false: %s", body)
	}
	// Viewer high_unwatched = personal even though template
	// is personal-flagged; guest cannot create at all.
	code, body = viewer.do(t, "POST", "/api/media/rule-libraries/from-template",
		`{"key":"high_unwatched"}`)
	if code != 201 {
		t.Fatalf("viewer from-template = %d %s", code, body)
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.OwnerID != user.ID {
		t.Fatalf("high_unwatched owner = %d, want viewer %d",
			created.OwnerID, user.ID)
	}
	personalID := created.ID
	if code, _ := guestC.do(t, "POST",
		"/api/media/rule-libraries/from-template", `{"key":"huayu"}`); code != 403 {
		t.Errorf("guest from-template = %d, want 403", code)
	}
	if code, _ := guestC.do(t, "POST", "/api/media/rule-libraries",
		`{"name":"访客库","rules":{}}`); code != 403 {
		t.Errorf("guest create = %d, want 403", code)
	}
	if code, _ := viewer.do(t, "POST",
		"/api/media/rule-libraries/from-template", `{"key":"bogus"}`); code != 400 {
		t.Errorf("bogus template = %d, want 400", code)
	}

	// Visibility: guest list = public only (3 seeds + huayu),
	// viewer = public + own personal, admin = all.
	listLen := func(c fbzClient) int {
		code, body := c.do(t, "GET", "/api/media/rule-libraries", "")
		if code != 200 {
			t.Fatalf("list = %d %s", code, body)
		}
		var libs []RuleLibrary
		if err := json.Unmarshal(body, &libs); err != nil {
			t.Fatal(err)
		}
		return len(libs)
	}
	if n := listLen(guestC); n != 4 {
		t.Errorf("guest list = %d, want 4 public", n)
	}
	if n := listLen(viewer); n != 5 {
		t.Errorf("viewer list = %d, want 4 public + 1 personal", n)
	}
	if n := listLen(admin); n != 5 {
		t.Errorf("admin list = %d, want 5", n)
	}
	// Another user's personal: items 404 for guest, PUT 404.
	if code, _ := guestC.do(t, "GET",
		fmt.Sprintf("/api/media/rule-libraries/%d/items", personalID), ""); code != 404 {
		t.Errorf("guest personal items = %d, want 404", code)
	}
	if code, _ := admin.do(t, "PUT",
		fmt.Sprintf("/api/media/rule-libraries/%d", personalID),
		`{"show_home":false}`); code != 200 {
		t.Errorf("admin PUT personal = %d, want 200", code)
	}
	// Disabled public: viewer items 404, admin preview 200.
	huayuID := created.ID // personal; refetch public huayu id below
	var publicID int64
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT id FROM rule_libraries WHERE name='华语精选' AND owner_id=0`).
		Scan(&publicID); err != nil {
		t.Fatal(err)
	}
	_ = huayuID
	if code, _ := admin.do(t, "PUT",
		fmt.Sprintf("/api/media/rule-libraries/%d", publicID),
		`{"enabled":false}`); code != 200 {
		t.Fatalf("admin disable public = %d", code)
	}
	if code, _ := viewer.do(t, "GET",
		fmt.Sprintf("/api/media/rule-libraries/%d/items", publicID), ""); code != 404 {
		t.Errorf("viewer disabled public items = %d, want 404", code)
	}
	if code, _ := admin.do(t, "GET",
		fmt.Sprintf("/api/media/rule-libraries/%d/items", publicID), ""); code != 200 {
		t.Errorf("admin disabled public items = %d, want 200", code)
	}
	// Viewer PUT own personal works; DELETE own works.
	if code, _ := viewer.do(t, "PUT",
		fmt.Sprintf("/api/media/rule-libraries/%d", personalID),
		`{"enabled":false}`); code != 200 {
		t.Errorf("viewer PUT own = %d, want 200", code)
	}
	if code, _ := viewer.do(t, "DELETE",
		fmt.Sprintf("/api/media/rule-libraries/%d", personalID), ""); code != 200 {
		t.Errorf("viewer DELETE own = %d, want 200", code)
	}
}

func TestChartRefreshMatching(t *testing.T) {
	f := newRuleFixture(t)
	ctx := context.Background()
	lib := f.insertLibrary(t, "电影", LibraryMovies)
	// Netflix series tmdb 7001, CN movie tmdb 7002, douban
	// movie by title+year. A movie sharing the series' tmdb
	// id must not match the netflix (tv) chart.
	seriesID := f.insertItem(t, lib, ItemSeries, "网飞剧", 2024, 8.0,
		`["剧情"]`, "/media/网飞剧")
	movieSameID := f.insertItem(t, lib, ItemMovie, "同号电影", 2024, 8.0,
		`["剧情"]`, "/media/同号电影")
	cnMovie := f.insertItem(t, lib, ItemMovie, "热映片", 2026, 8.0,
		`["剧情"]`, "/media/热映片")
	doubanMovie := f.insertItem(t, lib, ItemMovie, "肖申克的救赎", 1994, 9.7,
		`["剧情"]`, "/media/肖申克的救赎")
	for id, tmdbID := range map[int64]int64{
		seriesID: 7001, movieSameID: 7001, cnMovie: 7002,
	} {
		if _, err := f.store.Pool().Exec(ctx,
			`UPDATE items SET tmdb_id=$2 WHERE id=$1`, id, tmdbID); err != nil {
			t.Fatal(err)
		}
	}

	tmdbSrv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/discover/tv":
				if r.URL.Query().Get("with_networks") != "213" {
					t.Errorf("netflix query = %s", r.URL.RawQuery)
				}
				fmt.Fprint(w, `{"results":[{"id":7001,"name":"网飞剧"}],
					"total_pages":1,"total_results":1}`)
			case "/discover/movie":
				if r.URL.Query().Get("with_origin_country") != "CN" {
					t.Errorf("cn_now query = %s", r.URL.RawQuery)
				}
				fmt.Fprint(w, `{"results":[{"id":7002,"title":"热映片"}],
					"total_pages":1,"total_results":1}`)
			default:
				http.NotFound(w, r)
			}
		}))
	t.Cleanup(tmdbSrv.Close)
	f.svc.tmdbOverride = &TMDBClient{
		BaseURL: tmdbSrv.URL, APIKey: "test-key",
	}
	doubanSrv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.UserAgent(), "iPhone") {
				t.Errorf("douban UA = %q", r.UserAgent())
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"subject_collection_items":[
				{"title":"肖申克的救赎","year":"1994"},
				{"title":"库里没有的片","year":"2000"}],
				"total":2}`)
		}))
	t.Cleanup(doubanSrv.Close)
	f.svc.doubanBaseURL = doubanSrv.URL

	counts, errs := f.svc.RefreshCharts(ctx)
	if len(errs) != 0 {
		t.Fatalf("refresh errors = %v", errs)
	}
	if counts[ChartNetflix] != 1 || counts[ChartCNNnowPlaying] != 1 ||
		counts[ChartDoubanTop250] != 1 {
		t.Fatalf("counts = %v, want 1/1/1", counts)
	}
	var members int
	if err := f.store.Pool().QueryRow(ctx, `
SELECT count(*) FROM chart_memberships
WHERE (chart='netflix' AND item_id=$1)
   OR (chart='cn_now_playing' AND item_id=$2)
   OR (chart='douban_top250' AND item_id=$3)`,
		seriesID, cnMovie, doubanMovie).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != 3 {
		t.Fatalf("memberships = %d, want 3", members)
	}
	if err := f.store.Pool().QueryRow(ctx, `
SELECT count(*) FROM chart_memberships WHERE item_id=$1`,
		movieSameID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != 0 {
		t.Fatalf("movie with series tmdb id matched netflix chart")
	}
	// Stale check: fresh after refresh.
	if stale, err := f.svc.chartsStale(ctx); err != nil || stale {
		t.Fatalf("chartsStale after refresh = %v err=%v", stale, err)
	}
	// Failed source keeps old rows.
	f.svc.doubanBaseURL = doubanSrv.URL + "/gone"
	// Point at a 404 handler path on the same server: the
	// handler above answers any path, so use a closed server.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	f.svc.doubanBaseURL = deadURL
	_, errs = f.svc.RefreshCharts(ctx)
	if errs[ChartDoubanTop250] == "" {
		t.Fatalf("expected douban error, got %v", errs)
	}
	if err := f.store.Pool().QueryRow(ctx, `
SELECT count(*) FROM chart_memberships WHERE chart='douban_top250'`).
		Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != 1 {
		t.Fatalf("douban rows after failed refresh = %d, want kept 1", members)
	}
}
