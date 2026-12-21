package subs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/unlock"
)

// Source restricted （操作行为异常）: search enters a persisted
// cooldown and later rounds skip the source entirely until
// expiry/re-login. With every source unavailable the search
// returns an error, never an empty success (2026-12-17 audit).
func TestSearchCooldownOnRestriction(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(403)
		fmt.Fprint(w, `{"message":"操作行为异常，已暂时限制"}`)
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t, Options{})
	f.engine.wiring.clientOverride = &UnlockClients{
		HDHaven:    &unlock.HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"},
		configured: map[string]bool{unlock.SourceHDHaven: true},
	}
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", TmdbID: 999, MediaType: MediaTV, Season: 1,
		TotalEpisodes: 10})

	if _, err := f.engine.CheckOne(ctx, sub.ID); err == nil {
		t.Fatal("all sources restricted must error, not empty success")
	}
	if v, _ := f.settings.Get(ctx, sourceCooldownKey(unlock.SourceHDHaven), ""); v == "" {
		t.Fatal("cooldown not persisted")
	}
	first := hits.Load()
	if first == 0 {
		t.Fatal("source never searched")
	}
	// Second round: source in cooldown, skipped with no new
	// upstream hits, still an error (not empty success).
	if _, err := f.engine.CheckOne(ctx, sub.ID); err == nil {
		t.Fatal("all sources in cooldown must error, not empty success")
	}
	if hits.Load() != first {
		t.Fatalf("cooldown source searched again: hits %d -> %d", first, hits.Load())
	}
}

// A restriction recorded only in the unlock ledger (e.g. a TG
// forward before the shared cooldown existed) seeds the shared
// cooldown from the failure time, so search /
// subscription / TG / manual all stop calling the source.
func TestCooldownSeededFromLedger(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	pool := f.engine.pool
	if _, err := pool.Exec(ctx, `
INSERT INTO unlock_ledger(source, resource_key, title, points, status, detail, updated_at)
VALUES('hdhaven','slug-x','新西游历险记',0,'failed',
  '{"error":"操作行为异常，已暂时限制"}'::jsonb, now() - interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	clients := &UnlockClients{configured: map[string]bool{unlock.SourceHDHaven: true}}
	until := SourceCooldownUntil(ctx, f.settings, clients, unlock.SourceHDHaven, pool)
	if until.IsZero() {
		t.Fatal("ledger restriction did not seed cooldown")
	}
	// ~5h left of the 6h window (failure was 1h ago).
	if d := time.Until(until); d < 4*time.Hour+50*time.Minute || d > 5*time.Hour+10*time.Minute {
		t.Fatalf("seeded until %v, want ~5h from now", until)
	}
	if v, _ := f.settings.Get(ctx, sourceCooldownKey(unlock.SourceHDHaven), ""); v == "" {
		t.Fatal("seeded cooldown not persisted")
	}
	// A later success supersedes: clear the row, mark unlocked,
	// and no cooldown is seeded.
	_ = f.settings.Set(ctx, sourceCooldownKey(unlock.SourceHDHaven), "")
	if _, err := pool.Exec(ctx, `
UPDATE unlock_ledger SET status='unlocked', detail='{"link":"https://example.com/s/x"}'::jsonb,
  updated_at=now() WHERE source='hdhaven'`); err != nil {
		t.Fatal(err)
	}
	if until := SourceCooldownUntil(ctx, f.settings, clients, unlock.SourceHDHaven, pool); !until.IsZero() {
		t.Fatalf("success after restriction must not seed cooldown, got %v", until)
	}
}
