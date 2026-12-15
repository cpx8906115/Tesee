package tgbot

// Share-transfer idempotency tests against real PostgreSQL
// (skip without TESEA_TEST_DATABASE_URL; `make test-pg`).

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

func openWiring(t *testing.T) *linkWiring {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	return newLinkWiring(st, settings)
}

// Concurrent duplicate submits (TG + manual + subscription
// channels share this chain) execute the upstream transfer
// exactly once; the rest return the existing result.
func TestTransferIdempotentConcurrent(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	var calls atomic.Int32
	w.transferFunc = func(_ context.Context, pan, link string) (drives.TransferResult, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond) // widen the race window
		return drives.TransferResult{OK: true, TargetDir: "sylink",
			LandedNames: []string{"某片.mkv"}}, nil
	}
	link := "https://115.com/s/sharekey1?password=<redacted>"
	var wg sync.WaitGroup
	results := make([]LinkResult, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			source := []string{"tg", "manual"}[i%2]
			res, err := w.transfer(ctx, Kind115, link, "某片", source)
			if err != nil {
				t.Errorf("transfer %d err = %v", i, err)
			}
			results[i] = res
		}(i)
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream transfer calls = %d, want exactly 1", got)
	}
	okCount := 0
	for _, r := range results {
		if r.OK && r.Status == StatusTransferred {
			okCount++
		} else if r.Status != StatusPending {
			t.Fatalf("duplicate result = %+v, want transferred or pending", r)
		}
	}
	if okCount == 0 {
		t.Fatal("no submit reported transferred")
	}
	// After completion, a resubmit (even without the code, via a
	// different channel) reuses the recorded landing.
	res, err := w.transfer(ctx, Kind115, "https://115.com/s/sharekey1",
		"", "manual")
	if err != nil || !res.OK || !res.Reused || len(res.LandedNames) != 1 {
		t.Fatalf("reuse result = %+v err=%v", res, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls after reuse = %d, want 1", got)
	}
	var rows int
	if err := w.store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM transfer_records WHERE idem_key=$1`,
		"115:sharekey1").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("transfer rows = %d err=%v, want 1", rows, err)
	}
}

// A failed transfer is re-claimable by a later submit; a pending
// row blocks duplicates without executing.
func TestTransferFailedReclaimAndPendingBlocks(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	var calls atomic.Int32
	w.transferFunc = func(_ context.Context, pan, link string) (drives.TransferResult, error) {
		if calls.Add(1) == 1 {
			return drives.TransferResult{}, fmt.Errorf("network down")
		}
		return drives.TransferResult{OK: true, TargetDir: "sylink"}, nil
	}
	link := "https://115.com/s/sharekey2"
	if _, err := w.transfer(ctx, Kind115, link, "", "tg"); err == nil {
		t.Fatal("first transfer should fail")
	}
	res, err := w.transfer(ctx, Kind115, link, "", "manual")
	if err != nil || !res.OK {
		t.Fatalf("retry after failure = %+v err=%v", res, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2 (fail + retry)", got)
	}

	// Pending row (another channel mid-transfer): no execution.
	if _, err := w.store.Pool().Exec(ctx, `
INSERT INTO transfer_records(source, drive, resource_key, status, idem_key)
VALUES('tg','115','x','pending','115:sharekey3')`); err != nil {
		t.Fatal(err)
	}
	res, err = w.transfer(ctx, Kind115, "https://115.com/s/sharekey3",
		"", "manual")
	if err != nil || res.Status != StatusPending || res.OK {
		t.Fatalf("pending duplicate = %+v err=%v", res, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want still 2", got)
	}
}

func TestTransferIdemKeyNormalization(t *testing.T) {
	cases := [][2]string{
		{"115:abc", transferIdemKey(Kind115, "https://115.com/s/abc?password=<redacted>")},
		{"115:abc", transferIdemKey(Kind115, "https://115.com/s/abc")},
		{"guangya:xyz", transferIdemKey(KindGuangya, "https://www.guangyapan.com/s/xyz?code=qq")},
		{"123:k1", transferIdemKey(Kind123, "https://www.123pan.com/s/k1?pwd=zz")},
	}
	for _, c := range cases {
		if c[0] != c[1] {
			t.Errorf("idem key = %q, want %q", c[1], c[0])
		}
	}
	// No share key: hash fallback is stable across code params.
	a := transferIdemKey(Kind115, "https://115.com/share/1?password=<redacted>&utm_source=x")
	b := transferIdemKey(Kind115, "https://115.com/share/1")
	if a != b {
		t.Errorf("hash fallback keys differ: %q vs %q", a, b)
	}
}
