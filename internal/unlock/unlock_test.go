package unlock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- slug 规范化 -------------------------------------------------------

func TestCanonicalHDHavenSlug(t *testing.T) {
	compact := "0123456789abcdef0123456789abcdef"
	want := "01234567-89ab-cdef-0123-456789abcdef"
	if got := CanonicalHDHavenSlug(compact); got != want {
		t.Errorf("compact: got %q want %q", got, want)
	}
	if got := CanonicalHDHavenSlug(strings.ToUpper(compact)); got != want {
		t.Errorf("upper compact: got %q want %q", got, want)
	}
	if got := CanonicalHDHavenSlug(want); got != want {
		t.Errorf("already canonical changed: %q", got)
	}
	if got := CanonicalHDHavenSlug(" some-slug_1 "); got != "some-slug_1" {
		t.Errorf("non-uuid slug mangled: %q", got)
	}
	if got := CanonicalHDHavenSlug("0123456789abcdef"); got != "0123456789abcdef" {
		t.Errorf("16-hex must pass through: %q", got)
	}
	// Ledger key: compact and hyphenated forms are the same resource.
	a := Candidate{Source: SourceHDHaven, Slug: compact}
	b := Candidate{Source: SourceHDHaven, Slug: want}
	if a.ResourceKey() != b.ResourceKey() {
		t.Errorf("resource keys differ: %q vs %q", a.ResourceKey(), b.ResourceKey())
	}
}

func TestHDHavenSlugVariantsBounded(t *testing.T) {
	compact := "0123456789abcdef0123456789abcdef"
	canonical := "01234567-89ab-cdef-0123-456789abcdef"
	variants := HDHavenSlugVariants(compact)
	if len(variants) > 3 {
		t.Fatalf("variants not bounded to 3: %v", variants)
	}
	if variants[0] != canonical {
		t.Errorf("canonical must be first: %v", variants)
	}
	variants = HDHavenSlugVariants(canonical)
	if len(variants) != 2 || variants[0] != canonical || variants[1] != compact {
		t.Errorf("canonical input variants: %v", variants)
	}
	if v := HDHavenSlugVariants("plain-slug"); len(v) > 3 || v[0] != "plain-slug" {
		t.Errorf("plain slug variants: %v", v)
	}
}

// --- 门控 0 = 暂停 -----------------------------------------------------

func TestGateZeroMeansPaused(t *testing.T) {
	open := GateConfig{AutoUnlock: true, DailyMax: 2, PerRunMax: 1}
	if dec := EvaluateGate(open, Usage{}, false); !dec.Allowed {
		t.Fatalf("open gate refused: %+v", dec)
	}
	cases := []struct {
		name   string
		cfg    GateConfig
		manual bool
	}{
		{"auto off", GateConfig{AutoUnlock: false, DailyMax: 2, PerRunMax: 1}, false},
		{"auto off manual", GateConfig{AutoUnlock: false, DailyMax: 2, PerRunMax: 1}, true},
		{"daily 0", GateConfig{AutoUnlock: true, DailyMax: 0, PerRunMax: 1}, false},
		{"daily 0 manual", GateConfig{AutoUnlock: true, DailyMax: 0, PerRunMax: 1}, true},
		{"per-run 0", GateConfig{AutoUnlock: true, DailyMax: 2, PerRunMax: 0}, false},
		{"per-run 0 manual", GateConfig{AutoUnlock: true, DailyMax: 2, PerRunMax: 0}, true},
		{"negative daily", GateConfig{AutoUnlock: true, DailyMax: -1, PerRunMax: 1}, false},
		{"defaults paused", DefaultGateConfig(), false},
	}
	for _, tc := range cases {
		dec := EvaluateGate(tc.cfg, Usage{}, tc.manual)
		if dec.Allowed || !dec.Paused {
			t.Errorf("%s: want paused refusal, got %+v", tc.name, dec)
		}
	}
	// Budget exhaustion is deferred, not paused.
	if dec := EvaluateGate(open, Usage{ThisRun: 1}, false); dec.Allowed || dec.Paused {
		t.Errorf("per-run budget: %+v", dec)
	}
	// Manual bypasses per-run count but not the daily count.
	if dec := EvaluateGate(open, Usage{ThisRun: 99}, true); !dec.Allowed {
		t.Errorf("manual per-run exempt: %+v", dec)
	}
	if dec := EvaluateGate(open, Usage{Today: 2}, true); dec.Allowed || dec.Paused {
		t.Errorf("manual daily budget: %+v", dec)
	}
	if dec := EvaluateGate(open, Usage{Today: 2}, false); dec.Allowed {
		t.Errorf("auto daily budget: %+v", dec)
	}
}

