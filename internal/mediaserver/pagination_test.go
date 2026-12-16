package mediaserver

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

// TestBuildListQueriesDeferredJoin pins the pagination structure:
// LIMIT/OFFSET apply to a narrow id-only inner query, the wide
// columns/subqueries/joins run only for the returned page, every
// sort ends in the unique i.id tiebreaker, and the season filter
// is in SQL. No database needed.
func TestBuildListQueriesDeferredJoin(t *testing.T) {
	zero := int64(0)
	countSQL, pageSQL, _, args, err := buildListQueries(ItemFilter{
		LibraryID: 3, ParentID: &zero, SeasonNo: 2, SeasonSet: true,
		Types: []string{"episode"}, Sort: "year_desc",
		Limit: 60, Offset: 12000, UserID: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Merge-presentation dedupe predicates carry JOINs inside
	// EXISTS subqueries; the count itself must not join
	// play_states/series-name at the top level.
	if !strings.Contains(countSQL, "SELECT COUNT(*) FROM items i WHERE") ||
		strings.Contains(countSQL, "LEFT JOIN") {
		t.Errorf("count query should not top-level join: %s", countSQL)
	}
	inner := pageSQL[strings.Index(pageSQL, "(SELECT i.id"):]
	if !strings.HasPrefix(inner, "(SELECT i.id FROM items i WHERE") {
		t.Errorf("inner page query must select ids only: %s", pageSQL)
	}
	if strings.Count(pageSQL, "LIMIT $") != 1 || strings.Count(pageSQL, "OFFSET") != 1 {
		t.Errorf("LIMIT/OFFSET must appear once (inner only): %s", pageSQL)
	}
	// Wide-column subqueries sit in the outer select list, i.e.
	// before the inner query textually but evaluated per page row
	// after the join; the inner query must not carry them.
	if strings.Contains(inner, "i.overview") {
		t.Errorf("inner query carries wide columns: %s", inner)
	}
	if !strings.Contains(pageSQL, "i.season_no=$") {
		t.Errorf("season filter missing from SQL: %s", pageSQL)
	}
	if got := args[len(args)-2:]; got[0] != 60 || got[1] != 12000 {
		t.Errorf("trailing args = %v, want [60 12000]", got)
	}
	for _, sort := range []string{"", "added_desc", "added_asc", "name",
		"year_desc", "rating_desc", "played_desc", "episode"} {
		_, q, _, _, _ := buildListQueries(ItemFilter{Sort: sort, Limit: 10})
		if !strings.Contains(q, "i.id ASC") && !strings.Contains(q, "i.id DESC") {
			t.Errorf("sort %q lacks id tiebreaker: %s", sort, q)
		}
	}
	// played_desc is the only sort whose inner query joins
	// play_states (its order key lives there).
	_, playedQ, _, _, _ := buildListQueries(ItemFilter{Sort: "played_desc", Limit: 10})
	if !strings.Contains(playedQ, "FROM items i LEFT JOIN play_states ps") {
		t.Errorf("played_desc inner query must join play_states: %s", playedQ)
	}
	_, addedQ, _, _, _ := buildListQueries(ItemFilter{Sort: "added_desc", Limit: 10})
	if strings.Contains(addedQ, "FROM items i LEFT JOIN") {
		t.Errorf("added_desc inner query must page over items alone: %s", addedQ)
	}
}

// seedItems inserts n top-level movies with identical year/rating
// (worst case for tie handling) and staggered added_at.
func seedItems(t testing.TB, svc *Service, libID int64, n int) {
	t.Helper()
	_, err := svc.pool.Exec(context.Background(), `
INSERT INTO items(library_id,type,name,sort_name,year,community_rating,path,added_at)
SELECT $1,'movie','片'||g,'片'||g,2020,8.0,'/seed/'||g,
       now() - (g || ' seconds')::interval
FROM generate_series(1,$2) g`, libID, n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.pool.Exec(context.Background(), `ANALYZE items`); err != nil {
		t.Fatal(err)
	}
}

func newListService(t testing.TB) (*Service, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	lib, err := svc.CreateLibrary(ctx, "电影", LibraryMovies)
	if err != nil {
		t.Fatal(err)
	}
	return svc, lib.ID
}

// TestListItemsDeepPagination: pages over tied sort keys neither
// repeat nor skip rows, deep OFFSET returns the right slice with
// the full total, and the season filter pages in SQL.
func TestListItemsDeepPagination(t *testing.T) {
	ctx := context.Background()
	svc, libID := newListService(t)
	const n = 3000
	seedItems(t, svc, libID, n)
	zero := int64(0)

	for _, sort := range []string{"added_desc", "year_desc", "rating_desc", "name"} {
		seen := map[int64]bool{}
		for offset := 0; offset < n; offset += 250 {
			items, total, err := svc.ListItems(ctx, ItemFilter{
				LibraryID: libID, ParentID: &zero, Sort: sort,
				Limit: 250, Offset: offset,
			})
			if err != nil {
				t.Fatalf("%s offset %d: %v", sort, offset, err)
			}
			if total != n {
				t.Fatalf("%s total = %d, want %d", sort, total, n)
			}
			for _, it := range items {
				if seen[it.ID] {
					t.Fatalf("%s: id %d repeated across pages", sort, it.ID)
				}
				seen[it.ID] = true
			}
		}
		if len(seen) != n {
			t.Fatalf("%s: paged %d distinct ids, want %d", sort, len(seen), n)
		}
	}

	// Deep page beyond the end: empty page, true total.
	items, total, err := svc.ListItems(ctx, ItemFilter{
		LibraryID: libID, ParentID: &zero, Sort: "added_desc",
		Limit: 60, Offset: n + 5000,
	})
	if err != nil || len(items) != 0 || total != n {
		t.Fatalf("beyond-end page: items=%d total=%d err=%v", len(items), total, err)
	}

	// Season filter: 30 episodes across 2 seasons under one series.
	var seriesID int64
	if err := svc.pool.QueryRow(ctx, `
INSERT INTO items(library_id,type,name,path) VALUES($1,'series','剧','/seed/series')
RETURNING id`, libID).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.pool.Exec(ctx, `
INSERT INTO items(library_id,parent_id,series_id,type,name,season_no,episode_no,path)
SELECT $1,$2,$2,'episode','E'||g, CASE WHEN g<=10 THEN 1 ELSE 2 END,
       CASE WHEN g<=10 THEN g ELSE g-10 END, '/seed/ep'||g
FROM generate_series(1,30) g`, libID, seriesID); err != nil {
		t.Fatal(err)
	}
	items, total, err = svc.ListItems(ctx, ItemFilter{
		SeriesID: seriesID, SeasonNo: 2, SeasonSet: true, Types: []string{ItemEpisode},
		Sort: "episode", Limit: 5, Offset: 15,
	})
	if err != nil || total != 20 || len(items) != 5 {
		t.Fatalf("season page: items=%d total=%d err=%v", len(items), total, err)
	}
	for _, it := range items {
		if it.SeasonNo != 2 {
			t.Fatalf("season filter leaked season %d", it.SeasonNo)
		}
	}
	if items[0].EpisodeNo != 16 {
		t.Fatalf("season page starts at episode %d, want 16", items[0].EpisodeNo)
	}

	// EXPLAIN the deep-page query for the record (plan shape is
	// planner/version dependent, so log rather than assert; the
	// structural guarantee is pinned by the builder test above).
	_, pageSQL, _, args, _ := buildListQueries(ItemFilter{
		LibraryID: libID, ParentID: &zero, Sort: "added_desc",
		Limit: 60, Offset: 2400,
	})
	rows, err := svc.pool.Query(ctx, "EXPLAIN "+pageSQL, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err == nil {
			plan = append(plan, line)
		}
	}
	t.Logf("deep page EXPLAIN:\n%s", strings.Join(plan, "\n"))
}

// BenchmarkListItemsDeepPage measures a deep OFFSET page (the
// poster wall scrolled far / Emby StartIndex large) over 12k
// top-level items. Run: go test ./internal/mediaserver/ -bench
// ListItemsDeepPage -run XXX (needs TESEA_TEST_DATABASE_URL; use
// scripts/test-pg.sh with -bench, or set the DSN manually).
func BenchmarkListItemsDeepPage(b *testing.B) {
	svc, libID := newListService(b)
	seedItems(b, svc, libID, 12000)
	zero := int64(0)
	ctx := context.Background()
	f := ItemFilter{LibraryID: libID, ParentID: &zero,
		Sort: "added_desc", Limit: 60, Offset: 9000}
	if items, total, err := svc.ListItems(ctx, f); err != nil ||
		len(items) != 60 || total != 12000 {
		b.Fatalf("warmup: items=%d total=%d err=%v", len(items), total, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items, _, err := svc.ListItems(ctx, f)
		if err != nil || len(items) != 60 {
			b.Fatalf("items=%d err=%v", len(items), err)
		}
	}
	b.ReportMetric(9000, "offset")
}

// TestListItemsKeysetCursor: cursor paging over tied sort keys
// neither repeats nor skips, matches OFFSET order exactly,
// reports the full total, and rejects malformed/mismatched
// cursors instead of silently restarting.
func TestListItemsKeysetCursor(t *testing.T) {
	ctx := context.Background()
	svc, libID := newListService(t)
	const n = 1200
	seedItems(t, svc, libID, n)
	zero := int64(0)
	for _, sort := range []string{"added_desc", "added_asc", "name", "year_desc", "rating_desc", "played_desc"} {
		seen := map[int64]bool{}
		cursor := ""
		var order []int64
		for page := 0; ; page++ {
			items, total, err := svc.ListItems(ctx, ItemFilter{
				LibraryID: libID, ParentID: &zero, Sort: sort,
				Limit: 250, Cursor: cursor,
			})
			if err != nil {
				t.Fatalf("%s page %d: %v", sort, page, err)
			}
			if total != n {
				t.Fatalf("%s total = %d, want %d", sort, total, n)
			}
			for _, it := range items {
				if seen[it.ID] {
					t.Fatalf("%s: id %d repeated", sort, it.ID)
				}
				seen[it.ID] = true
				order = append(order, it.ID)
			}
			if len(items) < 250 {
				break
			}
			cursor = CursorFor(sort, &items[len(items)-1])
		}
		if len(seen) != n {
			t.Fatalf("%s: cursor paged %d, want %d", sort, len(seen), n)
		}
		// Same order as one big OFFSET page.
		all, _, err := svc.ListItems(ctx, ItemFilter{
			LibraryID: libID, ParentID: &zero, Sort: sort, Limit: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		rest, _, err := svc.ListItems(ctx, ItemFilter{
			LibraryID: libID, ParentID: &zero, Sort: sort, Limit: 1000, Offset: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, rest...)
		if len(all) != n {
			t.Fatalf("%s offset all = %d", sort, len(all))
		}
		for i := range all {
			if all[i].ID != order[i] {
				t.Fatalf("%s order differs at %d: offset %d cursor %d", sort, i, all[i].ID, order[i])
			}
		}
	}
	if _, _, err := svc.ListItems(ctx, ItemFilter{
		LibraryID: libID, Sort: "added_desc", Limit: 10, Cursor: "not-a-cursor!!",
	}); err == nil {
		t.Fatal("malformed cursor must error")
	}
	items, _, err := svc.ListItems(ctx, ItemFilter{
		LibraryID: libID, ParentID: &zero, Sort: "name", Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	mismatch := CursorFor("name", &items[len(items)-1])
	if _, _, err := svc.ListItems(ctx, ItemFilter{
		LibraryID: libID, Sort: "added_desc", Limit: 10, Cursor: mismatch,
	}); err == nil {
		t.Fatal("sort-mismatched cursor must error")
	}
}
