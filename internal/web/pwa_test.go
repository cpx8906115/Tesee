package web_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
	"github.com/cpx8906115/Tesee/internal/web"
)

func TestPWAAndAIAndBackupWiring(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.New(st, false)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/setup", authSvc.HandleSetup)
	mux.Handle("GET /api/auth/me", authSvc.RequireAuth(http.HandlerFunc(authSvc.HandleMe)))
	web.Register(mux, web.Deps{
		Store: st, Settings: settings, Auth: authSvc,
		Version: "test", Started: time.Now(),
		BackupDir: filepath.Join(dir, "backups"),
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Post(srv.URL+"/api/auth/setup", "application/json",
		strings.NewReader(`{"username":"admin","password":"correct horse","remember":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("setup: %d", resp.StatusCode)
	}

	// Manifest: valid JSON, icons resolve to real PNGs.
	resp, err = client.Get(srv.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "manifest") {
		t.Errorf("manifest content-type = %q", ct)
	}
	var manifest struct {
		Name  string `json:"name"`
		Icons []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
		} `json:"icons"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if manifest.Name != "Tesea" || len(manifest.Icons) < 3 {
		t.Fatalf("manifest = %+v", manifest)
	}
	for _, icon := range manifest.Icons {
		r, err := client.Get(srv.URL + icon.Src)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 200 || len(body) < 8 ||
			string(body[1:4]) != "PNG" {
			t.Errorf("icon %s: %d, %d bytes, magic %q",
				icon.Src, r.StatusCode, len(body), body[:min(8, len(body))])
		}
	}

	// Service worker at root scope, never cached.
	resp, err = client.Get(srv.URL + "/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "tesea-") || strings.Contains(string(body), "__ASSET_V__") {
		t.Fatalf("sw.js: %d", resp.StatusCode)
	}
	if resp.Header.Get("Service-Worker-Allowed") != "/" {
		t.Error("sw.js missing Service-Worker-Allowed: /")
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-cache") {
		t.Error("sw.js must be no-cache")
	}

	// Pages + shell PWA links.
	for _, p := range []string{"/ai", "/backup"} {
		r, err := client.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 200 ||
			!strings.Contains(string(b), `rel="manifest"`) ||
			!strings.Contains(string(b), "apple-touch-icon") {
			t.Errorf("%s: %d, shell missing PWA links", p, r.StatusCode)
		}
	}

	// AI status (unconfigured) and backup create/list through the
	// default-constructed services.
	var status map[string]any
	if code := getJSON(t, client, srv.URL+"/api/ai/status", &status); code != 200 {
		t.Fatalf("ai status: %d", code)
	}
	if status["configured"] != false {
		t.Fatalf("ai status = %v", status)
	}
	resp, err = client.Post(srv.URL+"/api/backups", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var created map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != 201 || created["name"] == nil {
		t.Fatalf("create backup: %d %v", resp.StatusCode, created)
	}
	var list []map[string]any
	if code := getJSON(t, client, srv.URL+"/api/backups", &list); code != 200 || len(list) != 1 {
		t.Fatalf("list backups: %d, %d entries", code, len(list))
	}
	// Unauthenticated access refused.
	for _, p := range []string{"/api/ai/status", "/api/backups"} {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 401 {
			t.Errorf("%s unauth: %d", p, r.StatusCode)
		}
	}
}
