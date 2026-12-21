package accountadmin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/accountadmin"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Account management on :8220 (moved from :8320): admin-only
// gating, user CRUD smoke, API-key scope/expiry creation +
// listing DTOs. Real PostgreSQL via testdb.
func TestAccountAdminFlow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	authSvc := auth.New(st, false)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/setup", authSvc.HandleSetup)
	mux.HandleFunc("POST /api/auth/login", authSvc.HandleLogin)
	accountadmin.Deps{Store: st}.Register(mux, authSvc.RequireAdmin)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	do := func(cookie, method, path string, body any) (int, []byte, string) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		for _, ck := range resp.Cookies() {
			if ck.Name == auth.CookieName && ck.Value != "" {
				cookie = ck.Name + "=" + ck.Value
			}
		}
		return resp.StatusCode, data, cookie
	}

	code, body, admin := do("", "POST", "/api/auth/setup",
		map[string]any{"username": "admin", "password": "admin-password"})
	if code != 200 || admin == "" {
		t.Fatalf("setup: %d %s", code, body)
	}
	// Anon 401, and the routes exist on this mux.
	if code, _, _ := do("", "GET", "/api/users", nil); code != 401 {
		t.Fatalf("anon users: %d, want 401", code)
	}
	if code, _, _ := do("", "GET", "/api/api-keys", nil); code != 401 {
		t.Fatalf("anon keys: %d, want 401", code)
	}

	// Create a normal user; it is gated out of account admin.
	code, body, _ = do(admin, "POST", "/api/users",
		map[string]any{"username": "viewer", "password": "viewer-password"})
	if code != 201 {
		t.Fatalf("create viewer: %d %s", code, body)
	}
	var viewer struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(body, &viewer)
	_, _, vc := do("", "POST", "/api/auth/login",
		map[string]any{"username": "viewer", "password": "viewer-password"})
	if vc == "" {
		t.Fatal("viewer login failed")
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/users"}, {"POST", "/api/users"},
		{"GET", "/api/api-keys"}, {"POST", "/api/api-keys"},
	} {
		if code, _, _ := do(vc, tc.method, tc.path,
			map[string]any{"username": "evil", "password": "evil-password", "app_name": "evil"}); code != 403 {
			t.Fatalf("viewer %s %s: %d, want 403", tc.method, tc.path, code)
		}
	}

	// Read-only key, 365 days (the UI default).
	code, body, _ = do(admin, "POST", "/api/api-keys",
		map[string]any{"app_name": "reader", "scope": "read", "expires_days": 365})
	if code != 200 {
		t.Fatalf("create read key: %d %s", code, body)
	}
	var created struct {
		ID        int64      `json:"id"`
		Scope     string     `json:"scope"`
		ExpiresAt *time.Time `json:"expires_at"`
		Token     string     `json:"token"`
	}
	if err := json.Unmarshal(body, &created); err != nil ||
		created.Scope != "read" || created.ExpiresAt == nil || created.Token == "" {
		t.Fatalf("read key dto: %v %s", err, body)
	}
	if d := time.Until(*created.ExpiresAt); d < 364*24*time.Hour || d > 366*24*time.Hour {
		t.Fatalf("read key expiry in %v, want ~365d", d)
	}
	// The minted token resolves as read-scope.
	if u, err := st.TokenUser(ctx, created.Token); err != nil || u.APIKeyScope != "read" {
		t.Fatalf("read token resolve: %v %+v", err, u)
	}

	// Legacy payload (no scope/expiry) stays full + never.
	code, body, _ = do(admin, "POST", "/api/api-keys",
		map[string]any{"app_name": "legacy"})
	if code != 200 {
		t.Fatalf("create legacy key: %d %s", code, body)
	}
	var legacy struct {
		Scope     string     `json:"scope"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	_ = json.Unmarshal(body, &legacy)
	if legacy.Scope != "full" || legacy.ExpiresAt != nil {
		t.Fatalf("legacy dto: %s", body)
	}

	// Explicit never-expire full key.
	code, body, _ = do(admin, "POST", "/api/api-keys",
		map[string]any{"app_name": "forever", "scope": "full", "expires_days": 0})
	if code != 200 {
		t.Fatalf("create forever key: %d %s", code, body)
	}

	// Invalid scope / expiry rejected.
	for _, bad := range []map[string]any{
		{"app_name": "x", "scope": "write"},
		{"app_name": "x", "scope": "read", "expires_days": 7},
		{"app_name": "x", "expires_days": -1},
	} {
		if code, body, _ := do(admin, "POST", "/api/api-keys", bad); code != 400 {
			t.Fatalf("bad key %v: %d %s, want 400", bad, code, body)
		}
	}

	// List carries scope/expires_at and never the token.
	code, body, _ = do(admin, "GET", "/api/api-keys", nil)
	var keys []map[string]any
	if code != 200 || json.Unmarshal(body, &keys) != nil || len(keys) != 3 {
		t.Fatalf("list keys: %d %s", code, body)
	}
	for _, k := range keys {
		if _, leaked := k["token"]; leaked {
			t.Fatalf("list leaked token: %v", k)
		}
		if k["scope"] == nil {
			t.Fatalf("list missing scope: %v", k)
		}
	}

	// Delete by id, then 404.
	if code, _, _ := do(admin, "DELETE",
		fmt.Sprintf("/api/api-keys/%d", created.ID), nil); code != 204 {
		t.Fatalf("delete key: %d, want 204", code)
	}
	if code, _, _ := do(admin, "DELETE",
		fmt.Sprintf("/api/api-keys/%d", created.ID), nil); code != 404 {
		t.Fatalf("delete missing key: %d, want 404", code)
	}
	if _, err := st.TokenUser(ctx, created.Token); err != store.ErrNotFound {
		t.Fatalf("deleted read token resolve err = %v", err)
	}

	// Guards moved from the old :8320 batch2 flow: duplicate /
	// short password, delete-self, demote-last-admin, and a
	// rename+password reset killing the old session/password.
	if code, _, _ := do(admin, "POST", "/api/users",
		map[string]any{"username": "viewer", "password": "viewer-password"}); code != 409 {
		t.Fatalf("duplicate user: %d, want 409", code)
	}
	if code, _, _ := do(admin, "POST", "/api/users",
		map[string]any{"username": "shorty", "password": "short"}); code != 400 {
		t.Fatalf("short password: %d, want 400", code)
	}
	adminUser, err := st.UserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := do(admin, "DELETE",
		fmt.Sprintf("/api/users/%d", adminUser.ID), nil); code != 400 {
		t.Fatalf("delete self: %d, want 400", code)
	}
	if code, _, _ := do(admin, "PUT",
		fmt.Sprintf("/api/users/%d", adminUser.ID),
		map[string]any{"is_admin": false}); code != 409 {
		t.Fatalf("demote last admin: %d, want 409", code)
	}
	if code, body, _ := do(admin, "PUT",
		fmt.Sprintf("/api/users/%d", viewer.ID),
		map[string]any{"username": "viewer2", "password": "new-viewer-password"}); code != 200 {
		t.Fatalf("rename+reset viewer: %d %s", code, body)
	}
	// vc is the viewer's pre-reset session (login above).
	if code, _, _ := do(vc, "GET", "/api/users", nil); code != 401 {
		t.Fatalf("old session after reset: %d, want 401", code)
	}
	if code, _, c := do("", "POST", "/api/auth/login",
		map[string]any{"username": "viewer2", "password": "viewer-password"}); code != 401 || c != "" {
		t.Fatalf("old password login: %d, want 401", code)
	}
	if code, _, c := do("", "POST", "/api/auth/login",
		map[string]any{"username": "viewer2", "password": "new-viewer-password"}); code != 200 || c == "" {
		t.Fatalf("new password login: %d, want 200", code)
	}

	// User list / role flip / delete still behave.
	code, body, _ = do(admin, "GET", "/api/users", nil)
	var users []map[string]any
	if code != 200 || json.Unmarshal(body, &users) != nil || len(users) != 2 {
		t.Fatalf("list users: %d %s", code, body)
	}
	if code, body, _ := do(admin, "PUT",
		fmt.Sprintf("/api/users/%d", viewer.ID),
		map[string]any{"is_admin": true}); code != 200 {
		t.Fatalf("promote viewer: %d %s", code, body)
	}
	if code, _, _ := do(admin, "DELETE",
		fmt.Sprintf("/api/users/%d", viewer.ID), nil); code != 200 {
		t.Fatalf("delete viewer: %d", code)
	}
}
