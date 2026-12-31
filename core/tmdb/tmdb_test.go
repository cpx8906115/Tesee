package tmdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTMDBCandidatesAndBearer(t *testing.T) {
	var authHeader, apiKeyParam string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		apiKeyParam = r.URL.Query().Get("api_key")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/search/tv"):
			_, _ = w.Write([]byte(`{"results":[{"id":101,"name":"示例剧",
				"original_name":"Example Show","first_air_date":"2024-01-01",
				"genre_ids":[16,18],"origin_country":["CN"],
				"popularity":12.5,"vote_average":8.1}]}`))
		case strings.HasPrefix(r.URL.Path, "/movie/202"):
			_, _ = w.Write([]byte(`{"id":202,"title":"示例电影",
				"release_date":"2023-05-01","genres":[{"id":28,"name":"动作"}],
				"production_countries":[{"iso_3166_1":"CN"}],
				"popularity":3.5,"vote_average":7.0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// v4 JWT: Bearer header, no api_key param.
	client := &Client{BaseURL: srv.URL, APIKey: "eyJhbGciOiJIUzI1NiJ9.eyJhdWQiOiJ4In0.signature"}
	cands, err := client.SearchCandidates(context.Background(), "tv", "示例剧", 2024)
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %+v err=%v", cands, err)
	}
	c := cands[0]
	if c.ID != 101 || c.MediaType != "tv" || c.Year != 2024 ||
		len(c.GenreIDs) != 2 || c.GenreIDs[0] != 16 ||
		len(c.OriginCountry) != 1 || c.OriginCountry[0] != "CN" {
		t.Fatalf("candidate = %+v", c)
	}
	if !strings.HasPrefix(authHeader, "Bearer eyJ") || apiKeyParam != "" {
		t.Fatalf("bearer auth header=%q api_key=%q", authHeader, apiKeyParam)
	}

	// Meta (Details) carries OriginCountry too (movie
	// production_countries fallback) for items.countries.
	meta, err := client.Details(context.Background(), "movie", 202)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.OriginCountry) != 1 || meta.OriginCountry[0] != "CN" {
		t.Fatalf("meta origin = %v", meta.OriginCountry)
	}

	// v3 key: query param, no Authorization. Details carry genre
	// ids and production-country origin fallback.
	client.APIKey = "v3key"
	detail, err := client.CandidateDetails(context.Background(), "movie", 202)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.GenreIDs) != 1 || detail.GenreIDs[0] != 28 ||
		len(detail.OriginCountry) != 1 || detail.OriginCountry[0] != "CN" {
		t.Fatalf("detail = %+v", detail)
	}
	if authHeader != "" || apiKeyParam != "v3key" {
		t.Fatalf("v3 auth header=%q api_key=%q", authHeader, apiKeyParam)
	}
}

func TestConfidence(t *testing.T) {
	exact := SearchResult{Title: "第一滴血3", ReleaseDate: "1988-05-25"}
	if c := Confidence("第一滴血3", 1988, exact); c < 0.9 {
		t.Errorf("exact+year confidence %v", c)
	}
	wrongYear := SearchResult{Title: "第一滴血3", ReleaseDate: "2008-01-01"}
	// Movie exact title >1 year off must fall below the 0.5
	// apply threshold (it used to score 0.55 and auto-apply
	// the remake/sequel).
	if c := Confidence("第一滴血3", 1988, wrongYear); c >= 0.5 {
		t.Errorf("movie year mismatch should be <0.5, got %v", c)
	}
	other := SearchResult{Title: "完全不同的片", ReleaseDate: "1988-01-01"}
	if c := Confidence("第一滴血3", 1988, other); c >= 0.5 {
		t.Errorf("unrelated should be <0.5, got %v", c)
	}
}

// Details parses belongs_to_collection (Teseo's superset; Tesea
// ignores the fields). Series payloads have none: zero values.
func TestDetailsCollection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/movie/") {
			_, _ = w.Write([]byte(`{"id":11,"title":"示例电影","release_date":"2020-01-01",
				"belongs_to_collection":{"id":77,"name":"示例合集"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":12,"name":"示例剧","first_air_date":"2021-01-01"}`))
	}))
	defer srv.Close()
	client := &Client{BaseURL: srv.URL, APIKey: "k"}
	m, err := client.Details(context.Background(), "movie", 11)
	if err != nil || m.CollectionID != 77 || m.CollectionName != "示例合集" {
		t.Fatalf("movie meta = %+v err=%v", m, err)
	}
	m, err = client.Details(context.Background(), "tv", 12)
	if err != nil || m.CollectionID != 0 || m.CollectionName != "" {
		t.Fatalf("tv meta = %+v err=%v", m, err)
	}
}

type fakeSettings map[string]string

func (f fakeSettings) Get(_ context.Context, key, def string) (string, error) {
	if v, ok := f[key]; ok {
		return v, nil
	}
	return def, nil
}

// FromSettings must return the same client for unchanged settings
// (rate limiter state survives), and transport errors must not
// carry the api_key URL.
func TestFromSettingsReuseAndErrorSanitized(t *testing.T) {
	s := fakeSettings{"tmdb_api_key": "secretkey123", "tmdb_rate_ms": "250"}
	a := FromSettings(context.Background(), s)
	b := FromSettings(context.Background(), s)
	if a == nil || a != b {
		t.Fatalf("FromSettings not reused: %p vs %p", a, b)
	}
	s2 := fakeSettings{"tmdb_api_key": "otherkey456", "tmdb_rate_ms": "250"}
	if c := FromSettings(context.Background(), s2); c == a {
		t.Fatal("changed key must yield a fresh client")
	}
	// Unreachable host: error must not contain the key.
	dead := &Client{BaseURL: "http://127.0.0.1:1/3", APIKey: "secretkey123"}
	_, err := dead.SearchCandidates(context.Background(), "movie", "x", 2024)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), "secretkey123") || strings.Contains(err.Error(), "api_key") {
		t.Fatalf("error leaks key/url: %v", err)
	}
}

