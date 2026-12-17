package mediaserver_test

import (
	"context"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// itemCols three counts now come from one LATERAL pass
// (itemCountsLateral) instead of three correlated union
// subqueries. This pins the old semantics across the shapes
// that differ: merged shells, played-on-sibling, episode_no=0
// extras (per-row fold), missing episodes (excluded), folder
// child count, and zero counts for playable rows.
func TestItemCountsLateralEquivalence(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := buildMergeShells(t, f)

	aItem, err := f.svc.GetItem(ctx, m.a, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	rootID := aItem.RootID
	// ep0 extra + a missing episode on shell a.
	extra := insertMergeItem(t, f, m.libID, rootID, m.aSeason1, m.a,
		"episode", "牧神记 花絮", 236534, 1, 0, "/a/牧神记/extra.mkv", 10)
	_ = extra
	missing := insertMergeItem(t, f, m.libID, rootID, m.aSeason1, m.a,
		"episode", "牧神记 E9", 236534, 1, 9, "/a/牧神记/S1E9.mkv", 10)
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=1 WHERE id=$1`, missing); err != nil {
		t.Fatal(err)
	}
	// Played state on the sibling shell's copy only.
	if err := f.svc.SetPlayed(ctx, f.userID, m.epB3, true); err != nil {
		t.Fatal(err)
	}

	// Folder with two direct children.
	folder := insertMergeItem(t, f, m.libID, rootID, 0, 0,
		"folder", "合集", 0, 0, 0, "/a/合集", 0)
	insertMergeItem(t, f, m.libID, rootID, folder, 0,
		"video", "片段1", 0, 0, 0, "/a/合集/1.mkv", 10)
	insertMergeItem(t, f, m.libID, rootID, folder, 0,
		"video", "片段2", 0, 0, 0, "/a/合集/2.mkv", 10)

	cases := []struct {
		id                     int64
		child, episode, unplay int
		what                   string
	}{
		// Union: S1E1-5 + S2E1 + ep0 extra = 7 eps, 2 seasons;
		// missing E9 excluded; E3 played via sibling copy.
		{m.a, 2, 7, 6, "canonical series"},
		{m.b, 2, 7, 6, "small shell series"},
		// Season 1 union: E1-5 + extra = 6, E3 played.
		{m.aSeason1, 6, 6, 5, "season1 shell a"},
		{m.bSeason1, 6, 6, 5, "season1 shell b"},
		{m.bSeason2, 1, 1, 1, "season2"},
		{folder, 2, 0, 0, "folder"},
		{f.movie.ID, 0, 0, 0, "movie"},
		{m.epA[1], 0, 0, 0, "episode"},
	}
	for _, c := range cases {
		it, err := f.svc.GetItem(ctx, c.id, f.userID)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		if it.ChildCount != c.child || it.EpisodeCount != c.episode ||
			it.UnplayedCount != c.unplay {
			t.Fatalf("%s counts child=%d ep=%d unplayed=%d, want %d/%d/%d",
				c.what, it.ChildCount, it.EpisodeCount, it.UnplayedCount,
				c.child, c.episode, c.unplay)
		}
	}

	// List path (deferred join + lateral) agrees, and
	// SkipEpisodeCounts zeroes without the lateral.
	items, _, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		Types: []string{mediaserver.ItemSeries}, Search: "牧神记",
		UserID: f.userID, Limit: 10,
	})
	if err != nil || len(items) != 1 {
		t.Fatalf("list merged: %v %+v", err, items)
	}
	if items[0].ChildCount != 2 || items[0].EpisodeCount != 7 ||
		items[0].UnplayedCount != 6 {
		t.Fatalf("list counts %d/%d/%d, want 2/7/6",
			items[0].ChildCount, items[0].EpisodeCount, items[0].UnplayedCount)
	}
	items, _, err = f.svc.ListItems(ctx, mediaserver.ItemFilter{
		Types: []string{mediaserver.ItemSeries}, Search: "牧神记",
		UserID: f.userID, Limit: 10, SkipEpisodeCounts: true,
	})
	if err != nil || len(items) != 1 || items[0].EpisodeCount != 0 {
		t.Fatalf("skip counts: %v %+v", err, items)
	}

	// Stats distinct-key series count: fixture series + merged
	// group counted once despite two shells.
	stats, err := f.svc.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats[mediaserver.ItemSeries] != 2 {
		t.Fatalf("stats series=%d, want 2 (fixture + merged group)", stats[mediaserver.ItemSeries])
	}
	// Second call is the cached copy; mutating it must not
	// poison the cache.
	stats[mediaserver.ItemSeries] = 999
	stats2, err := f.svc.Stats(ctx)
	if err != nil || stats2[mediaserver.ItemSeries] != 2 {
		t.Fatalf("stats cache copy: %v %v", stats2, err)
	}
	libs, err := f.svc.ListLibraries(ctx)
	if err != nil || len(libs) == 0 {
		t.Fatalf("libs: %v %+v", err, libs)
	}
	libs[0].Roots = nil
	libs2, err := f.svc.ListLibraries(ctx)
	if err != nil || libs2[0].Roots == nil {
		t.Fatalf("libs cache copy: %v %+v", err, libs2)
	}
}