// --- 积分上限 ----------------------------------------------------------

func TestPointsCaps(t *testing.T) {
	// Direct cap 0 = free only.
	if d := CheckDirectPoints(0, 0, false); !d.Allowed {
		t.Errorf("free under cap 0: %+v", d)
	}
	if d := CheckDirectPoints(5, 0, false); d.Allowed || !d.NeedsConfirm {
		t.Errorf("paid under cap 0 must need confirm: %+v", d)
	}
	if d := CheckDirectPoints(5, 0, true); !d.Allowed || d.MaxPoints != 5 {
		t.Errorf("confirmed pays full price: %+v", d)
	}
	if d := CheckDirectPoints(5, 8, false); !d.Allowed || d.MaxPoints != 8 {
		t.Errorf("under cap auto, max_points=max(price,cap): %+v", d)
	}
	if d := CheckDirectPoints(9, 8, false); !d.NeedsConfirm {
		t.Errorf("over cap needs confirm: %+v", d)
	}
	// B1: per-item cap 0 = paid paused; unlimited is explicit.
	if d := CheckItemPoints(999, 0, false); d.Allowed {
		t.Errorf("per-item 0 must pause paid: %+v", d)
	}
	if d := CheckItemPoints(0, 0, false); !d.Allowed {
		t.Errorf("per-item 0 must pass free: %+v", d)
	}
	if d := CheckItemPoints(999, 0, true); !d.Allowed {
		t.Errorf("explicit unlimited: %+v", d)
	}
	if d := CheckItemPoints(9, 8, false); d.Allowed {
		t.Errorf("per-item over cap: %+v", d)
	}
	// Reserve.
	bal := 10
	if d := CheckBalanceReserve(&bal, 6, 5); d.Allowed {
		t.Errorf("reserve breached: %+v", d)
	}
	if d := CheckBalanceReserve(nil, 6, 5); !d.Allowed {
		t.Errorf("unknown balance must not block: %+v", d)
	}
	// Source caps.
	cfg := GateConfig{HDHavenDirectMaxPoints: 8}
	if cfg.DirectMaxPoints(SourceHDHaven) != 8 {
		t.Errorf("source caps wrong")
	}
	// 2026-12-31 budget package: the auto cap covers 聚影 too.
	if cfg.DirectMaxPoints(SourceJying) != 8 {
		t.Errorf("jying direct cap must share the auto budget cap")
	}
}

// --- 台账防重复 --------------------------------------------------------

type fakeClient struct {
	source string
	calls  atomic.Int32
	res    Result
	err    error
	delay  time.Duration
}

func (f *fakeClient) Source() string { return f.source }
func (f *fakeClient) Profile(context.Context) (Profile, error) {
	return Profile{Points: 100}, nil
}
func (f *fakeClient) Search(context.Context, SearchQuery) ([]Candidate, error) {
	return nil, nil
}
func (f *fakeClient) Checkin(context.Context) (CheckinResult, error) {
	return CheckinResult{}, nil
}
func (f *fakeClient) Unlock(ctx context.Context, cand Candidate, maxPoints int) (Result, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	if f.err != nil {
		return Result{}, f.err
	}
	return f.res, nil
}

