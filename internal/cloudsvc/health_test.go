package cloudsvc

// Drive-health panel tests: probe-judged state, success cache,
// auth backoff (no upstream probe while gated), manual-test
// force probe, degraded non-auth failures, and credential
// paste detection. The upstream probe is injected; no real
// drive, no DB. The shared tracker is process-global, so each
// test resets both drives around itself.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

func resetDriveHealth(t *testing.T) {
	t.Helper()
	drives.ResetLoginHealth("p115")
	drives.ResetLoginHealth("guangya")
	t.Cleanup(func() {
		drives.ResetLoginHealth("p115")
		drives.ResetLoginHealth("guangya")
	})
}

func TestDriveHealthUnconfiguredNoProbe(t *testing.T) {
	resetDriveHealth(t)
	probes := 0
	svc := &Service{probeOverride: func(context.Context, string) drives.AccountStatus {
		probes++
		return drives.AccountStatus{OK: true, Configured: true}
	}}
	view := svc.driveHealth(context.Background(), "p115", false)
	if view.State != driveHealthUnconfigured || probes != 0 {
		t.Fatalf("view=%+v probes=%d, want unconfigured without probe", view, probes)
	}
}

func TestDriveHealthOKCachedFiveMinutes(t *testing.T) {
	resetDriveHealth(t)
	base := time.Date(2026, 12, 19, 17, 0, 0, 0, time.Local)
	var offsetMin atomic.Int64
	var probes atomic.Int64
	svc := &Service{
		healthNow: func() time.Time {
			return base.Add(time.Duration(offsetMin.Load()) * time.Minute)
		},
		probeOverride: func(context.Context, string) drives.AccountStatus {
			probes.Add(1)
			return drives.AccountStatus{OK: true, Configured: true, Message: "115 已登录"}
		},
	}
	ctx := context.Background()
	if view := svc.driveHealth(ctx, "p115", true); view.State != driveHealthOK {
		t.Fatalf("view=%+v, want ok", view)
	}
	offsetMin.Store(4)
	if view := svc.driveHealth(ctx, "p115", true); view.State != driveHealthOK || probes.Load() != 1 {
		t.Fatalf("cached view=%+v probes=%d, want ok from cache", view, probes.Load())
	}
	offsetMin.Store(6) // past the ~5m success cache
	// SWR (2026-12-27): stale judgement answers immediately,
	// the re-probe runs in the background.
	if view := svc.driveHealth(ctx, "p115", true); view.State != driveHealthOK {
		t.Fatalf("view=%+v, want stale ok without blocking", view)
	}
	deadline := time.Now().Add(2 * time.Second)
	for probes.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if probes.Load() != 2 {
		t.Fatalf("probes=%d, want background re-probe after cache expiry", probes.Load())
	}
	if snap := drives.LoginHealthSnapshot("p115"); snap.Consecutive != 0 || snap.LastOK.IsZero() {
		t.Fatalf("snapshot=%+v, want success recorded", snap)
	}
}

// One auth failure is degraded （状态待确认， never 已登录） and
// gates re-probes for the backoff window; a forced manual
// test probes anyway, and the second consecutive failure
// flips the panel to expired.
func TestDriveHealthAuthFailureBackoffAndForce(t *testing.T) {
	resetDriveHealth(t)
	probes := 0
	svc := &Service{probeOverride: func(context.Context, string) drives.AccountStatus {
		probes++
		return drives.AccountStatus{Configured: true, NeedsLogin: true,
			Message: "115 登录已失效，请重新登录"}
	}}
	ctx := context.Background()
	view := svc.driveHealth(ctx, "p115", true)
	if view.State != driveHealthDegraded || view.ConsecutiveFailures != 1 ||
		view.NextProbeAt == "" {
		t.Fatalf("first failure view=%+v, want degraded/1/next_probe_at", view)
	}
	view = svc.driveHealth(ctx, "p115", true)
	if view.State != driveHealthDegraded || probes != 1 {
		t.Fatalf("backoff view=%+v probes=%d, want snapshot without probe", view, probes)
	}
	// Manual test forces a probe inside the backoff window.
	st, view := svc.probeHealth(ctx, "p115", true, true)
	if !st.NeedsLogin || probes != 2 {
		t.Fatalf("forced probe st=%+v probes=%d", st, probes)
	}
	if view.State != driveHealthExpired || view.ConsecutiveFailures != 2 {
		t.Fatalf("second failure view=%+v, want expired/2", view)
	}
	view = svc.driveHealth(ctx, "p115", true)
	if view.State != driveHealthExpired || probes != 2 {
		t.Fatalf("expired backoff view=%+v probes=%d, want no probe", view, probes)
	}
}

