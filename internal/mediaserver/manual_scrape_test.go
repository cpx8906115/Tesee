package mediaserver

// Manual scrape （手动刮削） regression tests: candidate search
// defaults to the path-parsed title, applying force-clears
// residue of a wrong scrape, episode picks land on the series
// (merge-group shells, seasons and episodes included), the
// manual choice is locked against automatic rescrape, and
// type mismatches / unsupported types are rejected.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type manualFakeTMDB struct {
	// details bodies by "movie/123" / "tv/123"; mutable so a
	// test can change what a later automatic rescrape sees.
	details map[string]string
	search  map[string]string
}

func (f *manualFakeTMDB) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasPrefix(path, "search/") {
			if body, ok := f.search[path+"?"+r.URL.Query().Get("query")]; ok {
				fmt.Fprint(w, body)
				return
			}
			fmt.Fprint(w, `{"results":[]}`)
			return
		}
		if body, ok := f.details[path]; ok {
			fmt.Fprint(w, body)
			return
		}
		http.NotFound(w, r)
	})
}

func (f *missingFixture) manualTMDB(t *testing.T, fake *manualFakeTMDB) {
	t.Helper()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	ctx := context.Background()
	_ = f.settings.SetSecret(ctx, "tmdb_api_key", "test-key")
	_ = f.settings.Set(ctx, "tmdb_base_url", srv.URL)
	_ = f.settings.Set(ctx, "tmdb_rate_ms", "0")
}

