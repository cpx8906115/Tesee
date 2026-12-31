package unlock

// Regression tests for the 2026-12-18 backend audit:
// P1-1 subscription path bypassing per-source direct caps,
// P2-3 stale candidate price, P3-14 HDHaven per-instance limits.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// P1-1: a subscription (non-Direct) unlock must obey the
// per-source direct caps even when unlock_max_points_per_item=0
// (unlimited): over-cap paid candidates on either source
// defer as NeedsConfirm with no upstream call and no ledger
// claim.
func TestSubscriptionPathDirectCaps(t *testing.T) {
	ctx := context.Background()
	gate := GateConfig{AutoUnlock: true, DailyMax: 2, PerRunMax: 1,
		HDHavenDirectMaxPoints: 8,
		MaxPointsPerItem:       0, MaxPointsUnlimited: true}
	cases := []struct {
		source string
		points int
	}{
		{SourceHDHaven, 20},
		{SourceJying, 20},
	}
	for _, tc := range cases {
		client := &fakeClient{source: tc.source,
			res: Result{Link: "l", Status: "ok"}}
		ledger := NewMemoryLedger()
		svc := &Service{Ledger: ledger, Gate: gate}
		cand := Candidate{Source: tc.source, Slug: "s-" + tc.source,
			Title: "片", Points: tc.points, NeedsUnlock: true}
		_, err := svc.Unlock(ctx, client, cand, Options{Usage: Usage{}})
		var confirmErr *NeedsConfirmError
		if !errors.As(err, &confirmErr) {
			t.Fatalf("%s %dpts: err=%v, want NeedsConfirm", tc.source, tc.points, err)
		}
		if client.calls.Load() != 0 {
			t.Fatalf("%s: upstream called despite cap", tc.source)
		}
		if _, ok, _ := ledger.Get(ctx, tc.source, cand.ResourceKey()); ok {
			t.Fatalf("%s: ledger claimed despite cap deferral", tc.source)
		}
	}
	// Within cap (either source, budget package) and free still unlock;
	// 0-point does not consume the daily budget.
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "l", Status: "ok"}}
	svc := &Service{Ledger: NewMemoryLedger(), Gate: gate}
	if _, err := svc.Unlock(ctx, client,
		Candidate{Source: SourceHDHaven, Slug: "ok8", Points: 8, NeedsUnlock: true},
		Options{Usage: Usage{Today: 1}}); err != nil {
		t.Fatalf("HDHaven at cap: %v", err)
	}
	free := &fakeClient{source: SourceJying, res: Result{Link: "l", Status: "ok"}}
	svc2 := &Service{Ledger: NewMemoryLedger(), Gate: gate}
	if _, err := svc2.Unlock(ctx, free,
		Candidate{Source: SourceJying, Slug: "free0", Points: 0, NeedsUnlock: true},
		Options{Usage: Usage{Today: 2}}); err != nil {
		t.Fatalf("0-point with daily exhausted: %v", err)
	}
	// Price unknown on the subscription path: paid confirmation.
	unk := &fakeClient{source: SourceHDHaven, res: Result{Link: "l", Status: "ok"}}
	svc3 := &Service{Ledger: NewMemoryLedger(), Gate: gate}
	_, err := svc3.Unlock(ctx, unk,
		Candidate{Source: SourceHDHaven, Slug: "unk", NeedsUnlock: true, PriceUnknown: true},
		Options{})
	var confirmErr *NeedsConfirmError
	if !errors.As(err, &confirmErr) || !confirmErr.PriceUnknown || unk.calls.Load() != 0 {
		t.Fatalf("price unknown: err=%v calls=%d", err, unk.calls.Load())
	}
}

type refreshingClient struct {
	fakeClient
	fresh    Candidate
	refreshE error
	refreshN int
	maxSeen  int
}

func (c *refreshingClient) RefreshCandidate(_ context.Context, cand Candidate) (Candidate, error) {
	c.refreshN++
	if c.refreshE != nil {
		return Candidate{}, c.refreshE
	}
	return c.fresh, nil
}

func (c *refreshingClient) Unlock(ctx context.Context, cand Candidate, maxPoints int) (Result, error) {
	c.maxSeen = maxPoints
	return c.fakeClient.Unlock(ctx, cand, maxPoints)
}

