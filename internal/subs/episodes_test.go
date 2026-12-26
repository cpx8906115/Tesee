package subs

import (
	"context"
	"testing"
	"time"
)

// Episode states: have / inflight (ranged + range0 pack) /
// missing with stuck reasons, unknown-total rolling universe.
func TestBuildEpisodeStates(t *testing.T) {
	now := time.Now()
	sub := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 10}
	have := []int{1, 2, 3, 4, 5, 6, 7}
	missing := []int{8, 9, 10}
	cands := []Candidate{
		{ID: 1, Source: "jying", Status: CandidateAccepted, EpisodeFrom: 8, EpisodeTo: 9, UpdatedAt: now},
		{ID: 2, Source: "hdhaven", Status: CandidatePending, Points: 2, EpisodeFrom: 10, EpisodeTo: 10},
	}
	states := buildEpisodeStates(sub, have, missing, cands, now)
	sum := summarizeEpisodes(states)
	if sum.Have != 7 || sum.Inflight != 2 || sum.Missing != 1 || sum.Total != 10 {
		t.Fatalf("summary = %+v", sum)
	}
	if states[9].Reason != "付费待确认" {
		t.Fatalf("E10 reason = %q", states[9].Reason)
	}
	// Range0 pack inflight but ranged still offerable (pick).
	pack := []Candidate{
		{ID: 3, Source: "jying", Status: CandidateAccepted, UpdatedAt: now},
		{ID: 4, Source: "radar", Status: CandidatePending, Score: 90, EpisodeFrom: 8, EpisodeTo: 10},
	}
	states = buildEpisodeStates(sub, have, missing, pack, now)
	if summarizeEpisodes(states).Inflight != 3 {
		t.Fatalf("range0 inflight = %+v", summarizeEpisodes(states))
	}
	if _, pick, _ := pickOfferable(sub, missing, pack, 50, nil); pick != 1 {
		t.Fatalf("radar ranged pick = %d, want 1", pick)
	}
	// Unknown total rolling: from E289, candidate E1-E288 must
	// not extend the universe backwards.
	sub2 := Subscription{MediaType: MediaTV, Season: 3, EpisodeFrom: 289}
	states = buildEpisodeStates(sub2, nil, nil, []Candidate{
		{ID: 5, Status: CandidatePending, EpisodeFrom: 1, EpisodeTo: 288},
	}, now)
	if len(states) != 1 || states[0].Episode != 289 || states[0].State != EpisodeMissing {
		t.Fatalf("rolling universe = %+v", states)
	}
}

// Coverage value: more new episodes per point wins over raw
// score; radar explicit range weighs highest; blacklist out.
func TestCoverageValuePick(t *testing.T) {
	sub := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 20}
	missing := []int{11, 12, 13, 14, 15, 16, 17, 18, 19, 20}
	pool := []Candidate{
		{ID: 1, Source: "hdhaven", Status: CandidatePending, Score: 99, Points: 5, EpisodeFrom: 11, EpisodeTo: 12},
		{ID: 2, Source: "jying", Status: CandidatePending, Score: 80, Points: 0, EpisodeFrom: 11, EpisodeTo: 20},
		{ID: 3, Source: "radar", Status: CandidatePending, Score: 70, Points: 0, EpisodeFrom: 11, EpisodeTo: 20, Blacklisted: true},
	}
	eligible, pick, _ := pickOfferable(sub, missing, pool, 50, nil)
	if pick != 1 {
		t.Fatalf("pick = %d, want 1 (coverage/cost)", pick)
	}
	if eligible[2] {
		t.Fatal("blacklisted candidate eligible")
	}
	// Radar same coverage beats non-radar.
	pool[2].Blacklisted = false
	if _, pick, _ := pickOfferable(sub, missing, pool, 50, nil); pick != 2 {
		t.Fatalf("radar pick = %d, want 2", pick)
	}
}

// Inflight timeout: ranged accepted >6h with nothing landed
// recycles with fail count; third fail blacklists. Partial
// landing marks done and releases the tail.
func TestInflightTimeoutRecycle(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	sub := f.mustCreate(t, Subscription{
		Title: "雪中悍刀行", MediaType: MediaTV, Season: 1, TotalEpisodes: 9,
	})
	mk := func(key string, from, to, fails int, age time.Duration) int64 {
		cands, err := f.engine.UpsertCandidates(ctx, sub, []int{6, 7, 8, 9},
			[]CandidateInput{{Source: "jying", ResourceKey: key, Title: "雪中悍刀行",
				EpisodeFrom: from, EpisodeTo: to}})
		if err != nil {
			t.Fatal(err)
		}
		id := cands[0].ID
		if _, err := f.engine.pool.Exec(ctx, `
UPDATE sub_candidates SET status='accepted', updated_at=$2, fail_count=$3
WHERE id=$1`, id, f.now.Add(-age), fails); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stuck := mk("stuck", 6, 9, 0, 7*time.Hour)
	third := mk("third", 6, 7, 2, 7*time.Hour)
	partial := mk("partial", 5, 9, 0, 7*time.Hour) // E5 landed, E6-9 missing
	fresh := mk("fresh", 8, 9, 0, time.Hour)
	f.engine.expireAccepted(ctx, sub, []int{6, 7, 8, 9}, 5)
	got := map[int64]Candidate{}
	cands, err := f.engine.ListCandidates(ctx, sub.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		got[c.ID] = c
	}
	if c := got[stuck]; c.Status != CandidatePending || c.FailCount != 1 || c.CooldownUntil == nil {
		t.Fatalf("stuck = %+v, want pending fail=1 cooldown", c)
	}
	if c := got[third]; !c.Blacklisted || c.Status != CandidateRejected || c.FailCount != 3 {
		t.Fatalf("third = %+v, want blacklisted rejected fail=3", c)
	}
	if c := got[partial]; c.Status != CandidateDone {
		t.Fatalf("partial = %+v, want done", c)
	}
	if c := got[fresh]; c.Status != CandidateAccepted {
		t.Fatalf("fresh = %+v, want accepted", c)
	}
}

// Sync persists states; wall reads summary + stuck list.
func TestSyncEpisodeStatesWall(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	sub := f.mustCreate(t, Subscription{
		Title: "遮天", MediaType: MediaTV, Season: 1, TotalEpisodes: 10,
	})
	if _, err := f.engine.UpsertCandidates(ctx, sub, []int{8, 9, 10},
		[]CandidateInput{{Source: "jying", ResourceKey: "pack", Title: "遮天 全集"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.pool.Exec(ctx,
		`UPDATE sub_candidates SET status='accepted' WHERE sub_id=$1`, sub.ID); err != nil {
		t.Fatal(err)
	}
	have := []int{1, 2, 3, 4, 5, 6, 7}
	f.engine.syncEpisodeStates(ctx, sub, have, []int{8, 9, 10})
	subs, err := f.engine.ListEnriched(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		if s.ID != sub.ID {
			continue
		}
		if s.EpisodeSummary == nil || s.EpisodeSummary.Have != 7 ||
			s.EpisodeSummary.Inflight != 3 {
			t.Fatalf("summary = %+v", s.EpisodeSummary)
		}
		if len(s.Episodes) != 3 || s.NextReconcileAt == nil {
			t.Fatalf("episodes = %+v next=%v", s.Episodes, s.NextReconcileAt)
		}
		return
	}
	t.Fatal("sub not in wall")
}
