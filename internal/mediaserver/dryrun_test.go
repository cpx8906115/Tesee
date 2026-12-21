package mediaserver_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Trial scan enumerates and estimates, but writes nothing: no
// scan_runs row, missing_rounds untouched, no deletions.
func TestDryRunScanLibrary(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	dir := t.TempDir()
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := mediaserver.New(st, settings,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	root := filepath.Join(dir, "lib")
	keep := filepath.Join(root, "Keep (2026).mkv")
	changed := filepath.Join(root, "Changed (2026).strm")
	fresh := filepath.Join(root, "Fresh (2026).mkv")
	for path, content := range map[string]string{
		keep: "keep", changed: "http://example.invalid/x", fresh: "fresh",
		filepath.Join(root, "sample.mkv"):  "skip",
		filepath.Join(root, ".hidden.mkv"): "skip",
		filepath.Join(root, "notes.txt"):   "skip",
	} {
		writeFile(t, path, content)
	}
	lib, err := svc.CreateLibrary(ctx, "电影", mediaserver.LibraryMovies)
	if err != nil {
		t.Fatal(err)
	}
	rootRow, err := svc.AddRoot(ctx, lib.ID, root)
	if err != nil {
		t.Fatal(err)
	}
	pool := st.Pool()
	// file_index: keep unchanged, changed with stale size.
	keepInfo, _ := os.Stat(keep)
	if _, err := pool.Exec(ctx, `
INSERT INTO file_index(root_id,path,size,mtime_ns) VALUES($1,$2,$3,$4),($1,$5,999,1)`,
		rootRow.ID, keep, keepInfo.Size(), keepInfo.ModTime().UnixNano(),
		changed); err != nil {
		t.Fatal(err)
	}
	// items: keep present; gone1 at missing_rounds=1 (a real scan
	// would delete it); gone0 at 0 (would increment).
	for _, it := range []struct {
		path   string
		rounds int
	}{
		{keep, 0},
		{filepath.Join(root, "Gone1.mkv"), 1},
		{filepath.Join(root, "Gone0.mkv"), 0},
	} {
		if _, err := pool.Exec(ctx, `
INSERT INTO items(library_id,root_id,type,name,path,missing_rounds,missing_since)
VALUES($1,$2,'movie','x',$3,$4, now() - interval '48 hours')`,
			lib.ID, rootRow.ID, it.path, it.rounds); err != nil {
			t.Fatal(err)
		}
	}

	reports, err := svc.DryRunScanLibrary(ctx, lib.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v", reports)
	}
	r := reports[0]
	if r.Error != "" || r.Seen != 3 || r.New != 1 || r.Changed != 1 ||
		r.Unchanged != 1 {
		t.Fatalf("report = %+v", r)
	}
	if r.Items != 3 || r.WouldMissing != 2 || r.WouldDelete != 1 ||
		len(r.SampleMissing) != 2 {
		t.Fatalf("missing estimate = %+v", r)
	}

	// Nothing was written.
	var scanRuns, items int
	var roundsSum int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM scan_runs`).Scan(&scanRuns)
	_ = pool.QueryRow(ctx,
		`SELECT count(*), COALESCE(sum(missing_rounds),0) FROM items`).
		Scan(&items, &roundsSum)
	if scanRuns != 0 || items != 3 || roundsSum != 1 {
		t.Fatalf("dry-run wrote state: scan_runs=%d items=%d rounds=%d",
			scanRuns, items, roundsSum)
	}
	var lastScan *time.Time
	_ = pool.QueryRow(ctx,
		`SELECT last_scan_at FROM library_roots WHERE id=$1`, rootRow.ID).
		Scan(&lastScan)
	if lastScan != nil {
		t.Fatalf("last_scan_at stamped by dry-run: %v", lastScan)
	}

	// Limited trial: truncated, missing not estimated.
	reports, err = svc.DryRunScanLibrary(ctx, lib.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if r := reports[0]; !r.Truncated || r.Seen != 1 || r.WouldMissing != 0 ||
		r.Note == "" {
		t.Fatalf("limited report = %+v", r)
	}

	// Unknown library is an error, not an empty success.
	if _, err := svc.DryRunScanLibrary(ctx, 999999, 0); err == nil {
		t.Fatal("unknown library accepted")
	}
}
