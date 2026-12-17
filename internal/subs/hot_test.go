package subs

import (
	"testing"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

func TestMergeHotCandidatesDedupAndRank(t *testing.T) {
	mk := func(id int64, mt string, score float64) hotCandidate {
		return hotCandidate{mediaType: mt, score: score,
			result: tmdb.SearchResult{ID: id, Name: "x"}}
	}
	out := mergeHotCandidates([][]hotCandidate{
		{mk(1, MediaTV, 300), mk(2, MediaTV, 299)},
		{mk(1, MediaTV, 200), mk(1, MediaMovie, 100)},
	})
	if len(out) != 3 || out[0].result.ID != 1 || out[0].score != 300 ||
		out[2].mediaType != MediaMovie {
		t.Fatalf("merged = %+v", out)
	}
}

func TestHotEligible(t *testing.T) {
	base := hotCandidate{mediaType: MediaTV,
		result: tmdb.SearchResult{ID: 1, Name: "剧", VoteAverage: 4, VoteCount: 100}}
	if hotEligible(base, 5.5) {
		t.Fatal("low rating with many votes should be excluded")
	}
	base.result.VoteCount = 3
	if !hotEligible(base, 5.5) {
		t.Fatal("few votes should not exclude")
	}
	base.result.GenreIDs = []int{10764}
	if hotEligible(base, 0) {
		t.Fatal("reality genre should be excluded")
	}
}

func TestLatestAiredSeason(t *testing.T) {
	meta := &tmdb.Meta{Seasons: []tmdb.SeasonMeta{
		{SeasonNumber: 0, EpisodeCount: 5, AirDate: "2025-01-01"},
		{SeasonNumber: 1, EpisodeCount: 24, AirDate: "2025-02-01"},
		{SeasonNumber: 2, EpisodeCount: 20, AirDate: "2027-01-01"},
	}}
	s, eps, ok := latestAiredSeason(meta, "2026-12-17")
	if !ok || s != 1 || eps != 24 {
		t.Fatalf("season=%d eps=%d ok=%v", s, eps, ok)
	}
}
