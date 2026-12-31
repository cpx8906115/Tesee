package unlock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingClient struct{ hits atomic.Int32 }

func (c *countingClient) Source() string { return SourceHDHaven }
func (c *countingClient) Search(context.Context, SearchQuery) ([]Candidate, error) {
	return nil, nil
}
func (c *countingClient) Unlock(_ context.Context, cand Candidate, _ int) (Result, error) {
	c.hits.Add(1)
	return Result{Link: "https://115.com/s/" + cand.Slug, PanType: "115"}, nil
}
func (c *countingClient) Checkin(context.Context) (CheckinResult, error) {
	return CheckinResult{}, nil
}
func (c *countingClient) Profile(context.Context) (Profile, error) {
	return Profile{}, nil
}

// Daily budget + claim are atomic: N concurrent unlocks with a
// daily cap of 2 spend at most twice, even though every caller
// passes the same stale Usage{Today:0}.
func TestBudgetClaimAtomicConcurrent(t *testing.T) {
	ledger := NewMemoryLedger()
	// HDHavenDirectMaxPoints covers the 5-point candidates:
	// since P1-1 the subscription path obeys the direct cap.
	svc := &Service{Ledger: ledger, Gate: GateConfig{
		AutoUnlock: true, DailyMax: 2, PerRunMax: 10,
		HDHavenDirectMaxPoints: 8, MaxPointsUnlimited: true}}
	client := &countingClient{}
	var wg sync.WaitGroup
	var okCount, gateCount atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := svc.Unlock(context.Background(), client, Candidate{
				Source: SourceHDHaven, Slug: fmt.Sprintf("slug-%d", i),
				Title: "t", NeedsUnlock: true, Points: 5,
			}, Options{Usage: Usage{Today: 0, ThisRun: 0}})
			if err == nil {
				okCount.Add(1)
			} else if errors.Is(err, ErrGateClosed) {
				gateCount.Add(1)
			} else {
				t.Errorf("unexpected err: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 2 || client.hits.Load() != 2 {
		t.Fatalf("ok=%d hits=%d, want 2/2 (daily cap)", okCount.Load(), client.hits.Load())
	}
	if gateCount.Load() != 6 {
		t.Fatalf("gate refusals = %d, want 6", gateCount.Load())
	}
}

// CountSince counts by claimed/updated time: an old failed row
// re-claimed today counts today.
func TestCountSinceByUpdatedAt(t *testing.T) {
	ledger := NewMemoryLedger()
	ctx := context.Background()
	old := time.Now().AddDate(0, 0, -3)
	ledger.rows[ledgerKey(SourceHDHaven, "k")] = Entry{
		Source: SourceHDHaven, ResourceKey: "k", Status: StatusFailed,
		CreatedAt: old, UpdatedAt: old}
	midnight := time.Now().Truncate(24 * time.Hour)
	if n, _ := ledger.CountSince(ctx, midnight); n != 0 {
		t.Fatalf("failed old row counted: %d", n)
	}
	if claimed, _, err := ledger.Claim(ctx, Entry{Source: SourceHDHaven, ResourceKey: "k", Points: 5}); err != nil || !claimed {
		t.Fatalf("reclaim: %v %v", claimed, err)
	}
	if n, _ := ledger.CountSince(ctx, midnight); n != 1 {
		t.Fatalf("re-claimed row not counted today: %d", n)
	}
}

func TestIsSourceRestricted(t *testing.T) {
	for _, err := range []error{
		newError(SourceHDHaven, KindManual, "操作行为异常"),
		newError(SourceHDHaven, KindThrottle, "请求过于频繁"),
		newError(SourceHDHaven, KindAuth, "页面已过期"),
		newError(SourceHDHaven, KindNetwork, "页面过期，请刷新"),
	} {
		if !IsSourceRestricted(err) {
			t.Errorf("not restricted: %v", err)
		}
	}
	for _, err := range []error{
		newError(SourceHDHaven, KindNetwork, "栖影请求失败（HTTP 500）"),
		newError(SourceHDHaven, KindInvalid, "栖影资源不存在"),
		nil,
	} {
		if IsSourceRestricted(err) {
			t.Errorf("wrongly restricted: %v", err)
		}
	}
}

func TestIsCooldownRestrictionNarrow(t *testing.T) {
	if !IsCooldownRestriction(newError(SourceHDHaven, KindManual, "操作行为异常，已暂时限制")) {
		t.Fatal("risk restriction must start cooldown")
	}
	if !IsCooldownRestriction(newError(SourceJying, KindThrottle, "请求过于频繁")) {
		t.Fatal("throttle must start cooldown")
	}
	// Recoverable session states and dead logins must not start a
	// timed cooldown (they have refresh/re-login handling).
	for _, msg := range []string{"抱歉页面过期请刷新页面", "权限不足"} {
		if IsCooldownRestriction(newError(SourceHDHaven, KindManual, msg)) {
			t.Fatalf("%q must not start cooldown", msg)
		}
	}
	if IsCooldownRestriction(newError(SourceHDHaven, KindAuth, "登录已失效")) {
		t.Fatal("auth failure must not start cooldown")
	}
	if IsCooldownRestriction(newError(SourceHDHaven, KindAuth, "令牌已失效，账号受限")) {
		t.Fatal("auth failure must not start cooldown even with restriction wording")
	}
}
