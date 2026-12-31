package archiveexec

// CleanupInboxNoise DB tests (skip without
// TESEA_TEST_DATABASE_URL, like the orphan tests).

import (
	"context"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestCleanupInboxNoiseDB(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	pool := st.Pool()

	insert := func(title, status string, age time.Duration, hidden bool) int64 {
		t.Helper()
		var id int64
		err := pool.QueryRow(ctx, `
INSERT INTO archive_records(source, drive, title, status, hidden, created_at)
VALUES('poll', '115', $1, $2, $3, now() - make_interval(secs => $4))
RETURNING id`, title, status, hidden, age.Seconds()).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	conflict := insert("冲突.mkv", "skipped_conflict", time.Hour, false)
	conflictOld := insert("旧冲突.mkv", "skipped_conflict", 30*24*time.Hour, false)
	// Superseded: failure first, same-title success later.
	superseded := insert("后成功.mkv", "unmatched", time.Hour, false)
	insert("后成功.mkv", "success", 0, false)
	supersededFailed := insert("后归档.mkv", "failed", 2*time.Hour, false)
	insert("后归档.mkv", "archived", 0, false)
	// Success BEFORE the failure does not supersede it.
	notSuperseded := insert("先成功.mkv", "success", 2*time.Hour, false)
	_ = notSuperseded
	stillFailing := insert("先成功.mkv", "failed", time.Hour, false)
	// Expired: unmatched/failed older than 7 days, no success.
	expiredUnmatched := insert("旧未匹配.mkv", "unmatched", 8*24*time.Hour, false)
	expiredFailed := insert("旧失败.mkv", "failed", 8*24*time.Hour, false)
	// Fresh failures stay visible.
	freshUnmatched := insert("新未匹配.mkv", "unmatched", time.Hour, false)
	freshFailed := insert("新失败.mkv", "failed", 6*24*time.Hour, false)
	// Empty-title failure is never superseded by an
	// empty-title success, and it is fresh so not expired.
	emptyTitle := insert("", "failed", time.Hour, false)
	insert("", "success", 0, false)
	// Already hidden rows are not recounted.
	alreadyHidden := insert("已隐藏.mkv", "skipped_conflict", time.Hour, true)

	counts, err := CleanupInboxNoise(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		InboxNoiseSkippedConflict: 2,
		InboxNoiseSuperseded:      2,
		InboxNoiseExpired:         2,
	}
	for bucket, n := range want {
		if counts[bucket] != n {
			t.Fatalf("counts[%s] = %d, want %d (all %+v)",
				bucket, counts[bucket], n, counts)
		}
	}
	isHidden := func(id int64) bool {
		t.Helper()
		var hidden bool
		if err := pool.QueryRow(ctx,
			`SELECT hidden FROM archive_records WHERE id=$1`, id).Scan(&hidden); err != nil {
			t.Fatal(err)
		}
		return hidden
	}
	for name, id := range map[string]int64{
		"conflict": conflict, "conflictOld": conflictOld,
		"superseded": superseded, "supersededFailed": supersededFailed,
		"expiredUnmatched": expiredUnmatched, "expiredFailed": expiredFailed,
		"alreadyHidden": alreadyHidden,
	} {
		if !isHidden(id) {
			t.Fatalf("%s (id %d) should be hidden", name, id)
		}
	}
	for name, id := range map[string]int64{
		"stillFailing": stillFailing, "freshUnmatched": freshUnmatched,
		"freshFailed": freshFailed, "emptyTitle": emptyTitle,
	} {
		if isHidden(id) {
			t.Fatalf("%s (id %d) should stay visible", name, id)
		}
	}
	// Idempotent: second pass hides nothing.
	counts, err = CleanupInboxNoise(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for bucket, n := range counts {
		if n != 0 {
			t.Fatalf("second pass counts[%s] = %d, want 0", bucket, n)
		}
	}
	if _, err := CleanupInboxNoise(ctx, nil); err == nil {
		t.Fatal("nil pool should error")
	}
}
