package archiveexec

// Cloud login-expiry alerting (A-group): when a 115/光鸭 archive
// poll (or cloud archive step) fails because the login session
// died （请重新登录 / 登录超时 / KindAuth), notify the operator
// over TG instead of letting archive polling fail silently in
// the log. Same source dedupes for 6h; a later successful poll
// of that source clears the state, so the next expiry alerts
// immediately again. A still-dead login re-alerts once per 6h.
//
// The TG send itself is injected (SetLoginAlertNotifier) so this
// package does not grow a hard dependency on tgbot wiring beyond
// what postarchive.go already has, and tests never send for real.
//
// Wired in cmd/tesea/main.go (SetLoginAlertNotifier next to the
// other TG hooks): the notifier honours login_alert_enabled and
// tg_notify_enabled (both default on) and returns
// ErrLoginAlertDisabled when either is off, so a disabled alert
// is neither sent nor dedupe-marked. With no notifier installed
// (tests), expiries are only logged (Warn, same 6h dedupe).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

// LoginAlertNotifier delivers one login-expiry alert text
// (cmd wires tgbot.Bot.SendBrief). Returning
// ErrLoginAlertDisabled means "alerts turned off": the expiry
// is not dedupe-marked, so re-enabling alerts on the next poll.
type LoginAlertNotifier func(ctx context.Context, text string) error

// ErrLoginAlertDisabled is returned by the injected notifier
// when login alerts (or TG notify generally) are turned off.
var ErrLoginAlertDisabled = errors.New("login alert disabled")

// loginAlertDedupe is the per-source suppression window.
const loginAlertDedupe = 6 * time.Hour

var (
	loginAlertMu       sync.Mutex
	loginAlertNotifier LoginAlertNotifier
	loginAlertLast     = map[string]time.Time{} // drive kind -> last alert sent
	loginAlertEpisode  = map[string]int64{}     // manual911 key -> last alerted episode
	loginAlertNow      = time.Now               // test seam
)

// SetLoginAlertNotifier installs the process-wide notifier
// (cmd wiring at startup; nil disables sending, expiries are
// still logged with the same dedupe).
func SetLoginAlertNotifier(n LoginAlertNotifier) {
	loginAlertMu.Lock()
	loginAlertNotifier = n
	loginAlertMu.Unlock()
}

// resetLoginAlertState clears dedupe state (tests).
func resetLoginAlertState() {
	loginAlertMu.Lock()
	loginAlertLast = map[string]time.Time{}
	loginAlertEpisode = map[string]int64{}
	loginAlertMu.Unlock()
}

// loginExpiredHints are message fragments that mean the cloud
// login session is dead. KindAuth from core/drives is the
// primary signal; the text check catches wrapped/flattened
// errors (archive Result.Error strings, 登录超时 wording the
// drives hint table does not carry).
var loginExpiredHints = []string{
	"请重新登录", "重新登录", "登录超时", "登录已失效", "登录失效",
	"登录已过期", "请重新扫码", "重新扫码登录", "请扫码登录",
	"未登录，请", "请先登录",
}

// isLoginExpiredText reports whether a flattened error message
// says the login died. "未配置" (no credential supplied at all)
// is not an expiry: the operator never logged in, and alerting
// every poll for an unconfigured drive would be noise.
func isLoginExpiredText(msg string) bool {
	if strings.Contains(msg, "未配置") {
		return false
	}
	for _, h := range loginExpiredHints {
		if strings.Contains(msg, h) {
			return true
		}
	}
	return false
}

// manualVerificationHints are flattened-message fragments
// for a human security check demand (115 errno 911). The
// typed signal is drives.KindManual.
var manualVerificationHints = []string{
	"需要安全验证", "人工安全验证", "完成验证码", "人机验证", "安全验证后重试",
}

// isManualVerificationError reports whether err is a
// manual-verification demand (115 911), which is not a dead
// login and gets its own alert + archive pause.
func isManualVerificationError(err error) bool {
	if err == nil {
		return false
	}
	if drives.KindOf(err) == drives.KindManual {
		return true
	}
	msg := err.Error()
	for _, h := range manualVerificationHints {
		if strings.Contains(msg, h) {
			return true
		}
	}
	return false
}

func isLoginExpiredError(err error) bool {
	if err == nil {
		return false
	}
	if drives.KindOf(err) == drives.KindAuth {
		return true
	}
	return isLoginExpiredText(err.Error())
}

func loginAlertSource(kind string) (label, action string, ok bool) {
	switch kind {
	case DriveP115:
		return "115", "设置→网盘账号→115网盘 扫码/更新登录", true
	case DriveGuangya:
		return "光鸭", "设置→网盘账号→光鸭云盘 扫码登录", true
	}
	return "", "", false
}

