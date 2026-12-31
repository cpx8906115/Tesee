package cloudsvc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/httpx"
)

// Guangya QR login (settings 网盘账号): OAuth device-code flow.
// Start mints a server-side session and renders the QR PNG
// locally (the verification URL carries the user_code, so it
// never goes to a third-party QR service); the browser polls
// status; on confirm the token pair is stored encrypted. Token
// values are never returned to the browser.

type guangyaQRSession struct {
	sess    drives.GuangyaQRSession
	image   []byte
	expires time.Time
}

func (s *Service) registerGuangyaQR(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	mux.Handle("POST /api/cloud/guangya/qr/start", requireAdmin(http.HandlerFunc(s.handleGuangyaQRStart)))
	mux.Handle("GET /api/cloud/guangya/qr/image", requireAdmin(http.HandlerFunc(s.handleGuangyaQRImage)))
	mux.Handle("GET /api/cloud/guangya/qr/status", requireAdmin(http.HandlerFunc(s.handleGuangyaQRStatus)))
}

func (s *Service) guangyaQRClient() *drives.Guangya {
	return drives.NewGuangya(drives.GuangyaConfig{Bases: s.qrBases})
}

func (s *Service) handleGuangyaQRStart(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	sess, err := s.guangyaQRClient().QRLoginStart(ctx)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{
			"error": "获取光鸭二维码失败：" + err.Error()})
		return
	}
	img, err := qrcode.Encode(sess.VerifyURL, qrcode.Medium, 512)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "生成光鸭二维码图片失败"})
		return
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成会话失败"})
		return
	}
	token := hex.EncodeToString(raw)
	ttl := time.Duration(sess.ExpiresIn) * time.Second
	s.qrMu.Lock()
	if s.guangyaQRSessions == nil {
		s.guangyaQRSessions = map[string]*guangyaQRSession{}
	}
	now := time.Now()
	for k, v := range s.guangyaQRSessions {
		if now.After(v.expires) {
			delete(s.guangyaQRSessions, k)
		}
	}
	s.guangyaQRSessions[token] = &guangyaQRSession{sess: sess, image: img, expires: now.Add(ttl)}
	s.qrMu.Unlock()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token":         token,
		"image_url":     "/api/cloud/guangya/qr/image?token=" + token,
		"expires_in":    int(ttl.Seconds()),
		"poll_interval": int(sess.Interval),
		"user_code":     sess.UserCode,
	})
}

func (s *Service) guangyaQRSessionOf(token string) *guangyaQRSession {
	s.qrMu.Lock()
	defer s.qrMu.Unlock()
	sess := s.guangyaQRSessions[token]
	if sess != nil && time.Now().After(sess.expires) {
		delete(s.guangyaQRSessions, token)
		return nil
	}
	return sess
}

func (s *Service) guangyaQRDrop(token string) {
	s.qrMu.Lock()
	delete(s.guangyaQRSessions, token)
	s.qrMu.Unlock()
}

func (s *Service) handleGuangyaQRImage(w http.ResponseWriter, r *http.Request) {
	sess := s.guangyaQRSessionOf(r.URL.Query().Get("token"))
	if sess == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(sess.image)
}

func (s *Service) handleGuangyaQRStatus(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	sess := s.guangyaQRSessionOf(token)
	if sess == nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "expired", "msg": "二维码已过期，请重新获取"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	st, err := s.guangyaQRClient().QRLoginPoll(ctx, &sess.sess)
	cancel()
	if err != nil {
		// Transient upstream trouble: keep the session, the
		// browser retries; only denied/expired are terminal.
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "waiting", "msg": "等待扫码…"})
		return
	}
	switch st {
	case drives.GuangyaQRDone:
		s.finishGuangyaQRLogin(w, r, token, sess)
	case drives.GuangyaQRDenied:
		s.guangyaQRDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "扫码被拒绝，请重新获取二维码"})
	case drives.GuangyaQRExpired:
		s.guangyaQRDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "expired", "msg": "二维码已失效，请重新获取"})
	default:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "waiting", "msg": "等待扫码…"})
	}
}

func (s *Service) finishGuangyaQRLogin(w http.ResponseWriter, r *http.Request, token string, sess *guangyaQRSession) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	access, refresh := sess.sess.AccessToken, sess.sess.RefreshTok
	if access == "" {
		s.guangyaQRDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "换取登录态失败，请重新扫码"})
		return
	}
	// Write the pair (and clear the legacy session JSON so a
	// stale fallback can never resurrect the old login).
	if err := s.settings.SetSecret(ctx, drives.KeyGuangyaAccessToken, access); err != nil {
		s.guangyaQRDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "保存登录态失败，请重新扫码"})
		return
	}
	if refresh != "" {
		if err := s.settings.SetSecret(ctx, drives.KeyGuangyaRefreshToken, refresh); err != nil {
			// A3: access token alone dies at expiry; never
			// report a clean login without the refresh half.
			s.guangyaQRDrop(token)
			httpx.WriteJSON(w, http.StatusOK, map[string]string{
				"status": "error", "msg": "保存光鸭刷新令牌失败，登录态不完整，请重新扫码"})
			return
		}
	}
	// Fresh login: forget the old credential's failure streak
	// and probe cache so panel + archive polling judge the new
	// tokens immediately instead of waiting out its backoff.
	drives.ResetLoginHealth("guangya")
	s.clearProbeCache("guangya")
	// Legacy-session clear + status stamps: failures surface
	// (a stale session JSON could resurrect the old login;
	// missing stamps leave the panel showing the old state).
	metaErr := s.settings.SetSecret(ctx, "guangya_session", "")
	if metaErr == nil {
		metaErr = s.settings.Set(ctx, "guangya_login_at", time.Now().Format("2006-01-02 15:04:05"))
	}
	if metaErr == nil {
		metaErr = s.settings.Set(ctx, "guangya_check_ok", "1")
	}
	s.guangyaQRDrop(token)
	if metaErr != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "光鸭令牌已保存，但登录状态记录失败，请刷新页面确认，异常时重新扫码"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status": "done", "msg": "光鸭登录成功"})
}
