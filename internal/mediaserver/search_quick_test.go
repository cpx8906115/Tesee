package mediaserver_test

import (
	"context"
	"testing"
)

// QuickSearch (topbar typeahead): duplicate series shells fold
// to one hit, empty shells never surface, episode count is the
// merge-group union.
func TestQuickSearch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := buildMergeShells(t, f)
	aItem, err := f.svc.GetItem(ctx, m.a, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	// Empty third shell of the same group.
	insertMergeItem(t, f, m.libID, aItem.RootID, 0, 0,
		"series", "牧神记", 236534, 0, 0, "/c/牧神记", 0)

	hits, err := f.svc.QuickSearch(ctx, "牧神记", 8, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits=%d (%+v), want 1 folded series", len(hits), hits)
	}
	if hits[0].Type != "series" || hits[0].EpisodeCount != 6 {
		t.Fatalf("hit=%+v, want series with union episode_count 6", hits[0])
	}
	none, err := f.svc.QuickSearch(ctx, "不存在的片名xyz", 8, false)
	if err != nil || len(none) != 0 {
		t.Fatalf("none=%v err=%v", none, err)
	}
}
