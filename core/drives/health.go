package drives

import (
	"strings"
	"sync"
	"time"
)

// Login health tracking (in-process).
//
// Background pollers (archive watcher, cloud service) used to
// re-probe an expired login every cycle and spam a WARN each
// time, while the panel still showed "已登录" because the
// credential string was non-empty. LoginHealthTracker is the
// shared in-process record of consecutive auth failures per
// drive so every caller agrees on three things:
//
//   - Expired: the login is judged gone (Consecutive >=
//     LoginHealthExpiredThreshold). Panels should show
//     需要重新登录, and regular work should skip the drive.
//     One failure alone is not Expired: a single transient
//     auth-looking response must not flip the panel.
//   - NextProbe / ShouldProbe: after a failure, probes back
//     off 15m -> 30m -> 1h -> 2h (cap) instead of running
//     every poll cycle. Expired does not block probing
//     forever: once NextProbe passes, one probe may run to
//     notice a re-login done elsewhere.
//   - LastOK / LastError: for panel display and diagnostics.
//
// Semantics:
//   - Callers record only auth-classified failures
//     (KindOf(err) == KindAuth, or AccountStatus.NeedsLogin);
//     the tracker trusts the caller and does not re-classify.
//     Network/throttle/unknown errors must NOT be recorded:
//     they say nothing about the login state.
//   - RecordSuccess (any successful authenticated call or
//     probe) clears the failure streak and stamps LastOK.
//   - Reset forgets everything, including LastOK; call it
//     after a fresh login (QR scan / new cookie or token) so
//     the new credential starts clean and probes immediately.
//   - State is process-local and intentionally not persisted:
//     a restart re-probes once, which is cheap and correct.
//
// Drive names are canonicalised (trimmed, lower-cased, and
// "115" maps to "p115") so callers using either spelling share
// one record. Use "p115" / "guangya". An empty name is
// a no-op: Snapshot returns the zero state and ShouldProbe
// returns true.

// LoginHealthExpiredThreshold is the consecutive-auth-failure
// count at which a login is judged expired.
const LoginHealthExpiredThreshold = 2

// loginHealthBackoffs is the probe delay after the 1st, 2nd,
// 3rd, ... consecutive auth failure; the last entry is the cap.
var loginHealthBackoffs = []time.Duration{
	15 * time.Minute,
	30 * time.Minute,
	time.Hour,
	2 * time.Hour,
}

// LoginHealthState is a point-in-time snapshot for one drive.
type LoginHealthState struct {
	Drive string // canonical drive name ("p115" / "guangya")
	// Consecutive is the current streak of auth failures
	// since the last success/reset.
	Consecutive int
	// Expired is Consecutive >= LoginHealthExpiredThreshold:
	// show 需要重新登录 and skip regular work for this drive.
	Expired bool
	// LastError is the most recent auth failure's message
	// ("" after success/reset). Never contains credentials:
	// drive error messages are credential-free by contract.
	LastError string
	// LastFailure is when the most recent auth failure was
	// recorded (zero if none since success/reset).
	LastFailure time.Time
	// NextProbe is the earliest time the next login probe
	// should run (zero = probe immediately).
	NextProbe time.Time
	// LastOK is the last recorded success (zero if none
	// since process start / Reset).
	LastOK time.Time
	// ManualVerification is true while the drive demands a
	// human security check (115 errno 911 / KindManual).
	// This is NOT a dead login: the credential may be fine,
	// a person must complete the captcha in the drive's own
	// web/App UI. Archive polling for the drive pauses
	// until ManualRecheckAt, then one attempt re-judges;
	// any recorded success (poll, manual test, QR re-login
	// via Reset) clears it automatically.
	ManualVerification bool
	// ManualSince is when the current verification demand
	// was first recorded.
	ManualSince time.Time
	// ManualRecheckAt is the earliest time archive polling
	// may try once more (zero when not paused).
	ManualRecheckAt time.Time
	// ManualEpisode identifies the current verification
	// episode (monotonic per drive, survives Reset): alert
	// dedupe is per episode, so a fresh demand after a
	// recovery alerts immediately even inside the window.
	ManualEpisode int64
}

