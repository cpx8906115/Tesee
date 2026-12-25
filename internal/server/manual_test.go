package server_test

// P2 manual endpoints regression (real PostgreSQL + httptest):
// auth, cloud_write gate, check-in idempotency through the same
// Engine (success never re-called, failure ≤3/day + 30min wait,
// force bypasses only the wait), qB download add in category
// tesee, and manual transfer confirm passthrough.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/cloudsvc"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

type fakeCheckinSource struct {
	name  string
	calls atomic.Int32
	fail  bool
}

func (s *fakeCheckinSource) Name() string { return s.name }
func (s *fakeCheckinSource) Checkin(context.Context) (checkin.Result, error) {
	s.calls.Add(1)
	if s.fail {
		return checkin.Result{}, errors.New("upstream boom")
	}
	return checkin.Result{Points: 5, Detail: "签到成功"}, nil
}

type fakeLinkHandler struct {
	calls     atomic.Int32
	lastLink  tgbot.Link
	confirmed bool
}

func (f *fakeLinkHandler) Handle(_ context.Context, link tgbot.Link, confirmed bool) (tgbot.LinkResult, error) {
	f.calls.Add(1)
	f.lastLink, f.confirmed = link, confirmed
	if link.Kind == tgbot.KindHDHaven && !confirmed {
		return tgbot.LinkResult{Status: tgbot.StatusNeedsConfirm, Kind: link.Kind,
			Title: "某电影", Points: 8, Cap: 0,
			Message: "《某电影》解锁需 8 积分（自动上限 0），确认后解锁。"}, nil
	}
	return tgbot.LinkResult{OK: true, Status: tgbot.StatusTransferred,
		Kind: link.Kind, Pan: link.Kind, TargetDir: "sylink",
		TransferStatus: "ok", Message: "✅ 已转存到 sylink"}, nil
}

