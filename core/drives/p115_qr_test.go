package drives

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestP115QRLoginFlow(t *testing.T) {
	var loginForm string
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("QR call leaked stored cookie to %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/api/1.0/web/1.0/token/":
			writeJSON(w, 200, `{"state":1,"code":0,"data":{"uid":"u123","time":1797596504,"sign":"s456","qrcode":"https://115.com/scan/dg-u123"}}`)
		case "/api/1.0/web/1.0/qrcode":
			if r.URL.Query().Get("uid") != "u123" {
				t.Errorf("image uid = %q", r.URL.Query().Get("uid"))
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG"))
		case "/get/status/":
			q := r.URL.Query()
			if q.Get("uid") != "u123" || q.Get("time") != "1797596504" || q.Get("sign") != "s456" {
				t.Errorf("status query = %v", q)
			}
			writeJSON(w, 200, `{"state":1,"code":0,"data":{"status":2}}`)
		case "/app/1.0/wechatmini/1.0/login/qrcode/":
			loginForm = string(body)
			writeJSON(w, 200, `{"state":true,"data":{"cookie":{"UID":"999_1_1","CID":"c1","SEID":"s1","KID":"k1"},"user_id":999}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	ctx := context.Background()
	sess, err := c.QRLoginToken(ctx)
	if err != nil || sess.UID != "u123" || sess.Time != 1797596504 || sess.Sign != "s456" ||
		sess.QRCode != "https://115.com/scan/dg-u123" {
		t.Fatalf("session = %+v err=%v", sess, err)
	}
	img, err := c.QRLoginImage(ctx, sess.UID)
	if err != nil || len(img) == 0 {
		t.Fatalf("image err=%v", err)
	}
	st, err := c.QRLoginStatus(ctx, sess)
	if err != nil || st != P115QRConfirmed {
		t.Fatalf("status = %d err=%v", st, err)
	}
	cookie, err := c.QRLoginResult(ctx, sess)
	if err != nil || cookie != "UID=999_1_1; CID=c1; SEID=s1; KID=k1" {
		t.Fatalf("cookie shape err=%v", err)
	}
	if !strings.Contains(loginForm, "app=wechatmini") || !strings.Contains(loginForm, "account=u123") {
		t.Fatalf("login form = %q", loginForm)
	}
}

func TestP115QRStatusWaitingEmptyData(t *testing.T) {
	// Long-poll expiry upstream: state=1 with empty data = waiting.
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"state":1,"code":0,"data":{}}`)
	})
	st, err := newTestP115(mock.URL).QRLoginStatus(context.Background(),
		P115QRSession{UID: "u", Time: 1, Sign: "s"})
	if err != nil || st != P115QRWaiting {
		t.Fatalf("status = %d err=%v", st, err)
	}
}
