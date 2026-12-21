package pt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestMergeSubUpdateValidation(t *testing.T) {
	base := PTSub{ID: 1, Title: "剧", Season: 1, Status: "following"}
	paused := "paused"
	sub, err := mergeSubUpdate(base, SubUpdate{Status: &paused})
	if err != nil || sub.Status != "paused" || sub.Title != "剧" {
		t.Fatalf("pause merge: %+v err=%v", sub, err)
	}
	bad := "archived"
	if _, err := mergeSubUpdate(base, SubUpdate{Status: &bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad status err=%v, want ErrInvalid", err)
	}
	neg := -1
	if _, err := mergeSubUpdate(base, SubUpdate{Season: &neg}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative season err=%v, want ErrInvalid", err)
	}
	empty := " "
	if _, err := mergeSubUpdate(base, SubUpdate{Title: &empty}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty title err=%v, want ErrInvalid", err)
	}
}

// Site cookie edit + sub pause/edit/delete through the service and
// the admin routes; the cookie value never appears in responses
// and pt_enabled is untouched by record management.
func TestPTAdminCRUDCompletion(t *testing.T) {
	svc := openTestService(t)
	ctx := context.Background()
	if err := svc.Settings.Set(ctx, KeyEnabled, "0"); err != nil {
		t.Fatal(err)
	}
	site, err := svc.CreateSite(ctx, "站", "pt.example.com", true, "uid=old")
	if err != nil {
		t.Fatal(err)
	}
	newCookie := "uid=new-secret"
	updated, err := svc.UpdateSite(ctx, site.ID, SiteUpdate{Cookie: &newCookie})
	if err != nil || !updated.HasCookie {
		t.Fatalf("update cookie: %+v err=%v", updated, err)
	}
	if got := svc.cookie(ctx, site.ID); got != newCookie {
		t.Fatalf("cookie not replaced: %q", got)
	}
	encoded, _ := json.Marshal(updated)
	if strings.Contains(string(encoded), "new-secret") {
		t.Fatalf("site JSON leaks cookie: %s", encoded)
	}
	// Empty cookie keeps, clear_cookie deletes.
	empty := ""
	if _, err := svc.UpdateSite(ctx, site.ID, SiteUpdate{Cookie: &empty}); err != nil {
		t.Fatal(err)
	}
	if got := svc.cookie(ctx, site.ID); got != newCookie {
		t.Fatalf("empty cookie must keep stored: %q", got)
	}
	cleared, err := svc.UpdateSite(ctx, site.ID, SiteUpdate{ClearCookie: true})
	if err != nil || cleared.HasCookie {
		t.Fatalf("clear cookie: %+v err=%v", cleared, err)
	}
	if _, err := svc.UpdateSite(ctx, 999999, SiteUpdate{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("update missing site err=%v, want ErrNoRows", err)
	}

	sub, err := svc.CreateSub(ctx, PTSub{Title: "剧", Season: 1, TotalEpisodes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if sub, err = svc.SetSubStatus(ctx, sub.ID, "paused"); err != nil || sub.Status != "paused" {
		t.Fatalf("pause: %+v err=%v", sub, err)
	}
	if _, err := svc.SetSubStatus(ctx, sub.ID, "bogus"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bogus status err=%v, want ErrInvalid", err)
	}
	title := "剧·改"
	if sub, err = svc.UpdateSub(ctx, sub.ID, SubUpdate{Title: &title}); err != nil ||
		sub.Title != title || sub.Status != "paused" {
		t.Fatalf("edit keeps paused: %+v err=%v", sub, err)
	}
	if err := svc.DeleteSub(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteSub(ctx, sub.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("delete missing err=%v, want ErrNoRows", err)
	}
	if v, _ := svc.Settings.Get(ctx, KeyEnabled, ""); v != "0" {
		t.Fatalf("pt_enabled changed by CRUD: %q", v)
	}

	// Routes registered (admin wrapper pass-through for the test).
	mux := http.NewServeMux()
	svc.RegisterAdmin(mux, func(h http.Handler) http.Handler { return h })
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/pt/sites/999999", `{}`},
		{"PUT", "/api/pt/subs/999999", `{}`},
		{"POST", "/api/pt/subs/999999/status", `{"status":"paused"}`},
		{"DELETE", "/api/pt/subs/999999", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404 (registered, missing row)", tc.method, tc.path, rec.Code)
		}
	}
}
