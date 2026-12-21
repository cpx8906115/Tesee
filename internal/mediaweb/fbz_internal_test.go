package mediaweb

// FBZ A+B核心 pure helpers: prefs body validation,
// missing-episode gap computation, library stats shares.

import (
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

func TestValidatePrefsBody(t *testing.T) {
	vals, err := validatePrefsBody([]byte(
		`{"home":{"order":["lib-1"],"hidden":[],"style":"grid"},
		  "theme":{"mode":"dark","brand":"amber","perf":true},
		  "recent_searches":["华语"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(vals) != 3 {
		t.Fatalf("vals = %v", vals)
	}
	// Partial update is fine.
	if _, err := validatePrefsBody([]byte(`{"theme":{"mode":"light"}}`)); err != nil {
		t.Fatalf("partial prefs: %v", err)
	}
	for _, bad := range []string{
		`{"bogus":{}}`,
		`{"home":[]}`,
		`{"theme":"dark"}`,
		`{"recent_searches":{}}`,
		`not json`,
		`[]`,
	} {
		if _, err := validatePrefsBody([]byte(bad)); err == nil {
			t.Errorf("validatePrefsBody(%s) = ok, want error", bad)
		}
	}
}

func TestMissingEpisodes(t *testing.T) {
	cases := []struct {
		present []int
		want    []int
	}{
		{[]int{1, 2, 3}, nil},
		{[]int{1, 3, 4, 7}, []int{2, 5, 6}},
		{[]int{3}, []int{1, 2}},
		{nil, nil},
		{[]int{0, 1, 2}, nil},
		{[]int{2, 2, 4}, []int{1, 3}},
	}
	for _, c := range cases {
		got := missingEpisodes(c.present)
		if len(got) != len(c.want) {
			t.Errorf("missingEpisodes(%v) = %v, want %v", c.present, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("missingEpisodes(%v) = %v, want %v", c.present, got, c.want)
				break
			}
		}
	}
}

func TestGroupMissing(t *testing.T) {
	rows := []missingRow{
		{seriesID: 1, name: "剧甲", year: 2024, hasPoster: true,
			season: 1, episodes: []int{1, 2, 4}},
		{seriesID: 1, name: "剧甲", year: 2024, hasPoster: true,
			season: 2, episodes: []int{1, 3}},
		{seriesID: 2, name: "剧乙", season: 1, episodes: []int{1, 2, 3}},
		{seriesID: 3, name: "剧丙", season: 1, episodes: []int{2, 3, 4, 5}},
	}
	items, total := groupMissing(rows, 100)
	if total != 2 || len(items) != 2 {
		t.Fatalf("groupMissing total=%d items=%+v", total, items)
	}
	// Worst first: 剧甲 missing 2 (S1E3 + S2E2), 剧丙 missing 1.
	if items[0].ID != 1 || items[0].MissingCount != 2 ||
		len(items[0].Seasons) != 2 || items[0].PosterURL == "" {
		t.Fatalf("first = %+v", items[0])
	}
	if items[1].ID != 3 || items[1].MissingCount != 1 {
		t.Fatalf("second = %+v", items[1])
	}
	// Cap keeps total honest.
	items, total = groupMissing(rows, 1)
	if total != 2 || len(items) != 1 {
		t.Fatalf("capped total=%d len=%d", total, len(items))
	}
}

func TestStatsFromLibraries(t *testing.T) {
	st := statsFromLibraries([]mediaserver.Library{
		{ID: 1, Name: "电影", Type: "movies", ItemCount: 75},
		{ID: 2, Name: "剧集", Type: "tvshows", ItemCount: 25},
	})
	if st.TotalLibraries != 2 || st.TotalItems != 100 {
		t.Fatalf("stats = %+v", st)
	}
	if st.Libraries[0].Share != 0.75 || st.Libraries[1].Share != 0.25 {
		t.Fatalf("shares = %+v", st.Libraries)
	}
	empty := statsFromLibraries(nil)
	if empty.TotalItems != 0 || len(empty.Libraries) != 0 {
		t.Fatalf("empty stats = %+v", empty)
	}
}