// Substring matches score by length ratio, not a flat 0.55:
// a short title inside a much longer one stays below the apply
// threshold even with a matching year, a near-complete
// containment still passes, and the movie year rule catches
// the sequel containment when the year is known.
func TestConfidenceSubstringByLengthRatio(t *testing.T) {
	short := SearchResult{Title: "金关大冒险传奇", ReleaseDate: "2026-01-01"}
	if c := Confidence("金关", 2026, short); c >= 0.5 {
		t.Errorf("short-in-long substring confidence %v, want <0.5", c)
	}
	near := SearchResult{Title: "流浪地球", ReleaseDate: "2019-02-05"}
	if c := Confidence("流浪地球2", 0, near); c < 0.5 {
		t.Errorf("near-complete containment confidence %v, want >=0.5", c)
	}
	if c := Confidence("流浪地球2", 2023, near); c >= 0.5 {
		t.Errorf("sequel containment with year clash %v, want <0.5", c)
	}
	// Ratio ordering: closer containment scores higher.
	mid := Confidence("误杀2", 0, SearchResult{Title: "误杀"})
	far := Confidence("误杀2", 0, SearchResult{Title: "误"})
	if !(mid > far) {
		t.Errorf("substring ratio ordering mid=%v far=%v", mid, far)
	}
	// Original-title containment counts too.
	orig := SearchResult{Title: "第一滴血3", OriginalTitle: "Rambo III"}
	if c := Confidence("Rambo", 0, orig); c < 0.5 {
		t.Errorf("original substring confidence %v, want >=0.5", c)
	}
}

