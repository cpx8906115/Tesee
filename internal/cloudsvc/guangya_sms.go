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

// Guangya phone (SMS) login: send mints a server-side session
// (phone/captcha/verification id never leave the server, code
// is one-shot), verify exchanges the code and stores the token
// pair encrypted, same landing as QR login.

type guangyaSMSSession struct {
	sess    drives.GuangyaSMSSession
	expires time.Time
}

const guangyaSMSTTL = 10 * time.Minute

func (s *Service) registerGuangyaSMS(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	mux.Handle("POST /api/cloud/guangya/sms/send", requireAdmin(http.HandlerFunc(s.handleGuangyaSMSSend)))
	mux.Handle("POST /api/cloud/guangya/sms/verify", requireAdmin(http.HandlerFunc(s.handleGuangyaSMSVerify)))
}

func (s *Service) handleGuangyaSMSSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
	// One SMS per minute server-wide: the upstream rate-limits
	// per number and repeated sends burn the account's quota.
	s.qrMu.Lock()
	if time.Since(s.guangyaSMSLastSend) < time.Minute {
		s.qrMu.Unlock()
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "短信发送太频繁，请 1 分钟后再试"})
		return
	}
	s.guangyaSMSLastSend = time.Now()
	s.qrMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	sess, err := s.guangyaQRClient().SMSLoginSend(ctx, req.Phone)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成会话失败"})
		return
	}
	token := hex.EncodeToString(raw)
	s.qrMu.Lock()
	if s.guangyaSMSSessions == nil {
		s.guangyaSMSSessions = map[string]*guangyaSMSSession{}
	}
	now := time.Now()
	for k, v := range s.guangyaSMSSessions {
		if now.After(v.expires) {
			delete(s.guangyaSMSSessions, k)
		}
	}
	s.guangyaSMSSessions[token] = &guangyaSMSSession{sess: sess, expires: now.Add(guangyaSMSTTL)}
	s.qrMu.Unlock()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token": token, "expires_in": int(guangyaSMSTTL.Seconds()),
		"msg": "短信验证码已发送",
	})
}

func (s *Service) handleGuangyaSMSVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
	s.qrMu.Lock()
	sess := s.guangyaSMSSessions[req.Token]
	if sess != nil && time.Now().After(sess.expires) {
		delete(s.guangyaSMSSessions, req.Token)
		sess = nil
	}
	s.qrMu.Unlock()
	if sess == nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error": "验证码会话已过期，请重新获取"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.guangyaQRClient().SMSLoginVerify(ctx, &sess.sess, req.Code); err != nil {
		httpx.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s.qrMu.Lock()
	delete(s.guangyaSMSSessions, req.Token)
	s.qrMu.Unlock()
	qr := &guangyaQRSession{sess: drives.GuangyaQRSession{
		AccessToken: sess.sess.AccessToken, RefreshTok: sess.sess.RefreshTok}}
	s.finishGuangyaQRLogin(w, r, "", qr)
}
