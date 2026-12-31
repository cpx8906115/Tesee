package settingsapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/unlock"
)

// Only explicit auth is expired; throttle/network are unknown
// (2026-12-27: 聚影 key worked while the card said 已过期）.
func TestProfileErrResultKinds(t *testing.T) {
	mk := func(kind unlock.Kind, msg string) error {
		return &unlock.Error{Kind: kind, Message: msg, Provider: "x"}
	}
	if r := profileErrResult("HDHaven",
		mk(unlock.KindAuth, "令牌已失效")); r.State != "expired" {
		t.Fatalf("auth state=%s", r.State)
	}
	if r := profileErrResult("聚影",
		mk(unlock.KindThrottle, "已暂停")); r.State != "unknown" ||
		!strings.Contains(r.Message, "限流") {
		t.Fatalf("throttle result=%+v", r)
	}
	if r := profileErrResult("聚影",
		mk(unlock.KindNetwork, "超时")); r.State != "unknown" {
		t.Fatalf("network state=%s", r.State)
	}
	if r := profileErrResult("聚影",
		errors.New("boom")); r.State != "unknown" {
		t.Fatalf("unknown state=%s", r.State)
	}
}

// SWR (2026-12-27 「设置打开很慢」): a stale cached judgement
// answers immediately (no 6s 聚影 probe on the settings first
// paint) and refreshes in the background; a cold cache still
// probes synchronously so first-ever status is real.
func TestProbeSWRStaleAnswersImmediately(t *testing.T) {
	kind := "swr-test"
	extProbeCache.mu.Lock()
	delete(extProbeCache.m, kind)
	extProbeCache.mu.Unlock()
	t.Cleanup(func() {
		extProbeCache.mu.Lock()
		delete(extProbeCache.m, kind)
		extProbeCache.mu.Unlock()
	})
	runs := 0
	run := func(ctx context.Context) probeResult {
		runs++
		return probeResult{OK: true, State: "ok", Message: "v1"}
	}
	// Cold: synchronous probe.
	res, _ := probeSWR(context.Background(), kind, run)
	if res.Message != "v1" || runs != 1 {
		t.Fatalf("cold res=%+v runs=%d, want synchronous v1", res, runs)
	}
	// Age the entry past the ok TTL; next read must return the
	// stale v1 at once while the background refresh lands v2.
	extProbeCache.mu.Lock()
	extProbeCache.m[kind].at = time.Now().Add(-10 * time.Minute)
	extProbeCache.mu.Unlock()
	run2 := func(ctx context.Context) probeResult {
		return probeResult{OK: true, State: "ok", Message: "v2"}
	}
	start := time.Now()
	res, at := probeSWR(context.Background(), kind, run2)
	if res.Message != "v1" {
		t.Fatalf("stale res=%+v, want stale v1 immediately", res)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("stale read blocked %v", time.Since(start))
	}
	if time.Since(at) < 9*time.Minute {
		t.Fatalf("checked_at=%v, want honest stale probe time", at)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		res, _ = probeSWR(context.Background(), kind, run2)
		if res.Message == "v2" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("background refresh never landed, res=%+v", res)
}
