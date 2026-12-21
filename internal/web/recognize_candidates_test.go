package web

import (
	"testing"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

func TestBuildRecognizeCandidatesScored(t *testing.T) {
	results := []tmdb.SearchResult{
		{ID: 2, Name: "别的剧", FirstAirDate: "2020-01-01", VoteAverage: 9},
		{ID: 1, Name: "大夏守墓人", FirstAirDate: "2026-01-01",
			VoteAverage: 7.5, PosterPath: "/p.jpg"},
		{ID: 0, Name: "无编号"},
	}
	out := buildRecognizeCandidates("tv", "大夏守墓人", 2026, 1, results)
	if len(out) != 2 {
		t.Fatalf("candidates=%+v", out)
	}
	if out[0].TMDBID != 1 || out[0].Confidence <= out[1].Confidence {
		t.Fatalf("exact match must rank first: %+v", out)
	}
	if out[0].Poster == "" || out[0].MediaType != "tv" || out[0].Year != 2026 {
		t.Fatalf("candidate fields: %+v", out[0])
	}
	if got := buildRecognizeCandidates("movie", "x", 0, -1, nil); len(got) != 0 {
		t.Fatalf("empty results must stay empty: %+v", got)
	}
}
