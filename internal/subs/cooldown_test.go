package subs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cpx8906115/Tesee/internal/unlock"
)

// RE0 restricted （操作行为异常）: search enters a persisted
// cooldown and later rounds skip the source entirely until
// expiry/re-login. With every source unavailable the search
// returns an error, never an empty success (2026-12-17 audit).
func TestRE0SearchCooldown(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(403)
		fmt.Fprint(w, `{"code":"probation_action_forbidden","message":"操作行为异常"}`)
	}))
	t.Cleanup(srv.Close)

	f := newFixture(t, Options{})
	re0 := unlock.NewRE0(nil)
	re0.BaseURL = srv.URL
	f.engine.wiring.clientOverride = &UnlockClients{
		RE0:        re0,
		configured: map[string]bool{unlock.SourceRE0: true},
	}
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", TmdbID: 999, MediaType: MediaTV, Season: 1,
		TotalEpisodes: 10})

	if _, err := f.engine.CheckOne(ctx, sub.ID); err == nil {
		t.Fatal("all sources restricted must error, not empty success")
	}
	if v, _ := f.settings.Get(ctx, sourceCooldownKey(unlock.SourceRE0), ""); v == "" {
		t.Fatal("cooldown not persisted")
	}
	first := hits.Load()
	if first == 0 {
		t.Fatal("RE0 never searched")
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
