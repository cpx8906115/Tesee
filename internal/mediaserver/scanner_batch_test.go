package mediaserver

// Batch leaf upsert (stage-3 B item 5): correctness at chunk
// boundaries, per-row fallback isolation, and a same-DB timing
// comparison against the old per-row path (logged, not asserted
// as a ratio — CI machines vary; the numbers land in test -v).

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func batchRows(f *missingFixture, prefix string, n int) []upsert {
	rows := make([]upsert, n)
	for i := range rows {
		rows[i] = upsert{
			libraryID: f.libID, rootID: f.root.ID, typ: ItemMovie,
			name: fmt.Sprintf("%s-%d", prefix, i), year: 2024,
			path:   fmt.Sprintf("%s/%s-%d.mkv", f.dir, prefix, i),
			source: "src", fileSize: 100, runID: 1,
		}
	}
	return rows
}

func TestUpsertItemsBatch(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()

	// 1200 rows crosses two 500-chunks.
	rows := batchRows(f, "batch", 1200)
	start := time.Now()
	res := f.svc.upsertItemsBatch(ctx, rows)
	batchDur := time.Since(start)
	ids := map[int64]bool{}
	for i, r := range res {
		if r.err != nil || !r.created || r.id == 0 {
			t.Fatalf("row %d: %+v", i, r)
		}
		if ids[r.id] {
			t.Fatalf("duplicate id %d", r.id)
		}
		ids[r.id] = true
	}
	// Re-upsert: same ids, created=false, name follows while
	// unscraped (tmdb_id=0).
	rows[0].name = "batch-renamed"
	res = f.svc.upsertItemsBatch(ctx, rows)
	for i, r := range res {
		if r.err != nil || r.created {
			t.Fatalf("re-upsert row %d: %+v", i, r)
		}
	}
	var name string
	if err := f.svc.pool.QueryRow(ctx,
		`SELECT name FROM items WHERE id=$1`, res[0].id).Scan(&name); err != nil || name != "batch-renamed" {
		t.Fatalf("renamed = %q err=%v", name, err)
	}

	// Per-row comparison on the same DB (fresh paths).
	rows2 := batchRows(f, "perrow", 1200)
	start = time.Now()
	for _, u := range rows2 {
		if _, _, err := f.svc.upsertItem(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	perRowDur := time.Since(start)
	t.Logf("1200 rows: batch=%s per-row=%s speedup=%.1fx",
		batchDur, perRowDur, float64(perRowDur)/float64(batchDur))
}

func TestUpsertItemsBatchFallbackIsolatesBadRow(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	rows := batchRows(f, "mixed", 10)
	rows[5].libraryID = 999999 // FK violation poisons the chunk
	res := f.svc.upsertItemsBatch(ctx, rows)
	for i, r := range res {
		if i == 5 {
			if r.err == nil {
				t.Fatal("bad row should error")
			}
			continue
		}
		if r.err != nil || r.id == 0 {
			t.Fatalf("good row %d failed with chunk: %+v", i, r)
		}
	}
}

// Full-scan stress: 1500 episode files across 3 series ingest in
// one pass; second pass is all-unchanged. Timing logged.
func TestScanBatchIngestStress(t *testing.T) {
	f := newMissingFixture(t)
	for s := 0; s < 3; s++ {
		for ep := 1; ep <= 500; ep++ {
			f.write(t, fmt.Sprintf("剧集%d/Season 1/剧集%d S01E%03d.mkv", s, s, ep))
		}
	}
	start := time.Now()
	run := f.scan(t)
	dur := time.Since(start)
	if run.Seen != 1500 || run.Added != 1500 {
		t.Fatalf("scan = %+v, want seen/added 1500", run)
	}
	t.Logf("scan 1500 episodes: %s (%.0f files/s)", dur, 1500/dur.Seconds())
	start = time.Now()
	run = f.scan(t)
	if run.Unchanged != 1500 || run.Added != 0 {
		t.Fatalf("rescan = %+v, want 1500 unchanged", run)
	}
	t.Logf("rescan 1500 unchanged: %s", time.Since(start))
}