// TV parsed years are often the season's year, so an exact TV
// title >1 year off still applies; a known season ≥2 softens
// the dent further (substring + season year).
func TestConfidenceTVSeasonYear(t *testing.T) {
	show := SearchResult{Name: "遮天", FirstAirDate: "2023-05-03"}
	if c := ConfidenceFor("tv", -1, "遮天", 2026, show); c < 0.5 {
		t.Errorf("tv exact with season year %v, want >=0.5", c)
	}
	if c := ConfidenceFor("movie", -1, "遮天", 2026,
		SearchResult{Title: "遮天", ReleaseDate: "2023-05-03"}); c >= 0.5 {
		t.Errorf("movie exact with year clash %v, want <0.5", c)
	}
	// 8-rune title contained in a 10-rune candidate (ratio
	// 0.8): unknown season + year clash drops below threshold,
	// known season 2 (season year) stays above.
	cand := SearchResult{Name: "凡人修仙传之风起天南", FirstAirDate: "2020-07-25"}
	if c := ConfidenceFor("tv", -1, "凡人修仙传之风起", 2024, cand); c >= 0.5 {
		t.Errorf("tv substring unknown season %v, want <0.5", c)
	}
	if c := ConfidenceFor("tv", 2, "凡人修仙传之风起", 2024, cand); c < 0.5 {
		t.Errorf("tv substring season year %v, want >=0.5", c)
	}
}

func TestTitleSimilarity(t *testing.T) {
	if s := TitleSimilarity("Rambo III", "Rambo: III"); s != 1 {
		t.Errorf("punctuation-folded similarity %v, want 1", s)
	}
	if s := TitleSimilarity("第一滴血3", "完全不同的片"); s >= 0.2 {
		t.Errorf("unrelated similarity %v, want <0.2", s)
	}
	if s := TitleSimilarity("庆余年", "庆余年第二季"); s < 0.5 {
		t.Errorf("containment similarity %v, want >=0.5", s)
	}
	if s := TitleSimilarity("", "庆余年"); s != 0 {
		t.Errorf("empty similarity %v, want 0", s)
	}
}

func TestConfidenceEmptyCandidateTitle(t *testing.T) {
	// strings.Contains(want, "") is true: a title-less result
	// must not score above the 0.5 apply threshold.
	if c := Confidence("第一滴血3", 1988, SearchResult{ReleaseDate: "1988-01-01"}); c >= 0.5 {
		t.Errorf("empty-title candidate confidence %v, want <0.5", c)
	}
}

func TestSearchMovieYearFallback(t *testing.T) {
	// Year-filtered movie search empty -> retry without year.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("year") != "" {
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":42,"title":"误杀2","release_date":"2021-12-17"}]}`))
	}))
	defer srv.Close()
	client := &Client{BaseURL: srv.URL, APIKey: "k"}
	res, err := client.Search(context.Background(), "movie", "误杀2", 2020)
	if err != nil || len(res) != 1 || res[0].ID != 42 {
		t.Fatalf("year fallback = %+v err=%v", res, err)
	}
}

