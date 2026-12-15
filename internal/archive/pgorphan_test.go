package archive

// Orphan/intent ledger tests against real PostgreSQL
// (skip without TESEA_TEST_DATABASE_URL; `make test-pg`).

import (
	"context"
	"errors"
	"testing"

	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

func openPGStore(t *testing.T) (*PGStore, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return &PGStore{Pool: st.Pool()}, st
}

// Intent -> success record closes it; intent -> MarkOpen leaves
// one open row; resolve is single-winner and audited.
func TestOrphanIntentLifecycle(t *testing.T) {
	pg, st := openPGStore(t)
	ctx := context.Background()
	o := Orphan{Drive: "p115", TaskID: 1,
		SourcePath: "/CloudNAS/115open/sylink/a.mkv",
		TargetPath: "/CloudNAS/115open/媒体/电影/a.mkv",
		StrmPath:   "/strm/a.strm", FileID: "f1", Size: 100}
	if err := pg.BeginIntent(ctx, o); err != nil {
		t.Fatal(err)
	}
	rows, err := pg.ListOrphans(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Status != OrphanStatusInflight {
		t.Fatalf("after intent: %+v err=%v", rows, err)
	}
	// Success record closes the intent in the same transaction.
	if err := pg.RecordArchive(ctx, RecordEvent{
		Source: "poll", Drive: "115", Title: "a.mkv",
		TargetPath: o.TargetPath, StrmPath: o.StrmPath,
		Status: string(StatusSuccess)}); err != nil {
		t.Fatal(err)
	}
	rows, _ = pg.ListOrphans(ctx, 10)
	if len(rows) != 0 {
		t.Fatalf("intent not closed by success record: %+v", rows)
	}

	// Post-move failure: intent flips to one open row.
	if err := pg.BeginIntent(ctx, o); err != nil {
		t.Fatal(err)
	}
	o.Kind = OrphanMovedUnverified
	o.Detail = "rename failed"
	if err := pg.MarkOpen(ctx, o); err != nil {
		t.Fatal(err)
	}
	rows, _ = pg.ListOrphans(ctx, 10)
	if len(rows) != 1 || rows[0].Status != OrphanStatusOpen ||
		rows[0].Kind != OrphanMovedUnverified {
		t.Fatalf("after MarkOpen: %+v", rows)
	}
	id := rows[0].ID
	if _, err := pg.ResolveOrphan(ctx, id, OrphanStatusRepaired,
		"admin", "archive_orphan_repair", "fixed"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.ResolveOrphan(ctx, id, OrphanStatusDismissed,
		"admin", "archive_orphan_dismiss", ""); !errors.Is(err, ErrOrphanResolved) {
		t.Fatalf("second resolve err = %v, want ErrOrphanResolved", err)
	}
	var audits int
	if err := st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM audit_log WHERE action='archive_orphan_repair'`).
		Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit rows = %d err=%v, want 1", audits, err)
	}
	rows, _ = pg.ListOrphans(ctx, 10)
	if len(rows) != 0 {
		t.Fatalf("resolved orphan still listed: %+v", rows)
	}
}

// A failure record must not close the intent (the file's fate is
// still unaccounted).
func TestOrphanIntentSurvivesFailureRecord(t *testing.T) {
	pg, _ := openPGStore(t)
	ctx := context.Background()
	o := Orphan{Drive: "local", SourcePath: "/watch/b.mkv",
		TargetPath: "/target/b.mkv", StrmPath: "/strm/b.strm"}
	if err := pg.BeginIntent(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := pg.RecordArchive(ctx, RecordEvent{
		Source: "poll", Drive: "local", Title: "b.mkv",
		TargetPath: o.TargetPath, StrmPath: o.StrmPath,
		Status: string(StatusFailed), Detail: "boom"}); err != nil {
		t.Fatal(err)
	}
	rows, _ := pg.ListOrphans(ctx, 10)
	if len(rows) != 1 {
		t.Fatalf("intent closed by failure record: %+v", rows)
	}
}
