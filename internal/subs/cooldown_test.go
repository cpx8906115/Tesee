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

// 聚影 plain throttle / Key cooldown floor is 65m (upstream Key
// cooldown ran a full hour 2026-12-23), and a fresh row is never
// shortened by the legacy plain-429 migration cap. An
// upstream-declared recovery time wins with a 5m buffer.
func TestJyingCooldownFloorAndUpstreamUntil(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	clients := &UnlockClients{Hash: "h", configured: map[string]bool{}}

	until := StartSourceCooldown(ctx, f.settings, clients,
		unlock.SourceJying, "jying: 聚影请求过于频繁（429）")
	if d := time.Until(until); d < 64*time.Minute || d > 66*time.Minute {
		t.Fatalf("jying plain throttle until in %v, want ~65m", d)
	}
	if got := SourceCooldownUntil(ctx, f.settings, clients,
		unlock.SourceJying, nil); !got.Equal(until.Truncate(time.Second)) &&
		time.Until(got) < 64*time.Minute {
		t.Fatalf("fresh jying cooldown shortened: got %v want %v", got, until)
	}

	// Upstream-declared recovery 2h out: honoured + 5m buffer,
	// never undercut by the 65m floor.
	recoverAt := time.Now().Add(2 * time.Hour)
	err := &unlock.Error{Kind: unlock.KindThrottle, Provider: unlock.SourceJying,
		Message:       "个人 API Key 冷静期：短时间内请求过于密集",
		CooldownUntil: recoverAt}
	until, started := MaybeStartSourceCooldown(ctx, f.settings, clients,
		unlock.SourceJying, err)
	if !started {
		t.Fatal("cooldown not started")
	}
	if d := until.Sub(recoverAt); d < 4*time.Minute || d > 6*time.Minute {
		t.Fatalf("upstream until buffer %v, want ~5m", d)
	}
}

// Per-round 聚影 search batch cap: the 7th subscription in one
// round does not call upstream.
func TestJyingSearchBatchCapPerRun(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"status":"success","results":[]}`)
	}))
	t.Cleanup(srv.Close)
	f := newFixture(t, Options{})
	f.engine.wiring.clientOverride = &UnlockClients{
		Jying:      &unlock.Jying{BaseURL: srv.URL, APIKey: "pk"},
		configured: map[string]bool{unlock.SourceJying: true},
	}
	f.engine.wiring.beginRun()
	sub := Subscription{ID: 1, Title: "片", MediaType: MediaMovie}
	for i := 0; i < maxJyingSearchesPerRun; i++ {
		if _, err := f.engine.wiring.SearchCandidates(ctx, sub, nil); err != nil {
			t.Fatalf("search %d: %v", i, err)
		}
	}
	if _, err := f.engine.wiring.SearchCandidates(ctx, sub, nil); err == nil {
		t.Fatal("batch-capped search must error when no other source succeeds")
	}
	if hits.Load() != maxJyingSearchesPerRun {
		t.Fatalf("upstream hits=%d want cap %d", hits.Load(), maxJyingSearchesPerRun)
	}
}
