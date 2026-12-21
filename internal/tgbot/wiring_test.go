package tgbot

// Batch-6 wiring tests: TG resource link -> unlock engine with
// points-confirm flow, share-link transfer, and the
// cloud_write_enabled gate (default off) refusing everything.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

const tgSlug = "01234567-89ab-cdef-0123-456789abcdef"

func TestLinkWiringGateOffByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(srv.Close)
	bot, settings := openTestBot(t, srv)
	ctx := context.Background()
	w := newLinkWiring(bot.Store, settings)

	// cloud_write_enabled unset: resource and share links are only
	// identified, nothing executes.
	reply, err := w.HandleLink(ctx, 42, Link{Kind: KindHDHaven, ID: tgSlug,
		URL: "https://hdhaven.com/resources/" + tgSlug})
	if err != nil || !strings.Contains(reply, "cloud_write_enabled=0") {
		t.Fatalf("gated resource reply=%q err=%v", reply, err)
	}
	reply, err = w.HandleLink(ctx, 42, Link{Kind: Kind115, ID: "abc",
		URL: "https://115.com/s/abc"})
	if err != nil || !strings.Contains(reply, "cloud_write_enabled=0") {
		t.Fatalf("gated share reply=%q err=%v", reply, err)
	}
	// Polling stays off by default (409 protection).
	if bot.PollEnabled(ctx) {
		t.Fatal("tg polling must default off")
	}
}

func TestLinkWiringUnlockConfirmFlow(t *testing.T) {
	var unlockHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/resources/"+tgSlug, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":{"slug":%q,"title":"某电影 2026","year":2026,`+
			`"unlock_points":8,"pan_type":"115","is_unlocked":false}}`, tgSlug)
	})
	mux.HandleFunc("/resources/"+tgSlug+"/unlock", func(w http.ResponseWriter, r *http.Request) {
		unlockHits.Add(1)
		fmt.Fprint(w, `{"data":{"url":"https://115.com/s/xyz?password=ab12","already_owned":false}}`)
	})
	mux.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"1","points":100}}`)
	})
	hdSrv := httptest.NewServer(mux)
	t.Cleanup(hdSrv.Close)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tgSrv.Close)
	bot, settings := openTestBot(t, tgSrv)
	ctx := context.Background()
	_ = settings.Set(ctx, "cloud_write_enabled", "1")
	_ = settings.Set(ctx, "auto_unlock", "1")
	_ = settings.Set(ctx, "unlock_daily_max", "2")
	// hdhaven_direct_max_points stays 0: 8 points needs confirmation.

	w := newLinkWiring(bot.Store, settings)
	// Build clients from settings secrets, then point HDHaven at
	// the mock (Configured() state comes from the secrets).
	_ = settings.SetSecret(ctx, "hdhaven_app_key", "k")
	_ = settings.SetSecret(ctx, "hdhaven_access_token", "t")
	clients := subs.NewUnlockClients(ctx, settings)
	clients.HDHaven.BaseURL = hdSrv.URL
	clients.HDHaven.MinInterval = 0
	clients.HDHaven.UnlockInterval = 0
	w.clientsOverride = clients

	var transfers []string
	w.transferFunc = func(_ context.Context, pan, link string) (drives.TransferResult, error) {
		transfers = append(transfers, pan+"|"+link)
		return drives.TransferResult{OK: true, Status: "ok", TargetDir: "sylink",
			LandedNames: []string{"某电影.mkv"}}, nil
	}

	reply, err := w.HandleLink(ctx, 42, Link{Kind: KindHDHaven, ID: tgSlug,
		URL: "https://hdhaven.com/resources/" + tgSlug})
	if err != nil || !strings.Contains(reply, "需 8 积分") || !strings.Contains(reply, "确认") {
		t.Fatalf("confirm ask reply=%q err=%v", reply, err)
	}
	if unlockHits.Load() != 0 {
		t.Fatal("unlocked before confirmation")
	}

	reply, err = w.HandleConfirm(ctx, 42, "确认")
	if err != nil || !strings.Contains(reply, "已解锁") || !strings.Contains(reply, "已转存") {
		t.Fatalf("confirm reply=%q err=%v", reply, err)
	}
	if unlockHits.Load() != 1 || len(transfers) != 1 ||
		!strings.HasPrefix(transfers[0], "115|https://115.com/s/xyz") {
		t.Fatalf("unlockHits=%d transfers=%v", unlockHits.Load(), transfers)
	}

	// Pending consumed exactly once.
	reply, err = w.HandleConfirm(ctx, 42, "确认")
	if err != nil || !strings.Contains(reply, "没有待确认") {
		t.Fatalf("second confirm reply=%q err=%v", reply, err)
	}
	if unlockHits.Load() != 1 {
		t.Fatal("double unlock via repeated confirm")
	}

	// Share link transfers directly when the gate is on, and a
	// transfer record lands in the DB.
	reply, err = w.HandleLink(ctx, 42, Link{Kind: KindGuangya, ID: "share1",
		URL: "https://www.guangyapan.com/s/share1", Code: "cd34"})
	if err != nil || !strings.Contains(reply, "已转存") {
		t.Fatalf("share reply=%q err=%v", reply, err)
	}
	var n int
	if err := bot.Store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM transfer_records WHERE source='tg' AND status='ok'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("transfer records=%d err=%v", n, err)
	}
}

