package mediaserver_test

// Regression tests for the 2026-12-17 media audit fixes: orphan
// season (tmdb=0) duplicate cards, missing-item direct access,
// and invalid Emby query parameters.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// An orphan season row (parent = old pack-folder season row,
// tmdb_id=0) parenting episodes of a tmdb-less series must not
// duplicate the normal season card of the same number.
func TestOrphanSeasonTmdbZeroNoDuplicateCard(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	libID := f.series.LibraryID
	root, err := f.svc.AddRoot(ctx, libID, "/orphan-root")
	if err != nil {
		t.Fatal(err)
	}
	series := insertMergeItem(t, f, libID, root.ID, 0, 0, "series", "孤儿剧", 0, 0, 0, "/o/孤儿剧", 0)
	normal := insertMergeItem(t, f, libID, root.ID, series, series, "season", "第 1 季", 0, 1, 0, "/o/孤儿剧/S1", 0)
	insertMergeItem(t, f, libID, root.ID, normal, series, "episode", "孤儿剧 E1", 0, 1, 1, "/o/孤儿剧/S1E1.mkv", 100)
	// Pack-folder row (season type, tmdb=0) with the orphan season
	// nested under it, parenting E2 of the same series.
	pack := insertMergeItem(t, f, libID, root.ID, 0, 0, "season", "孤儿剧 S01 pack", 0, 1, 0, "/o/pack", 0)
	orphan := insertMergeItem(t, f, libID, root.ID, pack, pack, "season", "第 1 季", 0, 1, 0, "/o/pack/S1", 0)
	insertMergeItem(t, f, libID, root.ID, orphan, series, "episode", "孤儿剧 E2", 0, 1, 2, "/o/pack/S1E2.mkv", 100)

	page, body := getMergePage(t, f,
		fmt.Sprintf("/Shows/%d/Seasons?UserId=%d", series, f.userID))
	if len(page.Items) != 1 || page.TotalRecordCount != 1 {
		t.Fatalf("season cards=%d total=%d, want 1/1: %s",
			len(page.Items), page.TotalRecordCount, body)
	}
	if page.Items[0].Id != fmt.Sprint(normal) {
		t.Fatalf("presented season=%s, want normal %d (orphan %d suppressed)",
			page.Items[0].Id, normal, orphan)
	}
	// Recursive season listing also dedupes.
	items, total, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		UserID: f.userID, LibraryID: libID, Types: []string{mediaserver.ItemSeason},
		Sort: "episode", Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	s1 := 0
	for _, it := range items {
		if it.SeasonNo == 1 && (it.ID == normal || it.ID == orphan) {
			s1++
		}
	}
	if s1 != 1 {
		t.Fatalf("recursive S1 season rows=%d (total %d), want 1", s1, total)
	}
}

