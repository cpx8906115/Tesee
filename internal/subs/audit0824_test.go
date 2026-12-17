package subs

import (
	"context"
	"fmt"
	"testing"
)

// 2026-12-17 audit H1: accepted coverage must block duplicate
// offers (range0 whole pack, fully covered missing set, unknown
// total with an accepted pack).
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
		{"accepted range0 whole pack", mk(10,
			Candidate{Status: CandidateAccepted},
			Candidate{Status: CandidatePending, EpisodeFrom: 1, EpisodeTo: 10}),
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

// 2026-12-17 audit: hot 已在库/已订阅 must match media_type+tmdb_id
// (movie/tv TMDB id spaces overlap).
func TestHotMarkMediaTypeTmdb(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	if _, err := f.engine.pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS items (
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  library_id BIGINT NOT NULL DEFAULT 0,
  type TEXT NOT NULL DEFAULT '', tmdb_id BIGINT NOT NULL DEFAULT 0,
  missing_rounds INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	// Movie 777 in library, TV 777 subscribed: neither may flag
	// the other media type.
	var libID int64
	if err := f.engine.pool.QueryRow(ctx,
		`INSERT INTO libraries(name) VALUES('电影') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.pool.Exec(ctx,
		`INSERT INTO items(library_id,type,tmdb_id) VALUES($1,'movie',777)`, libID); err != nil {
		t.Fatal(err)
	}
	f.mustCreate(t, Subscription{Title: "剧777", TmdbID: 777,
		MediaType: MediaTV, Season: 1, TotalEpisodes: 10})
	items := []HotItem{
		{TmdbID: 777, MediaType: MediaMovie},
		{TmdbID: 777, MediaType: MediaTV},
	}
	f.engine.markHotItems(ctx, items, []int64{777})
	if !items[0].InLibrary || items[0].Subscribed {
		t.Fatalf("movie flags = %+v, want in-library only", items[0])
	}
	if items[1].InLibrary || !items[1].Subscribed {
		t.Fatalf("tv flags = %+v, want subscribed only", items[1])
	}
}
