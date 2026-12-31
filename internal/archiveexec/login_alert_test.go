package archiveexec

// Login-expiry alert tests: classification, per-source 6h
// dedupe, recovery re-arm, disabled/send-failure handling, and
// the poll list hook. The notifier is a capture stub — no real
// TG send, no real drive.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

type alertCapture struct {
	mu    sync.Mutex
	texts []string
	err   error
}

func (a *alertCapture) notify(_ context.Context, text string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.texts = append(a.texts, text)
	return nil
}

func (a *alertCapture) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.texts)
}

// installAlertCapture wires a capture notifier + fake clock and
// restores globals afterwards.
func installAlertCapture(t *testing.T) (*alertCapture, *time.Time) {
	t.Helper()
	cap := &alertCapture{}
	now := time.Date(2026, 12, 18, 21, 0, 0, 0, time.Local)
	resetLoginAlertState()
	SetLoginAlertNotifier(cap.notify)
	loginAlertMu.Lock()
	oldNow := loginAlertNow
	loginAlertNow = func() time.Time { return now }
	loginAlertMu.Unlock()
	t.Cleanup(func() {
		SetLoginAlertNotifier(nil)
		resetLoginAlertState()
		// Poll list now records into the process-global
		// login-health tracker; never leak a backoff into
		// other tests' cloud lists.
		drives.ResetLoginHealth(DriveP115)
		drives.ResetLoginHealth(DriveGuangya)
		loginAlertMu.Lock()
		loginAlertNow = oldNow
		loginAlertMu.Unlock()
	})
	return cap, &now
}

