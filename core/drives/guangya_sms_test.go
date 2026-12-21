package drives

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuangyaSMSLoginFlow(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/v1/shield/captcha/init":
			if body["action"] != "POST:/v1/auth/verification" {
				t.Errorf("captcha body = %v", body)
			}
			_, _ = w.Write([]byte(`{"captcha_token":"ct1"}`))
		case "/v1/auth/verification":
			if r.Header.Get("X-Captcha-Token") != "ct1" ||
				body["phone_number"] != "+86 13800000000" || body["target"] != "ANY" {
				t.Errorf("verification header/body = %q %v", r.Header.Get("X-Captcha-Token"), body)
			}
			_, _ = w.Write([]byte(`{"verification_id":"vid1"}`))
		case "/v1/auth/verification/verify":
			if body["verification_id"] != "vid1" || body["verification_code"] != "123456" {
				t.Errorf("verify body = %v", body)
			}
			_, _ = w.Write([]byte(`{"verification_token":"vt1"}`))
		case "/v1/auth/signin":
			if body["verification_token"] != "vt1" ||
				body["username"] != "+86 13800000000" {
				t.Errorf("signin body = %v", body)
			}
			_, _ = w.Write([]byte(`{"access_token":"at1","refresh_token":"rt1"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()
	c := NewGuangya(GuangyaConfig{Bases: map[string]string{"account": mock.URL}})
	ctx := context.Background()
	if _, err := c.SMSLoginSend(ctx, "123"); err == nil {
		t.Fatal("bad phone accepted")
	}
	sess, err := c.SMSLoginSend(ctx, "13800000000")
	if err != nil {
		t.Fatal(err)
	}
	if sess.VerificationID != "vid1" || sess.CaptchaToken != "ct1" {
		t.Fatalf("sess = %+v", sess)
	}
	if err := c.SMSLoginVerify(ctx, &sess, "123456"); err != nil {
		t.Fatal(err)
	}
	if sess.AccessToken != "at1" || sess.RefreshTok != "rt1" {
		t.Fatalf("tokens = %+v", sess)
	}
}
