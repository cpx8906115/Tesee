package drives

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuangyaQRLoginFlow(t *testing.T) {
	polls := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/v1/auth/device/code":
			if body["client_id"] != guangyaClientID || body["device_id"] == "" {
				t.Errorf("device/code body = %v", body)
			}
			_, _ = w.Write([]byte(`{"device_code":"dc1","user_code":"UC1",` +
				`"verification_uri_complete":"https://www.guangyapan.com/auth/device?user_code=UC1",` +
				`"expires_in":"120","interval":"2"}`))
		case "/v1/auth/token":
			if body["device_code"] != "dc1" ||
				body["grant_type"] != "urn:ietf:params:oauth:grant-type:device_code" {
				t.Errorf("token body = %v", body)
			}
			polls++
			if polls == 1 {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"at1","refresh_token":"rt1","expires_in":3600}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()
	c := NewGuangya(GuangyaConfig{Bases: map[string]string{"account": mock.URL}})
	ctx := context.Background()
	sess, err := c.QRLoginStart(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sess.DeviceCode != "dc1" || sess.UserCode != "UC1" ||
		sess.ExpiresIn != 120 || sess.Interval != 2 || sess.VerifyURL == "" {
		t.Fatalf("sess = %+v", sess)
	}
	st, err := c.QRLoginPoll(ctx, &sess)
	if err != nil || st != GuangyaQRPending {
		t.Fatalf("poll1 = %s err=%v", st, err)
	}
	st, err = c.QRLoginPoll(ctx, &sess)
	if err != nil || st != GuangyaQRDone ||
		sess.AccessToken != "at1" || sess.RefreshTok != "rt1" {
		t.Fatalf("poll2 = %s sess=%+v err=%v", st, sess, err)
	}
}

func TestGuangyaQRLoginDeniedExpired(t *testing.T) {
	for _, tc := range []struct{ errCode, want string }{
		{"access_denied", GuangyaQRDenied},
		{"expired_token", GuangyaQRExpired},
	} {
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"` + tc.errCode + `"}`))
		}))
		c := NewGuangya(GuangyaConfig{Bases: map[string]string{"account": mock.URL}})
		sess := GuangyaQRSession{DeviceCode: "dc"}
		st, err := c.QRLoginPoll(context.Background(), &sess)
		mock.Close()
		if err != nil || st != tc.want {
			t.Fatalf("%s: st=%s err=%v", tc.errCode, st, err)
		}
	}
}
