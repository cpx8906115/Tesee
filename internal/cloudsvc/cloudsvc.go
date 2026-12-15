// Package cloudsvc wires batch-3 cloud features (drives/unlock/archive)
// into the admin API. Write paths are OFF by default during parallel
// running with Tesee (setting cloud_write_enabled, default "0"):
// unlock/transfer/archive/qB-upload endpoints refuse to execute until
// the operator flips the switch at cutover, preventing double-spend of
// points and double transfers. Read-only status is always available.
package cloudsvc

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/boolx"
	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/httpx"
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
	KeyRE0MaxPoints     = "re0_direct_max_points"
	KeyQBArchiveEnabled = "qb_archive_enabled"
)

// SecretKeys are login-state settings, encrypted at rest, never listed.
var SecretKeys = []string{
	"p115_cookie", "guangya_session", "p123_token",
	"hdhaven_cookie", "re0_password", "juying_cookie", "qb_password",
}

type Service struct {
	st       *store.Store
	settings *store.Settings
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
	RE0MaxPoints     int  `json:"re0_direct_max_points"`
	Paused           bool `json:"unlock_paused"`
}

func (s *Service) Gates(ctx context.Context) Gates {
	// One batched read for all gate keys (was six Get calls, six
	// queries on every cache expiry).
	vals, _ := s.settings.GetMany(ctx, []string{
		KeyWriteEnabled, KeyAutoUnlock, KeyUnlockDailyMax,
		KeyUnlockMaxPerRun, KeyHDHavenMaxPoints, KeyRE0MaxPoints,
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
		PerRunMax:        intOf(KeyUnlockMaxPerRun, 3),
		HDHavenMaxPoints: intOf(KeyHDHavenMaxPoints, 0),
		RE0MaxPoints:     intOf(KeyRE0MaxPoints, 0),
	}
	g.Paused = !g.WriteEnabled || !g.AutoUnlock || g.DailyMax <= 0 || g.PerRunMax <= 0
	return g
}

// UnlocksToday counts today's ledger rows (local date) for the
// daily gate; zero-point unlocks count too, mirroring Tesee.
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
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAuth func(http.Handler) http.Handler) {
	mux.Handle("GET /api/cloud/status", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Presence only: one query, no secret decryption.
		present, _ := s.settings.PresentMany(ctx, SecretKeys)
		if present == nil {
			present = map[string]bool{}
		}
		today, _ := s.UnlocksToday(ctx)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"gates": s.Gates(ctx), "login_state_present": present,
			"unlocks_today": today,
		})
	})))
	mux.Handle("POST /api/cloud/test", requireAuth(http.HandlerFunc(s.handleTest)))

}

// handleTest probes one drive's saved login state read-only
// (settings page 测试连接). Never returns credential values.
func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Drive string `json:"drive"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	get := func(k string) string { v, _ := s.settings.Get(ctx, k, ""); return strings.TrimSpace(v) }
	var st drives.AccountStatus
	switch body.Drive {
	case "p115":
		st, _ = drives.NewP115(drives.P115Config{Cookie: get("p115_cookie")}).CheckLogin(ctx)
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
		st = drives.NewGuangya(drives.GuangyaConfig{AccessToken: access, RefreshToken: refresh}).Status(ctx)
	case "p123":
		if get("p123_token") == "" && get("p123_username") != "" {
			// Imported Tesee state has account+password but no
			// token; say so instead of a bare "未登录".
			st = drives.AccountStatus{Configured: true, NeedsLogin: true,
				Message: "123 已保存账号密码，尚无登录令牌（扫码或粘贴令牌后可用）"}
			break
		}
		st = drives.NewP123(drives.P123Config{Token: get("p123_token")}).Status(ctx)
	default:
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "未知网盘"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": st.OK, "configured": st.Configured, "message": st.Message,
		"needs_login": st.NeedsLogin, "needs_manual": st.NeedsManual})
}
