package mediaserver

// Missing-accounting convergence tests (two-round deletion).
// DB-backed: they skip without TESEA_TEST_DATABASE_URL
// (`make test-pg` provides a throwaway PostgreSQL).

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

type missingFixture struct {
	svc      *Service
	st       *store.Store
	settings *store.Settings
	libID    int64
	root     Root
	dir      string
}

func newMissingFixture(t *testing.T) *missingFixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	// Two-round convergence tests scan back-to-back; the
	// min-interval guard (default 60m) and the settle delay
	// (default 24h) are exercised separately in
	// missing_guard_test.go.
	_ = settings.Set(ctx, "media_missing_min_interval_minutes", "0")
	_ = settings.Set(ctx, "media_missing_settle_hours", "0")
	svc := New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetPlaybackResolver(nil)
	lib, err := svc.CreateLibrary(ctx, "测试库", LibraryMixed)
	if err != nil {
		t.Fatal(err)
	}
	rootDir := filepath.Join(dir, "media")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := svc.AddRoot(ctx, lib.ID, rootDir)
	if err != nil {
		t.Fatal(err)
	}
	return &missingFixture{svc: svc, st: st, settings: settings,
		libID: lib.ID, root: *root, dir: rootDir}
}

func (f *missingFixture) write(t *testing.T, rel string) string {
	t.Helper()
	p := filepath.Join(f.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("video-"+rel), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *missingFixture) scan(t *testing.T) ScanRun {
	t.Helper()
	runs, err := f.svc.ScanLibrary(context.Background(), f.libID, ScanOptions{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("scan runs=%+v err=%v", runs, err)
	}
	if runs[0].Status != "done" {
		t.Fatalf("scan status = %+v", runs[0])
	}
	return runs[0]
}

// itemState returns (missing_rounds, exists) for the item at path.
func (f *missingFixture) itemState(t *testing.T, path string) (int, bool) {
	t.Helper()
	var rounds int
	err := f.st.Pool().QueryRow(context.Background(),
		`SELECT missing_rounds FROM items WHERE root_id=$1 AND path=$2`,
		f.root.ID, path).Scan(&rounds)
	if err != nil {
		return 0, false
	}
	return rounds, true
}

func (f *missingFixture) insertItem(t *testing.T, path string,
	missingRounds int, lastSeenRun int64) {
	t.Helper()
	_, err := f.st.Pool().Exec(context.Background(), `
INSERT INTO items(library_id,root_id,type,name,path,missing_rounds,last_seen_run)
VALUES($1,$2,'movie','幽灵片',$3,$4,$5)`,
		f.libID, f.root.ID, path, missingRounds, lastSeenRun)
	if err != nil {
		t.Fatal(err)
	}
}

// Imported Tesee rows carry last_seen_run=0 and (for the cutover
// stock) missing_rounds=1. They must converge by scanning: the
// rounds=1 row deletes on the first clean pass, a rounds=0
// never-seen row needs the full two passes.
func TestMissingImportedStockConverges(t *testing.T) {
	f := newMissingFixture(t)
	keep := f.write(t, "保留片 (2024).mkv")
	ghost1 := filepath.Join(f.dir, "存量缺失 (2020).mkv")
	ghost0 := filepath.Join(f.dir, "从未见过 (2021).mkv")
	f.insertItem(t, ghost1, 1, 0)
	f.insertItem(t, ghost0, 0, 0)

	run := f.scan(t)
	if _, ok := f.itemState(t, ghost1); ok {
		t.Fatal("missing_rounds=1 imported row should delete on first clean scan")
	}
	if rounds, ok := f.itemState(t, ghost0); !ok || rounds != 1 {
		t.Fatalf("never-seen row rounds=%d exists=%v, want 1/true", rounds, ok)
	}
	if run.Missing != 2 || run.Removed != 1 {
		t.Fatalf("run1 missing=%d removed=%d, want 2/1", run.Missing, run.Removed)
	}
	run = f.scan(t)
	if _, ok := f.itemState(t, ghost0); ok {
		t.Fatal("never-seen row should delete on second clean scan")
	}
	if run.Removed != 1 {
		t.Fatalf("run2 removed=%d, want 1", run.Removed)
	}
	if _, ok := f.itemState(t, keep); !ok {
		t.Fatal("kept file item vanished")
	}
}

// Deleting a whole series converges episode+season+series in two
// rounds while a sibling series (seen children) is untouched.
func TestMissingParentChainAndSiblingProtection(t *testing.T) {
	f := newMissingFixture(t)
	a1 := f.write(t, filepath.Join("甲剧 (2024)", "Season 1", "甲剧 S01E01.mkv"))
	a2 := f.write(t, filepath.Join("甲剧 (2024)", "Season 1", "甲剧 S01E02.mkv"))
	b1 := f.write(t, filepath.Join("乙剧 (2024)", "Season 1", "乙剧 S01E01.mkv"))
	f.scan(t)
	seriesA := filepath.Join(f.dir, "甲剧 (2024)")
	seasonA := filepath.Join(seriesA, "Season 1")
	seriesB := filepath.Join(f.dir, "乙剧 (2024)")

	_ = os.Remove(a1)
	_ = os.Remove(a2)
	run := f.scan(t)
	if run.Removed != 0 {
		t.Fatalf("round1 removed=%d, want 0 (two-round rule)", run.Removed)
	}
	for _, p := range []string{a1, a2, seasonA, seriesA} {
		if rounds, ok := f.itemState(t, p); !ok || rounds != 1 {
			t.Fatalf("round1 %s rounds=%d exists=%v, want 1/true", p, rounds, ok)
		}
	}
	if rounds, ok := f.itemState(t, seriesB); !ok || rounds != 0 {
		t.Fatalf("sibling series rounds=%d exists=%v, want 0/true", rounds, ok)
	}
	if rounds, ok := f.itemState(t, b1); !ok || rounds != 0 {
		t.Fatalf("sibling episode rounds=%d exists=%v", rounds, ok)
	}

	run = f.scan(t)
	for _, p := range []string{a1, a2, seasonA, seriesA} {
		if _, ok := f.itemState(t, p); ok {
			t.Fatalf("round2 %s should be deleted", p)
		}
	}
	if run.Removed != 4 {
		t.Fatalf("round2 removed=%d, want 4 (2ep+season+series)", run.Removed)
	}
	if _, ok := f.itemState(t, b1); !ok {
		t.Fatal("sibling episode deleted")
	}
}

// A file that reappears (unchanged size+mtime, so no re-ingest)
// resets missing_rounds; deletion then needs two fresh rounds.
func TestMissingReappearResets(t *testing.T) {
	f := newMissingFixture(t)
	f.write(t, "保留片 (2024).mkv")
	target := f.write(t, "目标片 (2023).mkv")
	info, _ := os.Stat(target)
	f.scan(t)

	_ = os.Remove(target)
	f.scan(t)
	if rounds, ok := f.itemState(t, target); !ok || rounds != 1 {
		t.Fatalf("after delete rounds=%d exists=%v", rounds, ok)
	}
	// Restore byte-identical with the original mtime: the seen
	// accounting (not ingest) must reset the counter.
	_ = os.WriteFile(target, []byte("video-目标片 (2023).mkv"), 0o644)
	_ = os.Chtimes(target, info.ModTime(), info.ModTime())
	f.scan(t)
	if rounds, ok := f.itemState(t, target); !ok || rounds != 0 {
		t.Fatalf("after reappear rounds=%d exists=%v, want 0/true", rounds, ok)
	}
	_ = os.Remove(target)
	f.scan(t)
	if _, ok := f.itemState(t, target); !ok {
		t.Fatal("deleted after only one fresh round")
	}
	f.scan(t)
	if _, ok := f.itemState(t, target); ok {
		t.Fatal("not deleted after two fresh rounds")
	}
}

// An enumeration seeing zero files in a root that has items is a
// bad mount, not a mass deletion: accounting skips, items stay.
func TestMissingEmptyRootGuard(t *testing.T) {
	f := newMissingFixture(t)
	only := f.write(t, "唯一片 (2024).mkv")
	f.scan(t)
	_ = os.Remove(only)
	for i := 0; i < 2; i++ {
		run := f.scan(t)
		if run.Removed != 0 || run.Missing != 0 {
			t.Fatalf("empty-root scan %d missing=%d removed=%d", i, run.Missing, run.Removed)
		}
		if !strings.Contains(run.Error, "0 个文件") {
			t.Fatalf("empty-root note = %q", run.Error)
		}
		if rounds, ok := f.itemState(t, only); !ok || rounds != 0 {
			t.Fatalf("item rounds=%d exists=%v, want untouched", rounds, ok)
		}
	}
}

// Items pointing outside the root (mount-alias leftovers) are
// never deleted by this root's scan, however high missing_rounds.
func TestMissingOutsideRootProtected(t *testing.T) {
	f := newMissingFixture(t)
	f.write(t, "保留片 (2024).mkv")
	outside := "/CloudNAS/115open/媒体/电影/别名片 (2020).mkv"
	f.insertItem(t, outside, 5, 0)
	run := f.scan(t)
	if _, ok := f.itemState(t, outside); !ok {
		t.Fatal("outside-root item deleted by scan")
	}
	if !strings.Contains(run.Error, "不在该根目录下") {
		t.Fatalf("run note = %q, want outside-root mention", run.Error)
	}
}

// Enumeration errors poison the pass: no increment, no deletion.
func TestMissingEnumErrorSkipsAccounting(t *testing.T) {
	f := newMissingFixture(t)
	keep := f.write(t, "保留片 (2024).mkv")
	gone := f.write(t, "消失片 (2023).mkv")
	f.scan(t)
	_ = os.Remove(gone)

	ctx := context.Background()
	seen, _, err := f.svc.openScanSeen(ctx, &Library{ID: f.libID}, f.root.ID, 990001,
		[]fileEntry{{path: keep}})
	if err != nil {
		t.Fatal(err)
	}
	defer seen.close()
	missing, removed, note, _ := f.svc.applyMissing(ctx, f.root, []fileEntry{{path: keep}}, seen, 1, 1)
	if missing != 0 || removed != 0 || !strings.Contains(note, "路径读取失败") {
		t.Fatalf("enum-error applyMissing = %d/%d %q", missing, removed, note)
	}
	if rounds, ok := f.itemState(t, gone); !ok || rounds != 0 {
		t.Fatalf("rounds=%d exists=%v after poisoned pass", rounds, ok)
	}
	missing, _, _, _ = f.svc.applyMissing(ctx, f.root, []fileEntry{{path: keep}}, seen, 1, 0)
	if missing != 1 {
		t.Fatalf("clean applyMissing missing=%d, want 1", missing)
	}
	if rounds, _ := f.itemState(t, gone); rounds != 1 {
		t.Fatalf("rounds=%d, want 1", rounds)
	}
}

// ScanOptions.Wait queues behind a running scan of the same root
// (post-archive scans); without it the root is skipped, and a
// cancelled wait abandons cleanly.
func TestScanWaitQueuesBehindRunningScan(t *testing.T) {
	f := newMissingFixture(t)
	f.write(t, "保留片 (2024).mkv")
	ctx := context.Background()

	release, err := f.svc.acquireRootLock(ctx, f.root.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	// Fail-fast: root skipped, no run recorded.
	runs, err := f.svc.ScanLibrary(ctx, f.libID, ScanOptions{})
	if err != nil || len(runs) != 0 {
		t.Fatalf("fail-fast runs=%+v err=%v", runs, err)
	}
	// Wait: completes once the lock frees.
	done := make(chan []ScanRun, 1)
	go func() {
		runs, _ := f.svc.ScanLibrary(ctx, f.libID, ScanOptions{Wait: true})
		done <- runs
	}()
	select {
	case <-done:
		t.Fatal("wait scan finished while lock held")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case runs := <-done:
		if len(runs) != 1 || runs[0].Status != "done" || runs[0].Seen != 1 {
			t.Fatalf("wait scan runs=%+v", runs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait scan never completed")
	}

	// Cancelled wait: no run, no hang.
	release, err = f.svc.acquireRootLock(ctx, f.root.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cancelCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	runs, err = f.svc.ScanLibrary(cancelCtx, f.libID, ScanOptions{Wait: true})
	if err != nil || len(runs) != 0 {
		t.Fatalf("cancelled wait runs=%+v err=%v", runs, err)
	}
}

// The scan enumeration temp table is dropped before its
// connection returns to the pool: after a scan, no scan_enum_*
// table is visible on any pooled connection, and a second scan
// (incremental, all unchanged) still converges.
func TestScanSeenTempTableCleanedUp(t *testing.T) {
	f := newMissingFixture(t)
	f.write(t, "甲片 (2024).mkv")
	f.write(t, "乙片 (2024).mkv")
	run := f.scan(t)
	if run.Added != 2 || run.Unchanged != 0 {
		t.Fatalf("first scan = %+v, want 2 added", run)
	}
	run = f.scan(t)
	if run.Unchanged != 2 || run.Added != 0 || run.Updated != 0 {
		t.Fatalf("second scan = %+v, want 2 unchanged", run)
	}
	// Probe several pooled connections: temp tables are
	// session-scoped, so check pg_temp on each acquired conn.
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		conn, err := f.svc.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		err = conn.QueryRow(ctx, `
SELECT count(*) FROM pg_class
WHERE relnamespace = pg_my_temp_schema()
  AND relname LIKE 'scan_enum_%'`).Scan(&n)
		conn.Release()
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("leftover scan_enum temp tables on pooled conn: %d", n)
		}
	}
}
