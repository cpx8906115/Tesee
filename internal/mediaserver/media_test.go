package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

// fakeTMDB serves search/details for one movie + one series, and can
// be switched to failing to prove good metadata survives.
type fakeTMDB struct {
	fail bool
	hits int
}

func (f *fakeTMDB) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		f.hits++
		if f.fail {
			http.Error(w, "boom", 500)
			return
		}
		fmt.Fprint(w, `{"results":[{"id":1370,"title":"第一滴血3","original_title":"Rambo III","release_date":"1988-05-25","vote_average":6.6}]}`)
	})
	mux.HandleFunc("/search/tv", func(w http.ResponseWriter, r *http.Request) {
		f.hits++
		if f.fail {
			http.Error(w, "boom", 500)
			return
		}
		fmt.Fprint(w, `{"results":[{"id":999,"name":"金关","original_name":"金关","first_air_date":"2026-01-01","vote_average":8.1}]}`)
	})
	mux.HandleFunc("/movie/1370", func(w http.ResponseWriter, r *http.Request) {
		f.hits++
		if f.fail {
			http.Error(w, "boom", 500)
			return
		}
		fmt.Fprint(w, `{"id":1370,"title":"第一滴血3","overview":"兰博再战。","release_date":"1988-05-25","vote_average":6.6,"poster_path":"/rambo3.jpg","backdrop_path":"/rambo3-bg.jpg","runtime":102,"genres":[{"name":"动作"}]}`)
	})
	mux.HandleFunc("/tv/999", func(w http.ResponseWriter, r *http.Request) {
		f.hits++
		if f.fail {
			http.Error(w, "boom", 500)
			return
		}
		fmt.Fprint(w, `{"id":999,"name":"金关","overview":"年代剧。","first_air_date":"2026-01-01","vote_average":8.1,"poster_path":"/jinguan.jpg","episode_run_time":[45],"genres":[{"name":"剧情"}]}`)
	})
	return mux
}

