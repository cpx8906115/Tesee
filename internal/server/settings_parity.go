package server

import (
	"net/http"
	"strings"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/notifyx"
)

// Settings-page parity endpoints (Symedia screenshots
// 2026-12-20): 微信/OnePush test send, guest user, TOTP 2FA.
// All admin-only; secrets never echo back except the freshly
// generated TOTP secret to the authenticated admin who just
// proved the current password.
func (d Deps) registerSettingsParity(mux *http.ServeMux) {
	admin := d.Auth.RequireAdmin
	mux.Handle("POST /api/notify/test", admin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Channel string `json:"channel"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		if err := notifyx.New(d.Settings).Test(r.Context(), body.Channel); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "测试通知已发送"})
	})))
	mux.Handle("POST /api/auth/guest", admin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled  bool   `json:"enabled"`
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		username := strings.TrimSpace(body.Username)
		if username == "" {
			username = "guest"
		}
		// Rename: retire the old guest row first, or it stays
		// able to log in under the previous name. Failures
		// abort (A3): silently continuing could leave the old
		// guest able to log in while reporting success.
		old, err := d.Settings.Get(r.Context(), "guest_username", "")
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "读取访客设置失败，未做任何修改"})
			return
		}
		if old != "" && old != username {
			if err := d.Auth.EnsureGuest(r.Context(), old, "", false); err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError,
					map[string]string{"error": "停用旧访客账号失败，未做任何修改：" + err.Error()})
				return
			}
		}
		if err := d.Auth.EnsureGuest(r.Context(), username, body.Password, body.Enabled); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		// Persist the toggle/name so the settings page reflects
		// reality after reload (password itself lives only as
		// the guest user's bcrypt hash).
		enabled := "0"
		if body.Enabled {
			enabled = "1"
		}
		// Persist errors must surface (A3): the account was
		// already reconciled, so say exactly that instead of
		// reporting success while the page reload shows the
		// old toggle/name.
		if err := d.Settings.Set(r.Context(), "guest_enabled", enabled); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "访客账号已调整，但开关保存失败，请重试保存"})
			return
		}
		if err := d.Settings.Set(r.Context(), "guest_username", username); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "访客账号已调整，但用户名保存失败，请重试保存"})
			return
		}
		msg := "访客用户已关闭"
		if body.Enabled {
			msg = "访客用户已启用（只读）"
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
	})))
	mux.Handle("GET /api/auth/totp", admin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := auth.UserFromContext(r.Context())
		enabled, err := d.Auth.TOTPStatus(r.Context(), u.ID)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"enabled": enabled})
	})))
	mux.Handle("POST /api/auth/totp/setup", admin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CurrentPassword string `json:"current_password"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		u := auth.UserFromContext(r.Context())
		secret, otpauth, err := d.Auth.TOTPSetup(r.Context(), u.ID, body.CurrentPassword)
		if err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "secret": secret, "otpauth_url": otpauth})
	})))
	mux.Handle("POST /api/auth/totp/verify", admin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		u := auth.UserFromContext(r.Context())
		if err := d.Auth.TOTPVerifySetup(r.Context(), u.ID, body.Code); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})))
	mux.Handle("POST /api/auth/totp/disable", admin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CurrentPassword string `json:"current_password"`
			Code            string `json:"code"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		u := auth.UserFromContext(r.Context())
		if err := d.Auth.TOTPDisable(r.Context(), u.ID, body.CurrentPassword, body.Code); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})))
}