// ManualRecheckInterval is how long archive polling pauses
// after a manual-verification demand before one recheck
// attempt. Hitting a captcha-gated account every poll cycle
// only deepens the risk control; hourly is enough to notice
// the operator completing the check, and a manual
// 测试连接 / QR login clears the pause immediately.
const ManualRecheckInterval = time.Hour

// LoginHealthTracker tracks login health per drive. The zero
// value is not usable; construct with NewLoginHealthTracker.
// All methods are safe for concurrent use.
type LoginHealthTracker struct {
	mu       sync.Mutex
	now      func() time.Time
	states   map[string]*LoginHealthState
	episodes map[string]int64
}

// NewLoginHealthTracker builds a tracker. now supplies the
// clock (tests inject a fake); nil means time.Now.
func NewLoginHealthTracker(now func() time.Time) *LoginHealthTracker {
	if now == nil {
		now = time.Now
	}
	return &LoginHealthTracker{
		now:      now,
		states:   make(map[string]*LoginHealthState),
		episodes: make(map[string]int64),
	}
}

// DefaultLoginHealth is the process-wide tracker shared by the
// archive watcher, cloud service and panel. Prefer it over
// constructing per-caller trackers, which would disagree.
var DefaultLoginHealth = NewLoginHealthTracker(nil)

func canonicalDriveName(drive string) string {
	name := strings.ToLower(strings.TrimSpace(drive))
	if name == "115" {
		return "p115"
	}
	return name
}

// stateLocked returns the mutable record for name, creating it
// on first use. Caller holds t.mu; name must be non-empty.
func (t *LoginHealthTracker) stateLocked(name string) *LoginHealthState {
	st, ok := t.states[name]
	if !ok {
		st = &LoginHealthState{Drive: name}
		t.states[name] = st
	}
	return st
}

func snapshotOf(st *LoginHealthState) LoginHealthState {
	out := *st
	out.Expired = out.Consecutive >= LoginHealthExpiredThreshold
	return out
}

