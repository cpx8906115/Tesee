package server_test

// POST /api/collections/auto-generate on :8220 (moved from
// :8320 in the B组 pure-watch split): admin-only, 400 without
// a TMDB key, 502 when every TMDB fetch fails, 200 with the
// counts otherwise. DB-backed (test-pg).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestCollectionsAutoGenerateAdminPort(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := mediaserver.New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(server.AdminHandler(server.Deps{
		Store: st, Settings: settings, Auth: auth.New(st, false),
		Media: svc, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}))
	t.Cleanup(srv.Close)

	hash, err := auth.HashPassword("password-123")
	if err != nil {
		t.Fatal(err)
	}
	mkToken := func(name string, admin bool) string {
		u, err := st.CreateUserWithRole(ctx, name, hash, admin)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	adminTok := mkToken("admin", true)
	userTok := mkToken("viewer", false)

	lib, err := svc.CreateLibrary(ctx, "电影", mediaserver.LibraryMovies)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx, `
INSERT INTO items(library_id,type,name,sort_name,year,tmdb_id,path)
VALUES($1,'movie','失败片','失败片',2022,104,'/movies/失败片.mkv')`, lib.ID); err != nil {
		t.Fatal(err)
	}

	do := func(token string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+"/api/collections/auto-generate",
			strings.NewReader(`{"limit":200}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tesea-Request", "1")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: token})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		out := map[string]any{}
		_ = json.Unmarshal(body, &out)
		return resp.StatusCode, out
	}

	if code, _ := do(""); code != 401 {
		t.Fatalf("anon auto-generate: %d, want 401", code)
	}
	if code, _ := do(userTok); code != 403 {
		t.Fatalf("viewer auto-generate: %d, want 403", code)
	}
	// No TMDB key: explicit 400, nothing fabricated.
	if code, out := do(adminTok); code != 400 ||
		!strings.Contains(fmt.Sprint(out["error"]), "tmdb api key not configured") {
		t.Fatalf("auto-generate without key: %d %v, want 400", code, out)
	}

	// Key configured but TMDB always 500s: every fetch failing
	// is a failed run (502 with counts), not a green 200.
	fail := true
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "boom", 500)
			return
		}
		fmt.Fprint(w, `{"id":104,"title":"失败片","overview":"简介",`+
			`"release_date":"2022-01-01","vote_average":8.0,`+
			`"poster_path":"/p.jpg","runtime":100,`+
			`"genres":[{"name":"剧情"}],"belongs_to_collection":null}`)
	}))
	t.Cleanup(tmdb.Close)
	_ = settings.Set(ctx, "tmdb_base_url", tmdb.URL)
	_ = settings.Set(ctx, "tmdb_rate_ms", "0")
	if err := settings.SetSecret(ctx, "tmdb_api_key", "test-key"); err != nil {
		t.Fatal(err)
	}
	code, out := do(adminTok)
	if code != 502 || out["checked"] != float64(0) || out["failed"] != float64(1) ||
		out["remaining"] != float64(1) {
		t.Fatalf("all-failed auto-generate: %d %v, want 502 counts", code, out)
	}
	// TMDB recovers: 200 with counts.
	fail = false
	code, out = do(adminTok)
	if code != 200 || out["checked"] != float64(1) || out["remaining"] != float64(0) {
		t.Fatalf("recovered auto-generate: %d %v, want 200 counts", code, out)
	}
}
