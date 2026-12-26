package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// BoxSet shelf collapse regressions (2026-12-26 《天使在美国》
// 上下部没合并）: marked two-part sets fold into one card on
// shelf/search/Latest with merged count+paging, the detail
// route opens the card, members stay reachable, unmarked
// collections are unchanged, and CollapseBoxSetItems=true
// folds every collection.

type collapseSeed struct {
	collID      int64 // marked 天使在美国
	part1       int64
	part2       int64
	plainCollID int64 // unmarked two-part set
	plain1      int64
	plain2      int64
}

func seedCollapse(t *testing.T, f *fixture) collapseSeed {
	t.Helper()
	ctx := context.Background()
	pool := f.store.Pool()
	mk := func(name string, tmdb int64) int64 {
		return insertMergeItem(t, f, f.libID, f.movie.RootID, 0, 0,
			"movie", name, tmdb, 0, 0, "/seed/"+name+".mkv", 100)
	}
	var s collapseSeed
	s.part1 = mk("天使在美国第一部：千禧年降临", 444459)
	s.part2 = mk("天使在美国第二部：重建", 444460)
	s.plain1 = mk("饥饿游戏3：嘲笑鸟（上）", 131631)
	s.plain2 = mk("饥饿游戏3：嘲笑鸟（下）", 131634)
	if err := pool.QueryRow(ctx, `
INSERT INTO collections(name, source, tmdb_collection_id, collapse_shelf, display_name)
VALUES('National Theatre Live: Angels In America Collection','tmdb',1485296,TRUE,'天使在美国')
RETURNING id`).Scan(&s.collID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
INSERT INTO collections(name, source, tmdb_collection_id)
VALUES('饥饿游戏（系列）','tmdb',131635) RETURNING id`).Scan(&s.plainCollID); err != nil {
		t.Fatal(err)
	}
	for coll, parts := range map[int64][]int64{
		s.collID: {s.part1, s.part2}, s.plainCollID: {s.plain1, s.plain2},
	} {
		for i, id := range parts {
			if _, err := pool.Exec(ctx, `
INSERT INTO collection_items(collection_id,item_id,sort) VALUES($1,$2,$3)`,
				coll, id, i); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func shelfIDs(items []map[string]any) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, fmt.Sprint(it["Id"]))
	}
	return out
}

func TestBoxSetShelfCollapse(t *testing.T) {
	f := newFixture(t)
	s := seedCollapse(t, f)
	collView := fmt.Sprintf("collection-%d", s.collID)
	plainView := fmt.Sprintf("collection-%d", s.plainCollID)
	lib := fmt.Sprintf("/Users/%d/Items?ParentId=lib-%d&IncludeItemTypes=Movie",
		f.userID, f.libID)

	// Shelf: one BoxSet card for the marked set, parts gone,
	// unmarked parts still individual cards.
	items := auditItems(t, f, lib+"&Limit=100")
	ids := shelfIDs(items)
	joined := strings.Join(ids, ",")
	if !strings.Contains(joined, collView) ||
		strings.Contains(joined, fmt.Sprint(s.part1)) ||
		strings.Contains(joined, fmt.Sprint(s.part2)) {
		t.Fatalf("shelf ids = %v, want %s without parts", ids, collView)
	}
	if !strings.Contains(joined, fmt.Sprint(s.plain1)) ||
		!strings.Contains(joined, fmt.Sprint(s.plain2)) ||
		strings.Contains(joined, plainView) {
		t.Fatalf("unmarked set changed on shelf: %v", ids)
	}
	for _, it := range items {
		if it["Id"] == collView {
			if it["Type"] != "BoxSet" || it["Name"] != "天使在美国" ||
				it["ChildCount"] != float64(2) || it["IsFolder"] != true {
				t.Fatalf("boxset card = %v", it)
			}
		}
	}

	// Paging the merged sequence: Limit=1 pages cover the
	// total exactly once, box set included.
	seen := map[string]bool{}
	total := -1
	for start := 0; start < 50; start++ {
		dto := auditDTO(t, f, fmt.Sprintf("%s&Limit=1&StartIndex=%d", lib, start))
		if total < 0 {
			total = int(dto["TotalRecordCount"].(float64))
		}
		page := auditItems(t, f, fmt.Sprintf("%s&Limit=1&StartIndex=%d", lib, start))
		if len(page) == 0 {
			break
		}
		if len(page) != 1 {
			t.Fatalf("page start=%d len=%d exceeds Limit", start, len(page))
		}
		id := fmt.Sprint(page[0]["Id"])
		if seen[id] {
			t.Fatalf("duplicate across pages: %s", id)
		}
		seen[id] = true
	}
	if len(seen) != total || !seen[collView] {
		t.Fatalf("paged %d distinct total %d, boxset seen=%v",
			len(seen), total, seen[collView])
	}

	// Chinese search hits the set by display name, by part
	// title, and by the English TMDB collection name.
	for _, term := range []string{"天使在美国", "千禧年降临", "Angels In America"} {
		got := auditItems(t, f, fmt.Sprintf(
			"/Users/%d/Items?Recursive=true&IncludeItemTypes=Movie&SearchTerm=%s",
			f.userID, url.QueryEscape(term)))
		if len(got) != 1 || got[0]["Id"] != collView || got[0]["Name"] != "天使在美国" {
			t.Fatalf("search %q = %v, want one 天使在美国 boxset", term, got)
		}
	}
	// BoxSet-only search matches member names too.
	got := auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?IncludeItemTypes=BoxSet&SearchTerm=%s",
		f.userID, url.QueryEscape("天使在美国")))
	if len(got) != 1 || got[0]["Id"] != collView {
		t.Fatalf("boxset search = %v", got)
	}
	// Search hints: one BoxSet hint, no part hints.
	hints := auditDTO(t, f, "/Search/Hints?SearchTerm="+url.QueryEscape("天使在美国"))
	rawHints, _ := hints["SearchHints"].([]any)
	if len(rawHints) != 1 {
		t.Fatalf("hints = %v, want one boxset hint", hints)
	}
	hint := rawHints[0].(map[string]any)
	if hint["Type"] != "BoxSet" || hint["Id"] != collView || hint["Name"] != "天使在美国" {
		t.Fatalf("hint = %v", hint)
	}

	// Detail route opens the card; members list both parts.
	detail := auditDTO(t, f, fmt.Sprintf("/Users/%d/Items/%s", f.userID, collView))
	if detail["Type"] != "BoxSet" || detail["Name"] != "天使在美国" ||
		detail["ChildCount"] != float64(2) {
		t.Fatalf("boxset detail = %v", detail)
	}
	members := auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?ParentId=%s", f.userID, collView))
	if len(members) != 2 ||
		members[0]["Id"] != fmt.Sprint(s.part1) ||
		members[1]["Id"] != fmt.Sprint(s.part2) {
		t.Fatalf("boxset members = %v, want both parts in order", members)
	}

	// Latest folds too.
	code, body, _ := f.get(t, fmt.Sprintf(
		"/Users/%d/Items/Latest?ParentId=lib-%d&IncludeItemTypes=Movie&Limit=50",
		f.userID, f.libID))
	if code != 200 {
		t.Fatalf("latest = %d %s", code, body)
	}
	var latest []map[string]any
	if err := json.Unmarshal(body, &latest); err != nil {
		t.Fatal(err)
	}
	latestIDs := strings.Join(shelfIDs(latest), ",")
	if !strings.Contains(latestIDs, collView) ||
		strings.Contains(latestIDs, fmt.Sprint(s.part1)) ||
		strings.Contains(latestIDs, fmt.Sprint(s.part2)) {
		t.Fatalf("latest ids = %v", latestIDs)
	}

	// CollapseBoxSetItems=true folds the unmarked set as well;
	// without it the unmarked parts stay (asserted above).
	got = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?Recursive=true&IncludeItemTypes=Movie&CollapseBoxSetItems=true&SearchTerm=%s",
		f.userID, url.QueryEscape("嘲笑鸟")))
	if len(got) != 1 || got[0]["Id"] != plainView || got[0]["Type"] != "BoxSet" {
		t.Fatalf("CollapseBoxSetItems=true search = %v, want one plain boxset", got)
	}
	got = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?Recursive=true&IncludeItemTypes=Movie&SearchTerm=%s",
		f.userID, url.QueryEscape("嘲笑鸟")))
	if len(got) != 2 {
		t.Fatalf("unmarked search without collapse param = %v, want 2 parts", got)
	}

	// Mixed Movie,BoxSet: every set lists, marked parts stay
	// folded, unmarked parts still list beside their set.
	got = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?ParentId=lib-%d&IncludeItemTypes=Movie,BoxSet&Limit=100",
		f.userID, f.libID))
	mixed := strings.Join(shelfIDs(got), ",")
	for _, want := range []string{collView, plainView,
		fmt.Sprint(s.plain1), fmt.Sprint(s.plain2)} {
		if !strings.Contains(mixed, want) {
			t.Fatalf("mixed ids = %v, missing %s", mixed, want)
		}
	}
	if strings.Contains(mixed, fmt.Sprint(s.part1)) {
		t.Fatalf("mixed ids = %v, marked part leaked", mixed)
	}

	// 8320口径 via ListItems directly: pseudo card + merged
	// total + cursor paging without repeats.
	ctx := context.Background()
	zero := int64(0)
	filter := mediaserver.ItemFilter{
		LibraryID: f.libID, ParentID: &zero,
		Types: []string{mediaserver.ItemMovie},
		Sort:  "added_desc", Limit: 2, UserID: f.userID,
		ExcludeBoxSetMembers: mediaserver.CollapseMarked,
		InjectBoxSets:        mediaserver.CollapseMarked,
	}
	seenIDs := map[int64]bool{}
	mergedTotal := -1
	for page := 0; page < 10; page++ {
		items, total, err := f.svc.ListItems(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		if mergedTotal < 0 {
			mergedTotal = total
		} else if total != mergedTotal {
			t.Fatalf("cursor page total drifted %d -> %d", mergedTotal, total)
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			if seenIDs[it.ID] {
				t.Fatalf("cursor paging repeated id %d", it.ID)
			}
			seenIDs[it.ID] = true
			if it.Type == mediaserver.ItemBoxSet &&
				(it.CollectionID != s.collID || it.Name != "天使在美国" ||
					it.ChildCount != 2 || it.PosterURL == "") {
				t.Fatalf("pseudo card = %+v", it)
			}
		}
		filter.Cursor = mediaserver.CursorFor(filter.Sort, &items[len(items)-1])
		if len(seenIDs) >= mergedTotal {
			break
		}
	}
	if len(seenIDs) != mergedTotal || !seenIDs[-s.collID] ||
		seenIDs[s.part1] || seenIDs[s.part2] {
		t.Fatalf("cursor merged = %v total %d", seenIDs, mergedTotal)
	}

	// QuickSearch: collapsed on the watch surface, parts on
	// the management surface.
	hits, err := f.svc.QuickSearch(ctx, "天使在美国", 8, true)
	if err != nil || len(hits) != 1 || hits[0].Type != mediaserver.ItemBoxSet ||
		hits[0].Name != "天使在美国" {
		t.Fatalf("quick collapsed = %+v err=%v", hits, err)
	}
	hits, err = f.svc.QuickSearch(ctx, "天使在美国", 8, false)
	if err != nil || len(hits) != 2 {
		t.Fatalf("quick unfolded = %+v err=%v, want 2 parts", hits, err)
	}

	// A set down to one live part shows that part again.
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=1 WHERE id=$1`, s.part2); err != nil {
		t.Fatal(err)
	}
	got = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?Recursive=true&IncludeItemTypes=Movie&SearchTerm=%s",
		f.userID, url.QueryEscape("天使在美国")))
	if len(got) != 1 || got[0]["Id"] != fmt.Sprint(s.part1) {
		t.Fatalf("single-part set = %v, want part1 movie card", got)
	}
}

