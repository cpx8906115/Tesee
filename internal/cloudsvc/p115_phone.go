package cloudsvc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/httpx"
)

// 115 phone login: account/phone + password, SMS only as the
// risk-control challenge. Password stays in the in-memory
// session (10m) for the resubmit branch, never persisted/logged.
// Lands the web (A1) slot, replacing the wechatmini QR cookie.

type p115PhoneSession struct {
	sess    drives.P115PhoneSession
	expires time.Time
}

func (s *Service) registerP115Phone(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	mux.Handle("POST /api/cloud/p115/phone/login", requireAdmin(http.HandlerFunc(s.handleP115PhoneLogin)))
	mux.Handle("POST /api/cloud/p115/phone/verify", requireAdmin(http.HandlerFunc(s.handleP115PhoneVerify)))
}

func (s *Service) saveP115Cookie(w http.ResponseWriter, r *http.Request, cookie string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.settings.SetSecret(ctx, "p115_cookie", cookie); err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存登录态失败"})
		return
	}
	drives.ResetLoginHealth("p115")
	s.clearProbeCache("p115")
	metaErr := s.settings.Set(ctx, "p115_login_at", time.Now().Format("2006-01-02 15:04:05"))
	if metaErr == nil {
		metaErr = s.settings.Set(ctx, "p115_check_ok", "1")
	}
	if metaErr == nil {
		metaErr = s.settings.Set(ctx, "p115_app_slot", "web")
	}
	if metaErr != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "115 登录态已保存，但状态记录失败，请刷新页面确认"})
		return
	}
	if st, err := drives.NewP115(drives.P115Config{
		Cookie: cookie, Bases: s.qrBases}).CheckLogin(ctx); err == nil && st.UID != "" {
		_ = s.settings.Set(ctx, "p115_userid", st.UID)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status": "done", "msg": "115 登录成功（网页槽位，浏览器登录 115 网页版可能顶掉）"})
}

func (s *Service) handleP115PhoneLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Account  string `json:"account"`
		Password string `json:"password"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	sess, st, err := s.p115QRClient().PhoneLogin(ctx, req.Account, req.Password)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if st == drives.P115PhoneDone {
		s.saveP115Cookie(w, r, sess.Cookie)
		return
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成会话失败"})
		return
	}
	token := hex.EncodeToString(raw)
	s.qrMu.Lock()
	if s.p115PhoneSessions == nil {
		s.p115PhoneSessions = map[string]*p115PhoneSession{}
	}
	now := time.Now()
	for k, v := range s.p115PhoneSessions {
		if now.After(v.expires) {
			delete(s.p115PhoneSessions, k)
		}
	}
	s.p115PhoneSessions[token] = &p115PhoneSession{sess: sess, expires: now.Add(10 * time.Minute)}
	s.qrMu.Unlock()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"status": "challenge", "token": token,
		"msg": "115 要求短信验证，验证码已发送，请输入",
	})
}

func (s *Service) handleP115PhoneVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
	s.qrMu.Lock()
	sess := s.p115PhoneSessions[req.Token]
	if sess != nil && time.Now().After(sess.expires) {
		delete(s.p115PhoneSessions, req.Token)
		sess = nil
	}
	s.qrMu.Unlock()
	if sess == nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "登录会话已过期，请重新登录"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.p115QRClient().PhoneLoginVerify(ctx, &sess.sess, req.Code); err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s.qrMu.Lock()
	delete(s.p115PhoneSessions, req.Token)
	s.qrMu.Unlock()
	s.saveP115Cookie(w, r, sess.sess.Cookie)
}