func openGate() GateConfig {
	return GateConfig{AutoUnlock: true, DailyMax: 10, PerRunMax: 5,
		HDHavenDirectMaxPoints: 0, MaxPointsUnlimited: true}
}

func TestLedgerReuseNoDoubleSpend(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{source: SourceHDHaven,
		res: Result{Link: "https://115.com/s/abc?password=x", PanType: "115", Status: "ok"}}
	svc := &Service{Ledger: NewMemoryLedger(), Gate: openGate()}
	cand := Candidate{Source: SourceHDHaven, Title: "片", Points: 0, NeedsUnlock: true,
		Slug: "0123456789abcdef0123456789abcdef"} // compact form

	res, err := svc.Unlock(ctx, client, cand, Options{Direct: true})
	if err != nil || res.Reused {
		t.Fatalf("first unlock: %+v err=%v", res, err)
	}
	// Second time with the hyphenated form: same ledger row, reused.
	cand.Slug = "01234567-89ab-cdef-0123-456789abcdef"
	res, err = svc.Unlock(ctx, client, cand, Options{Direct: true})
	if err != nil || !res.Reused || res.Link == "" || res.PointsCost != 0 {
		t.Fatalf("reuse: %+v err=%v", res, err)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("upstream called %d times, want 1", client.calls.Load())
	}
	// Reuse bypasses a now-closed gate (no spend involved).
	svc.Gate = DefaultGateConfig()
	if res, err = svc.Unlock(ctx, client, cand, Options{Direct: true}); err != nil || !res.Reused {
		t.Fatalf("reuse under closed gate: %+v err=%v", res, err)
	}
}

func TestLedgerConcurrentClaimOneWinner(t *testing.T) {
	ctx := context.Background()
	ledger := NewMemoryLedger()
	var wg sync.WaitGroup
	var wins atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, _, err := ledger.Claim(ctx, Entry{
				Source: SourceHDHaven, ResourceKey: "slug-1", Points: 3})
			if err == nil && claimed {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claim winners = %d, want 1", wins.Load())
	}
	// Pending row blocks a second service unlock without upstream call.
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "x", Status: "ok"}}
	svc := &Service{Ledger: ledger, Gate: openGate()}
	_, err := svc.Unlock(ctx, client,
		Candidate{Source: SourceHDHaven, Slug: "slug-1", Points: 3, NeedsUnlock: true},
		Options{Direct: true, Confirmed: true})
	if !errors.Is(err, ErrUnlockPending) {
		t.Fatalf("pending must block: err=%v", err)
	}
	if client.calls.Load() != 0 {
		t.Fatalf("upstream called despite pending row")
	}
	// Failed row may be re-claimed.
	if err := ledger.Fail(ctx, SourceHDHaven, "slug-1", "boom"); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Unlock(ctx, client,
		Candidate{Source: SourceHDHaven, Slug: "slug-1", Points: 3, NeedsUnlock: true},
		Options{Direct: true, Confirmed: true})
	if err != nil || res.Link != "x" || client.calls.Load() != 1 {
		t.Fatalf("re-claim after failure: %+v err=%v calls=%d", res, err, client.calls.Load())
	}
}

func TestServiceGateAndConfirmFlow(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "l", Status: "ok"}}
	cand := Candidate{Source: SourceHDHaven, Slug: "s1", Title: "片", Points: 5, NeedsUnlock: true}

	// Gate paused (daily 0): manual also refused, no upstream call.
	svc := &Service{Ledger: NewMemoryLedger(),
		Gate: GateConfig{AutoUnlock: true, DailyMax: 0, PerRunMax: 1}}
	_, err := svc.Unlock(ctx, client, cand, Options{Direct: true, Manual: true, Confirmed: true})
	var gateErr *GateError
	if !errors.As(err, &gateErr) || !gateErr.Decision.Paused {
		t.Fatalf("want paused GateError, got %v", err)
	}
	if client.calls.Load() != 0 {
		t.Fatal("upstream called under closed gate")
	}

	// Direct cap 0 + price 5: needs confirm, nothing claimed/spent.
	svc.Gate = openGate()
	_, err = svc.Unlock(ctx, client, cand, Options{Direct: true})
	var confirmErr *NeedsConfirmError
	if !errors.As(err, &confirmErr) || confirmErr.Points != 5 || confirmErr.Cap != 0 {
		t.Fatalf("want NeedsConfirmError, got %v", err)
	}
	if _, ok, _ := svc.Ledger.Get(ctx, SourceHDHaven, "s1"); ok {
		t.Fatal("needs-confirm must not claim the ledger")
	}
	// Confirmed: goes through.
	if _, err = svc.Unlock(ctx, client, cand, Options{Direct: true, Confirmed: true}); err != nil {
		t.Fatalf("confirmed unlock: %v", err)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("calls=%d want 1", client.calls.Load())
	}
}

