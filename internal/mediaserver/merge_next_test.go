package mediaserver_test

import (
	"context"
	"testing"
)

// Web-player next-episode crosses shells: from shell a's E5 the
// next distinct episode is shell b's S2E1.
func TestNextEpisodeAcrossShells(t *testing.T) {
	f := newFixture(t)
	m := buildMergeShells(t, f)
	ctx := context.Background()
	ep5, err := f.svc.GetItem(ctx, m.epA[5], 0)
	if err != nil {
		t.Fatal(err)
	}
	next, err := f.svc.NextEpisode(ctx, ep5)
	if err != nil {
		t.Fatal(err)
	}
	if next.SeasonNo != 2 || next.EpisodeNo != 1 || next.SeriesID != m.b {
		t.Fatalf("next = %+v, want S2E1 from shell b", next)
	}
	// From E2 the next is E3 (one copy, not the duplicate E2).
	ep2, err := f.svc.GetItem(ctx, m.epA[2], 0)
	if err != nil {
		t.Fatal(err)
	}
	next, err = f.svc.NextEpisode(ctx, ep2)
	if err != nil {
		t.Fatal(err)
	}
	if next.SeasonNo != 1 || next.EpisodeNo != 3 {
		t.Fatalf("next after E2 = %+v, want S1E3", next)
	}
}