func TestLoginExpiredClassification(t *testing.T) {
	auth := &drives.Error{Kind: drives.KindAuth, Provider: "115",
		Message: "115 登录已失效，请重新登录"}
	cases := []struct {
		err  error
		want bool
	}{
		{auth, true},
		{errors.New("定位 watch 目录失败（/x）: 115 登录已失效，请重新登录"), true},
		{errors.New("光鸭登录超时，请重新登录"), true},
		{errors.New("光鸭登录已失效，请重新扫码登录"), true},
		{errors.New("115 未登录（p115_cookie 未配置）"), false},
		{errors.New("列举 watch 目录失败: network timeout"), false},
		{&drives.Error{Kind: drives.KindThrottle, Message: "请求过于频繁"}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := isLoginExpiredError(c.err); got != c.want {
			t.Errorf("isLoginExpiredError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestLoginAlertDedupeRecoveryAndRealert(t *testing.T) {
	cap, now := installAlertCapture(t)
	cfg := &config{}
	ctx := context.Background()
	expired115 := errors.New("115 登录已失效，请重新登录")

	cfg.observeLoginError(ctx, DriveP115, expired115)
	cfg.observeLoginError(ctx, DriveP115, expired115) // deduped
	if cap.count() != 1 {
		t.Fatalf("alerts=%d, want 1 (6h dedupe)", cap.count())
	}
	if !strings.Contains(cap.texts[0], "115 登录已失效") ||
		!strings.Contains(cap.texts[0], "网盘账号") {
		t.Fatalf("alert text = %q", cap.texts[0])
	}
	// Other source is independent.
	cfg.observeLoginError(ctx, DriveGuangya,
		errors.New("光鸭登录超时，请重新登录"))
	if cap.count() != 2 {
		t.Fatalf("alerts=%d, want 2 (per-source dedupe)", cap.count())
	}
	// Still dead after 6h: re-alert once.
	*now = now.Add(6*time.Hour + time.Minute)
	cfg.observeLoginError(ctx, DriveP115, expired115)
	if cap.count() != 3 {
		t.Fatalf("alerts=%d, want 3 (re-alert after dedupe window)",
			cap.count())
	}
	// Recovery clears: next expiry alerts immediately.
	cfg.observeLoginOK(DriveP115)
	cfg.observeLoginError(ctx, DriveP115, expired115)
	if cap.count() != 4 {
		t.Fatalf("alerts=%d, want 4 (recovery re-arms)", cap.count())
	}
	// Non-auth / local / unconfigured never alert.
	cfg.observeLoginError(ctx, DriveP115, errors.New("network timeout"))
	cfg.observeLoginError(ctx, DriveLocal, expired115)
	cfg.observeLoginError(ctx, DriveGuangya,
		errors.New("光鸭未登录（guangya token 未配置）"))
	if cap.count() != 4 {
		t.Fatalf("alerts=%d, want still 4", cap.count())
	}
}

func TestLoginAlertDisabledAndSendFailureRetry(t *testing.T) {
	cap, _ := installAlertCapture(t)
	cfg := &config{}
	ctx := context.Background()
	expired := errors.New("115 登录已失效，请重新登录")

	cap.err = ErrLoginAlertDisabled
	cfg.observeLoginError(ctx, DriveP115, expired)
	cap.err = errors.New("tg down")
	cfg.observeLoginError(ctx, DriveP115, expired)
	if cap.count() != 0 {
		t.Fatalf("alerts=%d, want 0", cap.count())
	}
	// Neither disabled nor a failed send marks the dedupe
	// window: the next poll retries and delivers.
	cap.err = nil
	cfg.observeLoginError(ctx, DriveP115, expired)
	if cap.count() != 1 {
		t.Fatalf("alerts=%d, want 1 after retry", cap.count())
	}
}

// stubDrive fails ResolveDirPath with a configurable error;
// ListDir succeeds empty (recovered login shape).
type stubDrive struct {
	cloudDrive
	resolveErr   error
	resolveCalls int
}

func (d *stubDrive) ResolveDirPath(context.Context, string) (string, error) {
	d.resolveCalls++
	if d.resolveErr != nil {
		return "", d.resolveErr
	}
	return "root", nil
}

func (d *stubDrive) ListDir(context.Context, string) ([]drives.Entry, error) {
	return nil, nil
}

// The archive poll list path is the detection point: auth
// failure alerts once and records into login health, cycles
// inside the auth backoff are skipped quietly (no list, no
// error, no WARN spam), a re-login (QR reset) resumes polling,
// and the next failure alerts again.
func TestLoginAlertPollListHook(t *testing.T) {
	cap, _ := installAlertCapture(t)
	drives.ResetLoginHealth(DriveP115)
	drv := &stubDrive{resolveErr: &drives.Error{
		Kind: drives.KindAuth, Provider: "115",
		Message: "115 登录已失效，请重新登录"}}
	cfg := &config{drives: map[string]cloudDrive{DriveP115: drv}}
	src := &taskSource{cfg: cfg, kind: DriveP115,
		task:    Task{WatchDir: "/watch", TargetRoot: "/media/115open/媒体"},
		entries: map[string]drives.Entry{}, dirIndex: map[string]string{}}
	ctx := context.Background()

	if _, err := src.list(ctx); err == nil {
		t.Fatal("list should fail on auth error")
	}
	if snap := drives.LoginHealthSnapshot(DriveP115); snap.Consecutive != 1 {
		t.Fatalf("health=%+v, want 1 recorded auth failure", snap)
	}
	// Backoff: subsequent cycles make no upstream call but
	// fail explicitly (A6: never a silent success), alert
	// still deduped.
	for i := 0; i < 3; i++ {
		obs, err := src.list(ctx)
		if err == nil || obs != nil {
			t.Fatalf("backoff list obs=%v err=%v, want nil,explicit failure", obs, err)
		}
	}
	if drv.resolveCalls != 1 {
		t.Fatalf("resolveCalls=%d, want 1 (no upstream list in backoff)", drv.resolveCalls)
	}
	if cap.count() != 1 {
		t.Fatalf("alerts=%d, want 1 (deduped across polls)", cap.count())
	}
	drv.resolveErr = nil // operator re-logged in (QR login resets health)
	drives.ResetLoginHealth(DriveP115)
	if _, err := src.list(ctx); err != nil {
		t.Fatalf("recovered list err=%v", err)
	}
	if snap := drives.LoginHealthSnapshot(DriveP115); snap.Consecutive != 0 || snap.LastOK.IsZero() {
		t.Fatalf("health=%+v, want success recorded", snap)
	}
	drv.resolveErr = errors.New("115 登录超时，请重新登录")
	if _, err := src.list(ctx); err == nil {
		t.Fatal("list should fail again")
	}
	if cap.count() != 2 {
		t.Fatalf("alerts=%d, want 2 (recovery re-armed)", cap.count())
	}
}

// A non-auth list failure (network etc.) says nothing about
// the login: it is not recorded in login health and does not
// gate the next cycle.
func TestArchivePollNonAuthFailureNotRecorded(t *testing.T) {
	_, _ = installAlertCapture(t)
	drives.ResetLoginHealth(DriveGuangya)
	drv := &stubDrive{resolveErr: errors.New("network timeout")}
	cfg := &config{drives: map[string]cloudDrive{DriveGuangya: drv}}
	src := &taskSource{cfg: cfg, kind: DriveGuangya,
		task:    Task{WatchDir: "/watch", TargetRoot: "/media/光鸭云盘/media"},
		entries: map[string]drives.Entry{}, dirIndex: map[string]string{}}
	ctx := context.Background()

	// Transient network failures degrade to a quiet skip
	// (2026-12-23): no job ERROR for an isolated blip, and no
	// login-health recording / backoff either.
	for i := 0; i < 2; i++ {
		if obs, err := src.list(ctx); err != nil || obs != nil {
			t.Fatalf("transient list obs=%v err=%v, want nil,nil skip", obs, err)
		}
	}
	clearTransientListFailure(DriveGuangya, 0)
	if drv.resolveCalls != 2 {
		t.Fatalf("resolveCalls=%d, want 2 (no backoff for non-auth)", drv.resolveCalls)
	}
	if snap := drives.LoginHealthSnapshot(DriveGuangya); snap.Consecutive != 0 {
		t.Fatalf("health=%+v, non-auth failure must not record", snap)
	}
}

// 115 911 manual verification: distinct alert wording (not a
// dead login), 6h dedupe within the episode, archive poll
// paused without upstream calls, hourly recheck, and a
// successful recheck clears pause + dedupe automatically.
func TestManualVerification911AlertPauseRecovery(t *testing.T) {
	cap, now := installAlertCapture(t)
	drives.ResetLoginHealth(DriveP115)
	manual := &drives.Error{Kind: drives.KindManual, Provider: "115",
		Message: "115 需要安全验证，请在网页完成验证码后重试"}
	drv := &stubDrive{resolveErr: manual}
	cfg := &config{drives: map[string]cloudDrive{DriveP115: drv}}
	src := &taskSource{cfg: cfg, kind: DriveP115,
		task:    Task{WatchDir: "/watch", TargetRoot: "/media/115open/媒体"},
		entries: map[string]drives.Entry{}, dirIndex: map[string]string{}}
	ctx := context.Background()

	if _, err := src.list(ctx); err == nil {
		t.Fatal("list should fail on 911")
	}
	if cap.count() != 1 {
		t.Fatalf("alerts=%d, want 1", cap.count())
	}
	text := cap.texts[0]
	if !strings.Contains(text, "人工安全验证（911）") ||
		!strings.Contains(text, "不是掉登录") ||
		!strings.Contains(text, "归档源已暂停") {
		t.Fatalf("911 alert text = %q", text)
	}
	if strings.Contains(text, "登录已失效，请重新登录（") {
		t.Fatalf("911 alert must differ from login-expiry wording: %q", text)
	}
	// Paused: further cycles make no upstream call but fail
	// explicitly (A6). (The tracker uses the real clock; the
	// pause is 1h, so these immediate cycles are inside it.)
	for i := 0; i < 3; i++ {
		obs, err := src.list(ctx)
		if err == nil || obs != nil {
			t.Fatalf("paused list obs=%v err=%v, want nil,explicit failure", obs, err)
		}
	}
	if drv.resolveCalls != 1 {
		t.Fatalf("resolveCalls=%d, want 1 (paused, no upstream)", drv.resolveCalls)
	}
	snap := drives.LoginHealthSnapshot(DriveP115)
	if !snap.ManualVerification || snap.Consecutive != 0 {
		t.Fatalf("health=%+v, want manual pause without auth streak", snap)
	}
	// Same episode re-observed inside 6h: no second alert.
	cfg.observeLoginError(ctx, DriveP115, manual)
	if cap.count() != 1 {
		t.Fatalf("alerts=%d, want 1 (6h dedupe)", cap.count())
	}
	// Still demanding verification after 6h: re-alert once.
	*now = now.Add(6*time.Hour + time.Minute)
	cfg.observeLoginError(ctx, DriveP115, manual)
	if cap.count() != 2 {
		t.Fatalf("alerts=%d, want 2 (re-alert after dedupe window)", cap.count())
	}
	// Operator completes the check; a successful poll (the
	// hourly recheck, simulated by clearing the pause the
	// way a manual 测试连接 success does) clears everything.
	drv.resolveErr = nil
	drives.ClearManualVerification(DriveP115)
	if _, err := src.list(ctx); err != nil {
		t.Fatalf("recovered list err=%v", err)
	}
	snap = drives.LoginHealthSnapshot(DriveP115)
	if snap.ManualVerification || snap.LastOK.IsZero() {
		t.Fatalf("health=%+v, want pause cleared + success stamped", snap)
	}
	// A fresh 911 episode after recovery alerts immediately,
	// even though the last alert was minutes ago.
	drv.resolveErr = manual
	if _, err := src.list(ctx); err == nil {
		t.Fatal("list should fail on new 911 episode")
	}
	if cap.count() != 3 {
		t.Fatalf("alerts=%d, want 3 (new episode re-alerts)", cap.count())
	}
	drives.ResetLoginHealth(DriveP115)
}
