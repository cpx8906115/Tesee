package subs

import (
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

func TestHotEligible(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	base := tmdb.SearchResult{
		ID: 1, Name: "热播剧", FirstAirDate: "2026-12-01",
		VoteAverage: 7.8, VoteCount: 120, OriginCountry: []string{"CN"},
		GenreIDs: []int{18},
	}
	if !hotEligible(base, 6.5, 30, now) {
		t.Fatal("qualifying CN drama must be eligible")
	}
	low := base
	low.VoteAverage = 5.0
	if hotEligible(low, 6.5, 30, now) {
		t.Fatal("below rating floor must be skipped")
	}
	few := base
	few.VoteCount = 3
	if hotEligible(few, 6.5, 30, now) {
		t.Fatal("below vote floor must be skipped")
	}
	reality := base
	reality.GenreIDs = []int{10764}
	if hotEligible(reality, 6.5, 30, now) {
		t.Fatal("reality must be skipped")
	}
	foreign := base
	foreign.OriginCountry = []string{"US"}
	if hotEligible(foreign, 6.5, 30, now) {
		t.Fatal("non-CN origin must be skipped")
	}
	old := base
	old.FirstAirDate = "2024-01-01"
	if hotEligible(old, 6.5, 30, now) {
		t.Fatal("stale premiere must be skipped")
	}
	future := base
	future.FirstAirDate = "2027-02-01"
	if hotEligible(future, 6.5, 30, now) {
		t.Fatal("unaired must be skipped")
	}
}

func TestPickHotSeason(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	meta := &tmdb.Meta{
		Status: "Returning Series",
		Seasons: []tmdb.SeasonMeta{
			{SeasonNumber: 0, EpisodeCount: 3, AirDate: "2025-01-01"},
			{SeasonNumber: 1, EpisodeCount: 30, AirDate: "2025-06-01"},
			{SeasonNumber: 2, EpisodeCount: 24, AirDate: "2026-12-01"},
			{SeasonNumber: 3, EpisodeCount: 24, AirDate: "2027-06-01"},
		},
		NextEpisodeSeason: 2, NextEpisodeNumber: 11,
	}
	season, total, aired, ok := pickHotSeason(meta, now)
	if !ok || season != 2 || total != 24 || aired != 10 {
		t.Fatalf("pick = S%d total=%d aired=%d ok=%v, want S2/24/10/true",
			season, total, aired, ok)
	}
	// Next episode is E1 of the only season: not premiered.
	meta2 := &tmdb.Meta{
		Status:            "In Production",
		Seasons:           []tmdb.SeasonMeta{{SeasonNumber: 1, EpisodeCount: 12}},
		NextEpisodeSeason: 1, NextEpisodeNumber: 1,
	}
	if _, _, _, ok := pickHotSeason(meta2, now); ok {
		t.Fatal("unpremiered season must not be picked")
	}
}

// the user's example: 30-episode season, E1-E25 already in
// library -> only E26-E30 are chased, never the owned 25.
func TestMissingOnlyChasesMissing(t *testing.T) {
	have := make([]int, 0, 25)
	for ep := 1; ep <= 25; ep++ {
		have = append(have, ep)
	}
	missing := MissingEpisodes(Subscription{
		MediaType: MediaTV, Season: 1, TotalEpisodes: 30,
	}, have)
	if len(missing) != 5 || missing[0] != 26 || missing[4] != 30 {
		t.Fatalf("missing = %v, want [26 27 28 29 30]", missing)
	}
}
