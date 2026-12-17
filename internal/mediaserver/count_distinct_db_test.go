package mediaserver_test

import (
	"context"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// Distinct-key count equivalence: for no-ParentId lists the
// TotalRecordCount (distinct presentation keys) must equal
// the number of rows the dedupe-predicate page query actually
// presents, across merged shells, duplicate copies, ep0
// extras, orphans, empty shells and tmdb-less series.
func TestListItemsDistinctCountEquivalence(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := buildMergeShells(t, f)
	aItem, err := f.svc.GetItem(ctx, m.a, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	rootID := aItem.RootID

	// Two unnumbered extras: each is its own presented row.
	insertMergeItem(t, f, m.libID, rootID, m.aSeason1, m.a,
		"episode", "牧神记 花絮1", 236534, 1, 0, "/a/牧神记/extra1.mkv", 10)
	insertMergeItem(t, f, m.libID, rootID, m.aSeason1, m.a,
		"episode", "牧神记 花絮2", 236534, 1, 0, "/a/牧神记/extra2.mkv", 10)
	// Two orphan episodes (no series): never folded.
	insertMergeItem(t, f, m.libID, rootID, 0, 0,
		"episode", "孤儿集1", 0, 1, 1, "/a/orphan1.mkv", 10)
	insertMergeItem(t, f, m.libID, rootID, 0, 0,
		"episode", "孤儿集2", 0, 1, 1, "/a/orphan2.mkv", 10)
	// Empty third shell of the merged group: never surfaces.
	insertMergeItem(t, f, m.libID, rootID, 0, 0,
		"series", "牧神记", 236534, 0, 0, "/c/牧神记", 0)
	// Tmdb-less series with a duplicate episode copy in-shell.
	noTmdb := insertMergeItem(t, f, m.libID, rootID, 0, 0,
		"series", "无TMDB剧", 0, 0, 0, "/a/无TMDB剧", 0)
	noTmdbSeason := insertMergeItem(t, f, m.libID, rootID, noTmdb, noTmdb,
		"season", "第 1 季", 0, 1, 0, "/a/无TMDB剧/S1", 0)
	insertMergeItem(t, f, m.libID, rootID, noTmdbSeason, noTmdb,
		"episode", "无TMDB剧 E1", 0, 1, 1, "/a/无TMDB剧/S1E1.mkv", 100)
	insertMergeItem(t, f, m.libID, rootID, noTmdbSeason, noTmdb,
		"episode", "无TMDB剧 E1 副本", 0, 1, 1, "/a/无TMDB剧/S1E1-copy.mkv", 50)

	// Fixture tv library: 金关 (1 series / 1 season / 2 eps).
	// Merged 牧神记: 1 series / 2 seasons / 6 eps + 2 extras.
	// Plus 2 orphan eps, 无TMDB剧 1/1/1.
	cases := []struct {
		name   string
		filter mediaserver.ItemFilter
		want   int
	}{
		{"series", mediaserver.ItemFilter{
			LibraryID: m.libID, Types: []string{mediaserver.ItemSeries}}, 3},
		{"season", mediaserver.ItemFilter{
			LibraryID: m.libID, Types: []string{mediaserver.ItemSeason}}, 4},
		{"episode", mediaserver.ItemFilter{
			LibraryID: m.libID, Types: []string{mediaserver.ItemEpisode}}, 13},
		{"all tv types", mediaserver.ItemFilter{LibraryID: m.libID}, 20},
		{"season 1 episodes", mediaserver.ItemFilter{
			LibraryID: m.libID, Types: []string{mediaserver.ItemEpisode},
			SeasonNo: 1, SeasonSet: true}, 12},
		{"merged series union", mediaserver.ItemFilter{
			SeriesID: m.b, Types: []string{mediaserver.ItemEpisode}}, 8},
		{"movies no library", mediaserver.ItemFilter{
			Types: []string{mediaserver.ItemMovie}}, 2},
	}
	for _, c := range cases {
		c.filter.UserID = f.userID
		c.filter.Limit = 1000
		items, total, err := f.svc.ListItems(ctx, c.filter)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if total != c.want || len(items) != c.want {
			t.Fatalf("%s: total=%d items=%d, want %d/%d",
				c.name, total, len(items), c.want, c.want)
		}
	}
}
