package archiveexec

// Orphan reconciliation tests: real PostgreSQL ledger + mock
// cloud drive (skip without TESEA_TEST_DATABASE_URL).

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/store"
)

func openOrphanService(t *testing.T, cfg *config) *orphanService {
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
	_ = settings.Set(ctx, "cloud_write_enabled", "1")
	s := newOrphanService(st, settings)
	s.cfgOverride = cfg
	if cfg != nil {
		cfg.pool = st.Pool()
	}
	return s
}

func seedOrphan(t *testing.T, s *orphanService, o archive.Orphan) int64 {
	t.Helper()
	if err := s.pg.MarkOpen(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	rows, err := s.pg.ListOrphans(context.Background(), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("seed orphans = %+v err=%v", rows, err)
	}
	return rows[0].ID
}

// Cloud: file moved but rename failed (sits in target dir under
// source name). Repair renames, writes STRM, records, resolves;
// a second repair is a no-op conflict. Cloud file never deleted.
func TestOrphanRepairCloudMovedUnverified(t *testing.T) {
	mock := newMockDrive()
	fileID := mock.addPath("媒体/电影/示例电影 (2023) {tmdb-202}/示例电影 (2023).mkv", false, 500)
	strmRoot := t.TempDir()
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	s := openOrphanService(t, cfg)
	ctx := context.Background()

	target := "/CloudNAS/115open/媒体/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv"
	strm := filepath.Join(strmRoot, "示例电影(2023).strm")
	id := seedOrphan(t, s, archive.Orphan{
		Kind: archive.OrphanMovedUnverified, Drive: DriveP115, TaskID: 1,
		SourcePath: "/CloudNAS/115open/sylink/示例电影 (2023).mkv",
		TargetPath: target, StrmPath: strm, FileID: fileID, Size: 500,
	})
	msg, err := s.act(ctx, id, "repair", "admin", "")
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	_ = msg
	if got := mock.pathOf(fileID); got != "媒体/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv" {
		t.Fatalf("cloud path after repair = %q", got)
	}
	raw, err := os.ReadFile(strm)
	if err != nil || string(raw) != target {
		t.Fatalf("strm = %q err=%v, want %q", raw, err, target)
	}
	if mock.deletes != 0 {
		t.Fatalf("cloud deletes = %d, want 0", mock.deletes)
	}
	rows, _ := s.pg.ListOrphans(ctx, 10)
	if len(rows) != 0 {
		t.Fatalf("orphan still open after repair: %+v", rows)
	}
	var records int
	if err := s.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM archive_records
WHERE source='orphan-repair' AND status='success'`).Scan(&records); err != nil || records != 1 {
		t.Fatalf("repair records = %d err=%v", records, err)
	}
	if _, err := s.act(ctx, id, "repair", "admin", ""); err == nil {
		t.Fatal("second repair should conflict (already resolved)")
	}
}

// Cloud: file still in source dir (move never happened) ->
// repair dismisses and removes the dangling local STRM only.
func TestOrphanRepairCloudStillInSource(t *testing.T) {
	mock := newMockDrive()
	fileID := mock.addPath("sylink/示例电影 (2023).mkv", false, 500)
	strmRoot := t.TempDir()
	strm := filepath.Join(strmRoot, "x.strm")
	if err := os.WriteFile(strm, []byte("/target/x.mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	s := openOrphanService(t, cfg)
	id := seedOrphan(t, s, archive.Orphan{
		Kind: archive.OrphanMoveUncertain, Drive: DriveP115,
		SourcePath: "/CloudNAS/115open/sylink/示例电影 (2023).mkv",
		TargetPath: "/CloudNAS/115open/媒体/电影/示例电影(2023).mkv",
		StrmPath:   strm, FileID: fileID, Size: 500,
	})
	if _, err := s.act(context.Background(), id, "repair", "admin", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(strm); !os.IsNotExist(err) {
		t.Fatal("dangling STRM not removed")
	}
	if mock.deletes != 0 || mock.pathOf(fileID) != "sylink/示例电影 (2023).mkv" {
		t.Fatalf("cloud file touched: deletes=%d path=%q",
			mock.deletes, mock.pathOf(fileID))
	}
}

// Local: moved but STRM missing -> repair writes STRM + record.
// Source-not-removed: cleanup deletes only the source copy.
func TestOrphanRepairAndCleanupLocal(t *testing.T) {
	s := openOrphanService(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "target", "a.mkv")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	strm := filepath.Join(dir, "strm", "a.strm")
	id := seedOrphan(t, s, archive.Orphan{
		Kind: archive.OrphanMovedStrmMissing, Drive: DriveLocal,
		SourcePath: filepath.Join(dir, "watch", "a.mkv"),
		TargetPath: target, StrmPath: strm,
	})
	if _, err := s.act(ctx, id, "repair", "admin", ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(strm)
	if err != nil || string(raw) != target {
		t.Fatalf("strm = %q err=%v", raw, err)
	}

	// Source duplicate: cleanup removes source, keeps target.
	source := filepath.Join(dir, "watch", "b.mkv")
	targetB := filepath.Join(dir, "target", "b.mkv")
	_ = os.MkdirAll(filepath.Dir(source), 0o755)
	_ = os.WriteFile(source, []byte("video"), 0o644)
	_ = os.WriteFile(targetB, []byte("video"), 0o644)
	id = seedOrphan(t, s, archive.Orphan{
		Kind: archive.OrphanSourceNotRemoved, Drive: DriveLocal,
		SourcePath: source, TargetPath: targetB,
		StrmPath: filepath.Join(dir, "strm", "b.strm"),
	})
	if _, err := s.act(ctx, id, "cleanup", "admin", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatal("source copy not cleaned")
	}
	if _, err := os.Stat(targetB); err != nil {
		t.Fatal("target deleted by cleanup")
	}
	var audits int
	if err := s.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM audit_log WHERE target_kind='archive_orphan'`).
		Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("orphan audit rows = %d err=%v, want 2", audits, err)
	}
}

