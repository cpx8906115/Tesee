package cloudsvc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestP115QRLoginStoresCookie(t *testing.T) {
	// A dead previous login (expired + backoff) must be
	// forgotten by the fresh QR login.
	drives.RecordAuthFailure("p115", errText("115 登录已失效，请重新登录"))
	drives.RecordAuthFailure("p115", errText("115 登录已失效，请重新登录"))
	t.Cleanup(func() { drives.ResetLoginHealth("p115") })
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/1.0/web/1.0/token/":
			_, _ = w.Write([]byte(`{"state":1,"data":{"uid":"u1","time":42,"sign":"sg","qrcode":"https://115.com/scan/dg-u1"}}`))
		case "/api/1.0/web/1.0/qrcode":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG"))
		case "/get/status/":
			_, _ = w.Write([]byte(`{"state":1,"data":{"status":2}}`))
		case "/app/1.0/wechatmini/1.0/login/qrcode/":
			_, _ = w.Write([]byte(`{"state":true,"data":{"cookie":{"UID":"777_1","CID":"c","SEID":"s","KID":"k"}}}`))
		case "/app/1.0/web/1.0/check/sso":
			_, _ = w.Write([]byte(`{"state":0,"data":{"user_id":777}}`))
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()

	svc := New(st, settings)
	svc.qrBases = map[string]string{
		"qrcode": mock.URL, "passport": mock.URL,
	}
	mux := http.NewServeMux()
	svc.RegisterAdmin(mux, func(h http.Handler) http.Handler { return h })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/cloud/p115/qr/start", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	var start struct {
		Token    string `json:"token"`
		ImageURL string `json:"image_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&start); err != nil || start.Token == "" {
		t.Fatalf("start = %+v err=%v", start, err)
	}
	resp.Body.Close()

	img, err := http.Get(srv.URL + start.ImageURL)
	if err != nil || img.StatusCode != 200 ||
		!strings.HasPrefix(img.Header.Get("Content-Type"), "image/png") {
		t.Fatalf("image status=%v err=%v", img, err)
	}
	img.Body.Close()

	resp, err = http.Get(srv.URL + "/api/cloud/p115/qr/status?token=" + start.Token)
	if err != nil {
		t.Fatal(err)
	}
	var status struct {
		Status string `json:"status"`
		Msg    string `json:"msg"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if status.Status != "done" {
		t.Fatalf("status = %+v", status)
	}
	cookie, _ := settings.Get(ctx, "p115_cookie", "")
	if cookie != "UID=777_1; CID=c; SEID=s; KID=k" {
		t.Fatalf("stored cookie mismatch")
	}
	if uid, _ := settings.Get(ctx, "p115_userid", ""); uid != "777" {
		t.Fatalf("p115_userid = %q", uid)
	}
	if snap := drives.LoginHealthSnapshot("p115"); snap.Consecutive != 0 || snap.Expired {
		t.Fatalf("health after QR login = %+v, want reset", snap)
	}
	// Session consumed: second poll reports expired, no re-exchange.
	resp, err = http.Get(srv.URL + "/api/cloud/p115/qr/status?token=" + start.Token)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if status.Status != "expired" {
		t.Fatalf("second poll = %+v", status)
	}
}
