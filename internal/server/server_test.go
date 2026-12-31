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

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
)

// csrfTransport adds the frontend CSRF header like the real
// UI api() wrapper (cookie-session writes require it).
type csrfTransport struct{ next http.RoundTripper }

func (c csrfTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Set("X-Tesea-Request", "1")
	next := c.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(r2)
}

func newTestServer(t *testing.T) (*httptest.Server, *store.Store, *store.Settings) {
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
	return srv, st, settings
}

func TestHealthAndVersion(t *testing.T) {
	srv, _, _ := newTestServer(t)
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
	srv, st, settings := newTestServer(t)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Transport: csrfTransport{}}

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
	put("cloud_write_enabled", `{"value":"true","confirm":true}`) // B2 危险方向需服务端确认
	if v, _ := settings.Get(ctx, "cloud_write_enabled", ""); v != "1" {
		t.Fatalf("bool normalize: %q", v)
	}
	put("tmdb_base_url", `{"value":"https://example.invalid"}`)
	put("tmdb_base_url", `{"value":""}`)
	if v, _ := settings.Get(ctx, "tmdb_base_url", "DEFAULT"); v != "DEFAULT" {
		t.Fatalf("empty plain must restore default: %q", v)
	}
	if err := settings.SetSecret(ctx, "tmdb_api_key", "sensitive-value"); err != nil {
		t.Fatal(err)
	}
	put("tmdb_api_key", `{"value":"","secret":true}`)
	if v, _ := settings.Get(ctx, "tmdb_api_key", ""); v != "sensitive-value" {
		t.Fatalf("empty secret wiped value: %q", v)
	}

	// Whitelist: unknown and internal-state keys are rejected.
	for _, key := range []string{"no_such_key", "server_id", "tg_update_offset", "hdhaven_token"} {
		req, _ := http.NewRequest("PUT", srv.URL+"/api/settings/"+key,
			strings.NewReader(`{"value":"1"}`))
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT %s: %d, want 400", key, r.StatusCode)
		}
	}

	// Non-admin: settings read/write are admin-only (same as :8320).
	hash, err := auth.HashPassword("guest password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUserWithRole(ctx, "guest", hash, false); err != nil {
		t.Fatal(err)
	}
	guestJar, _ := cookiejar.New(nil)
	guest := &http.Client{Jar: guestJar, Transport: csrfTransport{}}
	resp, _ = guest.Post(srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"guest","password":"guest password"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("guest login: %d", resp.StatusCode)
	}
	resp, _ = guest.Get(srv.URL + "/api/settings")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("guest GET settings: %d, want 403", resp.StatusCode)
	}
	req, _ := http.NewRequest("PUT", srv.URL+"/api/settings/server_name",
		strings.NewReader(`{"value":"x"}`))
	r, err := guest.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("guest PUT settings: %d, want 403", r.StatusCode)
	}

	// Non-admin: the whole :8220 management surface is admin-only
	// (2026-12-16 B组收敛) — system/records/logs/downloads/
	// scheduler/archive/playback-cache/unlock-pending reads and
	// clears, backup/AI/tools/orphan, and the manual write
	// endpoints. (subs/pt/cloud/radar/checkin-records are wired
	// the same way in AdminHandler; their deps are nil here.)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/system-status"}, {"GET", "/api/records"},
		{"POST", "/api/records/clear?kind=play"},
		{"GET", "/api/logs"}, {"POST", "/api/logs/clear"},
		{"GET", "/api/scheduler"}, {"GET", "/api/downloads"},
		{"GET", "/api/archive-tasks"}, {"GET", "/api/playback/cache"},
		{"POST", "/api/playback/cache/clear"},
		{"GET", "/api/unlock/pending"},
		{"POST", "/api/unlock/pending/1/resolve"},
		{"GET", "/api/backups"}, {"POST", "/api/backups"},
		{"GET", "/api/ai/status"}, {"POST", "/api/ai/chat"},
		{"GET", "/api/subtitles/status"}, {"POST", "/api/subtitles/scan"},
		{"GET", "/api/rapid/tasks"}, {"POST", "/api/rapid/tasks"},
		{"GET", "/api/archive/orphans"},
		{"POST", "/api/archive/orphans/1/cleanup"},
		{"POST", "/api/checkin/run"}, {"POST", "/api/downloads/add"},
		{"POST", "/api/cloud/transfer"},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path,
			strings.NewReader(`{}`))
		r, err := guest.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Errorf("guest %s %s: %d, want 403", tc.method, tc.path, r.StatusCode)
		}
	}
	// Ordinary media reads / own account stay open to non-admins.
	// (Discover may 502 here: a fake tmdb_api_key is set above, so
	// it really calls upstream — anything but 403 proves access.)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/auth/me", ""},
		{"POST", "/api/recognize", `{"name":"test"}`},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path,
			strings.NewReader(tc.body))
		r, err := guest.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Errorf("guest %s %s: %d, want 200", tc.method, tc.path, r.StatusCode)
		}
	}
	resp, _ = guest.Get(srv.URL + "/api/discover")
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusUnauthorized {
		t.Errorf("guest GET /api/discover: %d, want access", resp.StatusCode)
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