// --- 未知错误非终态 ----------------------------------------------------

func TestUnknownErrorNonTerminal(t *testing.T) {
	if e := AsError(fmt.Errorf("weird")); e.Terminal() || !e.Retryable {
		t.Errorf("unknown error must be retryable: %+v", e)
	}
	// HDHaven: unknown business code and bare 403 are retryable.
	for name, handler := range map[string]http.HandlerFunc{
		"unknown code": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			fmt.Fprint(w, `{"code":"SOMETHING_NEW","message":"??"}`)
		},
		"bare 403": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			fmt.Fprint(w, `{"message":"forbidden"}`)
		},
		"non-json 502": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(502)
			fmt.Fprint(w, `<html>bad gateway</html>`)
		},
	} {
		srv := httptest.NewServer(handler)
		c := &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
		_, err := c.Profile(context.Background())
		srv.Close()
		if err == nil || AsError(err).Terminal() {
			t.Errorf("hdhaven %s: want retryable error, got %v", name, err)
		}
		if IsInvalidLink(err) {
			t.Errorf("hdhaven %s: must not be invalid_link", name)
		}
	}
	// Known invalid code IS terminal.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"code":"RESOURCE_NOT_FOUND","message":"gone"}`)
	}))
	defer srv.Close()
	c := &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
	_, err := c.ResourceDetail(context.Background(), "x")
	if err == nil || !AsError(err).Terminal() || AsError(err).Kind != KindInvalid {
		t.Errorf("RESOURCE_NOT_FOUND must be terminal invalid: %v", err)
	}
}

// --- HDHaven: 等价形式核实 / invalid_link 与解析失败分开 ----------------

func TestHDHavenResolveSlugVariants(t *testing.T) {
	compact := "0123456789abcdef0123456789abcdef"
	canonical := "01234567-89ab-cdef-0123-456789abcdef"
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimPrefix(r.URL.Path, "/resources/")
		hits = append(hits, slug)
		if slug == compact {
			// Compact form works upstream in this scenario; canonical 404s.
			fmt.Fprintf(w, `{"data":{"slug":%q,"title":"片","unlock_points":0,"pan_type":"115"}}`, compact)
			return
		}
		w.WriteHeader(404)
		fmt.Fprint(w, `{"code":"RESOURCE_NOT_FOUND","message":"资源不存在"}`)
	}))
	defer srv.Close()
	c := &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
	cand, err := c.ResolveSlug(context.Background(), compact)
	if err != nil {
		t.Fatalf("resolve via variant: %v (hits %v)", err, hits)
	}
	if cand.Slug != canonical {
		t.Errorf("ledger slug canonicalised: %q", cand.Slug)
	}
	if len(hits) != 2 || hits[0] != canonical || hits[1] != compact {
		t.Errorf("variant order canonical-first: %v", hits)
	}
}

