package subs

// Batch-6 wiring tests: candidate search from HDHaven (mock),
// unlock gated off by default (record-only), gate opening executes
// exactly once through the PG ledger.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/unlock"
)

const testSlug = "01234567-89ab-cdef-0123-456789abcdef"

type mockHDHaven struct {
	searchHits atomic.Int32
	unlockHits atomic.Int32
	failSearch bool
}

func (m *mockHDHaven) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/resources", func(w http.ResponseWriter, r *http.Request) {
		m.searchHits.Add(1)
		if m.failSearch {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"code":"INTERNAL","message":"boom"}`)
			return
		}
		fmt.Fprintf(w, `{"data":{"items":[{"slug":%q,"title":"复仇者联盟5 2026 2160p","year":2026,`+
			`"unlock_points":0,"pan_type":"115","is_unlocked":false}],"pages":1}}`, testSlug)
	})
	mux.HandleFunc("/resources/"+testSlug, func(w http.ResponseWriter, r *http.Request) {
		// Price re-check detail: same free candidate.
		fmt.Fprintf(w, `{"data":{"slug":%q,"title":"复仇者联盟5 2026 2160p","year":2026,`+
			`"unlock_points":0,"pan_type":"115","is_unlocked":false}}`, testSlug)
	})
	mux.HandleFunc("/resources/"+testSlug+"/unlock", func(w http.ResponseWriter, r *http.Request) {
		m.unlockHits.Add(1)
		fmt.Fprint(w, `{"data":{"url":"https://115.com/s/abc123?password=xy12","already_owned":false}}`)
	})
	mux.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"1","points":100}}`)
	})
	return mux
}

func mockClients(t *testing.T, mock *mockHDHaven) *UnlockClients {
	t.Helper()
	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)
	return &UnlockClients{
		HDHaven:    &unlock.HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"},
		configured: map[string]bool{unlock.SourceHDHaven: true},
	}
}

func TestWiringSearchRecordOnlyThenGatedUnlock(t *testing.T) {
	ctx := context.Background()
	mock := &mockHDHaven{}
	f := newFixture(t, Options{ShareTransfer: func(context.Context, string, string, string, string) error {
		return nil // transfer chain stub: unlock execution succeeds
	}}) // default wiring
	if f.engine.wiring == nil {
		t.Fatal("default wiring not installed")
	}
	f.engine.wiring.clientOverride = mockClients(t, mock)
	sub := f.mustCreate(t, Subscription{
		Title: "复仇者联盟5", TmdbID: 123, MediaType: MediaMovie, Year: 2026})

	// Gates default off: search records the candidate, unlock is
	// deferred, upstream unlock never called, no ledger row.
	res, err := f.engine.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 1 || res.Deferred != 1 || res.Offered != 0 || res.Failed != 0 {
		t.Fatalf("record-only run: %+v", res)
	}
	if mock.unlockHits.Load() != 0 {
		t.Fatal("unlock called while gated off")
	}
	cands, _ := f.engine.ListCandidates(ctx, sub.ID, false)
	if len(cands) != 1 || cands[0].Status != CandidatePending || cands[0].Source != "hdhaven" {
		t.Fatalf("candidates: %+v", cands)
	}
	ledger := &PGLedger{Pool: f.engine.pool}
	if _, ok, _ := ledger.Get(ctx, "hdhaven", testSlug); ok {
		t.Fatal("ledger row created while gated off")
	}

	// Write gate on but unlock gate still paused (auto_unlock off).
	_ = f.settings.Set(ctx, KeyWriteEnabled, "1")
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if mock.unlockHits.Load() != 0 {
		t.Fatal("unlock called while auto_unlock off")
	}

	// Open the unlock gate: exactly one unlock, ledger unlocked
	// with link, candidate accepted.
	_ = f.settings.Set(ctx, KeyAutoUnlock, "1")
	_ = f.settings.Set(ctx, KeyUnlockDailyMax, "2")
	res, err = f.engine.RunOnce(ctx)
	// Subscription may not be due yet (normal recheck schedule);
	// force via CheckOne if the run checked nothing.
	if err == nil && res.Checked == 0 {
		if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if mock.unlockHits.Load() != 1 {
		t.Fatalf("unlock hits=%d want 1", mock.unlockHits.Load())
	}
	entry, ok, err := ledger.Get(ctx, "hdhaven", testSlug)
	if err != nil || !ok || entry.Status != unlock.StatusUnlocked ||
		!strings.Contains(entry.Link, "115.com/s/abc123") {
		t.Fatalf("ledger entry: %+v ok=%v err=%v", entry, ok, err)
	}
	cands, _ = f.engine.ListCandidates(ctx, sub.ID, false)
	if cands[0].Status != CandidateAccepted {
		t.Fatalf("candidate status=%q want accepted", cands[0].Status)
	}

	// Recheck never re-unlocks an accepted candidate.
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if mock.unlockHits.Load() != 1 {
		t.Fatalf("re-unlock hits=%d", mock.unlockHits.Load())
	}
}

func TestWiringSearchSourceIsolation(t *testing.T) {
	ctx := context.Background()
	mock := &mockHDHaven{}
	f := newFixture(t, Options{})
	clients := mockClients(t, mock)
	// 聚影 configured but its endpoint 500s: HDHaven results stand.
	jyingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, `{"message":"boom"}`)
	}))
	t.Cleanup(jyingSrv.Close)
	clients.Jying = &unlock.Jying{BaseURL: jyingSrv.URL, Token: "tok"}
	clients.configured[unlock.SourceJying] = true
	f.engine.wiring.clientOverride = clients

	sub := f.mustCreate(t, Subscription{
		Title: "复仇者联盟5", TmdbID: 123, MediaType: MediaMovie, Year: 2026})
	res, err := f.engine.RunOnce(ctx)
	if err != nil || res.Failed != 0 || res.Candidates != 1 {
		t.Fatalf("isolated search: res=%+v err=%v", res, err)
	}
	_ = sub

	// All configured sources failing fails the search (backoff).
	mock.failSearch = true
	f2 := newFixture(t, Options{})
	f2.engine.wiring.clientOverride = mockClients(t, mock)
	f2.mustCreate(t, Subscription{
		Title: "复仇者联盟5", TmdbID: 123, MediaType: MediaMovie, Year: 2026})
	res, err = f2.engine.RunOnce(ctx)
	if !errors.Is(err, ErrAllFailed) || res.Failed != 1 {
		t.Fatalf("all-fail search: res=%+v err=%v", res, err)
	}
}

