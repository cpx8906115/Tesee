package cloudsvc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/httpx"
)

// 115 QR login (settings 网盘账号): start mints a server-side
// session and returns an opaque token + image URL; the browser
// long-polls status; on confirm the cookie is exchanged and
// stored encrypted as p115_cookie. The cookie value itself is
// never returned to the browser.

type p115QRSession struct {
	sess    drives.P115QRSession
	image   []byte
	expires time.Time
}

const p115QRTTL = 5 * time.Minute

func (s *Service) p115QRClient() *drives.P115 {
	return drives.NewP115(drives.P115Config{Bases: s.qrBases})
}

func (s *Service) registerP115QR(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	mux.Handle("POST /api/cloud/p115/qr/start", requireAdmin(http.HandlerFunc(s.handleP115QRStart)))
	mux.Handle("GET /api/cloud/p115/qr/image", requireAdmin(http.HandlerFunc(s.handleP115QRImage)))
	mux.Handle("GET /api/cloud/p115/qr/status", requireAdmin(http.HandlerFunc(s.handleP115QRStatus)))
}

func (s *Service) handleP115QRStart(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	client := s.p115QRClient()
	sess, err := client.QRLoginToken(ctx)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{
			"error": "获取 115 二维码失败：" + err.Error()})
		return
	}
	img, err := client.QRLoginImage(ctx, sess.UID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{
			"error": "获取 115 二维码图片失败：" + err.Error()})
		return
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成会话失败"})
		return
	}
	token := hex.EncodeToString(raw)
	s.qrMu.Lock()
	if s.qrSessions == nil {
		s.qrSessions = map[string]*p115QRSession{}
	}
	now := time.Now()
	for k, v := range s.qrSessions {
		if now.After(v.expires) {
			delete(s.qrSessions, k)
		}
	}
	s.qrSessions[token] = &p115QRSession{sess: sess, image: img, expires: now.Add(p115QRTTL)}
	s.qrMu.Unlock()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token":      token,
		"image_url":  "/api/cloud/p115/qr/image?token=" + token,
		"expires_in": int(p115QRTTL.Seconds()),
	})
}

func (s *Service) qrSession(token string) *p115QRSession {
	s.qrMu.Lock()
	defer s.qrMu.Unlock()
	sess := s.qrSessions[token]
	if sess != nil && time.Now().After(sess.expires) {
		delete(s.qrSessions, token)
		return nil
	}
	return sess
}

func (s *Service) qrDrop(token string) {
	s.qrMu.Lock()
	delete(s.qrSessions, token)
	s.qrMu.Unlock()
}

func (s *Service) handleP115QRImage(w http.ResponseWriter, r *http.Request) {
	sess := s.qrSession(r.URL.Query().Get("token"))
	if sess == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(sess.image)
}

func (s *Service) handleP115QRStatus(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	sess := s.qrSession(token)
	if sess == nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "expired", "msg": "二维码已过期，请重新获取"})
		return
	}
	// Upstream status long-polls ~30s; cap below that so the
	// browser loop stays responsive and proxies don't kill it.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	st, err := s.p115QRClient().QRLoginStatus(ctx, sess.sess)
	cancel()
	if err != nil {
		// Transient upstream trouble: keep the session, the
		// browser retries; only expiry/cancel are terminal.
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "waiting", "msg": "检测中…"})
		return
	}
	switch {
	case st == drives.P115QRConfirmed:
		s.finishP115QRLogin(w, r, token, sess)
	case st == drives.P115QRScanned:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "scanned", "msg": "已扫码，请在手机上确认登录"})
	case st < 0:
		s.qrDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "expired", "msg": "二维码已失效，请重新获取"})
	default:
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "waiting", "msg": "等待扫码…"})
	}
}

func (s *Service) finishP115QRLogin(w http.ResponseWriter, r *http.Request, token string, sess *p115QRSession) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cookie, err := s.p115QRClient().QRLoginResult(ctx, sess.sess)
	if err != nil {
		s.qrDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "换取登录态失败：" + err.Error() + "，请重新扫码"})
		return
	}
	if err := s.settings.SetSecret(ctx, "p115_cookie", cookie); err != nil {
		s.qrDrop(token)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "保存登录态失败，请重新扫码"})
		return
	}
	// Fresh login: forget the old credential's failure streak
	// and probe cache so panel + archive polling judge the new
	// cookie immediately instead of waiting out its backoff.
	drives.ResetLoginHealth("p115")
	s.clearProbeCache("p115")
	metaErr := s.settings.Set(ctx, "p115_login_at", time.Now().Format("2006-01-02 15:04:05"))
	if metaErr == nil {
		metaErr = s.settings.Set(ctx, "p115_check_ok", "1")
	}
	if metaErr == nil {
		metaErr = s.settings.Set(ctx, "p115_app_slot", "wechatmini")
	}
	// Identity record is best-effort (upstream probe); the
	// status stamps above are not — see metaErr below.
	if st, err := drives.NewP115(drives.P115Config{
		Cookie: cookie, Bases: s.qrBases}).CheckLogin(ctx); err == nil && st.UID != "" {
		_ = s.settings.Set(ctx, "p115_userid", st.UID)
	}
	s.qrDrop(token)
	if metaErr != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "error", "msg": "115 登录态已保存，但状态记录失败，请刷新页面确认"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status": "done", "msg": "115 登录成功"})
}
