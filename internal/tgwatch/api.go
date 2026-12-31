package tgwatch

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/cpx8906115/Tesee/core/httpx"
)

// RegisterAdmin mounts the tgwatch admin API (RequireAdmin).
// api_id/api_hash themselves go through the generic settings
// whitelist (tg_watch_api_id / tg_watch_api_hash, hash secret);
// everything stateful lives here.
func (s *Service) RegisterAdmin(mux *http.ServeMux,
	requireAdmin func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
	}
	reg("GET /api/tgwatch/status", func(w http.ResponseWriter, r *http.Request) {
		st := s.Status(r.Context())
		out := struct {
			Status
			QRImage string `json:"qr_image,omitempty"`
		}{Status: st}
		if st.QRURL != "" {
			if png, err := qrcode.Encode(st.QRURL, qrcode.Medium, 256); err == nil {
				out.QRImage = "data:image/png;base64," +
					base64.StdEncoding.EncodeToString(png)
			}
		}
		// The raw tg:// token is a login credential: only the
		// rendered QR leaves the server, never the URL itself.
		out.QRURL = ""
		httpx.WriteJSON(w, http.StatusOK, out)
	})
	reg("POST /api/tgwatch/enabled", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled bool `json:"enabled"`
		}
		if !decode(w, r, &body) {
			return
		}
		if err := s.SetEnabled(r.Context(), body.Enabled); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	reg("POST /api/tgwatch/keywords", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Keywords []string `json:"keywords"`
		}
		if !decode(w, r, &body) {
			return
		}
		clean, err := s.SetKeywords(r.Context(), body.Keywords)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "keywords": clean})
	})
	reg("POST /api/tgwatch/login/phone", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Phone string `json:"phone"`
		}
		if !decode(w, r, &body) {
			return
		}
		if err := s.LoginPhone(r.Context(), body.Phone); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "message": "验证码已发送到 Telegram 客户端/短信"})
	})
	reg("POST /api/tgwatch/login/code", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
		}
		if !decode(w, r, &body) {
			return
		}
		if err := s.LoginCode(r.Context(), body.Code); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	reg("POST /api/tgwatch/login/password", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		if !decode(w, r, &body) {
			return
		}
		if err := s.LoginPassword(r.Context(), body.Password); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	reg("POST /api/tgwatch/login/qr", func(w http.ResponseWriter, r *http.Request) {
		if err := s.LoginQR(r.Context()); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "message": "请用 Telegram 手机端扫码（设置→设备→扫码登录）"})
	})
	reg("POST /api/tgwatch/logout", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Logout(r.Context()); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	reg("POST /api/tgwatch/groups", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input string `json:"input"`
		}
		if !decode(w, r, &body) {
			return
		}
		group, candidates, err := s.AddGroup(r.Context(), body.Input)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "group": group, "candidates": candidates})
	})
	reg("POST /api/tgwatch/groups/add", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Kind string `json:"kind"`
			ID   int64  `json:"id"`
		}
		if !decode(w, r, &body) {
			return
		}
		group, err := s.AddCandidate(r.Context(), body.Kind, body.ID)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "group": group})
	})
	reg("DELETE /api/tgwatch/groups/{kind}/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": "群 id 不正确"})
			return
		}
		removed, err := s.RemoveGroup(r.Context(), r.PathValue("kind"), id)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "removed": removed})
	})
}

func decode(w http.ResponseWriter, r *http.Request, body any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(body); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest,
			map[string]string{"error": "请求格式不正确"})
		return false
	}
	return true
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, ErrRunnerBusy) {
		status = http.StatusServiceUnavailable
	}
	httpx.WriteJSON(w, status, map[string]string{"error": err.Error()})
}