// RecordAuthFailure records one auth-classified failure for
// drive and returns the updated state. The probe backoff grows
// with the streak: 15m, 30m, 1h, then 2h cap. err may be nil
// (e.g. AccountStatus.NeedsLogin with no error value), in
// which case LastError is left unchanged.
func (t *LoginHealthTracker) RecordAuthFailure(drive string, err error) LoginHealthState {
	name := canonicalDriveName(drive)
	if name == "" {
		return LoginHealthState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(name)
	now := t.now()
	st.Consecutive++
	st.LastFailure = now
	if err != nil {
		st.LastError = err.Error()
	}
	idx := st.Consecutive - 1
	if idx >= len(loginHealthBackoffs) {
		idx = len(loginHealthBackoffs) - 1
	}
	st.NextProbe = now.Add(loginHealthBackoffs[idx])
	return snapshotOf(st)
}

// RecordSuccess records a successful authenticated call/probe:
// the failure streak, LastError and probe backoff clear, and
// LastOK is stamped. Returns the updated state.
func (t *LoginHealthTracker) RecordSuccess(drive string) LoginHealthState {
	name := canonicalDriveName(drive)
	if name == "" {
		return LoginHealthState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(name)
	st.Consecutive = 0
	st.LastError = ""
	st.LastFailure = time.Time{}
	st.NextProbe = time.Time{}
	st.ManualVerification = false
	st.ManualSince = time.Time{}
	st.ManualRecheckAt = time.Time{}
	st.LastOK = t.now()
	return snapshotOf(st)
}

// RecordManualVerification marks drive as demanding a human
// security check (115 911) and pauses archive polling until
// the recheck time. Repeated demands keep the original
// ManualSince and push the recheck out by one interval from
// the latest demand. It does not touch the auth-failure
// streak: this is not a dead login.
func (t *LoginHealthTracker) RecordManualVerification(drive string, err error) LoginHealthState {
	name := canonicalDriveName(drive)
	if name == "" {
		return LoginHealthState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(name)
	now := t.now()
	if !st.ManualVerification {
		st.ManualSince = now
		t.episodes[name]++
		st.ManualEpisode = t.episodes[name]
	}
	st.ManualVerification = true
	st.ManualRecheckAt = now.Add(ManualRecheckInterval)
	if err != nil {
		st.LastError = err.Error()
		st.LastFailure = now
	}
	return snapshotOf(st)
}

// ClearManualVerification drops the manual-verification pause
// (operator completed the check and a manual test / QR login
// proved it). RecordSuccess and Reset also clear it.
func (t *LoginHealthTracker) ClearManualVerification(drive string) LoginHealthState {
	name := canonicalDriveName(drive)
	if name == "" {
		return LoginHealthState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(name)
	st.ManualVerification = false
	st.ManualSince = time.Time{}
	st.ManualRecheckAt = time.Time{}
	return snapshotOf(st)
}

// ManualPaused reports whether archive polling for drive is
// currently paused by a manual-verification demand (the
// recheck time has not yet arrived).
func (t *LoginHealthTracker) ManualPaused(drive string) bool {
	st := t.Snapshot(drive)
	return st.ManualVerification && t.now().Before(st.ManualRecheckAt)
}

// Snapshot returns the current state for drive (zero state for
// a drive never recorded). It never creates a record.
func (t *LoginHealthTracker) Snapshot(drive string) LoginHealthState {
	name := canonicalDriveName(drive)
	if name == "" {
		return LoginHealthState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.states[name]
	if !ok {
		return LoginHealthState{Drive: name}
	}
	return snapshotOf(st)
}

// ShouldProbe reports whether a login probe for drive may run
// now: true when there is no failure streak or the backoff
// (NextProbe) has elapsed. Callers that poll on a timer should
// skip the probe (and the WARN) while this is false.
func (t *LoginHealthTracker) ShouldProbe(drive string) bool {
	st := t.Snapshot(drive)
	return st.NextProbe.IsZero() || !t.now().Before(st.NextProbe)
}

// SkipUntil returns the time until which probes for drive
// should be skipped, or the zero time when a probe may run
// now (same condition as ShouldProbe). Useful for log lines
// and panel display ("下次探活 HH:MM").
func (t *LoginHealthTracker) SkipUntil(drive string) time.Time {
	st := t.Snapshot(drive)
	if st.NextProbe.IsZero() || !t.now().Before(st.NextProbe) {
		return time.Time{}
	}
	return st.NextProbe
}

// Reset forgets all state for drive, including LastOK. Call
// after a fresh login succeeds so the new credential is probed
// immediately and judged from a clean streak. Returns the
// zero state for the drive.
func (t *LoginHealthTracker) Reset(drive string) LoginHealthState {
	name := canonicalDriveName(drive)
	if name == "" {
		return LoginHealthState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.states, name)
	return LoginHealthState{Drive: name}
}

// Package-level shortcuts on DefaultLoginHealth, for callers
// that do not need their own tracker instance.

func RecordAuthFailure(drive string, err error) LoginHealthState {
	return DefaultLoginHealth.RecordAuthFailure(drive, err)
}

func RecordSuccess(drive string) LoginHealthState {
	return DefaultLoginHealth.RecordSuccess(drive)
}

func LoginHealthSnapshot(drive string) LoginHealthState {
	return DefaultLoginHealth.Snapshot(drive)
}

func ShouldProbeLogin(drive string) bool {
	return DefaultLoginHealth.ShouldProbe(drive)
}

func ResetLoginHealth(drive string) LoginHealthState {
	return DefaultLoginHealth.Reset(drive)
}

func RecordManualVerification(drive string, err error) LoginHealthState {
	return DefaultLoginHealth.RecordManualVerification(drive, err)
}

func ClearManualVerification(drive string) LoginHealthState {
	return DefaultLoginHealth.ClearManualVerification(drive)
}

// ManualVerificationPaused reports whether archive polling
// for drive is paused by a manual-verification demand.
func ManualVerificationPaused(drive string) bool {
	return DefaultLoginHealth.ManualPaused(drive)
}