func TestLinkWiringCancelAndJying(t *testing.T) {
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tgSrv.Close)
	bot, settings := openTestBot(t, tgSrv)
	ctx := context.Background()
	w := newLinkWiring(bot.Store, settings)

	reply, err := w.HandleLink(ctx, 42, Link{Kind: KindJying, ID: "x",
		URL: "https://www.jying.top/movie/x"})
	if err != nil || !strings.Contains(reply, "暂不支持") {
		t.Fatalf("jying reply=%q err=%v", reply, err)
	}
	// Cancel with nothing pending is a clean no-op reply.
	reply, err = w.HandleConfirm(ctx, 42, "取消")
	if err != nil || !strings.Contains(reply, "没有待确认") {
		t.Fatalf("cancel reply=%q err=%v", reply, err)
	}
}

// TestManualLinkServiceConfirmAndLedger is the P2 manual-transfer
// regression: same chain as TG, but confirmation is an explicit
// confirmed=true retry (no TG pending stash consumed/written),
// above-cap prices spend nothing until confirmed, and the PG
// unlock ledger prevents any double spend on retry.
func TestManualLinkServiceConfirmAndLedger(t *testing.T) {
	var unlockHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/resources/"+tgSlug, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":{"slug":%q,"title":"某电影 2026","year":2026,`+
			`"unlock_points":8,"pan_type":"115","is_unlocked":false}}`, tgSlug)
	})
	mux.HandleFunc("/resources/"+tgSlug+"/unlock", func(w http.ResponseWriter, r *http.Request) {
		unlockHits.Add(1)
		fmt.Fprint(w, `{"data":{"url":"https://115.com/s/xyz?password=ab12","already_owned":false}}`)
	})
	mux.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"1","points":100}}`)
	})
	hdSrv := httptest.NewServer(mux)
	t.Cleanup(hdSrv.Close)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tgSrv.Close)
	bot, settings := openTestBot(t, tgSrv)
	ctx := context.Background()

	w := newLinkWiring(bot.Store, settings)
	var transfers []string
	w.transferFunc = func(_ context.Context, pan, link string) (drives.TransferResult, error) {
		transfers = append(transfers, pan+"|"+link)
		return drives.TransferResult{OK: true, Status: "ok", TargetDir: "sylink",
			LandedNames: []string{"某电影.mkv"}}, nil
	}
	svc := &LinkService{w: w}
	link := Link{Kind: KindHDHaven, ID: tgSlug,
		URL: "https://hdhaven.com/resources/" + tgSlug}

	// Gate off: identified only, nothing executes.
	res, err := svc.Handle(ctx, link, true)
	if err != nil || res.Status != StatusGateClosed || unlockHits.Load() != 0 {
		t.Fatalf("gate-off res=%+v err=%v hits=%d", res, err, unlockHits.Load())
	}

	_ = settings.Set(ctx, "cloud_write_enabled", "1")
	_ = settings.Set(ctx, "auto_unlock", "1")
	_ = settings.Set(ctx, "unlock_daily_max", "2")
	// hdhaven_direct_max_points stays 0: 8 points needs confirmation.
	_ = settings.SetSecret(ctx, "hdhaven_app_key", "k")
	_ = settings.SetSecret(ctx, "hdhaven_access_token", "t")
	clients := subs.NewUnlockClients(ctx, settings)
	clients.HDHaven.BaseURL = hdSrv.URL
	clients.HDHaven.MinInterval = 0
	clients.HDHaven.UnlockInterval = 0
	w.clientsOverride = clients

	// Unconfirmed: needs_confirm, zero spend, no TG pending stash.
	res, err = svc.Handle(ctx, link, false)
	if err != nil || res.Status != StatusNeedsConfirm || res.Points != 8 || res.Cap != 0 {
		t.Fatalf("needs-confirm res=%+v err=%v", res, err)
	}
	if unlockHits.Load() != 0 || len(transfers) != 0 {
		t.Fatalf("spent before confirm: hits=%d transfers=%v", unlockHits.Load(), transfers)
	}
	if pending, _ := settings.Get(ctx, KeyPendingUnlock, ""); pending != "" {
		t.Fatalf("manual flow wrote TG pending stash: %q", pending)
	}

	// Confirmed: unlock + transfer, recorded as manual.
	res, err = svc.Handle(ctx, link, true)
	if err != nil || res.Status != StatusUnlocked || !res.OK ||
		res.TransferStatus != "ok" || res.TargetDir != "sylink" {
		t.Fatalf("confirmed res=%+v err=%v", res, err)
	}
	if unlockHits.Load() != 1 || len(transfers) != 1 {
		t.Fatalf("hits=%d transfers=%v", unlockHits.Load(), transfers)
	}
	var manual int
	if err := bot.Store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM transfer_records WHERE source='manual' AND status='ok'`).Scan(&manual); err != nil || manual != 1 {
		t.Fatalf("manual transfer records=%d err=%v", manual, err)
	}

	// Retry (even unconfirmed): ledger reuse, upstream not re-called.
	res, err = svc.Handle(ctx, link, false)
	if err != nil || res.Status != StatusUnlocked || !res.Reused || unlockHits.Load() != 1 {
		t.Fatalf("reuse res=%+v err=%v hits=%d", res, err, unlockHits.Load())
	}

	// Share link transfers directly under the manual source.
	res, err = svc.Handle(ctx, Link{Kind: KindGuangya, ID: "share1",
		URL: "https://www.guangyapan.com/s/share1", Code: "cd34"}, false)
	if err != nil || res.Status != StatusTransferred || !res.OK {
		t.Fatalf("share res=%+v err=%v", res, err)
	}
}

// P3-12 (2026-12-18 audit): pending confirmations are bound
// to their chat; another chat's 确认 must not consume them.
func TestPendingUnlockBoundToChat(t *testing.T) {
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tgSrv.Close)
	bot, settings := openTestBot(t, tgSrv)
	ctx := context.Background()
	w := newLinkWiring(bot.Store, settings)
	cand := unlock.Candidate{Source: unlock.SourceHDHaven, Slug: tgSlug,
		Title: "某电影", Points: 8, NeedsUnlock: true}
	if err := w.stashPending(ctx, 42, cand); err != nil {
		t.Fatal(err)
	}
	// Other chat: nothing to confirm, and 42's stash survives.
	reply, err := w.HandleConfirm(ctx, 99, "确认")
	if err != nil || !strings.Contains(reply, "没有待确认") {
		t.Fatalf("other chat confirm reply=%q err=%v", reply, err)
	}
	got, ok := w.takePending(ctx, 42)
	if !ok || got.Slug != tgSlug {
		t.Fatalf("owner pending lost: %+v ok=%v", got, ok)
	}
	// Consumed exactly once.
	if _, ok := w.takePending(ctx, 42); ok {
		t.Fatal("pending consumed twice")
	}
}

// Shared 风控 cooldown: a forwarded HDHaven link during
// cooldown is refused without any upstream call, with the
// retry time.
func TestLinkWiringHDHavenCooldownBlocksUpstream(t *testing.T) {
	var hits atomic.Int32
	hdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"data":{}}`)
	}))
	t.Cleanup(hdSrv.Close)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tgSrv.Close)
	bot, settings := openTestBot(t, tgSrv)
	ctx := context.Background()
	_ = settings.Set(ctx, "cloud_write_enabled", "1")
	_ = settings.Set(ctx, "auto_unlock", "1")
	_ = settings.Set(ctx, "unlock_daily_max", "2")
	_ = settings.SetSecret(ctx, "hdhaven_app_key", "k")
	_ = settings.SetSecret(ctx, "hdhaven_access_token", "t")
	clients := subs.NewUnlockClients(ctx, settings)
	clients.HDHaven.BaseURL = hdSrv.URL
	clients.HDHaven.MinInterval = 0
	clients.HDHaven.UnlockInterval = 0
	w := newLinkWiring(bot.Store, settings)
	w.clientsOverride = clients

	until := subs.StartSourceCooldown(ctx, settings, clients,
		unlock.SourceHDHaven, "操作行为异常，已暂时限制")
	if until.IsZero() {
		t.Fatal("cooldown not started")
	}
	reply, err := w.HandleLink(ctx, 42, Link{Kind: KindHDHaven, ID: tgSlug,
		URL: "https://hdhaven.com/resources/" + tgSlug})
	if err != nil || !strings.Contains(reply, "HDHaven风控冷却中") ||
		!strings.Contains(reply, "后再发") || !strings.Contains(reply, "未扣分") {
		t.Fatalf("cooldown reply=%q err=%v", reply, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream called during cooldown: hits=%d", hits.Load())
	}
	// Manual endpoint shares the same refusal + status.
	res, err := (&LinkService{w: w}).Handle(ctx, Link{Kind: KindHDHaven, ID: tgSlug,
		URL: "https://hdhaven.com/resources/" + tgSlug}, true)
	if err != nil || res.Status != StatusCooldown || hits.Load() != 0 {
		t.Fatalf("manual cooldown res=%+v err=%v hits=%d", res, err, hits.Load())
	}
}