func TestHDHavenResolveSlugInvalidVsParseFailure(t *testing.T) {
	// All forms 404 => proven invalid_link.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"code":"RESOURCE_NOT_FOUND","message":"资源不存在或已下架"}`)
	}))
	c := &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
	_, err := c.ResolveSlug(context.Background(), "0123456789abcdef0123456789abcdef")
	srv.Close()
	if !IsInvalidLink(err) {
		t.Fatalf("all-404 must be invalid_link, got %v", err)
	}

	// Network/unknown failure => parse failure, NOT invalid_link.
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, `{"code":"INTERNAL_ERROR","message":"boom"}`)
	}))
	defer srv.Close()
	c = &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
	_, err = c.ResolveSlug(context.Background(), "0123456789abcdef0123456789abcdef")
	if err == nil || IsInvalidLink(err) || AsError(err).Terminal() {
		t.Fatalf("500 must be retryable parse failure, got %v", err)
	}
}

func TestHDHavenUnlockFoldsCodeAndCaps(t *testing.T) {
	var unlockBody map[string]any
	profileCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/me":
			profileCalls++
			points := 100
			if profileCalls > 1 {
				points = 95
			}
			fmt.Fprintf(w, `{"data":{"id":"1","nickname":"n","points":%d}}`, points)
		case strings.HasSuffix(r.URL.Path, "/unlock"):
			_ = json.NewDecoder(r.Body).Decode(&unlockBody)
			if r.Header.Get("X-HDHaven-App-Key") != "k" ||
				r.Header.Get("Authorization") != "Bearer t" {
				t.Errorf("auth headers missing: %v", r.Header)
			}
			fmt.Fprint(w, `{"data":{"url":"https://115.com/s/abc","access_code":"pw1","already_owned":false}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := &HDHaven{BaseURL: srv.URL, AppKey: "k", AccessToken: "t"}
	cand := Candidate{Source: SourceHDHaven, Slug: "0123456789abcdef0123456789abcdef",
		PanType: "115", Points: 5, NeedsUnlock: true}
	// Over cap: refused client-side before any spend.
	if _, err := c.Unlock(context.Background(), cand, 0); AsError(err).Code != "PRICE_EXCEEDS_LIMIT" {
		t.Fatalf("over-cap unlock: %v", err)
	}
	res, err := c.Unlock(context.Background(), cand, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Link != "https://115.com/s/abc?password=pw1" {
		t.Errorf("access code not folded: %q", res.Link)
	}
	if res.PointsCost != 5 {
		t.Errorf("points cost from balance delta: %d", res.PointsCost)
	}
	if unlockBody["max_points"] != float64(5) {
		t.Errorf("max_points sent: %v", unlockBody)
	}
}

// --- 聚影 ---------------------------------------------------------------

func TestJyingSearchUnlockTokenRefresh(t *testing.T) {
	var refreshed string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-refreshed-token", "tok2")
		switch {
		case r.URL.Path == "/api/app/movies/":
			if r.Header.Get("X-App-User-Token") != "tok1" {
				t.Errorf("token header: %q", r.Header.Get("X-App-User-Token"))
			}
			fmt.Fprint(w, `{"status":"success","results":[
				{"id":7,"title":"片","media_type":"movie","resource_count":2,"tmdb_id":"42"}]}`)
		case r.URL.Path == "/api/app/movie/7/resources/":
			fmt.Fprint(w, `{"status":"success","resources":[
				{"id":11,"title":"片 2160p S01E01-E05","points":0,"resource_type":"115","access_ticket":"tk","file_size":"2GB"}],
				"has_more":false}`)
		case r.URL.Path == "/api/app/resource/11/access/":
			fmt.Fprint(w, `{"status":"success","target":"https://115.com/s/abc?pwd=old","access_code":"new1"}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"status":"error","message":"nope"}`)
		}
	}))
	defer srv.Close()
	c := &Jying{BaseURL: srv.URL, Token: "tok1",
		OnTokenRefresh: func(tok string) { refreshed = tok }}
	cands, err := c.Search(context.Background(), SearchQuery{Title: "片", MediaType: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].Slug != "7:11" || cands[0].Ticket != "tk" ||
		cands[0].PanType != "115" || cands[0].Resolution != "2160p" ||
		cands[0].EpisodeRange != "S01E01-E05" {
		t.Fatalf("candidate: %+v", cands)
	}
	if refreshed != "tok2" || c.Token != "tok2" {
		t.Errorf("token rotation captured: refreshed=%q token=%q", refreshed, c.Token)
	}
	res, err := c.Unlock(context.Background(), cands[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Link != "https://115.com/s/abc?password=new1" {
		t.Errorf("code folded/replaced: %q", res.Link)
	}
	// Cache: second unlock does not hit upstream again (server would
	// still answer, so count via token refresh side channel is weak;
	// assert same result at least).
	res2, err := c.Unlock(context.Background(), cands[0], 0)
	if err != nil || res2.Link != res.Link {
		t.Fatalf("cached unlock: %+v %v", res2, err)
	}
}

func TestJyingUnknownErrorRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, `{"status":"error","message":"something odd"}`)
	}))
	defer srv.Close()
	c := &Jying{BaseURL: srv.URL, Token: "tok"}
	_, err := c.Profile(context.Background())
	if err == nil || AsError(err).Terminal() {
		t.Fatalf("403 unknown must be retryable: %v", err)
	}
}

func TestServiceFreeLinkNoUpstreamNoGate(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "should-not-be-used"}}
	svc := &Service{Ledger: NewMemoryLedger(), Gate: DefaultGateConfig()} // paused
	cand := Candidate{Source: SourceHDHaven, Slug: "free1", Points: 0,
		Link: "https://115.com/s/free", PanType: "115", NeedsUnlock: false}
	res, err := svc.Unlock(ctx, client, cand, Options{Direct: true})
	if err != nil || res.Link != cand.Link || res.PointsCost != 0 {
		t.Fatalf("free link: %+v err=%v", res, err)
	}
	if client.calls.Load() != 0 {
		t.Fatal("upstream called for already-visible link")
	}
	res, err = svc.Unlock(ctx, client, cand, Options{Direct: true})
	if err != nil || !res.Reused {
		t.Fatalf("free link recorded then reused: %+v err=%v", res, err)
	}
}

// Zero-point unlocks do not consume the daily quota (2026-12-17):
// an exhausted daily budget blocks paid candidates only; the
// paused configuration still blocks everything.
func TestGateZeroPointExemptFromDailyBudget(t *testing.T) {
	open := GateConfig{AutoUnlock: true, DailyMax: 2, PerRunMax: 1}
	if dec := EvaluateGateForPrice(open, Usage{Today: 2}, false, 0); !dec.Allowed {
		t.Fatalf("zero-point blocked by daily budget: %+v", dec)
	}
	if dec := EvaluateGateForPrice(open, Usage{Today: 2}, true, 0); !dec.Allowed {
		t.Fatalf("manual zero-point blocked: %+v", dec)
	}
	if dec := EvaluateGateForPrice(open, Usage{Today: 2}, false, 5); dec.Allowed {
		t.Fatalf("paid allowed past daily budget: %+v", dec)
	}
	paused := GateConfig{AutoUnlock: true, DailyMax: 0, PerRunMax: 1}
	if dec := EvaluateGateForPrice(paused, Usage{}, false, 0); dec.Allowed || !dec.Paused {
		t.Fatalf("zero-point must stay paused when daily max is 0: %+v", dec)
	}
	// C4: zero-point exempt from per-run budget too; paid is not.
	if dec := EvaluateGateForPrice(open, Usage{ThisRun: 1}, false, 0); !dec.Allowed {
		t.Fatalf("zero-point blocked by per-run budget: %+v", dec)
	}
	if dec := EvaluateGateForPrice(open, Usage{ThisRun: 1}, false, 5); dec.Allowed {
		t.Fatalf("paid bypassed per-run budget: %+v", dec)
	}
}

// Price unknown (no price field upstream) must not auto-unlock as
// a free 0-point candidate: it needs confirmation, and even then
// counts against the daily budget as paid.
func TestPriceUnknownNeedsConfirm(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{source: SourceHDHaven, res: Result{Link: "l", Status: "ok"}}
	cand := Candidate{Source: SourceHDHaven, Slug: "u1", Title: "片",
		Points: 0, NeedsUnlock: true, PriceUnknown: true}
	svc := &Service{Ledger: NewMemoryLedger(), Gate: openGate()}
	_, err := svc.Unlock(ctx, client, cand, Options{Direct: true})
	var confirmErr *NeedsConfirmError
	if !errors.As(err, &confirmErr) || !confirmErr.PriceUnknown {
		t.Fatalf("want price-unknown NeedsConfirm, got %v", err)
	}
	if client.calls.Load() != 0 {
		t.Fatal("upstream called for unconfirmed unknown price")
	}
	// Daily budget exhausted: unknown price is paid, so blocked
	// even though Points==0 (a real 0-point unlock would pass).
	_, err = svc.Unlock(ctx, client, cand, Options{Direct: true, Confirmed: true,
		Usage: Usage{Today: openGate().DailyMax}})
	var gateErr *GateError
	if !errors.As(err, &gateErr) {
		t.Fatalf("want daily-budget GateError, got %v", err)
	}
	// Confirmed with budget: proceeds.
	res, err := svc.Unlock(ctx, client, cand, Options{Direct: true, Confirmed: true})
	if err != nil || res.Link != "l" || client.calls.Load() != 1 {
		t.Fatalf("confirmed unlock: %+v err=%v calls=%d", res, err, client.calls.Load())
	}
}

func TestJyingPersonalAPIKeyScope(t *testing.T) {
	var sawKey, sawTokenOnAccess bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/read/v1/movies/":
			sawKey = r.Header.Get("X-API-Key") == "pk" &&
				r.Header.Get("Authorization") == "" &&
				r.Header.Get("X-App-User-Token") == ""
			fmt.Fprint(w, `{"status":"success","results":[]}`)
		case "/api/key/v1/checkin/do/":
			if r.Header.Get("X-API-Key") != "pk" {
				t.Errorf("checkin must carry personal key")
			}
			fmt.Fprint(w, `{"status":"success","message":"签到成功","points":1,"total":9}`)
		case "/api/app/checkin/bonus-pool/":
			fmt.Fprint(w, `{"status":"success","pool":{"can_draw":false}}`)
		case "/api/app/resource/11/access/":
			sawTokenOnAccess = r.Header.Get("X-App-User-Token") == "tok" &&
				r.Header.Get("X-API-Key") == ""
			fmt.Fprint(w, `{"status":"success","target":"https://115.com/s/abc"}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"status":"error","message":"nope"}`)
		}
	}))
	defer srv.Close()
	c := &Jying{BaseURL: srv.URL, Token: "tok", APIKey: "pk"}
	if _, err := c.Search(context.Background(), SearchQuery{Title: "片"}); err != nil {
		t.Fatal(err)
	}
	if !sawKey {
		t.Error("search did not use personal API key headers")
	}
	if _, err := c.Checkin(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := c.Unlock(context.Background(),
		Candidate{ResourceID: "11", Points: 0}, 0)
	if err != nil || res.Link == "" {
		t.Fatalf("unlock: %+v %v", res, err)
	}
	if !sawTokenOnAccess {
		t.Error("unlock must use login token only, never personal key")
	}
	// Key-only client: unlock refuses locally, no upstream spend.
	keyOnly := &Jying{BaseURL: srv.URL, APIKey: "pk"}
	if _, err := keyOnly.Unlock(context.Background(),
		Candidate{ResourceID: "11", Points: 0}, 0); err == nil ||
		AsError(err).Kind != KindAuth {
		t.Fatalf("key-only unlock must auth-fail locally: %v", err)
	}
}

func TestJyingPersonalAPIKeyFallbackToToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"status":"error","message":"未登录"}`)
			return
		}
		fmt.Fprint(w, `{"status":"success","results":[]}`)
	}))
	defer srv.Close()
	c := &Jying{BaseURL: srv.URL, Token: "tok", APIKey: "bad"}
	if _, err := c.Search(context.Background(), SearchQuery{Title: "片"}); err != nil {
		t.Fatalf("fallback to login token: %v", err)
	}
}

