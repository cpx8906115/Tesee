package mediaserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// 演员表回填 regression tests: dead-local media-images paths
// (the deleted Tesee image tree) heal to TMDB paths for title
// poster/backdrop, season posters and people headshots; episode
// dead art clears for the series fallback; live TMDB paths are
// never overwritten; links are replaced with role names; a TMDB
// 404 clears dead paths and marks checked; the switch gates
// automatic runs but not the manual trigger.

type peopleFakeTMDB struct {
	hits atomic.Int64
}

func (f *peopleFakeTMDB) handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern, body string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		})
	}
	handle("/movie/3001", `{"id":3001,"title":"电影甲","poster_path":"/m3001.jpg",
		"production_countries":[{"iso_3166_1":"CN"}],
		"backdrop_path":"/b3001.jpg","credits":{"cast":[
			{"id":501,"name":"演员甲","character":"主角","order":0,"profile_path":"/a501.jpg"},
			{"id":502,"name":"演员乙","character":"配角","order":1,"profile_path":null}],
		"crew":[{"id":601,"name":"导演甲","job":"Director","profile_path":"/d601.jpg"}]}}`)
	handle("/tv/4001", `{"id":4001,"name":"剧甲","poster_path":"/s4001.jpg",
		"origin_country":["HK"],
		"backdrop_path":"/sb4001.jpg",
		"seasons":[{"season_number":1,"name":"第 1 季","poster_path":"/s4001s1.jpg"}],
		"aggregate_credits":{"cast":[
			{"id":501,"name":"演员甲","order":0,"profile_path":"/a501.jpg",
			 "roles":[{"character":"男一"}]}],
		"crew":[]}}`)
	mux.HandleFunc("/movie/3002", func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		http.NotFound(w, r)
	})
	return mux
}

func (f *missingFixture) insertPeopleItem(t *testing.T, typ, name string,
	tmdbID, seriesID int64, seasonNo, episodeNo int, poster, backdrop string) int64 {
	t.Helper()
	var id int64
	err := f.st.Pool().QueryRow(context.Background(), `
INSERT INTO items(library_id,root_id,series_id,type,name,sort_name,
  tmdb_id,season_no,episode_no,path,poster_path,backdrop_path,scrape_status)
VALUES($1,$2,NULLIF($3,0),$4,$5,$5,$6,$7,$8,$9,$10,$11,'ok') RETURNING id`,
		f.libID, f.root.ID, seriesID, typ, name, tmdbID, seasonNo, episodeNo,
		filepath.Join(f.dir, fmt.Sprintf("%s-%s-%d-%d-%d.mkv",
			typ, name, tmdbID, seasonNo, episodeNo)),
		poster, backdrop).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *missingFixture) itemArt(t *testing.T, id int64) (poster, backdrop string, fetched bool) {
	t.Helper()
	err := f.st.Pool().QueryRow(context.Background(), `
SELECT poster_path, backdrop_path, people_fetched_at IS NOT NULL
FROM items WHERE id=$1`, id).Scan(&poster, &backdrop, &fetched)
	if err != nil {
		t.Fatal(err)
	}
	return poster, backdrop, fetched
}

