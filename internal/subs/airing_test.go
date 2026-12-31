package subs

import (
	"testing"
	"time"
)

func TestAiredCapMissing(t *testing.T) {
	sub := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
		AiredEpisodes: 28, NextSeasonNo: 1, NextEpisodeNo: 29}
	have := make([]int, 28)
	for i := range have {
		have[i] = i + 1
	}
	if got := capMissingToAired(sub, have, MissingEpisodes(sub, have)); len(got) != 0 {
		t.Fatalf("aired-complete missing=%v want none", got)
	}
	if complete(sub, nil) {
		t.Fatal("aired-complete with unaired tail must not be complete")
	}
	if !hasUnairedTail(sub) {
		t.Fatal("expected unaired tail")
	}
	// One aired episode missing.
	have = have[:27]
	got := capMissingToAired(sub, have, MissingEpisodes(sub, have))
	if len(got) != 1 || got[0] != 28 {
		t.Fatalf("missing=%v want [28]", got)
	}
	// Unknown total materializes aired missing.
	sub.TotalEpisodes = 0
	got = capMissingToAired(sub, have, nil)
	if len(got) != 1 || got[0] != 28 {
		t.Fatalf("unknown-total missing=%v want [28]", got)
	}
}

func TestAirCheckpoints(t *testing.T) {
	air := time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local)
	cps := airCheckpoints(air)
	want := []time.Duration{-12 * time.Hour, 30 * time.Minute, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour}
	if len(cps) != len(want) {
		t.Fatalf("checkpoints=%d", len(cps))
	}
	for i, d := range want {
		if !cps[i].Equal(air.Add(d)) {
			t.Fatalf("checkpoint %d=%v want +%v", i, cps[i], d)
		}
	}
}
