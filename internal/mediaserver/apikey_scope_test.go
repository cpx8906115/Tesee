package mediaserver_test

import (
	"context"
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
	"github.com/cpx8906115/Tesee/internal/store"
)

// Read-only API keys on the Emby surface (schema v33): safe
// methods pass, writes are 403; expired keys are 401; full keys
// and session tokens write as before.
func TestEmbyReadOnlyAPIKey(t *testing.T) {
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
	svc := mediaserver.New(st, settings,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	hash, _ := auth.HashPassword("correct horse")
	user, err := st.CreateUser(ctx, "admin", hash)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.EmbyHandler())
	t.Cleanup(srv.Close)

	_, readTok, err := st.CreateAPIKeyScoped(ctx, user.ID, "reader",
		store.APIKeyScopeRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, fullTok, err := st.CreateAPIKey(ctx, user.ID, "full")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	_, expiredTok, err := st.CreateAPIKeyScoped(ctx, user.ID, "expired",
		store.APIKeyScopeFull, &past)
	if err != nil {
		t.Fatal(err)
	}
	sessTok, err := st.CreateSession(ctx, user.ID, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path, token string) int {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
		req.Header.Set("X-Emby-Token", token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	fav := "/Users/1/FavoriteItems/1"
	if code := do("GET", "/System/Info", readTok); code != 200 {
		t.Errorf("read key GET: %d, want 200", code)
	}
	if code := do("HEAD", "/System/Info", readTok); code == 403 || code == 401 {
		t.Errorf("read key HEAD: %d, want pass", code)
	}
	// (PUT favourite has no route at all: mux 405s first.)
	for _, method := range []string{"POST", "DELETE"} {
		if code := do(method, fav, readTok); code != 403 {
			t.Errorf("read key %s favourite: %d, want 403", method, code)
		}
	}
	if code := do("POST", "/Auth/Keys", readTok); code != 403 {
		t.Errorf("read key create key: %d, want 403", code)
	}
	if code := do("GET", "/System/Info", expiredTok); code != 401 {
		t.Errorf("expired key GET: %d, want 401", code)
	}
	// Full key / session: the write reaches the handler (item 1
	// does not exist, so not 200 — but never the scope 403).
	if code := do("POST", fav, fullTok); code == 403 || code == 401 {
		t.Errorf("full key POST favourite: %d, want handler reached", code)
	}
	if code := do("POST", fav, sessTok); code == 403 || code == 401 {
		t.Errorf("session POST favourite: %d, want handler reached", code)
	}
}
