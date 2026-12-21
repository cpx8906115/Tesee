package mediaserver_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// Versions with tmdb=0 must not match generic episode names
// across series; NextEpisode must not leak paths.
func TestVersionsTmdbZeroNoCrossSeries(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	libID := f.series.LibraryID
	rootID := f.series.RootID
	mk := func(parent, series int64, typ, name string, season, ep int, path string) int64 {
		return insertMergeItem(t, f, libID, rootID, parent, series, typ, name, 0, season, ep, path, 10)
	}
	sA := mk(0, 0, "series", "剧A", 0, 0, "/seed/a")
	sB := mk(0, 0, "series", "剧B", 0, 0, "/seed/b")
	seasonA := mk(sA, sA, "season", "第 1 季", 1, 0, "/seed/a/S1")
	seasonB := mk(sB, sB, "season", "第 1 季", 1, 0, "/seed/b/S1")
	epA1 := mk(seasonA, sA, "episode", "S01E01", 1, 1, "/seed/a/S01E01.mkv")
	epA2 := mk(seasonA, sA, "episode", "S01E02", 1, 2, "/seed/a/S01E02.mkv")
	_ = mk(seasonB, sB, "episode", "S01E01", 1, 1, "/seed/b/S01E01.mkv")
	// Give epA2 a source_path that must not leak via Next.
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET source_path='/CloudNAS/115open/secret/S01E02.mkv' WHERE id=$1`, epA2); err != nil {
		t.Fatal(err)
	}
	it, err := f.svc.GetItem(ctx, epA1, 0)
	if err != nil {
		t.Fatal(err)
	}
	vs, err := f.svc.Versions(ctx, it)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if strings.Contains(v.Path, "/seed/b") {
			t.Fatalf("cross-series version leaked: %+v", vs)
		}
		if v.SourcePath != "" {
			t.Fatalf("version source_path leaked: %+v", v)
		}
	}
	next, err := f.svc.NextEpisode(ctx, it)
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != epA2 || next.SourcePath != "" || strings.Contains(next.Path, "/seed/") {
		t.Fatalf("next = %+v, want epA2 slimmed", next)
	}
}

// Mixed Movie,BoxSet paging + Ids paging/order.
func TestEmbyMixedBoxSetAndIdsPaging(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var collID int64
	if err := f.store.Pool().QueryRow(ctx,
		`INSERT INTO collections(name,source) VALUES('合集甲','manual') RETURNING id`).Scan(&collID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO collection_items(collection_id,item_id,sort) VALUES($1,$2,0)`,
		collID, f.movie.ID); err != nil {
		t.Fatal(err)
	}
	// Limit=1 pages: no page exceeds limit, no repeats.
	seen := map[string]bool{}
	total := -1
	for start := 0; start < 10; start++ {
		page := getPage(t, f, fmt.Sprintf(
			"/Users/%d/Items?IncludeItemTypes=Movie,BoxSet&Limit=1&StartIndex=%d", f.userID, start))
		if total < 0 {
			total = page.TotalRecordCount
		}
		if len(page.Items) > 1 {
			t.Fatalf("page start=%d len=%d exceeds Limit", start, len(page.Items))
		}
		if len(page.Items) == 0 {
			break
		}
		if seen[page.Items[0].Id] {
			t.Fatalf("duplicate across pages: %s", page.Items[0].Id)
		}
		seen[page.Items[0].Id] = true
	}
	if len(seen) != total {
		t.Fatalf("paged %d distinct, total %d", len(seen), total)
	}
	// Ids: request order + Limit/StartIndex.
	ids := fmt.Sprintf("%d,%d", f.ep1.ID, f.movie.ID)
	page := getPage(t, f, fmt.Sprintf("/Users/%d/Items?Ids=%s&Limit=1&StartIndex=1", f.userID, ids))
	if page.TotalRecordCount != 2 || len(page.Items) != 1 ||
		page.Items[0].Id != fmt.Sprint(f.movie.ID) || page.StartIndex != 1 {
		t.Fatalf("ids page = %+v", page)
	}
}

// Search IDs full set (dedupe basis) + missing parent with live
// child resets instead of deadlocking hidden.
func TestSearchIDsAndMissingParentReset(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	ids, err := f.svc.TopLevelSearchIDs(ctx, "金关", f.userID)
	if err != nil || len(ids) != 1 || ids[0] != f.series.ID {
		t.Fatalf("search ids=%v err=%v", ids, err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=2 WHERE id=$1`, f.series.ID); err != nil {
		t.Fatal(err)
	}
	// Scan the TV library: applyMissing must reset the parent.
	var tvLib int64
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT library_id FROM items WHERE id=$1`, f.series.ID).Scan(&tvLib); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ScanLibrary(ctx, tvLib, mediaserver.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	var rounds int
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT missing_rounds FROM items WHERE id=$1`, f.series.ID).Scan(&rounds); err != nil {
		t.Fatal(err)
	}
	if rounds != 0 {
		t.Fatalf("series missing_rounds=%d, want reset 0", rounds)
	}
}
