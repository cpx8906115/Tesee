package archive

import (
	"context"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestPGStoreRoundTripAndLock(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pg := &PGStore{Pool: st.Pool()}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// FileState round-trip incl. failure throttle fields.
	want := FileState{Path: "/watch/ep.mkv", Size: 42, Mtime: now,
		StableCount: 2, Processed: true, FailCount: 1,
		LastFailedAt: now, LastError: "boom"}
	if err := pg.PutState(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, found, err := pg.GetState(ctx, want.Path)
	if err != nil || !found || got.Size != 42 || got.StableCount != 2 ||
		!got.Processed || got.FailCount != 1 || !got.Mtime.Equal(now) ||
		!got.LastFailedAt.Equal(now) || got.LastError != "boom" {
		t.Fatalf("state = %+v found=%v err=%v", got, found, err)
	}
	if _, found, _ := pg.GetState(ctx, "/watch/missing.mkv"); found {
		t.Fatal("missing state reported found")
	}

	// QBState upsert + detail readback.
	if err := pg.PutQBState(ctx, QBState{Hash: "h1", Name: "Show",
		Status: "failed", Detail: "a.mkv: failed", Attempts: 1,
		LastAttempt: &now}); err != nil {
		t.Fatal(err)
	}
	qs, found, err := pg.GetQBState(ctx, "h1")
	if err != nil || !found || qs.Status != "failed" || qs.Attempts != 1 ||
		qs.Detail != "a.mkv: failed" || qs.LastAttempt == nil {
		t.Fatalf("qb state = %+v found=%v err=%v", qs, found, err)
	}
	if err := pg.PutQBState(ctx, QBState{Hash: "h1", Name: "Show",
		Status: "archived", Attempts: 0, LastAttempt: &now}); err != nil {
		t.Fatal(err)
	}
	qs, _, _ = pg.GetQBState(ctx, "h1")
	if qs.Status != "archived" || qs.Attempts != 0 {
		t.Fatalf("qb state after upsert = %+v", qs)
	}

	// RetryStore round-trip + clear.
	if err := pg.PutRetry(ctx, RetryRecord{Key: "src|dst", Attempts: 2,
		LastFailedAt: now, FallbackPath: "/local/ep.mkv", LastError: "x"}); err != nil {
		t.Fatal(err)
	}
	rec, found, err := pg.GetRetry(ctx, "src|dst")
	if err != nil || !found || rec.Attempts != 2 || rec.FallbackPath != "/local/ep.mkv" {
		t.Fatalf("retry = %+v found=%v err=%v", rec, found, err)
	}
	if err := pg.ClearRetry(ctx, "src|dst"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := pg.GetRetry(ctx, "src|dst"); found {
		t.Fatal("retry not cleared")
	}

	// Advisory lock: second holder is refused until release.
	release, ok, err := pg.TryLock(ctx, "archive:poll")
	if err != nil || !ok {
		t.Fatalf("first lock ok=%v err=%v", ok, err)
	}
	if _, ok, err := pg.TryLock(ctx, "archive:poll"); err != nil || ok {
		t.Fatalf("second lock ok=%v err=%v, want refused", ok, err)
	}
	release()
	release2, ok, err := pg.TryLock(ctx, "archive:poll")
	if err != nil || !ok {
		t.Fatalf("lock after release ok=%v err=%v", ok, err)
	}
	release2()

	// RecordArchive: success deduplicated, failures append.
	// A transient failure superseded by a later success for the
	// same target_path is soft-hidden (pending badge must not
	// keep counting it); a same-title failure for a DIFFERENT
	// target (another episode, P3-15) and a failure after the
	// success stay visible.
	failEv := RecordEvent{Source: "poll", Drive: "115", Title: "ep.mkv",
		TargetPath: "/cloud/ep.mkv",
		Status:     "failed", Detail: "cloud network blip"}
	if err := pg.RecordArchive(ctx, failEv); err != nil {
		t.Fatal(err)
	}
	otherFail := failEv
	otherFail.TargetPath = "/cloud/ep2.mkv"
	if err := pg.RecordArchive(ctx, otherFail); err != nil {
		t.Fatal(err)
	}
	ev := RecordEvent{Source: "poll", Drive: "115", Title: "ep.mkv",
		TargetPath: "/cloud/ep.mkv", Status: "success", FileCount: 1}
	if err := pg.RecordArchive(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if err := pg.RecordArchive(ctx, ev); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM archive_records WHERE status='failed' AND NOT hidden`).
		Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("visible failures = %d err=%v, want 1 (same-title other episode only)", pending, err)
	}
	ev.Status = "failed"
	if err := pg.RecordArchive(ctx, ev); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM archive_records`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("archive_records = %d err=%v, want 4", n, err)
	}
}