// A failure recorded elsewhere (archive polling) is honoured:
// status answers expired from the snapshot without probing.
func TestDriveHealthHonoursExternallyRecordedFailure(t *testing.T) {
	resetDriveHealth(t)
	drives.RecordAuthFailure("guangya", errText("光鸭登录超时，请重新登录"))
	drives.RecordAuthFailure("guangya", errText("光鸭登录超时，请重新登录"))
	probes := 0
	svc := &Service{probeOverride: func(context.Context, string) drives.AccountStatus {
		probes++
		return drives.AccountStatus{OK: true, Configured: true}
	}}
	view := svc.driveHealth(context.Background(), "guangya", true)
	if view.State != driveHealthExpired || view.ConsecutiveFailures != 2 || probes != 0 {
		t.Fatalf("view=%+v probes=%d, want expired from snapshot", view, probes)
	}
}

type errText string

func (e errText) Error() string { return string(e) }

// Non-auth probe failures are degraded, do not touch the auth
// streak, and are cached only briefly.
func TestDriveHealthDegradedNonAuth(t *testing.T) {
	resetDriveHealth(t)
	base := time.Date(2026, 12, 19, 17, 0, 0, 0, time.Local)
	var offsetSec atomic.Int64
	var probes atomic.Int64
	svc := &Service{
		healthNow: func() time.Time {
			return base.Add(time.Duration(offsetSec.Load()) * time.Second)
		},
		probeOverride: func(context.Context, string) drives.AccountStatus {
			probes.Add(1)
			return drives.AccountStatus{Configured: true, NeedsManual: true,
				Message: "115 需要安全验证"}
		},
	}
	ctx := context.Background()
	view := svc.driveHealth(ctx, "p115", true)
	if view.State != driveHealthDegraded || view.ConsecutiveFailures != 0 {
		t.Fatalf("view=%+v, want degraded/0", view)
	}
	if view = svc.driveHealth(ctx, "p115", true); probes.Load() != 1 {
		t.Fatalf("probes=%d, want degraded result briefly cached", probes.Load())
	}
	offsetSec.Store(int64((probeDegradedTTL + time.Second) / time.Second))
	_ = svc.driveHealth(ctx, "p115", true) // SWR: stale now, re-probe in background
	deadline := time.Now().Add(2 * time.Second)
	for probes.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if probes.Load() != 2 {
		t.Fatalf("probes=%d, want re-probe after degraded cache expiry", probes.Load())
	}
	if snap := drives.LoginHealthSnapshot("p115"); snap.Consecutive != 0 {
		t.Fatalf("snapshot=%+v, non-auth failure must not record", snap)
	}
}

// Pasting a new credential (fingerprint change) resets the
// old streak and probes immediately, even inside backoff.
func TestDriveHealthCredentialChangeBypassesBackoff(t *testing.T) {
	resetDriveHealth(t)
	fingerprint := "old-cookie"
	status := drives.AccountStatus{Configured: true, NeedsLogin: true,
		Message: "115 登录已失效，请重新登录"}
	probes := 0
	svc := &Service{
		fingerprintOverride: func(string) string { return fingerprint },
		probeOverride: func(context.Context, string) drives.AccountStatus {
			probes++
			return status
		},
	}
	ctx := context.Background()
	_, _ = svc.probeHealth(ctx, "p115", true, true)
	_, view := svc.probeHealth(ctx, "p115", true, true)
	if view.State != driveHealthExpired {
		t.Fatalf("view=%+v, want expired before paste", view)
	}
	fingerprint = "new-cookie"
	status = drives.AccountStatus{OK: true, Configured: true, Message: "115 已登录"}
	view = svc.driveHealth(ctx, "p115", true)
	if view.State != driveHealthOK || probes != 3 {
		t.Fatalf("view=%+v probes=%d, want immediate probe of new credential", view, probes)
	}
	if snap := drives.LoginHealthSnapshot("p115"); snap.Consecutive != 0 || snap.Expired {
		t.Fatalf("snapshot=%+v, want streak cleared", snap)
	}
}