// Personal-Key cooldown: the upstream recovery timestamp in the
// message must survive into Error.CooldownUntil (2026-12-23:
// cooldown to 08:12:28, local pause must not retry before it),
// and a 429 must not fall back from the Key to the login token.
func TestJyingCooldownUntilParsed(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	recoverAt := time.Now().In(loc).Add(2 * time.Hour).Truncate(time.Second)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, `{"status":"error","message":"个人 API Key 冷静期：因异常调用暂时暂停，%s 后自动恢复。本次原因：短时间内请求过于密集。"}`,
			recoverAt.Format("2006/01/02 15:04:05"))
	}))
	defer srv.Close()
	c := &Jying{BaseURL: srv.URL, Token: "tok", APIKey: "pk"}
	_, err := c.Search(context.Background(), SearchQuery{Title: "片"})
	e := AsError(err)
	if e == nil || e.Kind != KindThrottle {
		t.Fatalf("want throttle, got %v", err)
	}
	if !e.CooldownUntil.Equal(recoverAt) {
		t.Fatalf("CooldownUntil=%v want %v", e.CooldownUntil, recoverAt)
	}
	if hits.Load() != 1 {
		t.Fatalf("cooldown must not fall back to token, hits=%d", hits.Load())
	}

	// Retry-After delta-seconds is honoured too.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"status":"error","message":"请求过于频繁"}`)
	}))
	defer srv2.Close()
	c2 := &Jying{BaseURL: srv2.URL, APIKey: "pk"}
	_, err = c2.Search(context.Background(), SearchQuery{Title: "片"})
	if d := time.Until(AsError(err).CooldownUntil); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("Retry-After CooldownUntil in %v, want ~1h", d)
	}
}

