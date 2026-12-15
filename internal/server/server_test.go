package server_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

func newTestServer(t *testing.T) (*httptest.Server, *store.Settings) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	h := server.AdminHandler(server.Deps{
		Store: st, Settings: settings,
		Auth: auth.New(st, false),
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, settings
}

func TestHealthAndVersion(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, path := range []string{"/healthz", "/readyz", "/api/version"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", path, resp.StatusCode)
		}
	}
}

func TestSetupLoginMeFlow(t *testing.T) {
	srv, settings := newTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// Fresh install requires setup; me is unauthorized.
	resp, _ := client.Get(srv.URL + "/api/auth/status")
	var status map[string]bool
	json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if !status["setup_required"] || status["authenticated"] {
		t.Fatalf("status = %v", status)
	}
	resp, _ = client.Get(srv.URL + "/api/auth/me")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me before login: %d", resp.StatusCode)
	}

	// Setup creates admin and logs in.
	resp, err := client.Post(srv.URL+"/api/auth/setup", "application/json",
		strings.NewReader(`{"username":"admin","password":"correct horse","remember":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup: %d", resp.StatusCode)
	}

	// Second setup is refused.
	resp, _ = client.Post(srv.URL+"/api/auth/setup", "application/json",
		strings.NewReader(`{"username":"x","password":"correct horse"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second setup: %d", resp.StatusCode)
	}

	// Me works with the session cookie.
	resp, _ = client.Get(srv.URL + "/api/auth/me")
	var me map[string]any
	json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if me["username"] != "admin" {
		t.Fatalf("me = %v", me)
	}

	// Wrong password rejected generically.
	resp, _ = client.Post(srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"admin","password":"wrong wrong"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login: %d", resp.StatusCode)
	}

	// Settings: secret stored encrypted, masked on list, readable via Get.
	ctx := context.Background()
	if err := settings.SetSecret(ctx, "pt_cookie_1", "sensitive-value"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "media_auto_scan_hours", "24"); err != nil {
		t.Fatal(err)
	}
	got, err := settings.Get(ctx, "pt_cookie_1", "")
	if err != nil || got != "sensitive-value" {
		t.Fatalf("secret roundtrip: %q %v", got, err)
	}
	resp, _ = client.Get(srv.URL + "/api/settings")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "sensitive-value") {
		t.Fatalf("secret leaked in list: %s", body)
	}
	if !strings.Contains(string(body), `"has_value":true`) {
		t.Fatalf("list missing has_value: %s", body)
	}

	// Settings PUT semantics: bool normalized, empty plain deletes
	// (default applies), empty secret never wipes.
	put := func(key, body string) {
		t.Helper()
		req, _ := http.NewRequest("PUT", srv.URL+"/api/settings/"+key,
			strings.NewReader(body))
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatalf("PUT %s: %d", key, r.StatusCode)
		}
	}
	put("cloud_write_enabled", `{"value":"true"}`)
	if v, _ := settings.Get(ctx, "cloud_write_enabled", ""); v != "1" {
		t.Fatalf("bool normalize: %q", v)
	}
	put("tmdb_base_url", `{"value":"https://example.invalid"}`)
	put("tmdb_base_url", `{"value":""}`)
	if v, _ := settings.Get(ctx, "tmdb_base_url", "DEFAULT"); v != "DEFAULT" {
		t.Fatalf("empty plain must restore default: %q", v)
	}
	put("pt_cookie_1", `{"value":"","secret":true}`)
	if v, _ := settings.Get(ctx, "pt_cookie_1", ""); v != "sensitive-value" {
		t.Fatalf("empty secret wiped value: %q", v)
	}

	// Logout revokes the session.
	resp, _ = client.Post(srv.URL+"/api/auth/logout", "application/json", strings.NewReader(`{}`))
	resp.Body.Close()
	resp, _ = client.Get(srv.URL + "/api/auth/me")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me after logout: %d", resp.StatusCode)
	}
}
