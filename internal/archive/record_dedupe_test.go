package archive

import (
	"context"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Same-title unmatched/skipped_conflict collapse to one row/day.
func TestRecordArchiveDedupesUnmatched(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pg := &PGStore{Pool: st.Pool()}
	for i := 0; i < 3; i++ {
		if err := pg.RecordArchive(ctx, RecordEvent{
			Source: "poll", Title: "某剧 S01E01", Status: string(StatusUnmatched),
			Detail: "no match",
		}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var detail string
	if err := st.Pool().QueryRow(ctx,
		`SELECT count(*), max(detail::text) FROM archive_records WHERE status='unmatched'`).
		Scan(&n, &detail); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("unmatched rows=%d want 1 (detail %s)", n, detail)
	}
}

// v55 provenance: source_path/task_id land on the record; the
// unmatched collapse merges only the same source file (a legacy
// pathless row adopts the path), same-title different files
// stay distinct; a later success hides the failure by source.
func TestRecordArchiveProvenance(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pg := &PGStore{Pool: st.Pool()}
	ev := RecordEvent{Source: "poll", Drive: "115", Title: "某剧 S01E01.mkv",
		Status: string(StatusUnmatched), Detail: "no match",
		SourcePath: "/watch/a/某剧 S01E01.mkv", TaskID: 7}
	for i := 0; i < 2; i++ {
		if err := pg.RecordArchive(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	other := ev
	other.SourcePath = "/watch/b/某剧 S01E01.mkv"
	if err := pg.RecordArchive(ctx, other); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM archive_records
WHERE status='unmatched' AND task_id=7 AND source_path<>''`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("provenance rows=%d err=%v want 2 (same title, two files)", n, err)
	}
	// Success for file a hides only its unmatched row.
	if err := pg.RecordArchive(ctx, RecordEvent{
		Source: "poll", Drive: "115", Title: ev.Title,
		TargetPath: "/cloud/某剧 S01E01.mkv", Status: "success",
		SourcePath: ev.SourcePath, TaskID: 7, FileCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var visible string
	if err := st.Pool().QueryRow(ctx, `
SELECT source_path FROM archive_records
WHERE status='unmatched' AND NOT hidden`).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if visible != other.SourcePath {
		t.Fatalf("visible unmatched = %s want %s", visible, other.SourcePath)
	}
}
