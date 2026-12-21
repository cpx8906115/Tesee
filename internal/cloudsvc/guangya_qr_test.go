package cloudsvc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestGuangyaQRLoginStoresTokens(t *testing.T) {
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
	_ = settings.SetSecret(ctx, "guangya_session", `{"access_token":"old","refresh_token":"old"}`)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_, _ = w.Write([]byte(`{"device_code":"dc1","user_code":"UC1",` +
				`"verification_uri_complete":"https://www.guangyapan.com/auth/device?user_code=UC1",` +
				`"expires_in":"120","interval":"2"}`))
		case "/v1/auth/token":
			_, _ = w.Write([]byte(`{"access_token":"at1","refresh_token":"rt1","expires_in":3600}`))
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()

	svc := New(st, settings)
	svc.qrBases = map[string]string{"account": mock.URL}
	mux := http.NewServeMux()
	svc.RegisterAdmin(mux, func(h http.Handler) http.Handler { return h })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/cloud/guangya/qr/start", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	var start struct {
		Token       string `json:"token"`
		ImageURL    string `json:"image_url"`
		ExpiresIn   int    `json:"expires_in"`
		PollSeconds int    `json:"poll_interval"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&start); err != nil || start.Token == "" {
		t.Fatalf("start = %+v err=%v", start, err)
	}
	resp.Body.Close()
	if start.ExpiresIn != 120 || start.PollSeconds != 2 {
		t.Fatalf("start timing = %+v", start)
	}

	img, err := http.Get(srv.URL + start.ImageURL)
	if err != nil || img.StatusCode != 200 ||
		!strings.HasPrefix(img.Header.Get("Content-Type"), "image/png") {
		t.Fatalf("image status=%v err=%v", img, err)
	}
	img.Body.Close()

	resp, err = http.Get(srv.URL + "/api/cloud/guangya/qr/status?token=" + start.Token)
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
	if v, _ := settings.Get(ctx, "guangya_access_token", ""); v != "at1" {
		t.Fatalf("stored access token mismatch")
	}
	if v, _ := settings.Get(ctx, "guangya_refresh_token", ""); v != "rt1" {
		t.Fatalf("stored refresh token mismatch")
	}
	if v, _ := settings.Get(ctx, "guangya_session", ""); v != "" {
		t.Fatalf("legacy session not cleared")
	}
	// Session consumed: second poll reports expired.
	resp, err = http.Get(srv.URL + "/api/cloud/guangya/qr/status?token=" + start.Token)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if status.Status != "expired" {
		t.Fatalf("second poll = %+v", status)
	}
}
