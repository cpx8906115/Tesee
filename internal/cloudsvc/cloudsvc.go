// Package cloudsvc wires cloud features (drives/unlock/archive)
// into the admin API. Write paths are OFF by default during parallel
// running with Tesee (setting cloud_write_enabled, default "0"):
// unlock/transfer/archive/qB-upload endpoints refuse to execute until
// the operator flips the switch at cutover, preventing double-spend of
// points and double transfers. Read-only status is always available.
package cloudsvc

import (
	"context"
	"encoding/json"
	"github.com/cpx8906115/Tesee/core/logx"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// Setting keys (secrets stored encrypted via store.Settings).
const (
	KeyWriteEnabled     = "cloud_write_enabled"
	KeyAutoUnlock       = "auto_unlock"
	KeyUnlockDailyMax   = "unlock_daily_max"
	KeyUnlockMaxPerRun  = "unlock_max_per_run"
	KeyHDHavenMaxPoints = "hdhaven_direct_max_points"
	KeyQBArchiveEnabled = "qb_archive_enabled"
)

// SecretKeys are login-state settings, encrypted at rest, never listed.
// Several services keep their login state under more than one key
// (Guangya access/refresh pair vs legacy session JSON); presence is
// reported per service by LoginStatePresent, never per raw key.
var SecretKeys = []string{
	"p115_cookie",
	"guangya_session", "guangya_access_token", "guangya_refresh_token",
	"hdhaven_access_token", "hdhaven_app_key",
	"jying_token", "jying_api_key",
	"qb_url", "qb_username", "qb_password",
	"tg_bot_token", "tmdb_api_key", "opensubtitles_api_key",
	"ai_api_key",
}

// LoginStatePresent reports, per service, whether a usable login
// state is stored. Keys are the canonical service names the admin
// UI renders (settings extension status, rapid account tab); a service counts
// as present when any of its credential keys holds a value.
// Presence only: no secret is decrypted or returned.
func (s *Service) LoginStatePresent(ctx context.Context) map[string]bool {
	raw, _ := s.settings.PresentMany(ctx, append(append([]string{}, SecretKeys...), "ai_base_url", "ai_model"))
	anyOf := func(keys ...string) bool {
		for _, k := range keys {
			if raw[k] {
				return true
			}
		}
		return false
	}
	return map[string]bool{
		"p115_cookie": raw["p115_cookie"],
		"guangya_session": anyOf("guangya_session",
			"guangya_access_token", "guangya_refresh_token"),
		"hdhaven":       raw["hdhaven_access_token"],
		"jying":         anyOf("jying_token", "jying_api_key"),
		"qb":            raw["qb_url"] && anyOf("qb_username", "qb_password"),
		"tg":            raw["tg_bot_token"],
		"tmdb":          raw["tmdb_api_key"],
		"opensubtitles": raw["opensubtitles_api_key"],
		"ai":            raw["ai_base_url"] && raw["ai_model"], // key optional (local Ollama)
	}
}

type Service struct {
	st       *store.Store
	settings *store.Settings

	// 115 QR login sessions (p115_qr.go); qrBases overrides the
	// 115 hosts in tests.
	qrMu               sync.Mutex
	qrSessions         map[string]*p115QRSession
	guangyaQRSessions  map[string]*guangyaQRSession
	guangyaSMSSessions map[string]*guangyaSMSSession
	guangyaSMSLastSend time.Time
	p115PhoneSessions  map[string]*p115PhoneSession
	qrBases            map[string]string

	// Drive login-health probe cache (health.go).
	healthMu         sync.Mutex
	probeCache       map[string]probeCacheEntry
	probeLocks       map[string]*sync.Mutex
	healthRefreshing map[string]bool // SWR background refresh in flight
	// Test seams: probeOverride replaces the upstream probe,
	// fingerprintOverride the credential fingerprint,
	// healthNow the cache clock.
	probeOverride       func(ctx context.Context, drive string) drives.AccountStatus
	fingerprintOverride func(drive string) string
	healthNow           func() time.Time
}

func New(st *store.Store, settings *store.Settings) *Service {
	return &Service{st: st, settings: settings}
}

// WriteEnabled reports whether cloud write paths may execute.
// Default false: parallel period, Tesee executes writes.
func (s *Service) WriteEnabled(ctx context.Context) bool {
	v, _ := s.settings.Get(ctx, KeyWriteEnabled, "0")
	return boolx.Parse(v, false)
}

// Gates mirrors Tesee semantics: auto_unlock off, or daily/per-run
// max == 0, pauses unlocking (manual included). 0 never means unlimited.
type Gates struct {
	WriteEnabled     bool `json:"write_enabled"`
	AutoUnlock       bool `json:"auto_unlock"`
	DailyMax         int  `json:"unlock_daily_max"`
	PerRunMax        int  `json:"unlock_max_per_run"`
	HDHavenMaxPoints int  `json:"hdhaven_direct_max_points"`
	Paused           bool `json:"unlock_paused"`
}

func (s *Service) Gates(ctx context.Context) Gates {
	// One batched read for all gate keys (was six Get calls, six
	// queries on every cache expiry).
	vals, _ := s.settings.GetMany(ctx, []string{
		KeyWriteEnabled, KeyAutoUnlock, KeyUnlockDailyMax,
		KeyUnlockMaxPerRun, KeyHDHavenMaxPoints,
	})
	intOf := func(key string, def int) int {
		if n, err := strconv.Atoi(vals[key]); err == nil {
			return n
		}
		return def
	}
	g := Gates{
		WriteEnabled:     boolx.Parse(vals[KeyWriteEnabled], false),
		AutoUnlock:       boolx.Parse(vals[KeyAutoUnlock], false),
		DailyMax:         intOf(KeyUnlockDailyMax, 0),
		PerRunMax:        intOf(KeyUnlockMaxPerRun, unlock.DefaultGateConfig().PerRunMax),
		HDHavenMaxPoints: intOf(KeyHDHavenMaxPoints, 0),
	}
	g.Paused = !g.WriteEnabled || !g.AutoUnlock || g.DailyMax <= 0 || g.PerRunMax <= 0
	return g
}

// UnlocksToday counts today's paid ledger rows (local date) for
// the daily gate; zero-point unlocks do not consume the quota.
// Delegates to the single ledger implementation (unlock.PGLedger).
func (s *Service) UnlocksToday(ctx context.Context) (int, error) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	return (&unlock.PGLedger{Pool: s.st.Pool()}).CountSince(ctx, midnight)
}

