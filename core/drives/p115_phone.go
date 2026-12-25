package drives

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 115 phone login = account/phone + password on the web channel
// (ssoent A1). There is no public SMS-only endpoint: SMS is the
// risk-control / two-step challenge after the password submit
// (errno 90059 resubmit with code, 40101010/70128 two-step via
// login/vip). NOTE slot: this lands the web (A1) cookie slot,
// replacing the wechatmini QR slot in single-cookie storage; a
// browser web login can later kick it. Password lives only in
// the in-memory session (90059 needs resubmit), never persisted
// or logged. Graphic point-select captcha is not implemented:
// that challenge reports KindManual and the UI steers to QR.

const (
	P115PhoneDone      = "done"
	P115PhoneChallenge = "challenge" // SMS sent, awaiting code
)

type P115PhoneSession struct {
	Account   string
	Password  string // memory only
	UserID    string
	Challenge string // "resubmit" | "two_step"
	CodeID    string
	SsoMode   string
	Cookie    string
}

func sha1hex(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func p115PwdLevel(pw string) int {
	classes := 0
	for _, test := range []func(rune) bool{
		func(r rune) bool { return r >= '0' && r <= '9' },
		func(r rune) bool { return r >= 'a' && r <= 'z' },
		func(r rune) bool { return r >= 'A' && r <= 'Z' },
		func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') },
	} {
		for _, r := range pw {
			if test(r) {
				classes++
				break
			}
		}
	}
	level := classes
	if len(pw) >= 12 {
		level++
	}
	if level > 5 {
		level = 5
	}
	return level
}

func (c *P115) phonePost(ctx context.Context, path string, form url.Values) (jobj, http.Header, error) {
	resp, err := c.do(ctx, PriorityBatch, http.MethodPost,
		c.url("passport", path, nil), c.qrHeaders(formCT), formBody(form))
	if err != nil {
		return nil, nil, err
	}
	payload, jerr := decodeJSON(resp.Body)
	if jerr != nil {
		return nil, resp.Header, newError("115", KindUnknown, "115 登录接口返回异常（HTTP %d）", resp.Status)
	}
	return payload, resp.Header, nil
}

func p115CookieFrom(payload jobj, header http.Header) string {
	parts := map[string]string{}
	if data := payload.obj("data"); data != nil {
		if ck := data.obj("cookie"); ck != nil {
			for _, k := range []string{"UID", "CID", "SEID", "KID"} {
				if v := ck.str(k); v != "" {
					parts[k] = v
				}
			}
		}
	}
	if parts["UID"] == "" && header != nil {
		for _, sc := range header.Values("Set-Cookie") {
			kv := strings.SplitN(strings.SplitN(sc, ";", 2)[0], "=", 2)
			if len(kv) == 2 {
				switch strings.TrimSpace(kv[0]) {
				case "UID", "CID", "SEID", "KID":
					parts[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
				}
			}
		}
	}
	if parts["UID"] == "" || parts["CID"] == "" || parts["SEID"] == "" {
		return ""
	}
	out := []string{"UID=" + parts["UID"], "CID=" + parts["CID"], "SEID=" + parts["SEID"]}
	if parts["KID"] != "" {
		out = append(out, "KID="+parts["KID"])
	}
	return strings.Join(out, "; ")
}

// PhoneLogin submits account+password. Returns done (Cookie
// set), challenge (SMS already sent), or an error.
func (c *P115) PhoneLogin(ctx context.Context, account, password string) (P115PhoneSession, string, error) {
	account = strings.TrimSpace(account)
	if account == "" || password == "" {
		return P115PhoneSession{}, "", newError("115", KindInvalid, "请输入手机号/账号和密码")
	}
	sess := P115PhoneSession{Account: account, Password: password}
	st, err := c.phoneSubmit(ctx, &sess, "")
	if err != nil {
		return sess, "", err
	}
	return sess, st, nil
}

func (c *P115) phoneSubmit(ctx context.Context, sess *P115PhoneSession, smsCode string) (string, error) {
	// RSA public key.
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet,
		c.url("passport", "/app/1.0/web/5.0.1/login/getKey", nil), c.qrHeaders(nil), nil)
	if err != nil {
		return "", err
	}
	keyB64 := ""
	if data := payload.obj("data"); data != nil {
		keyB64 = data.str("key")
	}
	pemBytes, derr := base64.StdEncoding.DecodeString(keyB64)
	if derr != nil || len(pemBytes) == 0 {
		return "", newError("115", KindUnknown, "115 取登录公钥失败")
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return "", newError("115", KindUnknown, "115 登录公钥格式异常")
	}
	pubAny, perr := x509.ParsePKIXPublicKey(block.Bytes)
	pub, ok := pubAny.(*rsa.PublicKey)
	if perr != nil || !ok {
		return "", newError("115", KindUnknown, "115 登录公钥解析失败")
	}
	ts := time.Now().Unix()
	plain := sha1hex(sess.Password) + "_" + strconv.FormatInt(ts, 10)
	//lint:ignore SA1019 115 登录协议要求 PKCS#1 v1.5，服务端不接受 OAEP
	cipher, cerr := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(plain))
	if cerr != nil {
		return "", newError("115", KindUnknown, "115 密码加密失败")
	}
	ssoextRaw := make([]byte, 16)
	_, _ = rand.Read(ssoextRaw)
	ssoext := hex.EncodeToString(ssoextRaw)
	ssopw := sha1hex(sha1hex(sha1hex(sess.Password)+sha1hex(sess.Account)) + strings.ToUpper(ssoext))
	form := url.Values{
		"account":           {sess.Account},
		"passwd":            {base64.StdEncoding.EncodeToString(cipher)},
		"cipher_ver":        {"2"},
		"login[ssoent]":     {"A1"},
		"login[version]":    {"2.0"},
		"login[ssoln]":      {sess.Account},
		"login[ssoext]":     {ssoext},
		"login[ssovcode]":   {ssoext},
		"login[ssopw]":      {ssopw},
		"login[pwd_level]":  {strconv.Itoa(p115PwdLevel(sess.Password))},
		"login[safe]":       {"1"},
		"login[safe_login]": {"0"},
		"login[time]":       {"1"},
		"login[country]":    {""},
		"country":           {""},
		"from_browser":      {"1"},
		"goto":              {"https://115.com"},
		"time":              {strconv.FormatInt(ts, 10)},
	}
	if smsCode != "" {
		form.Set("login[scode]", smsCode)
		form.Set("code", smsCode)
	}
	payload, header, err := c.phonePost(ctx, "/app/1.0/web/1.0/login/login", form)
	if err != nil {
		return "", err
	}
	if cookie := p115CookieFrom(payload, header); cookie != "" && truthy(payload["state"]) {
		sess.Cookie = cookie
		sess.Password = ""
		return P115PhoneDone, nil
	}
	errno, _ := p115Errno(payload)
	data := payload.obj("data")
	if data != nil {
		if uid := data.str("user_id"); uid != "" {
			sess.UserID = uid
		} else if id := data.integer("user_id"); id != 0 {
			sess.UserID = strconv.FormatInt(id, 10)
		}
		sess.CodeID = data.str("code_id", "token", "sign")
		sess.SsoMode = data.str("sso_mode")
	}
	switch errno {
	case 90059:
		sess.Challenge = "resubmit"
		return P115PhoneChallenge, c.phoneSendSMS(ctx, sess, "verify_code")
	case 40101010, 70128:
		sess.Challenge = "two_step"
		return P115PhoneChallenge, c.phoneSendSMS(ctx, sess, "login_from_two_step")
	case 10098, 40101004, 40103000:
		return "", newError("115", KindManual, "115 触发图形验证码，手机号登录暂不支持点选验证，请改用扫码登录")
	case 40101045:
		return "", newError("115", KindAuth, "115 账号或密码错误")
	default:
		msg := p115Msg(payload)
		if msg == "" {
			msg = fmt.Sprintf("登录失败（errno %d）", errno)
		}
		return "", newError("115", KindAuth, "115 %s", msg)
	}
}

