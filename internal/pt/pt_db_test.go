package pt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func openTestService(t *testing.T) *Service {
	t.Helper()
	dsn := testdb.DSN(t)
	ctx := context.Background()
	st, err := store.Open(ctx, dsn, 5)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, settings)
	svc.RequestInterval = 0
	return svc
}

func TestSiteCRUDAndCookieSecret(t *testing.T) {
	svc := openTestService(t)
	ctx := context.Background()
	site, err := svc.CreateSite(ctx, "示例站", "pt.example.com", true, "c_secure_uid=1; c_secure_pass=secret")
	if err != nil {
		t.Fatal(err)
	}
	if site.BaseURL != "https://pt.example.com" || !site.HasCookie {
		t.Errorf("site=%+v", site)
	}
	// Cookie is encrypted at rest and never in the Site JSON.
	var raw string
	var secret bool
	if err := svc.Store.Pool().QueryRow(ctx,
		"SELECT value, secret FROM settings WHERE key=$1",
		CookieKey(site.ID)).Scan(&raw, &secret); err != nil {
		t.Fatal(err)
	}
	if !secret || strings.Contains(raw, "c_secure_pass=secret") {
		t.Errorf("cookie not encrypted: secret=%v raw=%q", secret, raw)
	}
	encoded, _ := json.Marshal(site)
	if strings.Contains(string(encoded), "secret") {
		t.Errorf("site JSON leaks cookie: %s", encoded)
	}
	if got := svc.cookie(ctx, site.ID); got != "c_secure_uid=1; c_secure_pass=secret" {
		t.Errorf("cookie round-trip=%q", got)
	}

	if sites, err := svc.ListSites(ctx, true); err != nil || len(sites) != 1 {
		t.Errorf("enabled sites=%v err=%v", sites, err)
	}
	if err := svc.DeleteSite(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetSite(ctx, site.ID); err == nil {
		t.Error("deleted site still readable")
	}
	if v, _ := svc.Settings.Get(ctx, CookieKey(site.ID), ""); v != "" {
		t.Error("cookie survived site deletion")
	}
}

func TestCheckinIdempotentAndFailureRecord(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	ctx := context.Background()
	var hits atomic.Int32
	var mode atomic.Value
	mode.Store("ok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/attendance.php" {
			http.NotFound(w, r)
			return
		}
		if mode.Load() == "ok" {
			fmt.Fprint(w, loggedInMark+"签到成功，获得 15 魔力，连续签到 3 天")
		} else {
			fmt.Fprint(w, loggedInMark+"签到页结构变了")
		}
	}))
	defer srv.Close()
	site, err := svc.CreateSite(ctx, "签到站", srv.URL, true, "uid=1")
	if err != nil {
		t.Fatal(err)
	}

	// Gate off: nothing happens.
	if _, err := svc.CheckinSite(ctx, false, site); !errors.Is(err, ErrWriteDisabled) {
		t.Fatalf("gate err=%v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("gate-off checkin touched the site")
	}

	first, err := svc.CheckinSite(ctx, true, site)
	if err != nil || !first.Success || first.Status != "ok" || first.Bonus != "15" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	second, err := svc.CheckinSite(ctx, true, site)
	if err != nil || !second.Success || !second.Skipped {
		t.Fatalf("second=%+v err=%v", second, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("idempotent checkin hit site %d times, want 1", hits.Load())
	}
	rows, err := svc.ListCheckins(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].SiteName != "签到站" {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}

	// Failure is recorded; an immediate retry is gated (30min).
	mode.Store("fail")
	site2, err := svc.CreateSite(ctx, "失败站", srv.URL, true, "")
	if err != nil {
		t.Fatal(err)
	}
	failed, err := svc.CheckinSite(ctx, true, site2)
	if err != nil || failed.Success || failed.Attempts != 1 {
		t.Fatalf("failed=%+v err=%v", failed, err)
	}
	before := hits.Load()
	retry, err := svc.CheckinSite(ctx, true, site2)
	if err != nil || !retry.Skipped || hits.Load() != before {
		t.Fatalf("retry=%+v err=%v hits %d→%d", retry, err, before, hits.Load())
	}
}

type fakeAdder struct {
	files []string
	urls  []string
}

func (f *fakeAdder) AddTorrentURL(_ context.Context, u, _ string) error {
	f.urls = append(f.urls, u)
	return nil
}
func (f *fakeAdder) AddTorrentFile(_ context.Context, name string, _ []byte, _ string) error {
	f.files = append(f.files, name)
	return nil
}

func TestCheckSubFlow(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	ctx := context.Background()
	// One mock site serving search + torrent download.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents.php":
			if strings.Contains(r.URL.Query().Get("search"), "不存在") {
				fmt.Fprint(w, loggedInMark+"<table></table>")
				return
			}
			fmt.Fprint(w, loggedInMark+nexusFixture)
		case "/download.php":
			fmt.Fprint(w, "d4:infoe")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := svc.CreateSite(ctx, "订阅站", srv.URL, true, "uid=1"); err != nil {
		t.Fatal(err)
	}
	sub, err := svc.CreateSub(ctx, PTSub{
		Title: "某剧", TMDBID: 123, Season: 1, TotalEpisodes: 12})
	if err != nil {
		t.Fatal(err)
	}
	svc.Missing = func(_ context.Context, _ PTSub) ([]int, error) {
		return []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, nil
	}
	adder := &fakeAdder{}
	svc.QB = adder

	// Dry run (gate off): pack picked, nothing pushed.
	res, err := svc.CheckSub(ctx, sub, CheckSubOptions{Enabled: false})
	if err != nil || !res.DryRun || len(res.Picks) != 1 || len(adder.files) != 0 {
		t.Fatalf("dry res=%+v err=%v files=%v", res, err, adder.files)
	}
	if res.Picks[0].Torrent.ID != "101" {
		t.Errorf("pick=%+v, want the free whole-season pack", res.Picks[0].Torrent)
	}

	// Enabled: pushed via site download, state advanced.
	res, err = svc.CheckSub(ctx, sub, CheckSubOptions{Enabled: true})
	if err != nil || res.Pushed != 1 || len(adder.files) != 1 {
		t.Fatalf("push res=%+v err=%v files=%v", res, err, adder.files)
	}
	stored, err := svc.GetSub(ctx, sub.ID)
	if err != nil || stored.Status != "following" || stored.FailStreak != 0 ||
		stored.LastCheckedAt == nil || stored.NextCheckAt == nil {
		t.Errorf("stored=%+v err=%v", stored, err)
	}

	// No missing → completed.
	svc.Missing = func(_ context.Context, _ PTSub) ([]int, error) { return nil, nil }
	res, err = svc.CheckSub(ctx, stored, CheckSubOptions{Enabled: true})
	if err != nil || !res.Done {
		t.Fatalf("done res=%+v err=%v", res, err)
	}
	stored, _ = svc.GetSub(ctx, sub.ID)
	if stored.Status != "completed" || stored.NextCheckAt != nil {
		t.Errorf("completed stored=%+v", stored)
	}

	// Fruitless round grows the streak and backs off.
	sub2, err := svc.CreateSub(ctx, PTSub{Title: "不存在的剧", Season: 1, TotalEpisodes: 8})
	if err != nil {
		t.Fatal(err)
	}
	svc.Missing = func(_ context.Context, _ PTSub) ([]int, error) { return []int{1}, nil }
	before := time.Now()
	res, err = svc.CheckSub(ctx, sub2, CheckSubOptions{Enabled: true})
	if err != nil || len(res.Picks) != 0 {
		t.Fatalf("fruitless res=%+v err=%v", res, err)
	}
	stored2, _ := svc.GetSub(ctx, sub2.ID)
	if stored2.FailStreak != 1 || stored2.NextCheckAt == nil ||
		stored2.NextCheckAt.Before(before.Add(50*time.Minute)) {
		t.Errorf("backoff stored=%+v", stored2)
	}
}

func TestRegisterAdminSmoke(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	ctx := context.Background()
	site, err := svc.CreateSite(ctx, "管理站", "https://pt.example.com", true, "uid=secret")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.RegisterAdmin(mux, func(h http.Handler) http.Handler { return h })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/pt/sites", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret") ||
		!strings.Contains(rec.Body.String(), `"has_cookie":true`) {
		t.Fatalf("sites %d %s", rec.Code, rec.Body.String())
	}
	// Manual poll-all route exists (PT page button) and returns
	// an empty result list when there are no subscriptions.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/pt/subs/run", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("subs/run %d %s", rec.Code, rec.Body.String())
	}
	// Push refuses while cloud_write_enabled is off (default).
	rec = httptest.NewRecorder()
	body := fmt.Sprintf(`{"site_id":%d,"torrent_id":"101"}`, site.ID)
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/pt/push", strings.NewReader(body)))
	if rec.Code != http.StatusLocked {
		t.Fatalf("push gate %d %s", rec.Code, rec.Body.String())
	}
}

