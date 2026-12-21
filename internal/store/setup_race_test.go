package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Concurrent first-run setup: exactly one admin wins.
func TestCreateFirstAdminConcurrent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.CreateFirstAdmin(ctx, "admin", "hash")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	ok, done := 0, 0
	for err := range results {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, store.ErrSetupDone):
			done++
		default:
			t.Fatalf("unexpected err %v", err)
		}
	}
	if ok != 1 || done != 7 {
		t.Fatalf("ok=%d done=%d, want 1/7", ok, done)
	}
	if n, _ := st.CountUsers(ctx); n != 1 {
		t.Fatalf("users=%d want 1", n)
	}
}