// syncTMDBCollections must not rewrite collapse_shelf /
// display_name, and a newly created known two-part set starts
// folded with its Chinese display name.
func TestCollapseSyncPreservesMarks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.Pool()
	s := seedCollapse(t, f)
	// Parts carry the TMDB collection grouping the sync reads.
	if _, err := pool.Exec(ctx, `
UPDATE items SET tmdb_collection_id=1485296,
  tmdb_collection_name='National Theatre Live: Angels In America Collection',
  tmdb_collection_checked_at=now()
WHERE id IN ($1,$2)`, s.part1, s.part2); err != nil {
		t.Fatal(err)
	}
	// 赤壁 parts with grouping but no collection row yet.
	chi1 := insertMergeItem(t, f, f.libID, f.movie.RootID, 0, 0,
		"movie", "赤壁（上）", 12289, 0, 0, "/seed/赤壁上.mkv", 100)
	chi2 := insertMergeItem(t, f, f.libID, f.movie.RootID, 0, 0,
		"movie", "赤壁（下）", 15384, 0, 0, "/seed/赤壁下.mkv", 100)
	if _, err := pool.Exec(ctx, `
UPDATE items SET tmdb_collection_id=96677,
  tmdb_collection_name='赤壁（系列）', tmdb_collection_checked_at=now()
WHERE id IN ($1,$2)`, chi1, chi2); err != nil {
		t.Fatal(err)
	}
	// Every other movie is already collection-checked so the
	// run takes the full-reconcile path (an incremental batch
	// would only sync its own dirty groups).
	if _, err := pool.Exec(ctx, `
UPDATE items SET tmdb_collection_id=131635,
  tmdb_collection_name='饥饿游戏（系列）', tmdb_collection_checked_at=now()
WHERE id IN ($1,$2)`, s.plain1, s.plain2); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
UPDATE items SET tmdb_collection_checked_at=now()
WHERE type='movie' AND tmdb_collection_checked_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AutoGenerateCollections(ctx, 200); err != nil {
		t.Fatal(err)
	}
	var collapse bool
	var display string
	if err := pool.QueryRow(ctx, `
SELECT collapse_shelf, display_name FROM collections WHERE id=$1`,
		s.collID).Scan(&collapse, &display); err != nil {
		t.Fatal(err)
	}
	if !collapse || display != "天使在美国" {
		t.Fatalf("sync rewrote marks: collapse=%v display=%q", collapse, display)
	}
	if err := pool.QueryRow(ctx, `
SELECT collapse_shelf, display_name FROM collections
WHERE tmdb_collection_id=96677`).Scan(&collapse, &display); err != nil {
		t.Fatal(err)
	}
	if !collapse || display != "赤壁" {
		t.Fatalf("new known set marks: collapse=%v display=%q, want true/赤壁",
			collapse, display)
	}
}