func TestPeopleBackfillHealsDeadLocalArtwork(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	fake := &peopleFakeTMDB{}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	_ = f.settings.SetSecret(ctx, "tmdb_api_key", "test-key")
	_ = f.settings.Set(ctx, "tmdb_base_url", srv.URL)
	_ = f.settings.Set(ctx, "tmdb_rate_ms", "0")

	// 电影甲： dead-local poster/backdrop + imported person with
	// dead-local headshot and a stale link.
	m1 := f.insertPeopleItem(t, ItemMovie, "电影甲", 3001, 0, 0, 0,
		"media-images/tmdb-movie-3001-poster.webp",
		"media-images/tmdb-movie-3001-backdrop.webp")
	// Same title, second shell already carrying a live TMDB
	// poster: must not be overwritten.
	m1b := f.insertPeopleItem(t, ItemMovie, "电影甲副本", 3001, 0, 0, 0,
		"/live.jpg", "")
	var personID int64
	if err := f.st.Pool().QueryRow(ctx, `
INSERT INTO people(tmdb_id,name,sort_name,poster_path)
VALUES(501,'演员甲','演员甲','media-images/tmdb-person-501-poster.webp')
RETURNING id`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool().Exec(ctx, `
INSERT INTO item_people(item_id,person_id,role,kind,sort_order)
VALUES($1,$2,'','Actor',0)`, m1, personID); err != nil {
		t.Fatal(err)
	}
	// 剧甲： dead series/season/episode art.
	s1 := f.insertPeopleItem(t, ItemSeries, "剧甲", 4001, 0, 0, 0,
		"media-images/tmdb-tv-4001-poster.webp", "")
	season1 := f.insertPeopleItem(t, ItemSeason, "第 1 季", 0, s1, 1, 0,
		"media-images/tmdb-tv-4001-s01-poster.webp", "")
	ep1 := f.insertPeopleItem(t, ItemEpisode, "E1", 0, s1, 1, 1,
		"media-images/tmdb-tv-4001-s01e01-poster.webp", "")
	// 电影乙： TMDB 404.
	m2 := f.insertPeopleItem(t, ItemMovie, "电影乙", 3002, 0, 0, 0,
		"media-images/tmdb-movie-3002-poster.webp", "")

	res, err := f.svc.BackfillPeople(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Label != "演员表回填" || res.Checked != 3 || res.Failed != 0 ||
		res.Remaining != 0 {
		t.Fatalf("result = %+v", res)
	}
	if poster, backdrop, fetched := f.itemArt(t, m1); poster != "/m3001.jpg" ||
		backdrop != "/b3001.jpg" || !fetched {
		t.Errorf("m1 art = %q %q fetched=%v", poster, backdrop, fetched)
	}
	if poster, _, fetched := f.itemArt(t, m1b); poster != "/live.jpg" || !fetched {
		t.Errorf("m1b poster = %q fetched=%v, want live path untouched", poster, fetched)
	}
	if poster, backdrop, _ := f.itemArt(t, s1); poster != "/s4001.jpg" ||
		backdrop != "/sb4001.jpg" {
		t.Errorf("s1 art = %q %q", poster, backdrop)
	}
	if poster, _, _ := f.itemArt(t, season1); poster != "/s4001s1.jpg" {
		t.Errorf("season poster = %q", poster)
	}
	if poster, _, _ := f.itemArt(t, ep1); poster != "" {
		t.Errorf("episode dead poster = %q, want cleared for fallback", poster)
	}
	if poster, _, fetched := f.itemArt(t, m2); poster != "" || !fetched {
		t.Errorf("404 movie poster = %q fetched=%v, want cleared+checked", poster, fetched)
	}

	// Countries ride the same fetch (schema v35): movie via
	// production_countries fallback, series via origin_country,
	// marker stamped on every shell incl. the 404 title.
	var countries string
	var countriesFetched bool
	if err := f.st.Pool().QueryRow(ctx, `
SELECT countries::text, countries_fetched_at IS NOT NULL
FROM items WHERE id=$1`, m1).Scan(&countries, &countriesFetched); err != nil {
		t.Fatal(err)
	}
	if countries != `["CN"]` || !countriesFetched {
		t.Errorf("m1 countries = %s fetched=%v", countries, countriesFetched)
	}
	if err := f.st.Pool().QueryRow(ctx, `
SELECT countries::text FROM items WHERE id=$1`, s1).Scan(&countries); err != nil {
		t.Fatal(err)
	}
	if countries != `["HK"]` {
		t.Errorf("s1 countries = %s", countries)
	}
	if err := f.st.Pool().QueryRow(ctx, `
SELECT countries_fetched_at IS NOT NULL FROM items WHERE id=$1`,
		m2).Scan(&countriesFetched); err != nil || !countriesFetched {
		t.Errorf("404 countries marker = %v err=%v", countriesFetched, err)
	}

	// People: 501 healed, 502 created without headshot, 601
	// director; links carry roles on both movie shells + series.
	var healed string
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT poster_path FROM people WHERE tmdb_id=501`).Scan(&healed); err != nil {
		t.Fatal(err)
	}
	if healed != "/a501.jpg" {
		t.Errorf("person 501 poster = %q", healed)
	}
	var links int
	if err := f.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM item_people ip JOIN people p ON p.id=ip.person_id
WHERE ip.item_id=$1 AND p.tmdb_id=501 AND ip.role='主角' AND ip.kind='Actor'`,
		m1).Scan(&links); err != nil || links != 1 {
		t.Errorf("m1 lead link = %d err=%v", links, err)
	}
	if err := f.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM item_people WHERE item_id IN ($1,$2)`,
		m1, m1b).Scan(&links); err != nil || links != 6 {
		t.Errorf("movie links = %d err=%v, want 3 credits x 2 shells", links, err)
	}
	if !strings.Contains(res.Message, "演员表回填") {
		t.Errorf("message = %q", res.Message)
	}

	// Idempotent: second batch spends no TMDB requests.
	hits := fake.hits.Load()
	res, err = f.svc.BackfillPeople(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 0 || fake.hits.Load() != hits {
		t.Fatalf("second run checked=%d hits %d->%d, want no-op",
			res.Checked, hits, fake.hits.Load())
	}

	// Switch gates automatic runs, not the manual trigger.
	m3 := f.insertPeopleItem(t, ItemMovie, "电影丙", 3001, 0, 0, 0, "", "")
	_ = m3
	_ = f.settings.Set(ctx, peopleBackfillSetting, "0")
	if _, ran, err := f.svc.TryBackfillPeople(ctx, 10); err != nil || ran {
		t.Fatalf("auto run with switch off: ran=%v err=%v", ran, err)
	}
	_ = f.settings.Set(ctx, peopleBackfillSetting, "1")
	if _, ran, err := f.svc.TryBackfillPeople(ctx, 10); err != nil || !ran {
		t.Fatalf("auto run with switch on: ran=%v err=%v", ran, err)
	}
}

// Duplicate person+kind+role credits (created_by repeating a
// crew Creator, aggregate_credits repeats) must collapse to one
// link row or Postgres rejects the ON CONFLICT DO UPDATE batch
// ("cannot affect row a second time") and the title retries
// forever. Distinct roles for one person survive.
func TestDedupeLinkCredits(t *testing.T) {
	in := []tmdb.Credit{
		{TmdbID: 701, Name: "主创甲", Kind: "Creator", Order: 0},
		{TmdbID: 701, Name: "主创甲", Kind: "Creator", Order: 1},
		{TmdbID: 501, Name: "演员甲", Kind: "Actor", Role: "主角", Order: 2},
		{TmdbID: 501, Name: "演员甲", Kind: "Actor", Role: "客串", Order: 3},
		{TmdbID: 501, Name: "演员甲", Kind: "Actor", Role: "主角", Order: 4},
		{TmdbID: 501, Name: "演员甲", Kind: "Director", Order: 5},
	}
	out := dedupeLinkCredits(in)
	if len(out) != 4 {
		t.Fatalf("deduped = %+v, want 4 rows", out)
	}
	if out[0].Order != 0 || out[1].Role != "主角" || out[2].Role != "客串" || out[3].Kind != "Director" {
		t.Fatalf("deduped order/content = %+v", out)
	}
}