// P2-3: pre-spend price re-check. Rise -> NeedsConfirm at the
// new price, failure -> ErrPriceRecheckFailed, fall -> proceed
// with max_points tightened to the fresh price. Nothing spends
// in the defer cases.
func TestPriceRecheckBeforeSpend(t *testing.T) {
	ctx := context.Background()
	gate := GateConfig{AutoUnlock: true, DailyMax: 2, PerRunMax: 1,
		HDHavenDirectMaxPoints: 8, MaxPointsUnlimited: true}
	base := Candidate{Source: SourceHDHaven, Slug: "r1", Title: "片",
		Points: 5, NeedsUnlock: true}

	rise := &refreshingClient{fakeClient: fakeClient{source: SourceHDHaven,
		res: Result{Link: "l", Status: "ok"}},
		fresh: Candidate{Source: SourceHDHaven, Slug: "r1", Points: 30, NeedsUnlock: true}}
	svc := &Service{Ledger: NewMemoryLedger(), Gate: gate}
	_, err := svc.Unlock(ctx, rise, base, Options{})
	var confirmErr *NeedsConfirmError
	if !errors.As(err, &confirmErr) || confirmErr.Points != 30 {
		t.Fatalf("price rise: err=%v, want NeedsConfirm 30", err)
	}
	if rise.calls.Load() != 0 {
		t.Fatal("spent despite price rise")
	}

	// Rise within the approved cap proceeds (budget package).
	riseOK := &refreshingClient{fakeClient: fakeClient{source: SourceHDHaven,
		res: Result{Link: "l", Status: "ok"}},
		fresh: Candidate{Source: SourceHDHaven, Slug: "r1", Points: 8, NeedsUnlock: true}}
	svc = &Service{Ledger: NewMemoryLedger(), Gate: gate}
	if _, err := svc.Unlock(ctx, riseOK, base, Options{}); err != nil {
		t.Fatalf("price rise within cap must auto-proceed: %v", err)
	}
	if riseOK.maxSeen != 8 {
		t.Fatalf("max_points after in-cap rise = %d, want 8", riseOK.maxSeen)
	}

	fail := &refreshingClient{fakeClient: fakeClient{source: SourceHDHaven,
		res: Result{Link: "l", Status: "ok"}},
		refreshE: fmt.Errorf("boom")}
	svc = &Service{Ledger: NewMemoryLedger(), Gate: gate}
	if _, err := svc.Unlock(ctx, fail, base, Options{}); !errors.Is(err, ErrPriceRecheckFailed) {
		t.Fatalf("recheck failure: err=%v", err)
	}
	if fail.calls.Load() != 0 {
		t.Fatal("spent despite recheck failure")
	}

	fall := &refreshingClient{fakeClient: fakeClient{source: SourceHDHaven,
		res: Result{Link: "l", Status: "ok"}},
		fresh: Candidate{Source: SourceHDHaven, Slug: "r1", Points: 3, NeedsUnlock: true}}
	svc = &Service{Ledger: NewMemoryLedger(), Gate: gate}
	if _, err := svc.Unlock(ctx, fall, base, Options{}); err != nil {
		t.Fatalf("price fall: %v", err)
	}
	if fall.maxSeen != 3 {
		t.Fatalf("max_points=%d, want tightened to fresh price 3", fall.maxSeen)
	}

	// Over-cap stale price defers BEFORE any re-check traffic.
	over := &refreshingClient{fakeClient: fakeClient{source: SourceHDHaven,
		res: Result{Link: "l", Status: "ok"}},
		fresh: Candidate{Source: SourceHDHaven, Slug: "r1", Points: 30, NeedsUnlock: true}}
	svc = &Service{Ledger: NewMemoryLedger(), Gate: gate}
	overCand := base
	overCand.Points = 30
	if _, err := svc.Unlock(ctx, over, overCand, Options{}); !errors.As(err, &confirmErr) {
		t.Fatalf("over cap: err=%v", err)
	}
	if over.refreshN != 0 {
		t.Fatal("re-check traffic for already-deferred candidate")
	}
}

// P3-14: HDHaven daily call count is shared across instances
// of the same account (rebuilt clients must not reset it).
func TestHDHavenSharedDailyCap(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"1","points":100}}`)
	}))
	defer srv.Close()
	mk := func() *HDHaven {
		return &HDHaven{BaseURL: srv.URL, AppKey: "k-shared",
			AccessToken: "t-shared", DailyMax: 2}
	}
	if _, err := mk().profile(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := mk().profile(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := mk().profile(ctx, true); err == nil {
		t.Fatal("third instance must hit the shared daily cap")
	}
	// A different account is unaffected.
	other := &HDHaven{BaseURL: srv.URL, AppKey: "k-other",
		AccessToken: "t-other", DailyMax: 2}
	if _, err := other.profile(ctx, true); err != nil {
		t.Fatalf("other account: %v", err)
	}
}