func (c *P115) phoneSendSMS(ctx context.Context, sess *P115PhoneSession, tpl string) error {
	if sess.UserID == "" {
		return newError("115", KindManual, "115 需要短信验证但未返回 user_id，请改用扫码登录")
	}
	payload, _, err := c.phonePost(ctx, "/app/1.0/web/1.0/code/sms/login", url.Values{
		"user_id": {sess.UserID}, "tpl": {tpl}, "cv21": {"2"},
	})
	if err != nil {
		return err
	}
	if truthy(payload["state"]) {
		return nil
	}
	errno, _ := p115Errno(payload)
	if errno == 20026 || errno == 20028 || errno == 20038 {
		return newError("115", KindManual, "115 发短信需图形验证码，请改用扫码登录")
	}
	msg := p115Msg(payload)
	if msg == "" {
		msg = fmt.Sprintf("短信发送失败（errno %d）", errno)
	}
	return newError("115", KindAuth, "115 %s", msg)
}

// PhoneLoginVerify completes a challenge with the SMS code.
func (c *P115) PhoneLoginVerify(ctx context.Context, sess *P115PhoneSession, code string) error {
	code = strings.TrimSpace(code)
	if code == "" || sess.Challenge == "" {
		return newError("115", KindInvalid, "请先完成手机号密码登录并获取短信验证码")
	}
	if sess.Challenge == "resubmit" {
		st, err := c.phoneSubmit(ctx, sess, code)
		if err != nil {
			return err
		}
		if st != P115PhoneDone {
			return newError("115", KindAuth, "115 短信验证未通过")
		}
		return nil
	}
	form := url.Values{"account": {sess.UserID}, "code": {code}}
	if sess.CodeID != "" {
		form.Set("code_id", sess.CodeID)
	}
	if sess.SsoMode != "" {
		form.Set("sso_mode", sess.SsoMode)
	}
	payload, header, err := c.phonePost(ctx, "/app/1.0/web/1.0/login/vip", form)
	if err != nil {
		return err
	}
	cookie := p115CookieFrom(payload, header)
	if cookie == "" {
		msg := p115Msg(payload)
		if msg == "" {
			msg = "短信验证未通过"
		}
		return newError("115", KindAuth, "115 %s", msg)
	}
	sess.Cookie = cookie
	sess.Password = ""
	return nil
}
