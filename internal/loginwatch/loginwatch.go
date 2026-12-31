// Package loginwatch sends the new-IP login TG reminder (G):
// a successful login from an IP never recorded for that user
// notifies the operator over the existing TG notify path
// (tgbot.Bot.Notify, wired in cmd/tesea/main.go).
//
// IP source is the direct peer only (loginlimit.ClientIP),
// exactly like the failed-login limiter: X-Forwarded-For /
// X-Real-IP are never trusted, since a spoofed header could
// forge a "known" IP to suppress the alert (or frame another
// address). Behind a reverse proxy every login therefore
// appears as the proxy's IP — same口径 as the limiter in this
// direct-port deployment.
//
// Semantics (store.RecordLoginIP does the atomic accounting):
// the user's first-ever recorded login seeds the seen set
// silently (also the first login after the v56 upgrade, which
// has no IP history); later new IPs alert at most once per
// user per Cooldown, with cooldown-deferred alerts delivered
// on a later login instead of dropped; the seen set is capped
// and age-pruned. The managed guest account is recorded but
// never alerts (shared by design — alerting would spam).
// Switches: new_ip_login_alert_enabled and the tg_notify_enabled
// master, both default on; while off, logins still record and
// are marked accounted so re-enabling bursts no backlog.
//
// The hook never blocks or fails a login: Hook() runs Observe
// on a goroutine with a detached, time-bounded context, and
// every failure degrades to a log line. The message carries
// username/IP/surface/UA/time only — never password or token.
package loginwatch

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/cpx8906115/Tesee/core/auth"
	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/loginlimit"
	"github.com/cpx8906115/Tesee/internal/store"
)

// KeyEnabled is the settings switch for this reminder.
const KeyEnabled = "new_ip_login_alert_enabled"

const (
	// DefaultCooldown bounds alerts per user: IP rotation
	// (mobile networks, guest-style sharing, an attacker with
	// the password) must not turn into a TG flood. Deferred
	// alerts are delivered by a later login, not dropped.
	DefaultCooldown = time.Hour
	// DefaultMaxAge prunes IPs unseen this long; returning
	// from one alerts again as a new IP.
	DefaultMaxAge = 180 * 24 * time.Hour
	// DefaultMaxPerUser caps the seen set per user.
	DefaultMaxPerUser = 50
	// sendRetryCooldown spaces claim retries after a failed
	// send, so a dead TG path is not hammered per login. The
	// claim itself is released, so the alert is not lost.
	sendRetryCooldown = 15 * time.Minute
	observeTimeout    = 20 * time.Second
)

// Recorder is the persistence surface (*store.Store satisfies
// it; tests fake it).
type Recorder interface {
	RecordLoginIP(ctx context.Context, userID int64, ip, surface string,
		now time.Time, cooldown, maxAge time.Duration, maxPerUser int,
		suppress, deferClaim bool) (store.LoginIPOutcome, error)
	ReleaseLoginIPClaim(ctx context.Context, userID int64, ip string,
		claimedAt time.Time) error
}

// Settings is the settings read surface (*store.Settings
// satisfies it).
type Settings interface {
	GetMany(ctx context.Context, keys []string) (map[string]string, error)
}

// NotifyFunc delivers one alert (title + text) over TG.
type NotifyFunc func(ctx context.Context, title, text string) error

// Watcher bundles the reminder's dependencies. Zero-value
// Cooldown/MaxAge/MaxPerUser take the defaults above.
type Watcher struct {
	Store    Recorder
	Settings Settings
	Notify   NotifyFunc
	Logger   *slog.Logger
	Now      func() time.Time

	Cooldown   time.Duration
	MaxAge     time.Duration
	MaxPerUser int

	mu         sync.Mutex
	retryAfter map[int64]time.Time // userID -> earliest send retry
}

func (w *Watcher) log() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) cooldown() time.Duration {
	if w.Cooldown > 0 {
		return w.Cooldown
	}
	return DefaultCooldown
}

func (w *Watcher) maxAge() time.Duration {
	if w.MaxAge > 0 {
		return w.MaxAge
	}
	return DefaultMaxAge
}

func (w *Watcher) maxPerUser() int {
	if w.MaxPerUser > 0 {
		return w.MaxPerUser
	}
	return DefaultMaxPerUser
}

// Hook returns the login-success callback wired into the web
// auth service, the Emby endpoint and the Navidrome login.
// It captures what it needs and observes asynchronously, so
// recording/TG latency never delays the login response.
func (w *Watcher) Hook() func(r *http.Request, u *auth.User, surface string) {
	return func(r *http.Request, u *auth.User, surface string) {
		if w == nil || r == nil || u == nil {
			return
		}
		// Clone: the goroutine outlives the handler.
		req := r.Clone(context.WithoutCancel(r.Context()))
		user := *u
		go func() {
			ctx, cancel := context.WithTimeout(req.Context(), observeTimeout)
			defer cancel()
			w.Observe(ctx, req, &user, surface)
		}()
	}
}