type fixture struct {
	svc    *mediaserver.Service
	store  *store.Store
	admin  *httptest.Server // media (Emby) server
	userID int64
	token  string
	movie  *mediaserver.Item
	series *mediaserver.Item
	ep1    *mediaserver.Item
	libID  int64
	root   string
	tmdb   *fakeTMDB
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

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := mediaserver.New(st, settings,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Fake TMDB wired through settings (base URL + key).
	fake := &fakeTMDB{}
	tmdbSrv := httptest.NewServer(fake.handler())
	t.Cleanup(tmdbSrv.Close)
	_ = settings.SetSecret(ctx, "tmdb_api_key", "test-key")
	_ = settings.Set(ctx, "tmdb_base_url", tmdbSrv.URL)
	_ = settings.Set(ctx, "tmdb_rate_ms", "0")
	// Back-to-back scans in TestMissingTwoRounds; interval and
	// settle guards have their own tests (missing_guard_test.go).
	_ = settings.Set(ctx, "media_missing_min_interval_minutes", "0")
	_ = settings.Set(ctx, "media_missing_settle_hours", "0")

	// Media tree: one local movie, one STRM movie, one series.
	root := filepath.Join(dir, "media")
	writeFile(t, filepath.Join(root, "movies", "第一滴血3 (1988).mkv"),
		strings.Repeat("0123456789", 1000)) // 10000 bytes
	writeFile(t, filepath.Join(root, "movies", "远程片 (2024).strm"),
		"https://cdn.example.com/remote.mkv\n")
	writeFile(t, filepath.Join(root, "tv", "金关 (2026)", "Season 1", "金关 S01E01.mkv"), "ep1")
	writeFile(t, filepath.Join(root, "tv", "金关 (2026)", "Season 1", "金关 S01E02.mkv"), "ep2")

	lib, err := svc.CreateLibrary(ctx, "电影", mediaserver.LibraryMovies)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddRoot(ctx, lib.ID, filepath.Join(root, "movies")); err != nil {
		t.Fatal(err)
	}
	tvLib, err := svc.CreateLibrary(ctx, "剧集", mediaserver.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddRoot(ctx, tvLib.ID, filepath.Join(root, "tv")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{lib.ID, tvLib.ID} {
		runs, err := svc.ScanLibrary(ctx, id, mediaserver.ScanOptions{Scrape: true})
		if err != nil || len(runs) != 1 || runs[0].Status != "done" {
			t.Fatalf("scan lib %d: runs=%+v err=%v", id, runs, err)
		}
	}

	// Admin user + Emby token via real authenticate flow.
	hash, _ := auth.HashPassword("correct horse")
	user, err := st.CreateUser(ctx, "admin", hash)
	if err != nil {
		t.Fatal(err)
	}
	emby := httptest.NewServer(svc.EmbyHandler())
	t.Cleanup(emby.Close)

	f := &fixture{svc: svc, store: st, admin: emby, userID: user.ID,
		libID: lib.ID, root: root, tmdb: fake}
	f.token = f.authenticate(t)

	items, _, err := svc.ListItems(ctx, mediaserver.ItemFilter{
		Types: []string{mediaserver.ItemMovie, mediaserver.ItemSeries,
			mediaserver.ItemEpisode},
		Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		switch {
		case items[i].Type == mediaserver.ItemMovie && strings.Contains(items[i].Name, "第一滴血"):
			f.movie = &items[i]
		case items[i].Type == mediaserver.ItemSeries:
			f.series = &items[i]
		case items[i].Type == mediaserver.ItemEpisode && items[i].EpisodeNo == 1:
			f.ep1 = &items[i]
		}
	}
	if f.movie == nil || f.series == nil || f.ep1 == nil {
		t.Fatalf("fixture items missing: %+v", items)
	}
	return f
}

func (f *fixture) authenticate(t *testing.T) string {
	t.Helper()
	resp, err := http.Post(f.admin.URL+"/Users/AuthenticateByName",
		"application/json",
		strings.NewReader(`{"Username":"admin","Pw":"correct horse"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("authenticate: %d %s", resp.StatusCode, body)
	}
	var out struct {
		AccessToken string
		User        struct{ Id string }
		ServerId    string
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.AccessToken == "" || out.ServerId == "" {
		t.Fatalf("auth response incomplete: %+v", out)
	}
	return out.AccessToken
}

func (f *fixture) get(t *testing.T, path string) (int, []byte, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", f.admin.URL+path, nil)
	req.Header.Set("X-Emby-Token", f.token)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body, resp.Header
}

func TestScanScrapeAndIncremental(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// TMDB applied with confidence + poster + runtime.
	if f.movie.TmdbID != 1370 || f.movie.Overview == "" ||
		f.movie.PosterPath != "/rambo3.jpg" || f.movie.RuntimeTicks == 0 {
		t.Fatalf("movie not scraped: %+v", f.movie)
	}
	if f.movie.MatchConfidence == nil || *f.movie.MatchConfidence < 0.9 {
		t.Fatalf("confidence: %v", f.movie.MatchConfidence)
	}
	if f.series.TmdbID != 999 || f.series.PosterPath != "/jinguan.jpg" {
		t.Fatalf("series not scraped: %+v", f.series)
	}
	// Episode inherits series poster.
	ep, _ := f.svc.GetItem(ctx, f.ep1.ID, 0)
	if ep.PosterPath != "/jinguan.jpg" || ep.SeriesID != f.series.ID {
		t.Fatalf("episode linkage: %+v", ep)
	}

	// Second scan: everything unchanged, no TMDB hits.
	hitsBefore := f.tmdb.hits
	runs, err := f.svc.ScanLibrary(ctx, f.libID, mediaserver.ScanOptions{Scrape: true})
	if err != nil {
		t.Fatal(err)
	}
	if runs[0].Unchanged != 2 || runs[0].Added != 0 {
		t.Fatalf("incremental scan: %+v", runs[0])
	}
	if f.tmdb.hits != hitsBefore {
		t.Fatalf("unchanged scan hit TMDB: %d -> %d", hitsBefore, f.tmdb.hits)
	}

	// TMDB failure must not clobber good metadata.
	f.tmdb.fail = true
	_ = f.svc.ScrapeItem(ctx, f.movie.ID)
	after, _ := f.svc.GetItem(ctx, f.movie.ID, 0)
	if after.Overview != f.movie.Overview || after.PosterPath != "/rambo3.jpg" ||
		after.TmdbID != 1370 {
		t.Fatalf("metadata clobbered on TMDB failure: %+v", after)
	}
	f.tmdb.fail = false
}

func TestMissingTwoRounds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	target := filepath.Join(f.root, "movies", "远程片 (2024).strm")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	// Round 1: missing, still present.
	runs, _ := f.svc.ScanLibrary(ctx, f.libID, mediaserver.ScanOptions{})
	if runs[0].Missing != 1 || runs[0].Removed != 0 {
		t.Fatalf("round1: %+v", runs[0])
	}
	// Round 2: deleted.
	runs, _ = f.svc.ScanLibrary(ctx, f.libID, mediaserver.ScanOptions{})
	if runs[0].Removed != 1 {
		t.Fatalf("round2: %+v", runs[0])
	}
	items, _, _ := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: f.libID, Types: []string{mediaserver.ItemMovie},
	})
	if len(items) != 1 {
		t.Fatalf("movies after deletion: %d", len(items))
	}
}

func TestEmbyProtocolFlow(t *testing.T) {
	f := newFixture(t)

	// Public info + ping, no auth.
	resp, err := http.Get(f.admin.URL + "/System/Info/Public")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("info public: %v %v", resp, err)
	}
	resp.Body.Close()
	// Unauthenticated items rejected.
	resp, _ = http.Get(f.admin.URL + "/Items")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauth items: %d", resp.StatusCode)
	}
	// Wrong password rejected.
	resp, _ = http.Post(f.admin.URL+"/Users/AuthenticateByName",
		"application/json", strings.NewReader(`{"Username":"admin","Pw":"nope nope"}`))
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("bad auth: %d", resp.StatusCode)
	}

	// Views -> library items -> detail (also via /emby prefix).
	code, body, _ := f.get(t, fmt.Sprintf("/Users/%d/Views", f.userID))
	if code != 200 || !strings.Contains(string(body), "CollectionFolder") {
		t.Fatalf("views: %d %s", code, body)
	}
	code, body, _ = f.get(t, fmt.Sprintf(
		"/emby/Users/%d/Items?ParentId=lib-%d&IncludeItemTypes=Movie",
		f.userID, f.libID))
	if code != 200 || !strings.Contains(string(body), "第一滴血3") {
		t.Fatalf("library items: %d %s", code, body)
	}
	code, body, _ = f.get(t, fmt.Sprintf("/Users/%d/Items/%d", f.userID, f.movie.ID))
	if code != 200 || !strings.Contains(string(body), `"Tmdb":"1370"`) {
		t.Fatalf("item detail: %d %s", code, body)
	}
	// Seasons/episodes.
	code, body, _ = f.get(t, fmt.Sprintf("/Shows/%d/Seasons", f.series.ID))
	if code != 200 || !strings.Contains(string(body), "第 1 季") {
		t.Fatalf("seasons: %d %s", code, body)
	}
	code, body, _ = f.get(t, fmt.Sprintf("/Shows/%d/Episodes", f.series.ID))
	if code != 200 || strings.Count(string(body), `"Type":"Episode"`) != 2 {
		t.Fatalf("episodes: %d %s", code, body)
	}
	// Poster redirects to TMDB CDN.
	code, _, header := f.get(t, fmt.Sprintf("/Items/%d/Images/Primary", f.movie.ID))
	if code != 302 || !strings.Contains(header.Get("Location"), "image.tmdb.org") {
		t.Fatalf("poster: %d %s", code, header.Get("Location"))
	}
	// PlaybackInfo carries DirectStreamUrl.
	code, body, _ = f.get(t, fmt.Sprintf("/Items/%d/PlaybackInfo", f.movie.ID))
	if code != 200 || !strings.Contains(string(body), "DirectStreamUrl") ||
		!strings.Contains(string(body), "SupportsDirectPlay\":true") {
		t.Fatalf("playbackinfo: %d %s", code, body)
	}
}

func TestStreamRangeStrmAndProgress(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Local file Range request -> 206 with exact bytes.
	req, _ := http.NewRequest("GET",
		fmt.Sprintf("%s/Videos/%d/stream.mkv", f.admin.URL, f.movie.ID), nil)
	req.Header.Set("X-Emby-Token", f.token)
	req.Header.Set("Range", "bytes=100-199")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || len(body) != 100 ||
		!strings.Contains(resp.Header.Get("Content-Range"), "100-199/10000") {
		t.Fatalf("range: %d len=%d cr=%s", resp.StatusCode, len(body),
			resp.Header.Get("Content-Range"))
	}

	// STRM item -> 302 to the remote URL, bytes never proxied.
	items, _, lerr := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: f.libID, Types: []string{mediaserver.ItemMovie},
		Search: "远程片",
	})
	if len(items) != 1 || !items[0].IsStrm {
		t.Fatalf("strm item: %+v err=%v", items, lerr)
	}
	code, _, header := f.get(t, fmt.Sprintf("/Videos/%d/stream", items[0].ID))
	if code != 302 || header.Get("Location") != "https://cdn.example.com/remote.mkv" {
		t.Fatalf("strm redirect: %d %s", code, header.Get("Location"))
	}

	// Progress -> resume list; near-end -> played.
	post := func(path, payload string) int {
		req, _ := http.NewRequest("POST", f.admin.URL+path,
			strings.NewReader(payload))
		req.Header.Set("X-Emby-Token", f.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	half := f.movie.RuntimeTicks / 2
	if code := post("/Sessions/Playing/Progress", fmt.Sprintf(
		`{"ItemId":"%d","PositionTicks":%d}`, f.movie.ID, half)); code != 204 {
		t.Fatalf("progress: %d", code)
	}
	code, body, _ = f.get(t, fmt.Sprintf("/Users/%d/Items/Resume", f.userID))
	if code != 200 || !strings.Contains(string(body), "第一滴血3") {
		t.Fatalf("resume: %d %s", code, body)
	}
	if code := post("/Sessions/Playing/Stopped", fmt.Sprintf(
		`{"ItemId":"%d","PositionTicks":%d}`,
		f.movie.ID, f.movie.RuntimeTicks-1)); code != 204 {
		t.Fatalf("stopped: %d", code)
	}
	it, _ := f.svc.GetItem(ctx, f.movie.ID, f.userID)
	if !it.Played || it.PositionTicks != 0 || it.PlayCount < 1 {
		t.Fatalf("played state: %+v", it)
	}
	// Mark unplayed + favorite roundtrip.
	req, _ = http.NewRequest("DELETE",
		fmt.Sprintf("%s/Users/%d/PlayedItems/%d", f.admin.URL, f.userID, f.movie.ID), nil)
	req.Header.Set("X-Emby-Token", f.token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	it, _ = f.svc.GetItem(ctx, f.movie.ID, f.userID)
	if it.Played {
		t.Fatalf("still played after unmark")
	}
}