func postJSON(t *testing.T, client *http.Client, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := client.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestManualEndpointsGateAuthAndFlows(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	_ = settings.Set(ctx, "pt_enabled", "1")
	_ = settings.Set(ctx, "checkin_enabled", "1")
	cloud := cloudsvc.New(st, settings)
	okSrc := &fakeCheckinSource{name: "oksrc"}
	failSrc := &fakeCheckinSource{name: "failsrc", fail: true}
	engine := checkin.New(checkin.Options{
		Pool: st.Pool(), Settings: settings,
		Sources: []checkin.Source{okSrc, failSrc},
		Enabled: cloud.WriteEnabled,
	})
	ptSvc := pt.New(st, settings)
	ptSvc.RequestInterval = 0
	links := &fakeLinkHandler{}

	// PT site double: attendance page already signed in.
	ptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body>您今天已经签到过了</body></html>")
	}))
	defer ptSrv.Close()
	if _, err := ptSvc.CreateSite(ctx, "示例站", ptSrv.URL, true, "c_secure_uid=1"); err != nil {
		t.Fatal(err)
	}

	// qB double.
	var qbCategory, qbURLs string
	qbConflict := false
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "x"})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/torrents/add":
			_ = r.ParseMultipartForm(1 << 20)
			qbCategory, qbURLs = r.FormValue("category"), r.FormValue("urls")
			if qbConflict {
				w.WriteHeader(http.StatusConflict)
				return
			}
			fmt.Fprint(w, "Ok.")
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()
	_ = settings.Set(ctx, "qb_url", qbSrv.URL)
	_ = settings.Set(ctx, "qb_username", "u")
	_ = settings.SetSecret(ctx, "qb_password", "p")

	h := server.AdminHandler(server.Deps{
		Store: st, Settings: settings, Auth: auth.New(st, false),
		Cloud: cloud, Checkin: engine, PT: ptSvc, Links: links,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Unauthenticated: all three refuse.
	anon := &http.Client{}
	for _, path := range []string{"/api/checkin/run", "/api/downloads/add", "/api/cloud/transfer"} {
		code, _ := postJSON(t, anon, srv.URL+path, `{}`)
		if code != http.StatusUnauthorized {
			t.Errorf("anon %s = %d, want 401", path, code)
		}
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Transport: csrfTransport{}}
	code, _ := postJSON(t, client, srv.URL+"/api/auth/setup",
		`{"username":"admin","password":"correct horse","remember":true}`)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("setup = %d", code)
	}

	// Gate off (cloud_write_enabled unset): 423 everywhere, no
	// source/qB/link traffic at all.
	for path, body := range map[string]string{
		"/api/checkin/run":    `{"scope":"all"}`,
		"/api/downloads/add":  `{"url":"magnet:?xt=urn:btih:abc"}`,
		"/api/cloud/transfer": `{"link":"https://115.com/s/abc123"}`,
	} {
		code, out := postJSON(t, client, srv.URL+path, body)
		if code != http.StatusLocked {
			t.Errorf("gate-off %s = %d (%v), want 423", path, code, out)
		}
	}
	if okSrc.calls.Load() != 0 || failSrc.calls.Load() != 0 ||
		links.calls.Load() != 0 || qbURLs != "" {
		t.Fatalf("gate-off touched upstreams: ok=%d fail=%d links=%d qb=%q",
			okSrc.calls.Load(), failSrc.calls.Load(), links.calls.Load(), qbURLs)
	}

	_ = settings.Set(ctx, "cloud_write_enabled", "1")

	// Validation.
	if code, _ := postJSON(t, client, srv.URL+"/api/checkin/run", `{"scope":"bogus"}`); code != 400 {
		t.Errorf("bad scope = %d, want 400", code)
	}
	if code, _ := postJSON(t, client, srv.URL+"/api/downloads/add", `{"url":"ftp://x/y"}`); code != 400 {
		t.Errorf("bad download url = %d, want 400", code)
	}
	if code, _ := postJSON(t, client, srv.URL+"/api/cloud/transfer", `{"link":"hello"}`); code != 400 {
		t.Errorf("unrecognized link = %d, want 400", code)
	}

	// Check-in scope=all: cloud outcomes + PT result in one pass.
	code, out := postJSON(t, client, srv.URL+"/api/checkin/run", `{"scope":"all"}`)
	if code != 200 {
		t.Fatalf("checkin run = %d (%v)", code, out)
	}
	cloudOut, _ := out["cloud"].(map[string]any)
	outcomes, _ := cloudOut["outcomes"].([]any)
	if len(outcomes) != 2 {
		t.Fatalf("cloud outcomes=%v", out)
	}
	ptOut, _ := out["pt"].([]any)
	if len(ptOut) != 1 {
		t.Fatalf("pt outcomes=%v", out)
	}
	if okSrc.calls.Load() != 1 || failSrc.calls.Load() != 1 {
		t.Fatalf("calls ok=%d fail=%d", okSrc.calls.Load(), failSrc.calls.Load())
	}

	// Second pass: success source never re-called
	// (skipped_success), failure waits out the 30min interval
	// (skipped_wait) — same Engine idempotency as the scheduler.
	code, out = postJSON(t, client, srv.URL+"/api/checkin/run", `{"scope":"cloud"}`)
	if code != 200 {
		t.Fatalf("checkin rerun = %d (%v)", code, out)
	}
	statuses := map[string]string{}
	cloudOut, _ = out["cloud"].(map[string]any)
	for _, raw := range cloudOut["outcomes"].([]any) {
		o := raw.(map[string]any)
		statuses[o["source"].(string)] = o["status"].(string)
	}
	if statuses["oksrc"] != checkin.StatusSkippedSuccess ||
		statuses["failsrc"] != checkin.StatusSkippedWait {
		t.Fatalf("rerun statuses=%v", statuses)
	}
	if okSrc.calls.Load() != 1 || failSrc.calls.Load() != 1 {
		t.Fatalf("rerun re-called sources: ok=%d fail=%d",
			okSrc.calls.Load(), failSrc.calls.Load())
	}

	// force bypasses only the wait; the 3/day cap still binds.
	for i := 0; i < 2; i++ {
		code, _ = postJSON(t, client, srv.URL+"/api/checkin/run",
			`{"scope":"cloud","force":true}`)
		if code != 200 {
			t.Fatalf("force run %d = %d", i, code)
		}
	}
	if failSrc.calls.Load() != 3 {
		t.Fatalf("fail calls=%d, want cap 3", failSrc.calls.Load())
	}
	code, out = postJSON(t, client, srv.URL+"/api/checkin/run",
		`{"scope":"cloud","force":true}`)
	if code != 200 {
		t.Fatalf("checkin run code = %d", code)
	}
	cloudOut, _ = out["cloud"].(map[string]any)
	for _, raw := range cloudOut["outcomes"].([]any) {
		o := raw.(map[string]any)
		if o["source"] == "failsrc" && o["status"] != checkin.StatusSkippedExhausted {
			t.Fatalf("exhausted status=%v", o)
		}
	}
	if failSrc.calls.Load() != 3 {
		t.Fatalf("cap breached: fail calls=%d", failSrc.calls.Load())
	}
	// Records persisted in real PG.
	var successRows int
	if err := st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM checkin_records WHERE success`).Scan(&successRows); err != nil || successRows != 1 {
		t.Fatalf("checkin_records success=%d err=%v", successRows, err)
	}

	// Download add: magnet lands in category tesee; 409 = already.
	code, out = postJSON(t, client, srv.URL+"/api/downloads/add",
		`{"url":"magnet:?xt=urn:btih:0123456789abcdef"}`)
	if code != 200 || out["status"] != "added" || out["category"] != "tesee" {
		t.Fatalf("download add = %d (%v)", code, out)
	}
	if qbCategory != "tesee" || !strings.Contains(qbURLs, "magnet:") {
		t.Fatalf("qb form category=%q urls=%q", qbCategory, qbURLs)
	}
	qbConflict = true
	code, out = postJSON(t, client, srv.URL+"/api/downloads/add",
		`{"magnet":"magnet:?xt=urn:btih:0123456789abcdef"}`)
	if code != 200 || out["status"] != "already" {
		t.Fatalf("download already = %d (%v)", code, out)
	}

	// Manual transfer: needs_confirm is a 200 prompt; confirm
	// retry passes confirmed=true through to the chain.
	code, out = postJSON(t, client, srv.URL+"/api/cloud/transfer",
		`{"link":"https://hdhaven.com/resources/01234567-89ab-cdef-0123-456789abcdef"}`)
	if code != 200 || out["status"] != "needs_confirm" || out["points"] != float64(8) {
		t.Fatalf("needs_confirm = %d (%v)", code, out)
	}
	if links.confirmed {
		t.Fatal("first transfer call must be unconfirmed")
	}
	code, out = postJSON(t, client, srv.URL+"/api/cloud/transfer",
		`{"link":"https://hdhaven.com/resources/01234567-89ab-cdef-0123-456789abcdef","confirm":true}`)
	if code != 200 || out["status"] != "transferred" || !links.confirmed {
		t.Fatalf("confirmed transfer = %d (%v) confirmed=%v", code, out, links.confirmed)
	}
	// Pasted text with extraction code is detected like TG.
	code, out = postJSON(t, client, srv.URL+"/api/cloud/transfer",
		`{"link":"分享 https://115.com/s/abc123 提取码: wxyz"}`)
	if code != 200 || links.lastLink.Kind != tgbot.Kind115 || links.lastLink.Code != "wxyz" {
		t.Fatalf("share text = %d (%v) link=%+v", code, out, links.lastLink)
	}
}