// Missing items are not directly reachable: GetItem, Ids batch,
// PlaybackInfo and stream all 404/filter them.
func TestMissingItemDirectAccessFiltered(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=1 WHERE id=$1`, f.movie.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GetItem(ctx, f.movie.ID, f.userID); err == nil {
		t.Fatal("GetItem returned missing item")
	}
	items, err := f.svc.GetItemsByIDs(ctx, []int64{f.movie.ID}, f.userID)
	if err != nil || len(items) != 0 {
		t.Fatalf("GetItemsByIDs missing: %v err=%v", items, err)
	}
	for _, path := range []string{
		fmt.Sprintf("/Items/%d", f.movie.ID),
		fmt.Sprintf("/Items/%d/PlaybackInfo", f.movie.ID),
		fmt.Sprintf("/Videos/%d/stream.mkv", f.movie.ID),
	} {
		code, body, _ := f.get(t, path)
		if code != 404 {
			t.Fatalf("GET %s = %d %s, want 404", path, code, body)
		}
	}
}

// Invalid ParentId / IncludeItemTypes / SeriesId / SeasonId
// return empty results, never the whole library; a SeasonId from
// another series leaks nothing.
func TestInvalidEmbyParamsEmpty(t *testing.T) {
	f := newFixture(t)
	empty := func(path string) {
		t.Helper()
		code, body, _ := f.get(t, path)
		if code != 200 {
			t.Fatalf("GET %s = %d %s", path, code, body)
		}
		var page struct {
			Items            []json.RawMessage
			TotalRecordCount int
		}
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatalf("GET %s decode: %v (%s)", path, err, body)
		}
		if len(page.Items) != 0 || page.TotalRecordCount != 0 {
			t.Fatalf("GET %s = %d items total %d, want empty: %s",
				path, len(page.Items), page.TotalRecordCount, body)
		}
	}
	empty("/Items?ParentId=abc")
	empty("/Items?ParentId=-5")
	empty("/Items?ParentId=lib-xyz")
	empty("/Items?IncludeItemTypes=Banana")
	empty("/Shows/NextUp?SeriesId=abc")
	empty(fmt.Sprintf("/Shows/%d/Episodes?SeasonId=abc", f.series.ID))
	empty(fmt.Sprintf("/Shows/%d/Episodes?Season=-1", f.series.ID))
	// SeasonId belonging to another series: empty.
	ctx := context.Background()
	libID := f.series.LibraryID
	root, err := f.svc.AddRoot(ctx, libID, "/other-root")
	if err != nil {
		t.Fatal(err)
	}
	other := insertMergeItem(t, f, libID, root.ID, 0, 0, "series", "别家剧", 0, 0, 0, "/x/别家剧", 0)
	otherSeason := insertMergeItem(t, f, libID, root.ID, other, other, "season", "第 1 季", 0, 1, 0, "/x/别家剧/S1", 0)
	insertMergeItem(t, f, libID, root.ID, otherSeason, other, "episode", "别家剧 E1", 0, 1, 1, "/x/别家剧/S1E1.mkv", 100)
	empty(fmt.Sprintf("/Shows/%d/Episodes?SeasonId=%d", f.series.ID, otherSeason))
}

// Progress validation: negative ticks / unknown events rejected,
// over-runtime clamps instead of corrupting resume state.
func TestUpdateProgressValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.UpdateProgress(ctx, f.userID, f.movie, -1, "progress", "test"); err == nil {
		t.Fatal("negative position accepted")
	}
	if err := f.svc.UpdateProgress(ctx, f.userID, f.movie, 100, "bogus", "test"); err == nil {
		t.Fatal("unknown event accepted")
	}
	it := *f.movie
	it.RuntimeTicks = 100000
	if err := f.svc.UpdateProgress(ctx, f.userID, &it, 999999999, "stop", "test"); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.GetItem(ctx, f.movie.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PositionTicks > it.RuntimeTicks {
		t.Fatalf("position %d exceeds runtime %d", got.PositionTicks, it.RuntimeTicks)
	}
}

// 2026-12-17 audit: terminal/start progress at position 0 (player
// fired before the resume seek landed) must not erase resume;
// the 90% played crossing still clears it.
func TestUpdateProgressZeroKeepsResume(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	it := *f.movie
	it.RuntimeTicks = 100000000 // 10s in ticks, arbitrary scale
	if err := f.svc.UpdateProgress(ctx, f.userID, &it, 50000000, "progress", "test"); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []string{"start", "pause", "stop"} {
		if err := f.svc.UpdateProgress(ctx, f.userID, &it, 0, ev, "test"); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.GetItem(ctx, f.movie.ID, f.userID)
		if err != nil {
			t.Fatal(err)
		}
		if got.PositionTicks != 50000000 {
			t.Fatalf("%s at 0 cleared resume: %d", ev, got.PositionTicks)
		}
	}
	// 90% crossing marks played and clears resume.
	if err := f.svc.UpdateProgress(ctx, f.userID, &it, 95000000, "stop", "test"); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.GetItem(ctx, f.movie.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Played || got.PositionTicks != 0 {
		t.Fatalf("played crossing: played=%v pos=%d", got.Played, got.PositionTicks)
	}
}
