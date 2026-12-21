package web

import (
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// TMDB 榜单/热播接入 (2026-12-18): every list the discover UI
// offers must map to a real TMDB endpoint with a Chinese title,
// for both media types; unknown lists are rejected.
func TestTMDBListSpecs(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cases := []struct{ media, list, path, title string }{
		{"movie", "hot", "/discover/movie", "热播电影"},
		{"tv", "hot", "/discover/tv", "热播电视剧"},
		{"movie", "trending-day", "/trending/movie/day", "今日趋势电影"},
		{"tv", "trending-week", "/trending/tv/week", "本周趋势电视剧"},
		{"movie", "popular", "/movie/popular", "热门电影"},
		{"tv", "top-rated", "/tv/top_rated", "高分电视剧"},
		{"movie", "now", "/movie/now_playing", "正在上映"},
		{"tv", "now", "/tv/on_the_air", "热播中"},
		{"movie", "upcoming", "/movie/upcoming", "即将上映"},
		{"tv", "upcoming", "/tv/airing_today", "今日播出"},
	}
	for _, c := range cases {
		spec, ok := tmdbList(c.media, c.list, 2, now)
		if !ok || spec.path != c.path || spec.title != c.title {
			t.Errorf("%s/%s: %+v ok=%v", c.media, c.list, spec, ok)
		}
		if spec.query.Get("page") != "2" || spec.query.Get("include_adult") != "false" {
			t.Errorf("%s/%s query: %v", c.media, c.list, spec.query)
		}
	}
	hot, _ := tmdbList("tv", "hot", 1, now)
	if hot.query.Get("with_origin_country") != "CN" ||
		hot.query.Get("sort_by") != "popularity.desc" ||
		hot.query.Get("first_air_date.lte") != "2026-12-18" ||
		hot.query.Get("first_air_date.gte") == "" {
		t.Errorf("hot query: %v", hot.query)
	}
	if _, ok := tmdbList("movie", "bogus", 1, now); ok {
		t.Error("unknown list must be rejected")
	}
}

func TestFilterDiscoverResults(t *testing.T) {
	in := []tmdb.SearchResult{
		{ID: 1, Title: "好剧", VoteAverage: 8, VoteCount: 100},
		{ID: 2, Title: "新闻", GenreIDs: []int{10763}, VoteAverage: 9, VoteCount: 100},
		{ID: 3, Title: "低分", VoteAverage: 4, VoteCount: 100},
		{ID: 4, Title: "新剧少票", VoteAverage: 4, VoteCount: 3},
		{ID: 5, Title: "成人", Adult: true},
		{ID: 0, Title: "无编号"},
	}
	hot := filterDiscoverResults(append([]tmdb.SearchResult{}, in...), "hot", 5.5)
	if len(hot) != 2 || hot[0].ID != 1 || hot[1].ID != 4 {
		t.Errorf("hot filter: %+v", hot)
	}
	// Non-热播 lists keep news/low-rated, still drop adult/id-less.
	other := filterDiscoverResults(append([]tmdb.SearchResult{}, in...), "popular", 5.5)
	if len(other) != 4 {
		t.Errorf("popular filter: %+v", other)
	}
}
