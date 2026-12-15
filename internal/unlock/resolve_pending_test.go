package unlock

// Manual pending-recovery tests against real PostgreSQL
// (skip without TESEA_TEST_DATABASE_URL; `make test-pg`).

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

func openLedger(t *testing.T) (*PGLedger, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), testdb.DSN(t), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return &PGLedger{Pool: st.Pool()}, st
}

func claimPending(t *testing.T, l *PGLedger, key string) Entry {
	t.Helper()
	claimed, e, err := l.Claim(context.Background(), Entry{
		Source: SourceHDHaven, ResourceKey: key, Title: "某片", Points: 8})
	if err != nil || !claimed {
		t.Fatalf("claim %s: claimed=%v err=%v", key, claimed, err)
	}
	return e
}

func auditCount(t *testing.T, st *store.Store, action string) int {
	t.Helper()
	var n int
	if err := st.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action=$1`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Not-charged releases the row to failed and it becomes
// re-claimable; the resolution is audited.
func TestResolvePendingNotChargedReleases(t *testing.T) {
	l, st := openLedger(t)
	ctx := context.Background()
	e := claimPending(t, l, "slug-a")

	pending, err := l.ListPending(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != e.ID {
		t.Fatalf("ListPending = %+v err=%v", pending, err)
	}
	got, err := l.ResolvePending(ctx, e.ID, ResolveNotCharged,
		"admin", "", "", -1, "站点余额未变")
	if err != nil || got.Status != StatusFailed {
		t.Fatalf("resolve = %+v err=%v", got, err)
	}
	if n := auditCount(t, st, "unlock_resolve_pending"); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
	// Released: a later attempt may re-claim.
	claimed, _, err := l.Claim(ctx, Entry{
		Source: SourceHDHaven, ResourceKey: "slug-a", Points: 8})
	if err != nil || !claimed {
		t.Fatalf("re-claim after release: claimed=%v err=%v", claimed, err)
	}
	// Double resolve of the (again pending) row is fine, but a
	// settled row refuses.
	if _, err := l.ResolvePending(ctx, e.ID, ResolveCharged,
		"admin", "https://115.com/s/xyz", "", 8, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ResolvePending(ctx, e.ID, ResolveNotCharged,
		"admin", "", "", -1, ""); !errors.Is(err, ErrNotResolvable) {
		t.Fatalf("resolve settled row err = %v, want ErrNotResolvable", err)
	}
}

// Charged without a link parks in charged_no_link: never
// re-claimed, Service refuses without calling upstream, and it
// cannot later be released as not-charged. Supplying the link
// completes it for reuse.
func TestResolvePendingChargedNoLinkBlocks(t *testing.T) {
	l, _ := openLedger(t)
	ctx := context.Background()
	e := claimPending(t, l, "slug-b")

	got, err := l.ResolvePending(ctx, e.ID, ResolveCharged,
		"admin", "", "", 8, "余额少了8分，无链接")
	if err != nil || got.Status != StatusChargedNoLink {
		t.Fatalf("resolve = %+v err=%v", got, err)
	}
	claimed, existing, err := l.Claim(ctx, Entry{
		Source: SourceHDHaven, ResourceKey: "slug-b", Points: 8})
	if err != nil || claimed || existing.Status != StatusChargedNoLink {
		t.Fatalf("claim charged_no_link: claimed=%v existing=%+v err=%v",
			claimed, existing, err)
	}
	if _, err := l.ResolvePending(ctx, e.ID, ResolveNotCharged,
		"admin", "", "", -1, ""); !errors.Is(err, ErrNotResolvable) {
		t.Fatalf("release charged row err = %v", err)
	}
	// Still listed for recovery.
	pending, _ := l.ListPending(ctx, 10)
	if len(pending) != 1 {
		t.Fatalf("ListPending = %+v, want the charged_no_link row", pending)
	}
	// Supply the link: completes, later rounds reuse.
	got, err = l.ResolvePending(ctx, e.ID, ResolveCharged,
		"admin", "https://115.com/s/abc", "", -1, "")
	if err != nil || got.Status != StatusUnlocked || got.Link == "" {
		t.Fatalf("complete with link = %+v err=%v", got, err)
	}
	if got.PanType != "115" {
		t.Fatalf("pan type = %q, want 115 (derived from link)", got.PanType)
	}
	claimed, existing, err = l.Claim(ctx, Entry{
		Source: SourceHDHaven, ResourceKey: "slug-b", Points: 8})
	if err != nil || claimed || existing.Status != StatusUnlocked {
		t.Fatalf("claim unlocked: claimed=%v existing=%+v err=%v",
			claimed, existing, err)
	}
}

// Concurrent resolves: exactly one wins, one audit row.
func TestResolvePendingConcurrentSingleWinner(t *testing.T) {
	l, st := openLedger(t)
	ctx := context.Background()
	e := claimPending(t, l, "slug-c")

	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := l.ResolvePending(ctx, e.ID, ResolveNotCharged,
				"admin", "", "", -1, "")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrNotResolvable) {
			t.Fatalf("concurrent resolve err = %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("winners = %d, want exactly 1", wins)
	}
	if n := auditCount(t, st, "unlock_resolve_pending"); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
}
