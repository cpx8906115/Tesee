package mediaserver

import (
	"strings"
	"testing"
)

// No-ParentId list counts fold duplicate copies by
// presentation key (SELECT DISTINCT) instead of running the
// merge dedupe predicates over the whole library. Filters
// that are not copy-invariant (ParentId, Search, Genre,
// play-state) keep the predicate count.
func TestBuildListQueriesDistinctCountEligibility(t *testing.T) {
	played := true
	zero := int64(0)
	pid := int64(42)
	cases := []struct {
		name     string
		filter   ItemFilter
		distinct bool
	}{
		{"no parent, all types", ItemFilter{UserID: 7, Limit: 60}, true},
		{"library recursive series", ItemFilter{
			LibraryID: 3, Types: []string{ItemSeries}, UserID: 7, Limit: 60}, true},
		{"library episodes season", ItemFilter{
			LibraryID: 3, Types: []string{ItemEpisode},
			SeasonNo: 1, SeasonSet: true, UserID: 7, Limit: 60}, true},
		{"series union episodes", ItemFilter{
			SeriesID: 9, Types: []string{ItemEpisode}, UserID: 7, Limit: 60}, true},
		{"top level parent", ItemFilter{
			LibraryID: 3, ParentID: &zero, UserID: 7, Limit: 60}, false},
		{"shell children", ItemFilter{
			ParentID: &pid, UserID: 7, Limit: 60}, false},
		{"search", ItemFilter{Search: "牧神记", UserID: 7, Limit: 60}, false},
		{"genre", ItemFilter{Genre: "动作", UserID: 7, Limit: 60}, false},
		{"resume", ItemFilter{Resume: true, UserID: 7, Limit: 60}, false},
		{"played", ItemFilter{Played: &played, UserID: 7, Limit: 60}, false},
		{"favorite", ItemFilter{Favorite: true, UserID: 7, Limit: 60}, false},
	}
	for _, c := range cases {
		countSQL, pageSQL, countArgs, _, err := buildListQueries(c.filter)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// Marker is the presentation-key fold; the dedupe
		// predicates also contain SELECT DISTINCT (inside
		// own-episode counts), so match the key alias form.
		isDistinct := strings.Contains(countSQL, "AS k FROM items i")
		if isDistinct != c.distinct {
			t.Errorf("%s: distinct=%v want %v\ncount: %s", c.name, isDistinct, c.distinct, countSQL)
		}
		if c.distinct {
			// No dedupe ranking / play-state probes in the
			// count; the page query still dedupes.
			if strings.Contains(countSQL, "play_states") ||
				strings.Contains(countSQL, "NOT EXISTS") &&
					!strings.Contains(countSQL, "e.series_id=i.id") {
				t.Errorf("%s: distinct count carries dedupe predicates: %s", c.name, countSQL)
			}
			if !strings.Contains(countSQL, "LEFT JOIN items par") ||
				!strings.Contains(countSQL, "LEFT JOIN items sr") {
				t.Errorf("%s: distinct count missing key joins: %s", c.name, countSQL)
			}
		}
		// Page query is unchanged in shape either way.
		if !strings.Contains(pageSQL, "(SELECT i.id FROM items i") {
			t.Errorf("%s: page query shape changed: %s", c.name, pageSQL)
		}
		if len(countArgs) == 0 || countArgs[0] != int64(7) {
			t.Errorf("%s: countArgs = %v, want user id first", c.name, countArgs)
		}
	}
}
