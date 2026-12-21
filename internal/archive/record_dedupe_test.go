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