// RegisterAdmin mounts read-only cloud status + connection test.
// The parallel-running 501 write stubs (cloud/unlock,
// cloud/archive/run, cloud/qb/archive/run) were removed
// 2026-12-15: real execution lives in the manual endpoints
// (cloud/transfer, checkin/run) and the scheduler.
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	mux.Handle("GET /api/cloud/status", requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Presence only, per service: one query, no decryption.
		present := s.LoginStatePresent(ctx)
		today, _ := s.UnlocksToday(ctx)
		// drive_health is probe-judged (health.go), unlike
		// login_state_present: an expired-but-stored cookie
		// must not render as 已登录. Probes are cached /
		// backoff-gated and run in parallel with a cap, so
		// status stays fast and upstream sees at most one
		// probe per drive per cache/backoff window.
		health := map[string]driveHealthView{}
		var healthMu sync.Mutex
		var wg sync.WaitGroup
		for drive, presentKey := range map[string]string{
			"p115": "p115_cookie", "guangya": "guangya_session",
		} {
			wg.Add(1)
			go func(drive, presentKey string) {
				defer logx.Recover(nil, "drive-health-probe")
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, 12*time.Second)
				defer cancel()
				view := s.driveHealth(pctx, drive, present[presentKey])
				healthMu.Lock()
				health[drive] = view
				healthMu.Unlock()
			}(drive, presentKey)
		}
		wg.Wait()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"gates": s.Gates(ctx), "login_state_present": present,
			"drive_health": health, "unlocks_today": today,
		})
	})))
	mux.Handle("POST /api/cloud/test", requireAdmin(http.HandlerFunc(s.handleTest)))
	s.registerP115QR(mux, requireAdmin)
	s.registerP115Phone(mux, requireAdmin)
	s.registerGuangyaQR(mux, requireAdmin)
	s.registerGuangyaSMS(mux, requireAdmin)

}

// handleTest probes one drive's saved login state (read-only
// except Guangya token-rotation persistence, P1-2)
// (settings page 测试连接). Never returns credential values.
// For p115/guangya the manual test forces a probe (bypassing
// the status cache and the auth backoff) and records the
// outcome in the shared login-health tracker, so a successful
// test also unblocks archive polling immediately.
func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Drive string `json:"drive"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var st drives.AccountStatus
	var health *driveHealthView
	switch body.Drive {
	case "p115", "guangya":
		presentKey := map[string]string{
			"p115": "p115_cookie", "guangya": "guangya_session",
		}[body.Drive]
		var view driveHealthView
		st, view = s.probeHealth(ctx, body.Drive,
			s.LoginStatePresent(ctx)[presentKey], true)
		health = &view
	default:
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "未知网盘"})
		return
	}
	resp := map[string]any{
		"ok": st.OK, "configured": st.Configured, "message": st.Message,
		"needs_login": st.NeedsLogin, "needs_manual": st.NeedsManual}
	resp["drive_health"] = *health
	httpx.WriteJSON(w, http.StatusOK, resp)
}
