package subs

import (
	"context"
	"fmt"
	"testing"
)

// 2026-12-17 audit H1: accepted coverage must block duplicate
// offers (fully covered missing set, unknown total with an
// accepted pack). 2026-12-26: an accepted range0 whole pack no
// longer blocks ranged candidates covering missing episodes
// (it blocked four subscriptions for a week); it still blocks
// a second whole pack.
func TestAcceptedCoverageBlocksDuplicateOffer(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	seq := 0
	mk := func(total int, cands ...Candidate) Subscription {
		seq++
		sub := f.mustCreate(t, Subscription{
			Title: fmt.Sprintf("剧%d", seq), TmdbID: int64(9000 + seq),
			MediaType: MediaTV, Season: 1, TotalEpisodes: total})
		for i, c := range cands {
			if _, err := f.engine.pool.Exec(ctx, `
INSERT INTO sub_candidates(sub_id,source,resource_key,title,season,
  episode_from,episode_to,score,status)
VALUES($1,'hdhaven',$2,'x',1,$3,$4,100,$5)`,
				sub.ID, fmt.Sprintf("k%d-%d", seq, i),
				c.EpisodeFrom, c.EpisodeTo, c.Status); err != nil {
				t.Fatal(err)
			}
		}
		return sub
	}
	missing := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	cases := []struct {
		name    string
		sub     Subscription
		missing []int
		want    bool
	}{
		{"accepted range0, ranged bypasses", mk(10,
			Candidate{Status: CandidateAccepted},
			Candidate{Status: CandidatePending, EpisodeFrom: 1, EpisodeTo: 10}),
			missing, true},
		{"accepted range0 blocks second pack", mk(10,
			Candidate{Status: CandidateAccepted},
			Candidate{Status: CandidatePending}),
			missing, false},
		{"accepted covers all, pending range0", mk(10,
			Candidate{Status: CandidateAccepted, EpisodeFrom: 1, EpisodeTo: 10},
			Candidate{Status: CandidatePending}),
			missing, false},
		{"unknown total with accepted", mk(0,
			Candidate{Status: CandidateDone, EpisodeFrom: 1, EpisodeTo: 10},
			Candidate{Status: CandidatePending, EpisodeFrom: 1, EpisodeTo: 10}),
			nil, false},
		{"partial accepted still offers rest", mk(10,
			Candidate{Status: CandidateAccepted, EpisodeFrom: 1, EpisodeTo: 5},
			Candidate{Status: CandidatePending, EpisodeFrom: 6, EpisodeTo: 10}),
			[]int{6, 7, 8, 9, 10}, true},
	}
	for _, c := range cases {
		_, ok, err := f.engine.bestOfferableExcluding(ctx, c.sub, c.missing, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if ok != c.want {
			t.Fatalf("%s: offered=%v want %v", c.name, ok, c.want)
		}
	}
}
