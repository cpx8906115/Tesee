package drives

import (
	"context"
	"strings"
)

// Guangya phone (SMS) login, same account host as QR/refresh:
// captcha/init mints an X-Captcha-Token, auth/verification sends
// the SMS and returns verification_id, verification/verify
// exchanges id+code for a verification_token, auth/signin
// exchanges that for the access/refresh pair. The phone number
// and code are transient: callers must not persist or log them.

// GuangyaSMSSession is one pending SMS login. CaptchaToken and
// VerificationID stay server-side; Phone is the normalized
// "+86 1…" form the upstream expects.
type GuangyaSMSSession struct {
	Phone          string
	CaptchaToken   string
	VerificationID string
	AccessToken    string
	RefreshTok     string
}

func normalizeGuangyaPhone(phone string) string {
	p := strings.ReplaceAll(strings.TrimSpace(phone), " ", "")
	if strings.HasPrefix(p, "+86") {
		return "+86 " + strings.TrimPrefix(p, "+86")
	}
	if strings.HasPrefix(p, "+") {
		return p
	}
	digits := strings.TrimPrefix(p, "86")
	if len(p) == 13 && strings.HasPrefix(p, "86") {
		return "+86 " + digits
	}
	if len(p) == 11 {
		return "+86 " + p
	}
	return p
}

func validGuangyaPhone(phone string) bool {
	n := normalizeGuangyaPhone(phone)
	rest := strings.TrimPrefix(n, "+86 ")
	if len(rest) != 11 || rest[0] != '1' {
		return false
	}
	for _, ch := range rest {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func (c *Guangya) smsPost(ctx context.Context, path string, body any, captcha string) (int, jobj, error) {
	return c.accountPostExtra(ctx, path, body, "9.0.2", PriorityBatch,
		map[string]string{"X-Captcha-Token": captcha})
}

func smsError(step string, status int, payload jobj) error {
	msg := payload.str("error_description", "error", "msg", "message")
	e := newError("guangya", KindAuth, "光鸭%s失败（HTTP %d）%s", step, status,
		map[bool]string{true: "：" + msg, false: ""}[msg != ""])
	e.StatusCode = status
	return e
}

// SMSLoginSend sends the SMS code and returns the pending session.
func (c *Guangya) SMSLoginSend(ctx context.Context, phone string) (GuangyaSMSSession, error) {
	if !validGuangyaPhone(phone) {
		return GuangyaSMSSession{}, newError("guangya", KindInvalid, "手机号格式不正确")
	}
	norm := normalizeGuangyaPhone(phone)
	sess := GuangyaSMSSession{Phone: norm}
	// Captcha token (shield) for the verification action.
	status, payload, err := c.smsPost(ctx, "/v1/shield/captcha/init", map[string]any{
		"client_id": c.clientID(),
		"action":    "POST:/v1/auth/verification",
		"device_id": c.DeviceID(),
		"meta": map[string]any{
			"username":           norm,
			"phone_number":       norm,
			"VERIFICATION_PHONE": norm,
		},
	}, "")
	if err != nil {
		return sess, err
	}
	sess.CaptchaToken = payload.str("captcha_token")
	if status != 200 || sess.CaptchaToken == "" {
		return sess, smsError("获取验证码令牌", status, payload)
	}
	if err := c.smsRequestCode(ctx, &sess); err != nil {
		return sess, err
	}
	return sess, nil
}

func (c *Guangya) smsRequestCode(ctx context.Context, sess *GuangyaSMSSession) error {
	status, payload, err := c.smsPost(ctx, "/v1/auth/verification", map[string]any{
		"phone_number": sess.Phone,
		"target":       "ANY",
		"client_id":    c.clientID(),
	}, sess.CaptchaToken)
	if err != nil {
		return err
	}
	sess.VerificationID = payload.str("verification_id")
	if status != 200 || sess.VerificationID == "" {
		return smsError("发送短信验证码", status, payload)
	}
	return nil
}

// SMSLoginVerify completes login with the SMS code; on success
// the session carries the token pair.
func (c *Guangya) SMSLoginVerify(ctx context.Context, sess *GuangyaSMSSession, code string) error {
	code = strings.TrimSpace(code)
	if sess.VerificationID == "" || code == "" {
		return newError("guangya", KindInvalid, "请先获取短信验证码")
	}
	status, payload, err := c.smsPost(ctx, "/v1/auth/verification/verify", map[string]any{
		"verification_id":   sess.VerificationID,
		"verification_code": code,
		"client_id":         c.clientID(),
	}, sess.CaptchaToken)
	if err != nil {
		return err
	}
	vtok := payload.str("verification_token")
	if status != 200 || vtok == "" {
		return smsError("短信验证码校验", status, payload)
	}
	status, payload, err = c.smsPost(ctx, "/v1/auth/signin", map[string]any{
		"verification_code":  code,
		"verification_token": vtok,
		"username":           sess.Phone,
		"client_id":          c.clientID(),
	}, sess.CaptchaToken)
	if err != nil {
		return err
	}
	sess.AccessToken = payload.str("access_token")
	sess.RefreshTok = payload.str("refresh_token")
	if status != 200 || sess.AccessToken == "" {
		return smsError("手机号登录", status, payload)
	}
	return nil
}

func (c *Guangya) clientID() string { return guangyaClientID }
