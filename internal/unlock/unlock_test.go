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
	// Per-item cap 0 = unlimited (the exception).
	if d := CheckItemPoints(999, 0); !d.Allowed {
		t.Errorf("per-item 0 unlimited: %+v", d)
	}
	if d := CheckItemPoints(9, 8); d.Allowed {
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
	cfg := GateConfig{HDHavenDirectMaxPoints: 0, RE0DirectMaxPoints: 8}
	if cfg.DirectMaxPoints(SourceHDHaven) != 0 || cfg.DirectMaxPoints(SourceRE0) != 8 {
		t.Errorf("source caps wrong")
	}
	if cfg.DirectMaxPoints(SourceJying) != 0 {
		t.Errorf("jying direct cap defaults free-only")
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
		HDHavenDirectMaxPoints: 0, RE0DirectMaxPoints: 8}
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
				Source: SourceRE0, ResourceKey: "slug-1", Points: 3})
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
	client := &fakeClient{source: SourceRE0, res: Result{Link: "x", Status: "ok"}}
	svc := &Service{Ledger: ledger, Gate: openGate()}
	_, err := svc.Unlock(ctx, client,
		Candidate{Source: SourceRE0, Slug: "slug-1", Points: 3, NeedsUnlock: true},
		Options{Direct: true})
	if !errors.Is(err, ErrUnlockPending) {
		t.Fatalf("pending must block: err=%v", err)
	}
	if client.calls.Load() != 0 {
		t.Fatalf("upstream called despite pending row")
	}
	// Failed row may be re-claimed.
	if err := ledger.Fail(ctx, SourceRE0, "slug-1", "boom"); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Unlock(ctx, client,
		Candidate{Source: SourceRE0, Slug: "slug-1", Points: 3, NeedsUnlock: true},
		Options{Direct: true})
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

// --- RE0: playlist 权威 / resources 500 降级 ----------------------------

func TestRE0PlaylistAuthoritative(t *testing.T) {
	resourcesHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case re0PlaylistPath:
			fmt.Fprint(w, `{"data":{"items":[
				{"slug":"r1","title":"片 1080p","unlock_points":0,"pan_type":"guangya","tmdb_id":"42","share_size":"1.5GB"},
				{"slug":"r2","title":"别的片","unlock_points":0,"pan_type":"115","tmdb_id":"999"}
			]}}`)
		case re0Resources:
			resourcesHit = true
			w.WriteHeader(500)
			fmt.Fprint(w, `{"code":"INTERNAL_ERROR","message":"boom"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := &RE0{BaseURL: srv.URL}
	cands, err := c.Search(context.Background(),
		SearchQuery{TMDBID: "42", MediaType: "movie", Title: "片"})
	if err != nil {
		t.Fatal(err)
	}
	if resourcesHit {
		t.Error("playlist had items; resources must not be consulted")
	}
	if len(cands) != 1 || cands[0].Slug != "r1" || cands[0].PanType != "guangya" {
		t.Fatalf("candidates: %+v", cands)
	}
	if cands[0].SizeBytes != 1536<<20 {
		t.Errorf("size parsed: %d", cands[0].SizeBytes)
	}
}

func TestRE0Resources500Degrades(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case re0PlaylistPath:
			fmt.Fprint(w, `{"data":{"items":[]}}`)
		case re0Resources:
			w.WriteHeader(500)
			fmt.Fprint(w, `{"code":"INTERNAL_ERROR","message":"boom"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := &RE0{BaseURL: srv.URL}
	// TMDB path: playlist empty + resources 500 => no candidates, no error.
	cands, err := c.Search(context.Background(), SearchQuery{TMDBID: "42", Title: "片"})
	if err != nil || len(cands) != 0 {
		t.Fatalf("tmdb degrade: cands=%v err=%v", cands, err)
	}
	// Keyword path: resources 500 => no candidates, no error.
	cands, err = c.Search(context.Background(), SearchQuery{Title: "片"})
	if err != nil || len(cands) != 0 {
		t.Fatalf("keyword degrade: cands=%v err=%v", cands, err)
	}
}

func TestRE0AuthErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"code":"unauthorized","message":"请先登录"}`)
	}))
	defer srv.Close()
	c := &RE0{BaseURL: srv.URL}
	_, err := c.Search(context.Background(), SearchQuery{TMDBID: "42"})
	if AsError(err).Kind != KindAuth || !AsError(err).Terminal() {
		t.Fatalf("auth must propagate terminally: %v", err)
	}
}

func TestRE0UnlockAlreadyOwnedAndCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == re0CurrentPath:
			fmt.Fprint(w, `{"data":{"user":{"id":"1","nickname":"n"},"points":50}}`)
		case strings.HasSuffix(r.URL.Path, "/unlock"):
			fmt.Fprint(w, `{"data":{"url":"https://www.guangyapan.com/s/xyz","access_code":"c1","already_owned":true,"pan_type":"guangya"}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := &RE0{BaseURL: srv.URL}
	cand := Candidate{Source: SourceRE0, Slug: "r1", Points: 9, NeedsUnlock: true}
	if _, err := c.Unlock(context.Background(), cand, 8); AsError(err).Code != "PRICE_EXCEEDS_LIMIT" {
		t.Fatalf("over cap: %v", err)
	}
	res, err := c.Unlock(context.Background(), cand, 9)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "already_owned" || res.PointsCost != 0 {
		t.Errorf("already_owned free: %+v", res)
	}
	if res.Link != "https://www.guangyapan.com/s/xyz?code=c1" {
		t.Errorf("guangya code folded: %q", res.Link)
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
	client := &fakeClient{source: SourceRE0, res: Result{Link: "should-not-be-used"}}
	svc := &Service{Ledger: NewMemoryLedger(), Gate: DefaultGateConfig()} // paused
	cand := Candidate{Source: SourceRE0, Slug: "free1", Points: 0,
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
	// Per-run budget still applies to zero-point auto unlocks.
	if dec := EvaluateGateForPrice(open, Usage{ThisRun: 1}, false, 0); dec.Allowed {
		t.Fatalf("zero-point bypassed per-run budget: %+v", dec)
	}
}

// Price unknown (no price field upstream) must not auto-unlock as
// a free 0-point candidate: it needs confirmation, and even then
// counts against the daily budget as paid.
func TestPriceUnknownNeedsConfirm(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{source: SourceRE0, res: Result{Link: "l", Status: "ok"}}
	cand := Candidate{Source: SourceRE0, Slug: "u1", Title: "片",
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