// insertManualItem inserts a wrong-scraped row with residue in
// every metadata field.
func (f *missingFixture) insertManualItem(t *testing.T, typ, name, path string,
	tmdbID, parentID, seriesID int64, seasonNo, episodeNo int) int64 {
	t.Helper()
	var id int64
	err := f.st.Pool().QueryRow(context.Background(), `
INSERT INTO items(library_id,root_id,parent_id,series_id,type,name,sort_name,
  overview,year,tmdb_id,tmdb_hint,season_no,episode_no,path,runtime_ticks,
  community_rating,genres,poster_path,backdrop_path,match_confidence,
  scrape_status,tmdb_collection_id,tmdb_collection_name)
VALUES($1,$2,NULLIF($3,0),NULLIF($4,0),$5,$6,$6,'错刮简介',1999,$7,777,$8,$9,$10,
  $11,9.9,'["错类型"]'::jsonb,'/wrong.jpg','/wrong-bg.jpg',0.6,'ok',555,'错合集')
RETURNING id`,
		f.libID, f.root.ID, parentID, seriesID, typ, name, tmdbID,
		seasonNo, episodeNo, path, int64(90)*runtimeTicksPerMinute).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *missingFixture) manualRow(t *testing.T, id int64) *Item {
	t.Helper()
	it, err := f.svc.getItemAny(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func TestManualScrapeCandidatesDefaults(t *testing.T) {
	f := newMissingFixture(t)
	fake := &manualFakeTMDB{
		details: map[string]string{},
		search: map[string]string{
			"search/movie?真片名": `{"results":[
				{"id":42,"title":"真片名","original_title":"Real","release_date":"2020-01-01","vote_average":7.5,"overview":"对的","poster_path":"/real.jpg"},
				{"id":42,"title":"真片名","release_date":"2020-01-01"},
				{"id":43,"title":"同名片","release_date":"1999-01-01","vote_average":5.0}]}`,
		},
	}
	f.manualTMDB(t, fake)
	// Stored name is the wrong scrape; the path carries the
	// real title and must seed the search.
	id := f.insertManualItem(t, ItemMovie, "错刮片名",
		"/media/真片名 (2020)/真片名 (2020).mkv", 43, 0, 0, 0, 0)

	out, err := f.svc.ManualScrapeCandidates(context.Background(), id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Query != "真片名" || out.MediaType != "movie" || out.TargetID != id {
		t.Fatalf("defaults: %+v", out)
	}
	if len(out.Candidates) != 2 {
		t.Fatalf("candidates deduped: %+v", out.Candidates)
	}
	c := out.Candidates[0]
	if c.TmdbID != 42 || c.Year != 2020 || c.Rating != 7.5 ||
		c.PosterURL != "https://image.tmdb.org/t/p/w185/real.jpg" || c.Current {
		t.Fatalf("candidate[0]: %+v", c)
	}
	if !out.Candidates[1].Current {
		t.Fatalf("current flag missing: %+v", out.Candidates[1])
	}
	// Bad type is a caller error, not a TMDB failure.
	if _, err := f.svc.ManualScrapeCandidates(
		context.Background(), id, "x", "book"); !errors.Is(err, errManualScrapeBadRequest) {
		t.Fatalf("bad type err: %v", err)
	}
}

func TestManualScrapeApplyMovieForceClears(t *testing.T) {
	f := newMissingFixture(t)
	fake := &manualFakeTMDB{
		// Candidate has no poster/overview/year/rating/genres/
		// runtime/collection: old wrong values must clear,
		// except the (possibly probed) movie runtime.
		details: map[string]string{
			"movie/42": `{"id":42,"title":"真片名"}`,
		},
		search: map[string]string{},
	}
	f.manualTMDB(t, fake)
	id := f.insertManualItem(t, ItemMovie, "错刮片名",
		"/media/真片名 (2020).mkv", 43, 0, 0, 0, 0)
	// Wrong-scrape credits.
	ctx := context.Background()
	var personID int64
	if err := f.st.Pool().QueryRow(ctx,
		`INSERT INTO people(name) VALUES('错演员') RETURNING id`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool().Exec(ctx,
		`INSERT INTO item_people(item_id,person_id) VALUES($1,$2)`,
		id, personID); err != nil {
		t.Fatal(err)
	}

	it, err := f.svc.ApplyManualScrape(ctx, id, 42, "movie")
	if err != nil {
		t.Fatal(err)
	}
	if it.Name != "真片名" || it.TmdbID != 42 || it.TmdbHint != 42 ||
		it.Overview != "" || it.Year != 0 || it.CommunityRating != 0 ||
		len(it.Genres) != 0 || it.PosterPath != "" || it.BackdropPath != "" ||
		it.ScrapeStatus != "ok" || it.MatchConfidence == nil ||
		*it.MatchConfidence != 1 || it.TmdbCollectionID != 0 ||
		it.TmdbCollectionName != "" {
		t.Fatalf("force-cleared item: %+v", it)
	}
	if it.RuntimeTicks != int64(90)*runtimeTicksPerMinute {
		t.Fatalf("movie runtime must survive a runtime-less candidate: %d",
			it.RuntimeTicks)
	}
	for _, field := range manualLockedFields {
		found := false
		for _, l := range it.LockedFields {
			found = found || l == field
		}
		if !found {
			t.Fatalf("locked_fields %v missing %s", it.LockedFields, field)
		}
	}
	var people int
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM item_people WHERE item_id=$1`, id).Scan(&people); err != nil {
		t.Fatal(err)
	}
	if people != 0 {
		t.Fatalf("wrong credits survived: %d", people)
	}

	// Automatic rescrape must not overwrite the manual choice,
	// even if TMDB now returns different metadata for the id.
	fake.details["movie/42"] = `{"id":42,"title":"又变了","overview":"新简介","poster_path":"/new.jpg","release_date":"2021-01-01","vote_average":8.0,"genres":[{"name":"剧情"}]}`
	if err := f.svc.ScrapeItem(ctx, id); err != nil {
		t.Fatal(err)
	}
	it = f.manualRow(t, id)
	if it.Name != "真片名" || it.Overview != "" || it.PosterPath != "" ||
		it.Year != 0 || it.TmdbID != 42 {
		t.Fatalf("automatic rescrape overwrote manual choice: %+v", it)
	}
}

func TestManualScrapeApplyEpisodeToSeriesGroup(t *testing.T) {
	f := newMissingFixture(t)
	fake := &manualFakeTMDB{
		details: map[string]string{
			"tv/900": `{"id":900,"name":"真剧","overview":"对的简介","first_air_date":"2023-05-01","vote_average":8.8,"poster_path":"/show.jpg","backdrop_path":"/show-bg.jpg","episode_run_time":[30],"genres":[{"name":"剧情"}],"seasons":[{"season_number":1,"name":"Season 1","overview":"第一季简介","poster_path":"/s1.jpg"}]}`,
		},
		search: map[string]string{},
	}
	f.manualTMDB(t, fake)
	// Two merge-group shells (same library + wrong tmdb 800),
	// each with a season and episode carrying wrong art.
	s1 := f.insertManualItem(t, ItemSeries, "错剧", "/media/真剧 (2023)", 800, 0, 0, 0, 0)
	s2 := f.insertManualItem(t, ItemSeries, "错剧", "/media2/真剧 (2023)", 800, 0, 0, 0, 0)
	season1 := f.insertManualItem(t, ItemSeason, "错季", "/media/真剧/Season 1", 800, s1, s1, 1, 0)
	ep1 := f.insertManualItem(t, ItemEpisode, "E1", "/media/真剧/Season 1/E1.mkv", 800, season1, s1, 1, 1)
	season2 := f.insertManualItem(t, ItemSeason, "错季", "/media2/真剧/Season 1", 800, s2, s2, 1, 0)
	ep2 := f.insertManualItem(t, ItemEpisode, "E1", "/media2/真剧/Season 1/E1.mkv", 800, season2, s2, 1, 1)

	ctx := context.Background()
	// Type mismatch is rejected before any write.
	if _, err := f.svc.ApplyManualScrape(ctx, ep1, 900, "movie"); !errors.Is(err, errManualScrapeBadRequest) {
		t.Fatalf("mismatch err: %v", err)
	}
	if got := f.manualRow(t, s1); got.TmdbID != 800 {
		t.Fatalf("mismatch wrote anyway: %+v", got)
	}

	it, err := f.svc.ApplyManualScrape(ctx, ep1, 900, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if it.ID != s1 || it.Name != "真剧" || it.TmdbID != 900 || it.TmdbHint != 900 {
		t.Fatalf("applied target: %+v", it)
	}
	for _, shell := range []int64{s1, s2} {
		got := f.manualRow(t, shell)
		if got.Name != "真剧" || got.TmdbID != 900 || got.TmdbHint != 900 ||
			got.PosterPath != "/show.jpg" || got.ScrapeStatus != "ok" ||
			got.MatchConfidence == nil || *got.MatchConfidence != 1 {
			t.Fatalf("shell %d not fixed: %+v", shell, got)
		}
	}
	for _, season := range []int64{season1, season2} {
		got := f.manualRow(t, season)
		if got.Name != "第 1 季" || got.PosterPath != "/s1.jpg" ||
			got.Overview != "第一季简介" || got.TmdbID != 900 ||
			got.BackdropPath != "/show-bg.jpg" {
			t.Fatalf("season %d not fixed: %+v", season, got)
		}
	}
	for _, ep := range []int64{ep1, ep2} {
		got := f.manualRow(t, ep)
		if got.PosterPath != "/show.jpg" || got.BackdropPath != "/show-bg.jpg" ||
			got.TmdbID != 900 {
			t.Fatalf("episode %d not fixed: %+v", ep, got)
		}
	}
}

func TestManualScrapeValidation(t *testing.T) {
	f := newMissingFixture(t)
	f.manualTMDB(t, &manualFakeTMDB{
		details: map[string]string{}, search: map[string]string{}})
	ctx := context.Background()
	video := f.insertManualItem(t, ItemVideo, "视频", "/media/v.mkv", 0, 0, 0, 0, 0)
	movie := f.insertManualItem(t, ItemMovie, "片", "/media/m.mkv", 0, 0, 0, 0, 0)

	if _, err := f.svc.ApplyManualScrape(ctx, video, 1, "movie"); !errors.Is(err, errManualScrapeBadRequest) {
		t.Fatalf("video apply err: %v", err)
	}
	if _, err := f.svc.ManualScrapeCandidates(ctx, video, "v", ""); !errors.Is(err, errManualScrapeBadRequest) {
		t.Fatalf("video candidates err: %v", err)
	}
	if _, err := f.svc.ApplyManualScrape(ctx, movie, 0, "movie"); !errors.Is(err, errManualScrapeBadRequest) {
		t.Fatalf("tmdb_id=0 err: %v", err)
	}
	if _, err := f.svc.ApplyManualScrape(ctx, movie, 1, "tv"); !errors.Is(err, errManualScrapeBadRequest) {
		t.Fatalf("movie/tv mismatch err: %v", err)
	}
	if _, err := f.svc.ApplyManualScrape(ctx, 999999, 1, "movie"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing item err: %v", err)
	}
}

func TestManualScrapeRoutesAreAdmin(t *testing.T) {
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
	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/media/items/1/scrape/candidates?q=x&type=movie"},
		{"POST", "/api/media/items/1/scrape/manual"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusTeapot || rec.Header().Get("X-Route") != "admin" {
			t.Errorf("%s %s: %d route=%q, want admin",
				rt.method, rt.path, rec.Code, rec.Header().Get("X-Route"))
		}
	}
}
