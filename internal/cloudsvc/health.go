package cloudsvc

// Drive login health for the settings panel (/api/cloud/status
// drive_health). Presence of a credential string is not proof
// of a live login — an expired 115 cookie used to render
// 「已登录」 while archive polling failed every cycle — so the
// panel state comes from an actual probe, judged through the
// shared drives login-health tracker (core/drives/health.go):
//
//   - ok:           probe succeeded (cached ~5m, no re-probe)
//   - expired:      tracker Expired (consecutive auth failures
//     >= drives.LoginHealthExpiredThreshold)
//   - degraded:     one auth failure so far, or a non-auth probe
//     failure （状态待确认）; never rendered as 已登录
//   - unconfigured: no credential stored; no probe is run
//   - unknown:      reserved for a present credential we could
//     not classify (frontend renders 状态待确认）
//
// Auth failures are recorded in the tracker, whose backoff
// (15m -> 30m -> 1h -> 2h) gates status probes: inside the
// backoff window status answers from the snapshot without
// touching upstream. A manual /api/cloud/test always probes.
// Pasting a new credential is detected by fingerprint change
// against the cached entry and resets the streak, so a fresh
// cookie/token is judged immediately instead of waiting out
// the old credential's backoff (QR login resets explicitly).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

const (
	driveHealthOK           = "ok"
	driveHealthExpired      = "expired"
	driveHealthDegraded     = "degraded"
	driveHealthUnconfigured = "unconfigured"
	driveHealthUnknown      = "unknown"
)

// Probe result cache lifetimes. Success is trusted for ~5m;
// a degraded (non-auth) result only briefly, so a transient
// network failure neither hammers upstream on every settings
// refresh nor sticks around. Auth failures are not TTL-cached:
// the tracker backoff is their cache.
const (
	probeOKTTL       = 5 * time.Minute
	probeDegradedTTL = time.Minute
)