// SeasonEpisodes parses per-episode runtimes (null -> 0) and
// surfaces a missing season as ErrNotFound.
func TestSeasonEpisodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/tv/1001/season/1" {
			_, _ = w.Write([]byte(`{"season_number":1,"episodes":[
				{"season_number":1,"episode_number":1,"runtime":24,"name":"一","air_date":"2026-12-01"},
				{"season_number":1,"episode_number":2,"runtime":null,"name":"二","air_date":"2026-12-08"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := &Client{BaseURL: srv.URL, APIKey: "k"}
	eps, err := client.SeasonEpisodes(context.Background(), 1001, 1)
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes = %+v err=%v", eps, err)
	}
	if eps[0].RuntimeMin != 24 || eps[0].EpisodeNumber != 1 || eps[1].RuntimeMin != 0 ||
		eps[0].AirDate != "2026-12-01" || eps[1].AirDate != "2026-12-08" {
		t.Fatalf("episodes = %+v", eps)
	}
	if _, err := client.SeasonEpisodes(context.Background(), 1001, 9); err != ErrNotFound {
		t.Fatalf("missing season err = %v, want ErrNotFound", err)
	}
}

// DetailsWithCredits appends credits (movie) / aggregate_credits
// (TV) to the detail request and normalizes cast+crew to the
// library kinds, deduped by person+kind, headshots carried.
func TestDetailsWithCredits(t *testing.T) {
	var appends []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appends = append(appends, r.URL.Query().Get("append_to_response"))
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/movie/") {
			_, _ = w.Write([]byte(`{"id":21,"title":"示例电影","poster_path":"/p.jpg",
				"credits":{"cast":[
					{"id":501,"name":"演员甲","character":"主角","order":0,"profile_path":"/a.jpg"},
					{"id":502,"name":"演员乙","character":"配角","order":1,"profile_path":null},
					{"id":501,"name":"演员甲","character":"客串","order":2,"profile_path":"/a.jpg"}],
				"crew":[
					{"id":601,"name":"导演甲","job":"Director","profile_path":"/d.jpg"},
					{"id":602,"name":"编剧甲","job":"Screenplay","profile_path":"/w.jpg"},
					{"id":603,"name":"摄影甲","job":"Director of Photography","profile_path":"/c.jpg"},
					{"id":604,"name":"制片甲","job":"Executive Producer","profile_path":null}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":22,"name":"示例剧","poster_path":"/s.jpg",
			"created_by":[{"id":701,"name":"主创甲","profile_path":"/cr.jpg"}],
			"aggregate_credits":{"cast":[
				{"id":801,"name":"演员丙","order":0,"profile_path":"/e.jpg",
				 "roles":[{"character":"男一"}]}],
			"crew":[
				{"id":802,"name":"导演乙","profile_path":"/f.jpg",
				 "jobs":[{"job":"Director"}]}]}}`))
	}))
	defer srv.Close()
	client := &Client{BaseURL: srv.URL, APIKey: "k"}

	m, err := client.DetailsWithCredits(context.Background(), "movie", 21)
	if err != nil {
		t.Fatal(err)
	}
	want := []Credit{
		{TmdbID: 501, Name: "演员甲", Role: "主角", Kind: "Actor", ProfilePath: "/a.jpg", Order: 0},
		{TmdbID: 502, Name: "演员乙", Role: "配角", Kind: "Actor", ProfilePath: "", Order: 1},
		{TmdbID: 601, Name: "导演甲", Kind: "Director", ProfilePath: "/d.jpg", Order: 2},
		{TmdbID: 602, Name: "编剧甲", Kind: "Writer", ProfilePath: "/w.jpg", Order: 3},
		{TmdbID: 604, Name: "制片甲", Kind: "Producer", ProfilePath: "", Order: 4},
	}
	if len(m.Credits) != len(want) {
		t.Fatalf("movie credits = %+v, want %+v", m.Credits, want)
	}
	for i := range want {
		if m.Credits[i] != want[i] {
			t.Errorf("credit %d = %+v, want %+v", i, m.Credits[i], want[i])
		}
	}

	m, err = client.DetailsWithCredits(context.Background(), "tv", 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Credits) != 3 ||
		m.Credits[0].Role != "男一" || m.Credits[0].ProfilePath != "/e.jpg" ||
		m.Credits[1].Kind != "Director" ||
		m.Credits[2].Kind != "Creator" || m.Credits[2].Name != "主创甲" {
		t.Fatalf("tv credits = %+v", m.Credits)
	}
	if len(appends) != 2 || appends[0] != "credits" || appends[1] != "aggregate_credits" {
		t.Fatalf("append_to_response = %v", appends)
	}

	// Plain Details never asks for credits.
	if _, err := client.Details(context.Background(), "movie", 21); err != nil {
		t.Fatal(err)
	}
	if appends[2] != "" {
		t.Fatalf("plain Details append_to_response = %q", appends[2])
	}
}
