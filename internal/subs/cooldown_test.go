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
// cooldown, counts as waiting (no fail_streak), and later rounds
// skip the source entirely until expiry/re-login.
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

	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatalf("restricted search should be waiting, not error: %v", err)
	}
	got, err := f.engine.Get(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FailStreak != 0 {
		t.Fatalf("fail_streak = %d, want 0 (restriction is not sub failure)", got.FailStreak)
	}
	if v, _ := f.settings.Get(ctx, sourceCooldownKey(unlock.SourceRE0), ""); v == "" {
		t.Fatal("cooldown not persisted")
	}
	first := hits.Load()
	if first == 0 {
		t.Fatal("RE0 never searched")
	}
	// Second round: source skipped, no new upstream hits.
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != first {
		t.Fatalf("cooldown source searched again: hits %d -> %d", first, hits.Load())
	}
}
