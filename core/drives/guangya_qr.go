package drives

import (
	"context"
	"fmt"
)

// Guangya QR login = OAuth device-code flow (the same public
// web client id as refresh): POST /v1/auth/device/code mints a
// device_code + user_code + verification_uri_complete (the QR
// encodes that URL; scan with the Guangya app or WeChat), then
// POST /v1/auth/token with the device_code grant polls until
// the user confirms. Codes live ~120s upstream.

// GuangyaQRSession is one pending device-code login.
type GuangyaQRSession struct {
	DeviceCode  string
	UserCode    string
	VerifyURL   string // verification_uri_complete, QR payload
	ExpiresIn   int64  // seconds
	Interval    int64  // poll interval seconds
	AccessToken string // filled on confirm
	RefreshTok  string
}

// QR poll outcomes.
const (
	GuangyaQRPending = "pending"
	GuangyaQRDone    = "done"
	GuangyaQRDenied  = "denied"
	GuangyaQRExpired = "expired"
)

type guangyaDeviceCodeRequest struct {
	ClientID string `json:"client_id"`
	DeviceID string `json:"device_id"`
	Scope    string `json:"scope"`
}

type guangyaDeviceTokenRequest struct {
	ClientID   string `json:"client_id"`
	GrantType  string `json:"grant_type"`
	DeviceCode string `json:"device_code"`
}

func guangyaUUID() string {
	h := randomHex(16)
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// QRLoginStart mints a device code for QR login.
func (c *Guangya) QRLoginStart(ctx context.Context) (GuangyaQRSession, error) {
	status, payload, err := c.accountPost(ctx, "/v1/auth/device/code",
		guangyaDeviceCodeRequest{
			ClientID: guangyaClientID,
			DeviceID: guangyaUUID(),
			Scope:    "user profile sso offline_access",
		}, "9.0.2", PriorityBatch)
	if err != nil {
		return GuangyaQRSession{}, err
	}
	sess := GuangyaQRSession{
		DeviceCode: payload.str("device_code"),
		UserCode:   payload.str("user_code"),
		VerifyURL:  payload.str("verification_uri_complete"),
		ExpiresIn:  payload.integer("expires_in"),
		Interval:   payload.integer("interval"),
	}
	if status != 200 || sess.DeviceCode == "" || sess.VerifyURL == "" {
		e := newError("guangya", KindUnknown, "光鸭取二维码失败（HTTP %d）", status)
		e.StatusCode = status
		return GuangyaQRSession{}, e
	}
	if sess.ExpiresIn <= 0 {
		sess.ExpiresIn = 120
	}
	if sess.Interval <= 0 {
		sess.Interval = 2
	}
	return sess, nil
}

// QRLoginPoll checks the device code once. On confirm the
// session carries the tokens; authorization_pending / slow_down
// stay pending, access_denied / expired_token are terminal.
func (c *Guangya) QRLoginPoll(ctx context.Context, sess *GuangyaQRSession) (string, error) {
	status, payload, err := c.accountPost(ctx, "/v1/auth/token",
		guangyaDeviceTokenRequest{
			ClientID:   guangyaClientID,
			GrantType:  "urn:ietf:params:oauth:grant-type:device_code",
			DeviceCode: sess.DeviceCode,
		}, "9.0.2", PriorityBatch)
	if err != nil {
		return GuangyaQRPending, err
	}
	if access := payload.str("access_token"); status == 200 && access != "" {
		sess.AccessToken = access
		sess.RefreshTok = payload.str("refresh_token")
		return GuangyaQRDone, nil
	}
	switch payload.str("error") {
	case "authorization_pending", "slow_down", "":
		return GuangyaQRPending, nil
	case "access_denied":
		return GuangyaQRDenied, nil
	case "expired_token":
		return GuangyaQRExpired, nil
	default:
		e := newError("guangya", KindUnknown,
			"光鸭扫码状态异常：%s（HTTP %d）", payload.str("error"), status)
		e.StatusCode = status
		return GuangyaQRPending, e
	}
}
