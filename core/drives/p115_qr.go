package drives

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 115 QR-code login (ported from Tesee p115.qr_token/qr_status/
// qr_login): token -> long-poll status -> exchange for a cookie
// bound to the wechatmini app slot, the same slot the stored
// cookie already uses, so re-login does not kick the phone/web
// sessions. No stored cookie is sent on these calls.

// P115QRSession is one pending QR login. UID/Time/Sign come from
// the token endpoint; QRCode is the scan URL the QR image encodes.
type P115QRSession struct {
	UID    string
	Time   int64
	Sign   string
	QRCode string
}

// QR status codes from /get/status/: 0 waiting, 1 scanned,
// 2 confirmed, negative = expired/cancelled. The status endpoint
// long-polls (~30s); an empty data object means still waiting.
const (
	P115QRWaiting   = 0
	P115QRScanned   = 1
	P115QRConfirmed = 2
)

func (c *P115) qrHeaders(extra map[string]string) map[string]string {
	ua := c.cfg.UserAgent
	if ua == "" {
		ua = browserUA
	}
	h := map[string]string{"User-Agent": ua, "Referer": "https://115.com/"}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

// QRLoginToken fetches a fresh QR login token.
func (c *P115) QRLoginToken(ctx context.Context) (P115QRSession, error) {
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet,
		c.url("qrcode", "/api/1.0/web/1.0/token/", nil), c.qrHeaders(nil), nil)
	if err != nil {
		return P115QRSession{}, err
	}
	data := payload.obj("data")
	if !truthy(payload["state"]) || data == nil || data.str("uid") == "" {
		return P115QRSession{}, c.payloadError(payload, 200, "115 取二维码失败")
	}
	return P115QRSession{
		UID:    data.str("uid"),
		Time:   data.integer("time"),
		Sign:   data.str("sign"),
		QRCode: data.str("qrcode"),
	}, nil
}

// QRLoginImage fetches the QR PNG for a session uid from 115
// itself (no local QR encoder dependency).
func (c *P115) QRLoginImage(ctx context.Context, uid string) ([]byte, error) {
	if uid == "" {
		return nil, newError("115", KindInvalid, "115 二维码缺少 uid")
	}
	q := url.Values{"uid": {uid}}
	resp, err := c.do(ctx, PriorityBatch, http.MethodGet,
		c.url("qrcode", "/api/1.0/web/1.0/qrcode", q), c.qrHeaders(nil), nil)
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 || len(resp.Body) == 0 ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		return nil, newError("115", KindUnknown, "115 二维码图片获取失败（HTTP %d）", resp.Status)
	}
	return resp.Body, nil
}

// QRLoginStatus long-polls the scan state. Callers bound it with
// a context deadline shorter than the upstream hold (~30s); a
// deadline expiry is reported as waiting, not an error.
func (c *P115) QRLoginStatus(ctx context.Context, sess P115QRSession) (int, error) {
	q := url.Values{
		"uid":  {sess.UID},
		"time": {strconv.FormatInt(sess.Time, 10)},
		"sign": {sess.Sign},
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet,
		c.url("qrcode", "/get/status/", q), c.qrHeaders(nil), nil)
	if err != nil {
		if ctx.Err() != nil {
			return P115QRWaiting, nil
		}
		return P115QRWaiting, err
	}
	data := payload.obj("data")
	if data == nil {
		if !truthy(payload["state"]) {
			return P115QRWaiting, c.payloadError(payload, 200, "115 查二维码状态失败")
		}
		return P115QRWaiting, nil
	}
	if _, ok := data.get("status"); !ok {
		return P115QRWaiting, nil
	}
	return int(data.integer("status")), nil
}

// QRLoginResult exchanges a confirmed session for the login
// cookie ("UID=...; CID=...; SEID=...; KID=..."). The exchange
// is a write (binds the slot): never auto-retried.
func (c *P115) QRLoginResult(ctx context.Context, sess P115QRSession) (string, error) {
	form := url.Values{"app": {"wechatmini"}, "account": {sess.UID}}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost,
		c.url("passport", "/app/1.0/wechatmini/1.0/login/qrcode/", nil),
		c.qrHeaders(formCT), formBody(form))
	if err != nil {
		return "", err
	}
	data := payload.obj("data")
	var cookie jobj
	if data != nil {
		cookie = data.obj("cookie")
	}
	if !truthy(payload["state"]) || cookie == nil || cookie.str("UID") == "" {
		return "", c.payloadError(payload, 200, "115 二维码登录失败")
	}
	parts := []string{"UID=" + cookie.str("UID")}
	for _, k := range []string{"CID", "SEID", "KID"} {
		if v := cookie.str(k); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, "; "), nil
}