func TestMasterSwitchOffBlocksAllPTActivity(t *testing.T) {
	svc := openTestService(t)
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, loggedInMark)
	}))
	defer srv.Close()
	if _, err := svc.CreateSite(ctx, "开关站", srv.URL, true, "uid=1"); err != nil {
		t.Fatal(err)
	}
	if svc.Enabled(ctx) {
		t.Fatal("PT should default to disabled on new installs")
	}
	if err := svc.Settings.Set(ctx, KeyEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	if !svc.Enabled(ctx) {
		t.Fatal("pt_enabled=1 should enable PT")
	}
	if err := svc.Settings.Set(ctx, KeyEnabled, "0"); err != nil {
		t.Fatal(err)
	}
	if svc.Enabled(ctx) {
		t.Fatal("pt_enabled=0 still enabled")
	}
	if _, err := svc.CheckinAll(ctx, true); !errors.Is(err, ErrDisabled) {
		t.Errorf("CheckinAll err=%v, want ErrDisabled", err)
	}
	if _, err := svc.Search(ctx, "x"); !errors.Is(err, ErrDisabled) {
		t.Errorf("Search err=%v, want ErrDisabled", err)
	}
	if _, err := svc.Push(ctx, true, PushRequest{DownloadURL: "magnet:?xt=urn:btih:x"}); !errors.Is(err, ErrDisabled) {
		t.Errorf("Push err=%v, want ErrDisabled", err)
	}
	if _, err := svc.RunDueSubs(ctx, CheckSubOptions{Enabled: true}); !errors.Is(err, ErrDisabled) {
		t.Errorf("RunDueSubs err=%v, want ErrDisabled", err)
	}
	if _, err := svc.RunAllSubs(ctx, CheckSubOptions{Enabled: true}); !errors.Is(err, ErrDisabled) {
		t.Errorf("RunAllSubs err=%v, want ErrDisabled", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("disabled PT touched site %d times", hits.Load())
	}
	// Sites/subscriptions data is untouched and re-enabling works.
	if sites, err := svc.ListSites(ctx, false); err != nil || len(sites) != 1 {
		t.Errorf("sites=%v err=%v", sites, err)
	}
	if err := svc.Settings.Set(ctx, KeyEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	if !svc.Enabled(ctx) {
		t.Fatal("pt_enabled=1 not re-enabled")
	}
	// Garbage stored value fails closed.
	if err := svc.Settings.Set(ctx, KeyEnabled, "banana"); err != nil {
		t.Fatal(err)
	}
	if svc.Enabled(ctx) {
		t.Fatal("pt_enabled=banana still enabled (must fail closed)")
	}
}

// CheckinAll with every site failing returns ErrAllFailed with
// the per-site rows still populated (no fake job success).
func TestCheckinAllAllFailed(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, loggedInMark+"签到页结构变了")
	}))
	defer srv.Close()
	if _, err := svc.CreateSite(ctx, "失败站", srv.URL, true, ""); err != nil {
		t.Fatal(err)
	}
	out, err := svc.CheckinAll(ctx, true)
	if !errors.Is(err, ErrAllFailed) || len(out) != 1 || out[0].Success {
		t.Fatalf("all-fail checkin: out=%+v err=%v", out, err)
	}
}
