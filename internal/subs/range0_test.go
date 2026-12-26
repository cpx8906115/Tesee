package subs

import (
	"context"
	"testing"
	"time"
)

// An accepted range0 whole pack must not block a ranged
// candidate that provably covers missing episodes, but a second
// whole pack stays blocked until the reconcile expires the first.
func TestRange0AcceptedRangedBypass(t *testing.T) {
	sub := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 10}
	missing := []int{8, 9, 10}
	pool := []Candidate{
		{ID: 1, Status: CandidateAccepted, Score: 99}, // range0 pack
		{ID: 2, Status: CandidatePending, Score: 95},  // another range0
		{ID: 3, Status: CandidatePending, Score: 90, EpisodeFrom: 8, EpisodeTo: 10},
	}
	eligible, pick, _ := pickOfferable(sub, missing, pool, 50, nil)
	if pick != 2 {
		t.Fatalf("pick = %d, want 2 (ranged bypass)", pick)
	}
	if eligible[1] {
		t.Fatal("second range0 pack eligible while one is accepted")
	}
	// Unknown total: ranged still offers, range0 still blocked.
	sub.TotalEpisodes = 0
	sub.EpisodeFrom = 8
	if _, pick, _ := pickOfferable(sub, nil, pool, 50, nil); pick != 2 {
		t.Fatalf("unknown-total pick = %d, want 2", pick)
	}
}

// An expired pack in cooldown is skipped so the next pack gets
// its turn; after cooldown it is offerable again.
func TestCandidateCooldownSkipsPick(t *testing.T) {
	sub := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 10}
	now := time.Now()
	until := now.Add(time.Hour)
	pool := []Candidate{
		{ID: 1, Status: CandidatePending, Score: 99, CooldownUntil: &until},
		{ID: 2, Status: CandidatePending, Score: 90},
	}
	if _, pick, _ := pickOfferableAt(sub, []int{9, 10}, pool, 50, nil, now); pick != 1 {
		t.Fatalf("pick = %d, want 1 (cooldown skipped)", pick)
	}
	if _, pick, _ := pickOfferableAt(sub, []int{9, 10}, pool, 50, nil, now.Add(2*time.Hour)); pick != 0 {
		t.Fatalf("pick after cooldown = %d, want 0", pick)
	}
}

// Range0 reconcile: no progress in 12h -> pending + cooldown;
// progress -> done. Legacy rows without a snapshot expire too
// (the stock stuck packs from before v46).
func TestExpireAcceptedRange0(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	sub := f.mustCreate(t, Subscription{
		Title: "遮天", MediaType: MediaTV, Season: 1, TotalEpisodes: 10,
	})
	mk := func(key string, snapMissing int, age time.Duration) int64 {
		cands, err := f.engine.UpsertCandidates(ctx, sub, []int{8, 9, 10},
			[]CandidateInput{{Source: "jying", ResourceKey: key, Title: "遮天 全集"}})
		if err != nil {
			t.Fatal(err)
		}
		id := cands[0].ID
		if _, err := f.engine.pool.Exec(ctx, `
UPDATE sub_candidates SET status='accepted', updated_at=$2,
	accepted_missing_count=$3 WHERE id=$1`,
			id, f.now.Add(-age), snapMissing); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stuck := mk("stuck", 3, 13*time.Hour)   // snapshot 3, still 3 missing
	landed := mk("landed", 5, 13*time.Hour) // snapshot 5, now 3 missing
	legacy := mk("legacy", -1, 72*time.Hour)
	fresh := mk("fresh", 3, time.Hour) // inside 12h window
	f.engine.expireAccepted(ctx, sub, []int{8, 9, 10}, 7)
	got := map[int64]Candidate{}
	cands, err := f.engine.ListCandidates(ctx, sub.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		got[c.ID] = c
	}
	if c := got[stuck]; c.Status != CandidatePending || c.CooldownUntil == nil ||
		!c.CooldownUntil.After(f.now) {
		t.Fatalf("stuck = %+v, want pending+cooldown", c)
	}
	if c := got[landed]; c.Status != CandidateDone {
		t.Fatalf("landed = %+v, want done", c)
	}
	if c := got[legacy]; c.Status != CandidatePending || c.CooldownUntil == nil {
		t.Fatalf("legacy = %+v, want pending+cooldown", c)
	}
	if c := got[fresh]; c.Status != CandidateAccepted {
		t.Fatalf("fresh = %+v, want still accepted", c)
	}
}

// Wall counts are range-scoped: episodes outside the followed
// range are neither have nor missing.
func TestWallRangeScopedCounts(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	sub := f.mustCreate(t, Subscription{
		Title: "新聊斋", MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
		EpisodeFrom: 23, EpisodeTo: 24, TmdbID: 424242,
	})
	// Library: series + E1..E26 (range E23-E24 fully in).
	var libID, seriesID int64
	if err := f.engine.pool.QueryRow(ctx,
		`INSERT INTO libraries(name) VALUES('剧集') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.pool.QueryRow(ctx, `
INSERT INTO items(library_id, type, tmdb_id, name, season_no, episode_no)
VALUES($1, 'series', 424242, '新聊斋', 1, 0) RETURNING id`, libID).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	for ep := 1; ep <= 26; ep++ {
		if _, err := f.engine.pool.Exec(ctx, `
INSERT INTO items(library_id, type, series_id, tmdb_id, name, season_no, episode_no)
VALUES($1, 'episode', $2, 424242, '新聊斋', 1, $3)`, libID, seriesID, ep); err != nil {
			t.Fatal(err)
		}
	}
	subs, err := f.engine.ListEnriched(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		if s.ID == sub.ID {
			if s.HaveCount != 2 || s.MissingCount != 0 {
				t.Fatalf("have/missing = %d/%d, want 2/0 (range-scoped)",
					s.HaveCount, s.MissingCount)
			}
			return
		}
	}
	t.Fatal("subscription not in wall list")
}
