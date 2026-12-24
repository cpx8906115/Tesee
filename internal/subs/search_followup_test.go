package subs

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// 2026-12-23 search-card follow-up: empty query never reaches
// TMDB, hits carry in-library/subscribed state, a picked season
// is honoured, and a deduped create backfills a season total
// learned later (total=0 rows judged missing as nil forever).
func TestSearchStateSeasonAndTotalBackfill(t *testing.T) {
	ctx := context.Background()
	searched := 0
	f := newFixture(t, Options{
		Searcher: SearcherFunc(func(_ context.Context, q, mt string) ([]TMDBResult, error) {
			searched++
			return []TMDBResult{
				{ID: 777, Title: "剧777", Year: 2024, MediaType: MediaTV, Season: 1},
				{ID: 777, Title: "影777", Year: 2024, MediaType: MediaMovie},
				{ID: 888, Title: "新剧", Year: 2025, MediaType: MediaTV, Season: 1},
			}, nil
		}),
	})
	if _, err := f.engine.SearchTMDB(ctx, "  ", MediaTV); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty query err=%v, want ErrInvalid", err)
	}
	if searched != 0 {
		t.Fatalf("empty query reached searcher %d times", searched)
	}
	var libID int64
	if err := f.engine.pool.QueryRow(ctx,
		`INSERT INTO libraries(name) VALUES('剧集') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.pool.Exec(ctx, `
INSERT INTO items(library_id,type,name,tmdb_id) VALUES($1,'series','剧777',777)`,
		libID); err != nil {
		t.Fatal(err)
	}
	// Existing S1 row with unknown total (the old search shape).
	s1 := f.mustCreate(t, Subscription{Title: "剧777", TmdbID: 777,
		MediaType: MediaTV, Season: 1})
	if s1.TotalEpisodes != 0 {
		t.Fatalf("precondition total=%d, want 0", s1.TotalEpisodes)
	}
	hits, err := f.engine.SearchTMDB(ctx, "777", "")
	if err != nil || len(hits) != 3 {
		t.Fatalf("hits=%+v err=%v", hits, err)
	}
	tv, mv, fresh := hits[0], hits[1], hits[2]
	if !tv.InLibrary || !tv.Subscribed ||
		len(tv.SubscribedSeasons) != 1 || tv.SubscribedSeasons[0] != 1 {
		t.Fatalf("tv hit state=%+v, want in_library + subscribed S1", tv)
	}
	// Same TMDB id, movie side: neither flag may cross over.
	if mv.InLibrary || mv.Subscribed {
		t.Fatalf("movie hit state=%+v, want clean", mv)
	}
	if fresh.InLibrary || fresh.Subscribed {
		t.Fatalf("fresh hit state=%+v, want clean", fresh)
	}
	// Picking S2 creates S2 (not another S1), range honoured.
	s2, err := f.engine.CreateFromTMDB(ctx, TMDBResult{
		ID: 777, Title: "剧777", Year: 2024, MediaType: MediaTV,
		Season: 2, TotalEpisodes: 10, EpisodeFrom: 3, EpisodeTo: 8})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Season != 2 || s2.TotalEpisodes != 10 ||
		s2.EpisodeFrom != 3 || s2.EpisodeTo != 8 {
		t.Fatalf("s2=%+v", s2)
	}
	// Re-creating S1 with a learned total backfills the old row
	// instead of leaving total=0 (missing=nil forever).
	again, err := f.engine.CreateFromTMDB(ctx, TMDBResult{
		ID: 777, Title: "剧777", Year: 2024, MediaType: MediaTV,
		Season: 1, TotalEpisodes: 12})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != s1.ID || again.TotalEpisodes != 12 {
		t.Fatalf("backfill=%+v, want same row total 12", again)
	}
	if missing := MissingEpisodes(again, []int{1, 2, 3}); len(missing) != 9 {
		t.Fatalf("missing=%v, want 9 episodes judged", missing)
	}
	// Season status rides along so the card can offer 恢复 for
	// paused/done instead of blocking the season outright.
	if tv.SubscribedSeasonStatus[1] != StatusFollowing {
		t.Fatalf("season status=%v, want S1 following", tv.SubscribedSeasonStatus)
	}
	if _, err := f.engine.SetStatus(ctx, s1.ID, StatusDone); err != nil {
		t.Fatal(err)
	}
	hits, err = f.engine.SearchTMDB(ctx, "777", "")
	if err != nil || hits[0].SubscribedSeasonStatus[1] != StatusDone {
		t.Fatalf("done season status=%+v err=%v", hits, err)
	}
	// Re-subscribing the done season reactivates the same row.
	revived, err := f.engine.CreateFromTMDB(ctx, TMDBResult{
		ID: 777, Title: "剧777", Year: 2024, MediaType: MediaTV, Season: 1})
	if err != nil || revived.ID != s1.ID || revived.Status != StatusFollowing {
		t.Fatalf("revived=%+v err=%v", revived, err)
	}
	// Negative season is refused in Chinese, not defaulted to S1.
	if _, err := f.engine.CreateFromTMDB(ctx, TMDBResult{
		ID: 888, Title: "新剧", MediaType: MediaTV, Season: -1}); err == nil ||
		!strings.Contains(err.Error(), "季号不对") {
		t.Fatalf("negative season err=%v", err)
	}
}