func TestPGLedgerClaimLifecycle(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	ledger := &PGLedger{Pool: f.engine.pool}

	claimed, _, err := ledger.Claim(ctx, unlock.Entry{
		Source: "hdhaven", ResourceKey: "k1", Title: "片", Points: 5})
	if err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	// Pending row blocks a second claim (anti-double-spend).
	claimed, existing, err := ledger.Claim(ctx, unlock.Entry{
		Source: "hdhaven", ResourceKey: "k1", Title: "片", Points: 5})
	if err != nil || claimed || existing.Status != unlock.StatusPending {
		t.Fatalf("pending claim: claimed=%v existing=%+v err=%v", claimed, existing, err)
	}
	// Fail -> re-claim allowed.
	if err := ledger.Fail(ctx, "hdhaven", "k1", "boom"); err != nil {
		t.Fatal(err)
	}
	claimed, _, err = ledger.Claim(ctx, unlock.Entry{
		Source: "hdhaven", ResourceKey: "k1", Title: "片", Points: 5})
	if err != nil || !claimed {
		t.Fatalf("re-claim after fail: claimed=%v err=%v", claimed, err)
	}
	// Complete -> unlocked with link; further claims reuse.
	before, after := 100, 95
	if err := ledger.Complete(ctx, "hdhaven", "k1", unlock.Result{
		Link: "https://115.com/s/x", PanType: "115", PointsCost: 5,
		PointsBefore: &before, PointsAfter: &after,
	}, 5); err != nil {
		t.Fatal(err)
	}
	claimed, existing, err = ledger.Claim(ctx, unlock.Entry{
		Source: "hdhaven", ResourceKey: "k1", Title: "片", Points: 5})
	if err != nil || claimed || existing.Status != unlock.StatusUnlocked ||
		existing.Link != "https://115.com/s/x" || existing.Points != 5 {
		t.Fatalf("unlocked claim: claimed=%v existing=%+v err=%v", claimed, existing, err)
	}
	n, err := ledger.CountSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("CountSince=%d err=%v", n, err)
	}
}

func TestParseEpisodeRange(t *testing.T) {
	cases := []struct {
		in               string
		season, from, to int
	}{
		{"S01E01-E12", 1, 1, 12},
		{"S02E05", 2, 5, 5},
		{"第1-12集", 0, 1, 12},
		{"第5集", 0, 5, 5},
		{"", 0, 0, 0},
		{"全集", 0, 0, 0},
	}
	for _, c := range cases {
		s, from, to := parseEpisodeRange(c.in)
		if s != c.season || from != c.from || to != c.to {
			t.Errorf("parseEpisodeRange(%q)=%d,%d,%d want %d,%d,%d",
				c.in, s, from, to, c.season, c.from, c.to)
		}
	}
}

func TestGateConfigDefaultsPaused(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	cfg := GateConfigFromSettings(ctx, f.settings)
	if cfg.AutoUnlock || cfg.DailyMax != 0 || cfg.PerRunMax != 3 {
		t.Fatalf("default gate must be paused: %+v", cfg)
	}
	if WriteEnabled(ctx, f.settings) {
		t.Fatal("write gate must default off")
	}
}