// observeLoginError records one cloud failure for a drive kind
// and alerts (deduped per source for 6h) when it is a login
// expiry. Non-auth failures and non-cloud kinds are ignored.
// A failed send does not mark the dedupe window, so the next
// poll retries the alert.
func (c *config) observeLoginError(ctx context.Context, kind string, err error) {
	// 115 911 manual verification first: distinct alert
	// wording (not "登录已失效"), its own 6h dedupe key, and
	// the archive source pauses (drives tracker) until the
	// operator completes the check — one recheck attempt
	// per ManualRecheckInterval, success clears everything.
	if kind == DriveP115 && isManualVerificationError(err) {
		snap := drives.RecordManualVerification(kind, err)
		c.alertManualVerification(ctx, kind, err, snap.ManualEpisode)
		return
	}
	label, action, ok := loginAlertSource(kind)
	if !ok || !isLoginExpiredError(err) {
		return
	}
	now := loginAlertNow()
	loginAlertMu.Lock()
	if last, seen := loginAlertLast[kind]; seen &&
		now.Sub(last) < loginAlertDedupe {
		loginAlertMu.Unlock()
		return
	}
	// Claim the window before sending so concurrent polls of
	// the same source cannot double-alert; released below if
	// the send fails or alerts are disabled.
	loginAlertLast[kind] = now
	notifier := loginAlertNotifier
	loginAlertMu.Unlock()

	detail := strings.TrimSpace(err.Error())
	if r := []rune(detail); len(r) > 200 {
		detail = string(r[:200]) + "…"
	}
	text := fmt.Sprintf(
		"⚠️ %s 登录已失效，请重新登录（%s）。\n归档轮询已受影响，恢复前同源告警 6 小时内不重复。\n错误：%s",
		label, action, detail)
	if notifier == nil {
		c.log().Warn("cloud login expired; TG login alert not wired",
			"drive", label, "err", err)
		return
	}
	if sendErr := notifier(ctx, text); sendErr != nil {
		loginAlertMu.Lock()
		if loginAlertLast[kind].Equal(now) {
			delete(loginAlertLast, kind)
		}
		loginAlertMu.Unlock()
		if !errors.Is(sendErr, ErrLoginAlertDisabled) {
			c.log().Warn("cloud login alert send failed",
				"drive", label, "err", sendErr)
		}
		return
	}
	c.log().Warn("cloud login expired; TG alert sent",
		"drive", label, "err", err)
}

// alertManualVerification sends the 115 911 alert, deduped
// per source for 6h under its own key so it neither
// suppresses nor is suppressed by a login-expiry alert.
func (c *config) alertManualVerification(ctx context.Context, kind string, err error, episode int64) {
	key := kind + ":manual911"
	now := loginAlertNow()
	loginAlertMu.Lock()
	// Dedupe within one episode: a new episode (the pause
	// was cleared by a recovery in between) alerts
	// immediately even inside the 6h window.
	if last, seen := loginAlertLast[key]; seen &&
		now.Sub(last) < loginAlertDedupe &&
		loginAlertEpisode[key] == episode {
		loginAlertMu.Unlock()
		return
	}
	loginAlertLast[key] = now
	loginAlertEpisode[key] = episode
	notifier := loginAlertNotifier
	loginAlertMu.Unlock()

	detail := strings.TrimSpace(err.Error())
	if r := []rune(detail); len(r) > 200 {
		detail = string(r[:200]) + "…"
	}
	text := fmt.Sprintf(
		"🛑 115 需要人工安全验证（911），不是掉登录：请在 115 网页/App 完成验证码/安全验证。\n115 归档源已暂停轮询，完成后每小时自动复检一次并自动恢复（也可在 设置→网盘账号→115网盘 点「测试连接」立即恢复）；同源告警 6 小时内不重复。\n错误：%s",
		detail)
	if notifier == nil {
		c.log().Warn("115 manual verification required; TG alert not wired",
			"err", err)
		return
	}
	if sendErr := notifier(ctx, text); sendErr != nil {
		loginAlertMu.Lock()
		if loginAlertLast[key].Equal(now) {
			delete(loginAlertLast, key)
			delete(loginAlertEpisode, key)
		}
		loginAlertMu.Unlock()
		if !errors.Is(sendErr, ErrLoginAlertDisabled) {
			c.log().Warn("115 manual verification alert send failed",
				"err", sendErr)
		}
		return
	}
	c.log().Warn("115 manual verification required; TG alert sent, archive source paused",
		"err", err)
}

// observeLoginOK clears a source's alert state after a
// successful cloud operation, so a later expiry alerts again
// without waiting out the dedupe window.
func (c *config) observeLoginOK(kind string) {
	if _, _, ok := loginAlertSource(kind); !ok {
		return
	}
	drives.ClearManualVerification(kind)
	loginAlertMu.Lock()
	_, wasAlerted := loginAlertLast[kind]
	_, wasManual := loginAlertLast[kind+":manual911"]
	delete(loginAlertLast, kind)
	delete(loginAlertLast, kind+":manual911")
	loginAlertMu.Unlock()
	wasAlerted = wasAlerted || wasManual
	if wasAlerted {
		c.log().Info("cloud login recovered; login alert state cleared",
			"drive", kind)
	}
}