// driveHealthView is the wire shape of one drive_health entry.
type driveHealthView struct {
	State               string `json:"state"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	Message             string `json:"message"`
	NextProbeAt         string `json:"next_probe_at,omitempty"`
	LastOKAt            string `json:"last_ok_at,omitempty"`
	// C2/C3: last error + space usage when the probe reports
	// it （光鸭 assets; 115 unknown = 0).
	LastError  string `json:"last_error,omitempty"`
	UsedBytes  int64  `json:"used_bytes,omitempty"`
	TotalBytes int64  `json:"total_bytes,omitempty"`
}

type probeCacheEntry struct {
	view        driveHealthView
	at          time.Time
	ttl         time.Duration
	fingerprint string
}

func driveLabel(drive string) string {
	switch drive {
	case "p115":
		return "115"
	case "guangya":
		return "光鸭"
	}
	return drive
}

func (s *Service) healthClock() time.Time {
	if s.healthNow != nil {
		return s.healthNow()
	}
	return time.Now()
}

func (s *Service) probeLock(drive string) *sync.Mutex {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.probeLocks == nil {
		s.probeLocks = map[string]*sync.Mutex{}
	}
	m, ok := s.probeLocks[drive]
	if !ok {
		m = &sync.Mutex{}
		s.probeLocks[drive] = m
	}
	return m
}

func (s *Service) cachedProbe(drive string) (probeCacheEntry, bool) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	entry, ok := s.probeCache[drive]
	return entry, ok
}

func (s *Service) storeProbe(drive string, entry probeCacheEntry) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.probeCache == nil {
		s.probeCache = map[string]probeCacheEntry{}
	}
	s.probeCache[drive] = entry
}

// clearProbeCache drops the cached probe result for a drive
// (fresh QR login: the next status must probe the new login).
func (s *Service) clearProbeCache(drive string) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	delete(s.probeCache, drive)
}

// credentialFingerprint hashes the stored credential material
// for change detection only; the hash never leaves the process
// and the credential itself is never returned or logged.
func (s *Service) credentialFingerprint(ctx context.Context, drive string) string {
	if s.fingerprintOverride != nil {
		return s.fingerprintOverride(drive)
	}
	if s.settings == nil {
		return ""
	}
	get := func(k string) string {
		v, _ := s.settings.Get(ctx, k, "")
		return strings.TrimSpace(v)
	}
	var parts []string
	switch drive {
	case "p115":
		parts = []string{get("p115_cookie")}
	case "guangya":
		parts = []string{get("guangya_access_token"),
			get("guangya_refresh_token"), get("guangya_session")}
	default:
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func viewFromSnapshot(drive string, snap drives.LoginHealthState) driveHealthView {
	state := driveHealthDegraded
	if snap.Expired {
		state = driveHealthExpired
	}
	msg := strings.TrimSpace(snap.LastError)
	if msg == "" {
		if snap.Expired {
			msg = driveLabel(drive) + " 登录已过期，请重新登录"
		} else {
			msg = driveLabel(drive) + " 登录状态待确认"
		}
	}
	view := driveHealthView{
		State:               state,
		ConsecutiveFailures: snap.Consecutive,
		Message:             msg,
		LastError:           msg,
	}
	if !snap.NextProbe.IsZero() {
		view.NextProbeAt = snap.NextProbe.Format(time.RFC3339)
	}
	if !snap.LastOK.IsZero() {
		view.LastOKAt = snap.LastOK.Format(time.RFC3339)
	}
	return view
}

// driveHealth judges one drive for /api/cloud/status. It
// probes upstream only when there is no fresh cached result
// and the auth-failure backoff has elapsed.
func (s *Service) driveHealth(ctx context.Context, drive string, present bool) driveHealthView {
	_, view := s.probeHealth(ctx, drive, present, false)
	return view
}

// probeHealth is driveHealth plus the raw probe status for the
// manual test endpoint. force (manual test) always probes,
// bypassing cache and backoff, and records the outcome.
func (s *Service) probeHealth(ctx context.Context, drive string, present, force bool) (drives.AccountStatus, driveHealthView) {
	if !present && !force {
		return drives.AccountStatus{},
			driveHealthView{State: driveHealthUnconfigured,
				Message: driveLabel(drive) + " 未设置"}
	}
	lock := s.probeLock(drive)
	lock.Lock()
	defer lock.Unlock()

	now := s.healthClock()
	fingerprint := s.credentialFingerprint(ctx, drive)
	if entry, ok := s.cachedProbe(drive); ok &&
		entry.fingerprint != "" && fingerprint != "" &&
		entry.fingerprint != fingerprint {
		// A different credential was pasted since the last
		// probe: the old streak/backoff says nothing about
		// it. Reset and judge the new one from scratch.
		drives.ResetLoginHealth(drive)
		s.clearProbeCache(drive)
	}
	if present && !force {
		// Stale-while-revalidate: a cached judgement past its
		// TTL answers immediately and refreshes in the
		// background (singleflight per drive), so /api/cloud/
		// status never waits ~1.4s on drive probing when the
		// settings page opens (2026-12-27 「设置打开很慢」).
		// A changed credential fingerprint above already
		// cleared the cache, so a fresh paste still probes
		// synchronously; auth backoff below is untouched.
		if entry, ok := s.cachedProbe(drive); ok &&
			entry.view.State != "" && entry.ttl > 0 &&
			now.Sub(entry.at) >= entry.ttl {
			s.healthMu.Lock()
			if s.healthRefreshing == nil {
				s.healthRefreshing = map[string]bool{}
			}
			start := !s.healthRefreshing[drive]
			if start {
				s.healthRefreshing[drive] = true
			}
			s.healthMu.Unlock()
			if start {
				go func() {
					defer func() {
						s.healthMu.Lock()
						delete(s.healthRefreshing, drive)
						s.healthMu.Unlock()
					}()
					bg, cancel := context.WithTimeout(
						context.Background(), 12*time.Second)
					defer cancel()
					// Re-enter through the probe lock; the
					// refreshed entry is fresh by then or
					// this call probes and records it.
					s.refreshDriveHealth(bg, drive, present)
				}()
			}
			return drives.AccountStatus{}, entry.view
		}
		snap := drives.LoginHealthSnapshot(drive)
		if snap.Consecutive > 0 && !snap.NextProbe.IsZero() &&
			now.Before(snap.NextProbe) {
			// Auth backoff: answer from the snapshot, do
			// not touch upstream. Remember the current
			// fingerprint (failure may have been recorded
			// by archive polling, which has no cache here)
			// so a later credential paste is detected.
			if _, ok := s.cachedProbe(drive); !ok {
				s.storeProbe(drive, probeCacheEntry{
					at: now, fingerprint: fingerprint})
			}
			return drives.AccountStatus{}, viewFromSnapshot(drive, snap)
		}
		if entry, ok := s.cachedProbe(drive); ok && entry.ttl > 0 &&
			now.Sub(entry.at) < entry.ttl {
			return drives.AccountStatus{}, entry.view
		}
	}

	st := s.probeDrive(ctx, drive)
	return st, s.recordProbeResult(drive, st, fingerprint, now)
}

// refreshDriveHealth is the SWR background refresh: it takes
// the per-drive probe lock (waiting out any foreground probe),
// re-checks freshness/fingerprint, then probes and records.
// It must not re-enter probeHealth, whose SWR branch would
// just return the stale view again without probing.
func (s *Service) refreshDriveHealth(ctx context.Context, drive string, present bool) {
	lock := s.probeLock(drive)
	lock.Lock()
	defer lock.Unlock()
	now := s.healthClock()
	fingerprint := s.credentialFingerprint(ctx, drive)
	if entry, ok := s.cachedProbe(drive); ok {
		if entry.fingerprint != "" && fingerprint != "" &&
			entry.fingerprint != fingerprint {
			drives.ResetLoginHealth(drive)
			s.clearProbeCache(drive)
		} else if entry.view.State != "" && entry.ttl > 0 &&
			now.Sub(entry.at) < entry.ttl {
			return // a foreground probe already refreshed it
		}
	}
	if snap := drives.LoginHealthSnapshot(drive); snap.Consecutive > 0 &&
		!snap.NextProbe.IsZero() && now.Before(snap.NextProbe) {
		return // auth backoff still gates upstream
	}
	st := s.probeDrive(ctx, drive)
	s.recordProbeResult(drive, st, fingerprint, now)
}

// recordProbeResult folds one probe outcome into the shared
// tracker + probe cache and returns the panel view. Only
// auth-classified failures (NeedsLogin on a configured drive)
// are recorded as auth failures; network/manual failures are
// degraded and leave the streak untouched.
func (s *Service) recordProbeResult(drive string, st drives.AccountStatus, fingerprint string, now time.Time) driveHealthView {
	switch {
	case st.OK:
		snap := drives.RecordSuccess(drive)
		msg := strings.TrimSpace(st.Message)
		if msg == "" {
			msg = driveLabel(drive) + " 已登录"
		}
		view := driveHealthView{State: driveHealthOK, Message: msg,
			UsedBytes: st.UsedBytes, TotalBytes: st.TotalBytes}
		if !snap.LastOK.IsZero() {
			view.LastOKAt = snap.LastOK.Format(time.RFC3339)
		}
		s.storeProbe(drive, probeCacheEntry{
			view: view, at: now, ttl: probeOKTTL,
			fingerprint: fingerprint})
		return view
	case !st.Configured:
		s.clearProbeCache(drive)
		msg := strings.TrimSpace(st.Message)
		if msg == "" {
			msg = driveLabel(drive) + " 未设置"
		}
		return driveHealthView{State: driveHealthUnconfigured, Message: msg}
	case st.NeedsLogin:
		msg := strings.TrimSpace(st.Message)
		if msg == "" {
			msg = driveLabel(drive) + " 登录已失效，请重新登录"
		}
		snap := drives.RecordAuthFailure(drive, errors.New(msg))
		// ttl 0: the tracker backoff gates re-probes; the
		// entry exists for credential-change detection.
		s.storeProbe(drive, probeCacheEntry{
			at: now, fingerprint: fingerprint})
		return viewFromSnapshot(drive, snap)
	default:
		snap := drives.LoginHealthSnapshot(drive)
		msg := strings.TrimSpace(st.Message)
		if msg == "" {
			msg = driveLabel(drive) + " 状态待确认"
		}
		view := driveHealthView{
			State:               driveHealthDegraded,
			ConsecutiveFailures: snap.Consecutive,
			Message:             msg,
			LastError:           msg,
		}
		if !snap.NextProbe.IsZero() && now.Before(snap.NextProbe) {
			view.NextProbeAt = snap.NextProbe.Format(time.RFC3339)
		}
		if !snap.LastOK.IsZero() {
			view.LastOKAt = snap.LastOK.Format(time.RFC3339)
		}
		s.storeProbe(drive, probeCacheEntry{
			view: view, at: now, ttl: probeDegradedTTL,
			fingerprint: fingerprint})
		return view
	}
}

// probeDrive runs the upstream login probe for p115/guangya
// from the saved credential. Read-only except Guangya
// token-rotation persistence. Never returns credential values.
func (s *Service) probeDrive(ctx context.Context, drive string) drives.AccountStatus {
	if s.probeOverride != nil {
		return s.probeOverride(ctx, drive)
	}
	get := func(k string) string {
		if s.settings == nil {
			return ""
		}
		v, _ := s.settings.Get(ctx, k, "")
		return strings.TrimSpace(v)
	}
	switch drive {
	case "p115":
		st, _ := drives.NewP115(drives.P115Config{
			Cookie: get("p115_cookie"), Bases: s.qrBases}).CheckLogin(ctx)
		return st
	case "guangya":
		access, refresh := get("guangya_access_token"), get("guangya_refresh_token")
		if access == "" && refresh == "" {
			var sess struct {
				AccessToken  string `json:"access_token"`
				RefreshToken string `json:"refresh_token"`
			}
			if json.Unmarshal([]byte(get("guangya_session")), &sess) == nil {
				access, refresh = sess.AccessToken, sess.RefreshToken
			} else if v := get("guangya_session"); v != "" {
				refresh = v
			}
		}
		// Persist rotations: a probe that refreshes must not
		// strand the stored refresh token.
		return drives.NewGuangya(drives.GuangyaConfig{
			AccessToken: access, RefreshToken: refresh, Bases: s.qrBases,
			OnTokens: drives.PersistGuangyaTokens(s.settings, refresh),
		}).Status(ctx)
	}
	return drives.AccountStatus{Message: "未知网盘"}
}

// DriveHealthView is the exported wire shape of one
// drive_health entry (alias of the internal view).
type DriveHealthView = driveHealthView

// CachedDriveHealth returns the last known drive_health for
// 115/光鸭 WITHOUT probing upstream: the probe cache and the
// shared login-health tracker snapshot only. The environment
// check uses this so a read-only diagnostic never spends
// upstream requests (风控) or touches a captcha-gated
// account. A configured drive with no cached judgement yet
// reports degraded/状态待确认 rather than 已登录.
func (s *Service) CachedDriveHealth(ctx context.Context) map[string]DriveHealthView {
	present := s.LoginStatePresent(ctx)
	out := map[string]DriveHealthView{}
	for drive, presentKey := range map[string]string{
		"p115": "p115_cookie", "guangya": "guangya_session",
	} {
		out[drive] = s.cachedDriveHealth(drive, present[presentKey])
	}
	return out
}

func (s *Service) cachedDriveHealth(drive string, present bool) driveHealthView {
	if !present {
		return driveHealthView{State: driveHealthUnconfigured,
			Message: driveLabel(drive) + " 未设置"}
	}
	snap := drives.LoginHealthSnapshot(drive)
	if snap.ManualVerification {
		msg := driveLabel(drive) + " 需要人工安全验证（911），归档源已暂停"
		if !snap.ManualRecheckAt.IsZero() {
			msg += "，下次自动复检 " +
				snap.ManualRecheckAt.Format("01-02 15:04:05")
		}
		return driveHealthView{
			State: driveHealthDegraded, Message: msg,
			ConsecutiveFailures: snap.Consecutive,
		}
	}
	if entry, ok := s.cachedProbe(drive); ok && entry.view.State != "" {
		return entry.view
	}
	if snap.Consecutive > 0 {
		return viewFromSnapshot(drive, snap)
	}
	if !snap.LastOK.IsZero() {
		return driveHealthView{
			State: driveHealthOK,
			Message: driveLabel(drive) + " 已登录（最近探活 " +
				snap.LastOK.Format("01-02 15:04:05") + "）",
			LastOKAt: snap.LastOK.Format(time.RFC3339),
		}
	}
	return driveHealthView{
		State:   driveHealthDegraded,
		Message: driveLabel(drive) + " 登录状态待确认（尚未探活，打开设置页或点测试连接确认）",
	}
}

// ProbeDriveHealth returns probe-judged health for both drives
// (cached/backoff-gated, parallel) for the settings ext-status
// cards (C组). Same judgement as /api/cloud/status.
func (s *Service) ProbeDriveHealth(ctx context.Context) map[string]DriveHealthView {
	present := s.LoginStatePresent(ctx)
	out := map[string]DriveHealthView{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for drive, presentKey := range map[string]string{
		"p115": "p115_cookie", "guangya": "guangya_session",
	} {
		wg.Add(1)
		go func(drive, presentKey string) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			defer cancel()
			view := s.driveHealth(pctx, drive, present[presentKey])
			mu.Lock()
			out[drive] = view
			mu.Unlock()
		}(drive, presentKey)
	}
	wg.Wait()
	return out
}
