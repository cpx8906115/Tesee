package mediaserver_test

import (
	"context"
	"testing"
)

// Audit B regressions over the merge-group shells.
func TestAuditBFavoriteSeasonArtRewatch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := buildMergeShells(t, f)

	// Favorite on the sibling shell, un-favorite from the
	// canonical one: groupFavorite ORs shells, so the toggle
	// must cascade or the show can never be un-favorited.
	if err := f.svc.SetFavorite(ctx, f.userID, m.b, true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetFavorite(ctx, f.userID, m.a, false); err != nil {
		t.Fatal(err)
	}
	canon, err := f.svc.GetItem(ctx, m.a, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if canon.Favorite {
		t.Fatal("un-favorite from canonical shell did not clear sibling")
	}

	// Season art fallback: clear shell a's season poster; the
	// sibling season's poster must surface in lists/detail.
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET poster_path='' WHERE id=$1`, m.aSeason1); err != nil {
		t.Fatal(err)
	}
	season, err := f.svc.GetItem(ctx, m.aSeason1, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if season.PosterPath != "/poster.jpg" {
		t.Fatalf("season poster fallback = %q, want sibling /poster.jpg",
			season.PosterPath)
	}

	// Rewatch: a played episode reporting a positive position
	// below 90% unmarks played (continue-watching / badge).
	ep, err := f.svc.GetItem(ctx, m.epA[1], f.userID)
	if err != nil {
		t.Fatal(err)
	}
	ep.RuntimeTicks = 100000
	if err := f.svc.SetPlayed(ctx, f.userID, ep.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.UpdateProgress(ctx, f.userID, ep, 40000, "stop", "test"); err != nil {
		t.Fatal(err)
	}
	after, err := f.svc.GetItem(ctx, ep.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Played || after.PositionTicks != 40000 {
		t.Fatalf("rewatch state played=%v pos=%d, want false/40000",
			after.Played, after.PositionTicks)
	}
}