// Every upstream request is paced (search + resource expansion),
// and expansion is capped at 2 movies × 2 pages = 5 requests.
func TestJyingSearchPacingAndExpansionCap(t *testing.T) {
	var mu sync.Mutex
	var starts []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		switch {
		case r.URL.Path == "/api/read/v1/movies/":
			fmt.Fprint(w, `{"status":"success","results":[
				{"id":1,"title":"片","media_type":"movie","resource_count":9},
				{"id":2,"title":"片2","media_type":"movie","resource_count":9},
				{"id":3,"title":"片3","media_type":"movie","resource_count":9}]}`)
		case strings.HasPrefix(r.URL.Path, "/api/read/v1/movie/"):
			fmt.Fprint(w, `{"status":"success","resources":[
				{"id":11,"title":"片 2160p","points":0,"share_link":"https://115.com/s/x"}],
				"has_more":true}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"status":"error","message":"nope"}`)
		}
	}))
	defer srv.Close()
	// The limiter is process-wide: reset so other tests'
	// pacing state cannot leak in (and clean up after).
	jyingRequestLimiter.reset()
	defer jyingRequestLimiter.reset()
	c := &Jying{BaseURL: srv.URL, APIKey: "pk", SearchInterval: 100 * time.Millisecond}
	if _, err := c.Search(context.Background(),
		SearchQuery{Title: "片", MediaType: "movie"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) != 5 {
		t.Fatalf("requests=%d want 5 (1 search + 2 movies × 2 pages)", len(starts))
	}
	// Assert the total span only, never per-gap: handler-side
	// timestamps jitter by scheduler delays under load, so
	// even a >=50ms per-gap assertion flaked in the full
	// suite (C组; scheduled starts are 0/100/200/300/400ms,
	// a delayed handler timestamp compresses the next gap).
	// The span must still cover ~4 intervals: without pacing
	// all 5 requests land within a few ms.
	if span := starts[len(starts)-1].Sub(starts[0]); span < 350*time.Millisecond {
		t.Fatalf("total span %v, want >= ~400ms (4 paced gaps)", span)
	}
}
