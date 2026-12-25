package drives

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestP115PhoneLoginFlow(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	pemB64 := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	logins := 0
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/app/1.0/web/5.0.1/login/getKey":
			_, _ = w.Write([]byte(`{"state":true,"data":{"key":"` + pemB64 + `"}}`))
		case "/app/1.0/web/1.0/login/login":
			logins++
			if r.Form.Get("account") != "13800000000" || r.Form.Get("cipher_ver") != "2" ||
				r.Form.Get("passwd") == "" || r.Form.Get("login[ssoent]") != "A1" {
				t.Errorf("login form = %v", r.Form)
			}
			//lint:ignore SA1019 测试替身模拟 115 服务端 PKCS#1 v1.5 解密
			plain, derr := rsa.DecryptPKCS1v15(rand.Reader, key,
				mustB64(t, r.Form.Get("passwd")))
			if derr != nil || !strings.HasPrefix(string(plain), sha1hex("secret1")+"_") {
				t.Errorf("passwd plain = %q err=%v", plain, derr)
			}
			if logins == 1 {
				_, _ = w.Write([]byte(`{"state":false,"errno":90059,"data":{"user_id":4242}}`))
				return
			}
			if r.Form.Get("login[scode]") != "654321" {
				t.Errorf("resubmit scode = %q", r.Form.Get("login[scode]"))
			}
			_, _ = w.Write([]byte(`{"state":true,"data":{"user_id":4242,"cookie":{"UID":"4242_A1_x","CID":"c1","SEID":"s1","KID":"k1"}}}`))
		case "/app/1.0/web/1.0/code/sms/login":
			if r.Form.Get("user_id") != "4242" || r.Form.Get("tpl") != "verify_code" {
				t.Errorf("sms form = %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"state":true}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()
	c := NewP115(P115Config{Bases: map[string]string{"passport": mock.URL}})
	ctx := context.Background()
	sess, st, err := c.PhoneLogin(ctx, "13800000000", "secret1")
	if err != nil || st != P115PhoneChallenge || sess.Challenge != "resubmit" {
		t.Fatalf("login = %s %+v err=%v", st, sess, err)
	}
	if err := c.PhoneLoginVerify(ctx, &sess, "654321"); err != nil {
		t.Fatal(err)
	}
	if sess.Cookie != "UID=4242_A1_x; CID=c1; SEID=s1; KID=k1" || sess.Password != "" {
		t.Fatalf("sess = %+v", sess)
	}
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
