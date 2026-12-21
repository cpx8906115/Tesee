package unlock

// Regression tests for the 2026-12-17 audit fixes: price-unknown
// ledger counting, unparsable prices, ledger status guards, and
// non-idempotent unlock POSTs never auto-retried.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A confirmed price-unknown unlock whose measured cost is
// unavailable must still Complete with points>0, or CountSince
// stops counting it and the daily cap is bypassed.
func TestPriceUnknownCompleteCountsDaily(t *testing.T) {
	ctx := context.Background()
	ledger := NewMemoryLedger()
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "l", Status: "ok"}}
	svc := &Service{Ledger: ledger, Gate: openGate()}
	cand := Candidate{Source: SourceHDHaven, Slug: "u-count", Title: "片",
		Points: 0, NeedsUnlock: true, PriceUnknown: true}
	if _, err := svc.Unlock(ctx, client, cand,
		Options{Direct: true, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	entry, ok, err := ledger.Get(ctx, SourceHDHaven, cand.ResourceKey())
	if err != nil || !ok || entry.Points <= 0 {
		t.Fatalf("completed entry points=%d ok=%v err=%v, want >0", entry.Points, ok, err)
	}
	n, err := ledger.CountSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("CountSince=%d err=%v, want 1", n, err)
	}
	// already_owned genuinely costs 0 and must not count.
	ledger2 := NewMemoryLedger()
	client2 := &fakeClient{source: SourceHDHaven,
		res: Result{Link: "l2", Status: "already_owned"}}
	svc2 := &Service{Ledger: ledger2, Gate: openGate()}
	cand2 := Candidate{Source: SourceHDHaven, Slug: "u-owned", Title: "片",
		Points: 5, NeedsUnlock: true}
	if _, err := svc2.Unlock(ctx, client2, cand2, Options{Direct: true, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if n, _ := ledger2.CountSince(ctx, time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("already_owned CountSince=%d, want 0", n)
	}
}

// An unparsable price field is unknown, never free 0.
func TestFirstIntKnownUnparsable(t *testing.T) {
	cases := []struct {
		m    map[string]any
		want int
		ok   bool
	}{
		{map[string]any{"points": float64(0)}, 0, true},
		{map[string]any{"points": "0"}, 0, true},
		{map[string]any{"points": float64(5)}, 5, true},
		{map[string]any{"points": "abc"}, 0, false},
		{map[string]any{"points": true}, 0, false},
		{map[string]any{"points": float64(-3)}, 0, false},
		{map[string]any{"points": 2.5}, 0, false},
		{map[string]any{"points": nil}, 0, false},
		{map[string]any{"points": map[string]any{"x": 1}}, 0, false},
		// Later parsable key wins over earlier unparsable one.
		{map[string]any{"unlock_points": "?", "points": float64(7)}, 7, true},
		{map[string]any{}, 0, false},
	}
	for i, tc := range cases {
		got, ok := firstIntKnown(tc.m, "unlock_points", "points")
		if got != tc.want || ok != tc.ok {
			t.Errorf("case %d: got (%d,%v) want (%d,%v)", i, got, ok, tc.want, tc.ok)
		}
	}
}

// Complete/Fail only move pending rows; terminal rows never flip,
// and idempotent repeats of the same outcome stay success.
func TestLedgerStatusGuards(t *testing.T) {
	ctx := context.Background()
	ledger := NewMemoryLedger()
	claim := func(key string) {
		t.Helper()
		ok, _, err := ledger.Claim(ctx, Entry{Source: "s", ResourceKey: key, Points: 5})
		if err != nil || !ok {
			t.Fatalf("claim %s: ok=%v err=%v", key, ok, err)
		}
	}
	claim("a")
	if err := ledger.Complete(ctx, "s", "a", Result{Link: "l", PointsCost: 5}, 5); err != nil {
		t.Fatal(err)
	}
	// Late Fail must not flip unlocked -> failed.
	if err := ledger.Fail(ctx, "s", "a", "late"); !errors.Is(err, ErrLedgerStateConflict) {
		t.Fatalf("fail after complete: %v", err)
	}
	if e, _, _ := ledger.Get(ctx, "s", "a"); e.Status != StatusUnlocked || e.Link != "l" {
		t.Fatalf("unlocked row flipped: %+v", e)
	}
	// Idempotent Complete repeat (same link) is success.
	if err := ledger.Complete(ctx, "s", "a", Result{Link: "l", PointsCost: 5}, 5); err != nil {
		t.Fatalf("idempotent complete: %v", err)
	}
	// Complete with a different link on a terminal row conflicts.
	if err := ledger.Complete(ctx, "s", "a", Result{Link: "other"}, 5); !errors.Is(err, ErrLedgerStateConflict) {
		t.Fatalf("complete other link: %v", err)
	}
	claim("b")
	if err := ledger.Fail(ctx, "s", "b", "boom"); err != nil {
		t.Fatal(err)
	}
	// Late Complete must not resurrect a failed row.
	if err := ledger.Complete(ctx, "s", "b", Result{Link: "l"}, 5); !errors.Is(err, ErrLedgerStateConflict) {
		t.Fatalf("complete after fail: %v", err)
	}
	if err := ledger.Fail(ctx, "s", "b", "boom again"); err != nil {
		t.Fatalf("idempotent fail: %v", err)
	}
	// Missing row conflicts instead of silently creating one.
	if err := ledger.Complete(ctx, "s", "ghost", Result{Link: "l"}, 5); !errors.Is(err, ErrLedgerStateConflict) {
		t.Fatalf("complete ghost: %v", err)
	}
	if err := ledger.Fail(ctx, "s", "ghost", "x"); !errors.Is(err, ErrLedgerStateConflict) {
		t.Fatalf("fail ghost: %v", err)
	}
}

// The HDHaven unlock POST is sent exactly once on transport
// failure and on 429 (non-idempotent spend).
func TestHDHavenUnlockNoAutoRetry(t *testing.T) {
	for _, mode := range []string{"429", "hangup"} {
		var unlockHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/me":
				fmt.Fprint(w, `{"data":{"id":"1","points":100}}`)
			case strings.HasSuffix(r.URL.Path, "/unlock"):
				unlockHits.Add(1)
				if mode == "429" {
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprint(w, `{"code":"RATE_LIMITED","message":"slow down"}`)
					return
				}
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						conn.Close()
					}
				}
			default:
				w.WriteHeader(404)
			}
		}))
		c := &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
		cand := Candidate{Source: SourceHDHaven, Slug: "0123456789abcdef0123456789abcdef",
			PanType: "115", Points: 5, NeedsUnlock: true}
		_, err := c.Unlock(context.Background(), cand, 5)
		srv.Close()
		if err == nil {
			t.Fatalf("%s: unlock unexpectedly succeeded", mode)
		}
		if n := unlockHits.Load(); n != 1 {
			t.Fatalf("%s: unlock POST sent %d times, want exactly 1", mode, n)
		}
	}
}
