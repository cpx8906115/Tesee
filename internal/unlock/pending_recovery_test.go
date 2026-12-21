package unlock

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// 2026-12-18 新西游历险记: a pending row blocked every re-forward
// behind「已有解锁进行中」even though the freshly resolved
// candidate already showed the owned link. The visible link proves
// the earlier spend landed, so the row must self-recover.
func TestPendingRecoversFromVisibleLink(t *testing.T) {
	ctx := context.Background()
	ledger := NewMemoryLedger()
	if _, _, err := ledger.Claim(ctx, Entry{
		Source: SourceHDHaven, ResourceKey: "slug-pending", Title: "片", Points: 5,
	}); err != nil {
		t.Fatal(err)
	}
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "upstream", Status: "ok"}}
	svc := &Service{Ledger: ledger, Gate: openGate()}
	res, err := svc.Unlock(ctx, client, Candidate{
		Source: SourceHDHaven, Slug: "slug-pending", Title: "片",
		Points: 0, NeedsUnlock: false,
		Link: "https://www.guangyapan.com/s/abc", PanType: "guangya",
	}, Options{Direct: true, Manual: true})
	if err != nil {
		t.Fatalf("pending recovery: %v", err)
	}
	if res.Link != "https://www.guangyapan.com/s/abc" || client.calls.Load() != 0 {
		t.Fatalf("recovered result = %+v calls=%d", res, client.calls.Load())
	}
	e, ok, err := ledger.Get(ctx, SourceHDHaven, "slug-pending")
	if err != nil || !ok || e.Status != StatusUnlocked || e.Link != res.Link {
		t.Fatalf("ledger after recovery = %+v ok=%v err=%v", e, ok, err)
	}
	if e.Points != 5 {
		t.Fatalf("recovered row points = %d, want claimed 5 kept for daily budget", e.Points)
	}
}

// An uncertain upstream outcome leaves the row pending AND records
// why, so the stuck row is diagnosable instead of detail={}.
func TestUncertainUnlockAnnotatesPending(t *testing.T) {
	ctx := context.Background()
	ledger := NewMemoryLedger()
	client := &fakeClient{source: SourceHDHaven,
		err: newError(SourceHDHaven, KindNetwork, "栖影返回了非 JSON 响应（暂时无法确认）")}
	svc := &Service{Ledger: ledger, Gate: openGate()}
	_, err := svc.Unlock(ctx, client, Candidate{
		Source: SourceHDHaven, Slug: "slug-uncertain", Points: 0, NeedsUnlock: true,
	}, Options{Direct: true, Manual: true})
	if !errors.Is(err, ErrUnlockPending) {
		t.Fatalf("want pending, got %v", err)
	}
	e, ok, _ := ledger.Get(ctx, SourceHDHaven, "slug-uncertain")
	if !ok || e.Status != StatusPending || !strings.Contains(e.Error, "非 JSON") {
		t.Fatalf("pending row = %+v, want annotated error", e)
	}
	// The next attempt's pending error surfaces the recorded cause.
	_, err = svc.Unlock(ctx, client, Candidate{
		Source: SourceHDHaven, Slug: "slug-uncertain", Points: 0, NeedsUnlock: true,
	}, Options{Direct: true, Manual: true})
	if err == nil || !strings.Contains(err.Error(), "上次结果：") ||
		!strings.Contains(err.Error(), "非 JSON") {
		t.Fatalf("pending error must surface cause, got %v", err)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("upstream called %d times, want 1", client.calls.Load())
	}
}