// Observe records one successful login and sends the alert if
// one is due. Synchronous; Hook wraps it for production.
func (w *Watcher) Observe(ctx context.Context, r *http.Request,
	u *auth.User, surface string) {
	if w == nil || w.Store == nil || r == nil || u == nil {
		return
	}
	ip := NormalizeIP(loginlimit.ClientIP(r))
	if ip == "" {
		// No parseable peer address (synthetic requests):
		// nothing trustworthy to record or alert on.
		return
	}
	now := w.now()
	suppress := w.suppressed(ctx, u)

	// A recently failed send defers re-claiming, so logins
	// do not hammer a dead TG path; the alert stays pending
	// and a post-cooldown login delivers it.
	deferClaim := !suppress && w.sendCooling(u.ID, now)

	out, err := w.Store.RecordLoginIP(ctx, u.ID, ip, surface, now,
		w.cooldown(), w.maxAge(), w.maxPerUser(), suppress, deferClaim)
	if err != nil {
		w.log().Warn("loginwatch: record login ip", "err", err,
			"user", u.Username)
		return
	}
	if !out.Notify {
		return
	}
	if w.Notify == nil {
		w.release(ctx, u, ip, out.ClaimedAt)
		return
	}
	text := formatAlert(u.Username, ip, surface, r.UserAgent(),
		now, out.FirstSeenAt)
	if err := w.Notify(ctx, "新 IP 登录", text); err != nil {
		w.log().Warn("loginwatch: send new-ip alert", "err", err,
			"user", u.Username, "ip", ip)
		w.mu.Lock()
		if w.retryAfter == nil {
			w.retryAfter = map[int64]time.Time{}
		}
		w.retryAfter[u.ID] = now.Add(sendRetryCooldown)
		w.mu.Unlock()
		w.release(ctx, u, ip, out.ClaimedAt)
		return
	}
	w.log().Info("loginwatch: new-ip login alert sent",
		"user", u.Username, "ip", ip, "surface", surface)
}

func (w *Watcher) release(ctx context.Context, u *auth.User,
	ip string, claimedAt time.Time) {
	if err := w.Store.ReleaseLoginIPClaim(ctx, u.ID, ip, claimedAt); err != nil {
		w.log().Warn("loginwatch: release alert claim", "err", err,
			"user", u.Username, "ip", ip)
	}
}

func (w *Watcher) sendCooling(userID int64, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	until, ok := w.retryAfter[userID]
	if !ok {
		return false
	}
	if now.Before(until) {
		return true
	}
	delete(w.retryAfter, userID)
	return false
}

// suppressed reports whether alerts are off for this login:
// feature switch, TG master switch, or the managed guest
// account. Settings read failure suppresses (fail quiet: a
// broken settings read must not spam, and the login is still
// recorded + accounted). Nil Settings = enabled (tests).
func (w *Watcher) suppressed(ctx context.Context, u *auth.User) bool {
	if w.Settings == nil {
		return false
	}
	vals, err := w.Settings.GetMany(ctx, []string{
		KeyEnabled, "tg_notify_enabled", "guest_enabled", "guest_username"})
	if err != nil {
		w.log().Warn("loginwatch: read settings", "err", err)
		return true
	}
	if !boolx.Parse(vals[KeyEnabled], true) ||
		!boolx.Parse(vals["tg_notify_enabled"], true) {
		return true
	}
	if !u.IsAdmin && boolx.Parse(vals["guest_enabled"], false) {
		name := strings.TrimSpace(vals["guest_username"])
		if name == "" {
			name = auth.DefaultGuestUsername
		}
		if u.Username == name {
			return true
		}
	}
	return false
}

// NormalizeIP canonicalizes a peer address for storage:
// IPv4-in-IPv6 collapses to IPv4, zones are dropped, and
// anything unparseable yields "" (caller skips).
func NormalizeIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexByte(raw, '%'); i >= 0 {
		raw = raw[:i]
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.String()
}

// formatAlert renders the TG text. Username/UA are
// attacker-influenced: control characters (incl. newlines
// that could forge extra lines) are stripped and lengths
// capped. No password/token ever reaches here.
func formatAlert(username, ip, surface, userAgent string,
	now, firstSeen time.Time) string {
	var b strings.Builder
	b.WriteString("🔐 新 IP 登录提醒\n")
	fmt.Fprintf(&b, "账号：%s\n", sanitize(username, 64))
	fmt.Fprintf(&b, "IP：%s\n", ip)
	if surface != "" {
		fmt.Fprintf(&b, "入口：%s\n", sanitize(surface, 64))
	}
	if ua := sanitize(userAgent, 120); ua != "" {
		fmt.Fprintf(&b, "设备：%s\n", ua)
	}
	fmt.Fprintf(&b, "时间：%s\n", now.Format("2006-01-02 15:04:05"))
	// Cooldown-deferred delivery: say when the IP first
	// appeared so the operator can judge the delay.
	if !firstSeen.IsZero() && now.Sub(firstSeen) > 5*time.Minute {
		fmt.Fprintf(&b, "该 IP 首次出现：%s（提醒因防刷屏冷却延迟）\n",
			firstSeen.Format("2006-01-02 15:04:05"))
	}
	b.WriteString("如非本人操作，请尽快修改密码并检查登录会话。")
	return b.String()
}

func sanitize(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxRunes {
		s = string(r[:maxRunes]) + "…"
	}
	return s
}