// A7: automatic reconciliation repairs stale orphans without an
// operator click; fresh rows and operator-decision kinds wait.
func TestOrphanAutoReconcile(t *testing.T) {
	mock := newMockDrive()
	fileID := mock.addPath("媒体/电影/示例电影 (2023) {tmdb-202}/示例电影 (2023).mkv", false, 500)
	strmRoot := t.TempDir()
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	s := openOrphanService(t, cfg)
	ctx := context.Background()
	target := "/CloudNAS/115open/媒体/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv"
	strm := filepath.Join(strmRoot, "示例电影(2023).strm")
	id := seedOrphan(t, s, archive.Orphan{
		Kind: archive.OrphanMovedUnverified, Drive: DriveP115, TaskID: 1,
		SourcePath: "/CloudNAS/115open/sylink/示例电影 (2023).mkv",
		TargetPath: target, StrmPath: strm, FileID: fileID, Size: 500,
	})
	// Fresh row: auto-reconcile leaves it alone.
	if n, err := reconcileOrphans(ctx, s); err != nil || n != 0 {
		t.Fatalf("fresh reconcile n=%d err=%v, want 0,nil", n, err)
	}
	// Backdate past 30m: repaired automatically.
	if _, err := s.st.Pool().Exec(ctx,
		`UPDATE archive_orphans SET updated_at=now()-interval '31 minutes' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := reconcileOrphans(ctx, s); err != nil || n != 1 {
		t.Fatalf("stale reconcile n=%d err=%v, want 1,nil", n, err)
	}
	rows, _ := s.pg.ListOrphans(ctx, 10)
	if len(rows) != 0 {
		t.Fatalf("orphan still open after auto-reconcile: %+v", rows)
	}
	if _, err := os.Stat(strm); err != nil {
		t.Fatalf("strm not written by auto-reconcile: %v", err)
	}
	if mock.deletes != 0 {
		t.Fatalf("cloud deletes = %d, want 0", mock.deletes)
	}
}
