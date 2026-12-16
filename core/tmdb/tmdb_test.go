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
	if c := Confidence("第一滴血3", 1988, wrongYear); c >= 0.8 {
		t.Errorf("year mismatch should penalize, got %v", c)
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
