package mediaserver

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// B组 2026-12-25 regression tests: Emby random sampling,
// one-pass facet aggregation + cache, library-cover cache.

func TestRandomSamplePctAndQueryShape(t *testing.T) {
	if got := randomSamplePct(0, 10); got != 100 {
		t.Fatalf("empty count pct = %v, want 100", got)
	}
	if got := randomSamplePct(100000, 0); got != 100 {
		t.Fatalf("zero want pct = %v, want 100", got)
	}
	if got := randomSamplePct(100000, 10); got != 0.3 {
		t.Fatalf("100k/10 pct = %v, want 0.3 (30x wanted)", got)
	}
	if got := randomSamplePct(100000000, 1); got != 0.05 {
		t.Fatalf("tiny pct clamp = %v, want 0.05", got)
	}
	if got := randomSamplePct(100, 50); got != 100 {
		t.Fatalf("large pct clamp = %v, want 100", got)
	}

	_, sampled, _, _, err := buildListQueries(ItemFilter{
		Sort: "random", Limit: 10, SamplePct: 0.3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sampled, "FROM items i TABLESAMPLE SYSTEM (0.3000) WHERE") {
		t.Fatalf("sampled random query missing TABLESAMPLE: %s", sampled)
	}
	for _, f := range []ItemFilter{
		{Sort: "random", Limit: 10},
		{Sort: "random", Limit: 10, SamplePct: 100},
		{Sort: "added_desc", Limit: 10, SamplePct: 0.3},
	} {
		_, q, _, _, err := buildListQueries(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(q, "TABLESAMPLE") {
			t.Fatalf("filter %+v must not sample: %s", f, q)
		}
	}
}

func TestFacetQueryOnePassCacheAndFallbacks(t *testing.T) {
	svc, libID := newListService(t)
	ctx := context.Background()
	// Three facet groups with distinct counts/extras.
	if _, err := svc.pool.Exec(ctx, `
INSERT INTO items(library_id,type,name,path,year,genres)
VALUES
($1,'movie','甲','/facet/a',2024,'["动作"]'::jsonb),
($1,'movie','乙','/facet/b',2024,'["动作"]'::jsonb),
($1,'movie','丙','/facet/c',2023,'["剧情"]'::jsonb),
($1,'movie','丁','/facet/d',2022,'["喜剧"]'::jsonb)`, libID); err != nil {
		t.Fatal(err)
	}
	grouped := `
SELECT g AS name, count(*) AS cnt, max(i.year) AS extra
FROM items i, jsonb_array_elements_text(i.genres) AS g
WHERE i.library_id=$1 AND i.missing_rounds=0
GROUP BY g`
	rows, total, err := svc.facetQuery(ctx, "test-facet", grouped,
		[]any{libID}, "cnt DESC, name ASC", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(rows) != 2 || rows[0].name != "动作" ||
		rows[0].cnt != 2 || rows[0].extra != 2024 {
		t.Fatalf("facet page = rows %+v total %d", rows, total)
	}

	// Cache proof: a new group inserted after the first call is
	// invisible to the same key inside the TTL, while a fresh key
	// sees it immediately.
	if _, err := svc.pool.Exec(ctx, `
INSERT INTO items(library_id,type,name,path,year,genres)
VALUES($1,'movie','戊','/facet/e',2025,'["科幻"]'::jsonb)`, libID); err != nil {
		t.Fatal(err)
	}
	rows, total, err = svc.facetQuery(ctx, "test-facet", grouped,
		[]any{libID}, "cnt DESC, name ASC", 2, 0)
	if err != nil || total != 3 || len(rows) != 2 {
		t.Fatalf("cached facet = rows %+v total %d err %v", rows, total, err)
	}
	rows, total, err = svc.facetQuery(ctx, "test-facet-fresh", grouped,
		[]any{libID}, "cnt DESC, name ASC", 10, 0)
	if err != nil || total != 4 || len(rows) != 4 {
		t.Fatalf("fresh facet = rows %+v total %d err %v", rows, total, err)
	}

	// Limit=0 and offset-past-end have no OVER() row to ride on;
	// both must still return the true total.
	rows, total, err = svc.facetQuery(ctx, "test-facet-limit0", grouped,
		[]any{libID}, "name ASC", 0, 0)
	if err != nil || total != 4 || len(rows) != 0 {
		t.Fatalf("limit0 facet = rows %+v total %d err %v", rows, total, err)
	}
	rows, total, err = svc.facetQuery(ctx, "test-facet-offset", grouped,
		[]any{libID}, "name ASC", 2, 99)
	if err != nil || total != 4 || len(rows) != 0 {
		t.Fatalf("offset facet = rows %+v total %d err %v", rows, total, err)
	}
}

func TestLibraryCoverPicksCache(t *testing.T) {
	svc, libID := newListService(t)
	ctx := context.Background()
	insert := func(name, poster string, added time.Time) int64 {
		t.Helper()
		var id int64
		if err := svc.pool.QueryRow(ctx, `
INSERT INTO items(library_id,type,name,path,poster_path,added_at)
VALUES($1,'movie',$2,$3,$4,$5) RETURNING id`,
			libID, name, "/cover/"+name, poster, added).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	base := time.Now().Add(-time.Hour)
	var seedIDs []int64
	for i := 0; i < 6; i++ {
		seedIDs = append(seedIDs, insert(fmt.Sprintf("片%d", i),
			fmt.Sprintf("/p%d.jpg", i),
			base.Add(time.Duration(i)*time.Minute)))
	}
	first := svc.libraryCoverPicks(ctx, libID)
	if len(first) != 4 {
		t.Fatalf("cover picks = %+v, want 4", first)
	}
	// A newer poster landing inside the TTL must not change the
	// cached picks; expiring the entry must reveal it.
	newID := insert("新片", "/new.jpg", time.Now())
	second := svc.libraryCoverPicks(ctx, libID)
	if fmt.Sprint(first) != fmt.Sprint(second) {
		t.Fatalf("cached picks changed inside TTL: %+v -> %+v", first, second)
	}
	// Shrink the pool to <=4 before expiring: with a larger
	// pool the daily-rotation window legitimately may not
	// include the newest item on a given day (date-flaky).
	if _, err := svc.pool.Exec(ctx,
		`DELETE FROM items WHERE id = ANY($1)`, seedIDs[:4]); err != nil {
		t.Fatal(err)
	}
	svc.coverMu.Lock()
	e := svc.coverCache[libID]
	e.at = time.Now().Add(-libStatsCacheTTL - time.Second)
	svc.coverCache[libID] = e
	svc.coverMu.Unlock()
	third := svc.libraryCoverPicks(ctx, libID)
	found := false
	for _, p := range third {
		if p.ID == newID {
			found = true
		}
	}
	if !found {
		t.Fatalf("expired cover cache did not refresh to include %d: %+v", newID, third)
	}
}
