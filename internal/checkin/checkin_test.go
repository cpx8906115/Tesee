package checkin_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/store"
)

var shanghai = time.FixedZone("CST", 8*60*60)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// mockSource scripts results per call; the last entry repeats.
type mockSource struct {
	name    string
	mu      sync.Mutex
	calls   int
	results []mockResult
}

type mockResult struct {
	res checkin.Result
	err error
}

func (m *mockSource) Name() string { return m.name }

func (m *mockSource) Checkin(context.Context) (checkin.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.calls
	m.calls++
	if i >= len(m.results) {
		i = len(m.results) - 1
	}
	return m.results[i].res, m.results[i].err
}

func (m *mockSource) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newEngine builds an in-memory engine (no DB) on a fake clock at
// 2026-12-14 07:00 Shanghai.
func newEngine(clock *fakeClock, sources ...checkin.Source) *checkin.Engine {
	return checkin.New(checkin.Options{
		Sources:       sources,
		Location:      shanghai,
		Now:           clock.now,
		Logger:        quietLogger(),
		MaxAttempts:   3,
		RetryInterval: 30 * time.Minute,
	})
}

func morningClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 14, 7, 0, 0, 0, shanghai)}
}

func TestSuccessStopsForTheDay(t *testing.T) {
	clock := morningClock()
	src := &mockSource{name: "115", results: []mockResult{
		{res: checkin.Result{Points: 5, Detail: "签到成功"}},
	}}
	e := newEngine(clock, src)
	sum, err := e.RunOnce(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.AllSuccess() || sum.Outcomes[0].Status != checkin.StatusSuccess ||
		sum.Outcomes[0].Points != 5 {
		t.Fatalf("summary = %+v", sum)
	}
	clock.advance(time.Hour)
	sum, err = e.RunOnce(context.Background(), true) // even force must not re-call
	if err != nil {
		t.Fatal(err)
	}
	if sum.Outcomes[0].Status != checkin.StatusSkippedSuccess {
		t.Fatalf("second pass = %+v", sum.Outcomes[0])
	}
	if src.callCount() != 1 {
		t.Fatalf("source called %d times, want 1", src.callCount())
	}
}

func TestAlreadyDoneCountsAsSuccess(t *testing.T) {
	cases := []struct {
		name string
		res  mockResult
	}{
		{"flag", mockResult{res: checkin.Result{AlreadyDone: true}}},
		{"chinese error", mockResult{err: errors.New("今日已签到，请明天再来")}},
		{"english error", mockResult{err: errors.New("Already signed in today")}},
		{"detail wording", mockResult{res: checkin.Result{Detail: "已签到"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := morningClock()
			src := &mockSource{name: "光鸭", results: []mockResult{tc.res}}
			e := newEngine(clock, src)
			sum, err := e.RunOnce(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			if sum.Outcomes[0].Status != checkin.StatusAlready || !sum.AllSuccess() {
				t.Fatalf("outcome = %+v, want already/success", sum.Outcomes[0])
			}
			sum, _ = e.RunOnce(context.Background(), false)
			if sum.Outcomes[0].Status != checkin.StatusSkippedSuccess ||
				src.callCount() != 1 {
				t.Fatalf("already-done source re-called: %+v calls=%d",
					sum.Outcomes[0], src.callCount())
			}
		})
	}
}

func TestFailureCapAndRetryInterval(t *testing.T) {
	clock := morningClock()
	src := &mockSource{name: "mock", results: []mockResult{
		{err: errors.New("network boom")},
	}}
	e := newEngine(clock, src)
	ctx := context.Background()

	sum, _ := e.RunOnce(ctx, false) // attempt 1
	if o := sum.Outcomes[0]; o.Status != checkin.StatusFailed || o.Attempts != 1 {
		t.Fatalf("attempt1 = %+v", o)
	}
	sum, _ = e.RunOnce(ctx, false) // too soon
	if o := sum.Outcomes[0]; o.Status != checkin.StatusSkippedWait || src.callCount() != 1 {
		t.Fatalf("immediate retry not held: %+v calls=%d", o, src.callCount())
	}
	clock.advance(29 * time.Minute)
	sum, _ = e.RunOnce(ctx, false)
	if sum.Outcomes[0].Status != checkin.StatusSkippedWait {
		t.Fatalf("retry at 29m = %+v", sum.Outcomes[0])
	}
	clock.advance(2 * time.Minute) // 31m after attempt 1
	sum, _ = e.RunOnce(ctx, false) // attempt 2
	if o := sum.Outcomes[0]; o.Status != checkin.StatusFailed || o.Attempts != 2 {
		t.Fatalf("attempt2 = %+v", o)
	}
	// Force bypasses the wait but not the cap.
	sum, _ = e.RunOnce(ctx, true) // attempt 3
	if o := sum.Outcomes[0]; o.Status != checkin.StatusFailed || o.Attempts != 3 ||
		!o.Terminal() {
		t.Fatalf("attempt3 = %+v", o)
	}
	clock.advance(2 * time.Hour)
	sum, _ = e.RunOnce(ctx, true) // cap is hard, even forced
	if o := sum.Outcomes[0]; o.Status != checkin.StatusSkippedExhausted ||
		src.callCount() != 3 {
		t.Fatalf("past cap = %+v calls=%d", o, src.callCount())
	}
	if !sum.AllTerminal() || sum.AllSuccess() {
		t.Fatalf("summary terminal/success wrong: %+v", sum)
	}

	// Next local day resets the budget.
	clock.advance(24 * time.Hour)
	sum, _ = e.RunOnce(ctx, false)
	if o := sum.Outcomes[0]; o.Status != checkin.StatusFailed || o.Attempts != 1 {
		t.Fatalf("next day = %+v", o)
	}
}

// 风控防续撞 (2026-12-20): a NoRetry restriction failure is
// terminal for the day — PendingRetry stays false after the 6h
// cooldown would have expired, brief does not say 待重试， and
// the next local day gets exactly one fresh attempt.
func TestNoRetryRestrictionTerminalForDay(t *testing.T) {
	clock := morningClock()
	src := &mockSource{name: "hdhaven", results: []mockResult{
		{res: checkin.Result{NoRetry: true,
			Detail: "风控限制，今日不再重试，明日只试一次"},
			err: errors.New("操作行为异常，已暂时限制")},
		{res: checkin.Result{Points: 3, Detail: "签到成功"}},
	}}
	e := newEngine(clock, src)
	ctx := context.Background()
	sum, _ := e.RunOnce(ctx, false)
	o := sum.Outcomes[0]
	if o.Status != checkin.StatusFailed || !o.Terminal() ||
		!o.NextRetryAt.IsZero() || o.Attempts != 1 {
		t.Fatalf("restriction outcome = %+v", o)
	}
	if pending, err := e.PendingRetry(ctx); pending || err != nil {
		t.Fatalf("PendingRetry after restriction = %v, %v", pending, err)
	}
	brief, err := e.BuildBrief(ctx)
	if err != nil || strings.Contains(brief, "待重试") ||
		!strings.Contains(brief, "今日不再重试") {
		t.Fatalf("brief = %q err=%v", brief, err)
	}
	// Cooldown expiry later the same day must not re-hit upstream
	// via the retry path (PendingRetry gate above); next day the
	// single fresh probe succeeds.
	clock.advance(24 * time.Hour)
	sum, err = e.RunOnce(ctx, false)
	if err != nil || sum.Outcomes[0].Status != checkin.StatusSuccess ||
		src.callCount() != 2 {
		t.Fatalf("next day probe = %+v err=%v calls=%d",
			sum.Outcomes[0], err, src.callCount())
	}
}

func TestBriefDedupeForceAndFailure(t *testing.T) {
	clock := morningClock()
	src := &mockSource{name: "115", results: []mockResult{
		{res: checkin.Result{Points: 5}},
	}}
	var sends atomic.Int32
	var lastText atomic.Value
	failSend := atomic.Bool{}
	e := checkin.New(checkin.Options{
		Sources: []checkin.Source{src}, Location: shanghai, Now: clock.now,
		Logger: quietLogger(),
		SendBrief: func(_ context.Context, text string) error {
			if failSend.Load() {
				return errors.New("telegram down")
			}
			sends.Add(1)
			lastText.Store(text)
			return nil
		},
	})
	ctx := context.Background()
	if _, err := e.RunOnce(ctx, false); err != nil {
		t.Fatal(err)
	}

	// Failed send must not mark: retry goes through.
	failSend.Store(true)
	if sent, err := e.SendBrief(ctx, false); sent || err == nil {
		t.Fatalf("failing SendBrief = %v, %v", sent, err)
	}
	failSend.Store(false)
	if sent, err := e.SendBrief(ctx, false); !sent || err != nil {
		t.Fatalf("SendBrief after failure = %v, %v", sent, err)
	}
	if sends.Load() != 1 {
		t.Fatalf("sends = %d", sends.Load())
	}
	// Same day again: deduped. Force: resends.
	if sent, err := e.SendBrief(ctx, false); sent || err != nil {
		t.Fatalf("duplicate SendBrief = %v, %v", sent, err)
	}
	if sent, err := e.SendBrief(ctx, true); !sent || err != nil {
		t.Fatalf("forced SendBrief = %v, %v", sent, err)
	}
	if sends.Load() != 2 {
		t.Fatalf("sends after force = %d", sends.Load())
	}
	text := lastText.Load().(string)
	if !strings.Contains(text, "2026-12-14") || !strings.Contains(text, "115") ||
		!strings.Contains(text, "+5 积分") {
		t.Fatalf("brief text = %q", text)
	}
	// Next day: brief goes out again without force.
	clock.advance(24 * time.Hour)
	if sent, err := e.SendBrief(ctx, false); !sent || err != nil {
		t.Fatalf("next-day SendBrief = %v, %v", sent, err)
	}
}

func TestRunBriefsImmediatelyRetriesNonBlocking(t *testing.T) {
	clock := morningClock()
	flaky := &mockSource{name: "聚影", results: []mockResult{
		{err: errors.New("boom")},
		{err: errors.New("boom again")},
		{res: checkin.Result{Points: 8, Detail: "签到成功"}},
	}}
	dead := &mockSource{name: "HDHaven", results: []mockResult{
		{err: errors.New("cookie expired")},
	}}
	var briefs atomic.Int32
	e := checkin.New(checkin.Options{
		Sources: []checkin.Source{flaky, dead}, Location: shanghai,
		Now: clock.now, Logger: quietLogger(),
		MaxAttempts: 3, RetryInterval: 30 * time.Minute,
		SendBrief: func(_ context.Context, text string) error {
			briefs.Add(1)
			if !strings.Contains(text, "聚影") || !strings.Contains(text, "HDHaven") ||
				!strings.Contains(text, "待重试（1/3）") {
				return fmt.Errorf("brief missing pending sources: %q", text)
			}
			return nil
		},
	})
	ctx := context.Background()
	// Before the daily pass there is nothing to retry.
	if pending, err := e.PendingRetry(ctx); pending || err != nil {
		t.Fatalf("PendingRetry before Run = %v, %v", pending, err)
	}
	// Run = one pass + brief now; it must NOT sleep through the
	// 30m retry rounds (clock untouched, one call per source).
	sum, err := e.Run(ctx)
	// All sources failed: brief still sent, but the job reports
	// failure instead of fake success.
	if !errors.Is(err, checkin.ErrAllFailed) {
		t.Fatalf("Run err=%v, want ErrAllFailed", err)
	}
	if flaky.callCount() != 1 || dead.callCount() != 1 {
		t.Fatalf("calls flaky=%d dead=%d, want 1/1",
			flaky.callCount(), dead.callCount())
	}
	if sum.AllTerminal() || briefs.Load() != 1 {
		t.Fatalf("summary = %+v briefs=%d", sum, briefs.Load())
	}
	if pending, err := e.PendingRetry(ctx); !pending || err != nil {
		t.Fatalf("PendingRetry after failed Run = %v, %v", pending, err)
	}
	// Retry job passes: spacing still enforced (29m = no call),
	// then attempts 2 and 3 land; the cap holds at 3/day.
	clock.advance(29 * time.Minute)
	if _, err := e.RunOnce(ctx, false); err != nil {
		t.Fatal(err)
	}
	if flaky.callCount() != 1 {
		t.Fatalf("retry inside interval called source: %d", flaky.callCount())
	}
	clock.advance(2 * time.Minute)
	if _, err := e.RunOnce(ctx, false); !errors.Is(err, checkin.ErrAllFailed) {
		t.Fatalf("retry all-fail err=%v, want ErrAllFailed", err)
	}
	clock.advance(31 * time.Minute)
	sum, err = e.RunOnce(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if flaky.callCount() != 3 || dead.callCount() != 3 {
		t.Fatalf("calls flaky=%d dead=%d, want 3/3",
			flaky.callCount(), dead.callCount())
	}
	if !sum.AllTerminal() || sum.AllSuccess() {
		t.Fatalf("summary = %+v", sum)
	}
	if pending, err := e.PendingRetry(ctx); pending || err != nil {
		t.Fatalf("PendingRetry after terminal = %v, %v", pending, err)
	}
	// A second Run the same day: everything terminal, brief deduped,
	// no source recalled (当日幂等）.
	if _, err := e.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if briefs.Load() != 1 || flaky.callCount() != 3 || dead.callCount() != 3 {
		t.Fatalf("second Run resent/recalled: briefs=%d flaky=%d dead=%d",
			briefs.Load(), flaky.callCount(), dead.callCount())
	}
}

func TestDisabledGateTouchesNothing(t *testing.T) {
	clock := morningClock()
	src := &mockSource{name: "115", results: []mockResult{
		{res: checkin.Result{Points: 1}},
	}}
	enabled := atomic.Bool{}
	var briefs atomic.Int32
	e := checkin.New(checkin.Options{
		Sources: []checkin.Source{src}, Location: shanghai, Now: clock.now,
		Logger:  quietLogger(),
		Enabled: func(context.Context) bool { return enabled.Load() },
		SendBrief: func(context.Context, string) error {
			briefs.Add(1)
			return nil
		},
	})
	ctx := context.Background()
	sum, err := e.Run(ctx)
	if err != nil || !sum.Disabled {
		t.Fatalf("disabled Run = %+v, %v", sum, err)
	}
	if src.callCount() != 0 || briefs.Load() != 0 {
		t.Fatalf("disabled engine acted: calls=%d briefs=%d",
			src.callCount(), briefs.Load())
	}
	if sent, err := e.SendBrief(ctx, true); sent || err != nil {
		t.Fatalf("disabled SendBrief(force) = %v, %v", sent, err)
	}
	records, err := e.Records(ctx)
	if err != nil || len(records) != 1 || records[0].Attempts != 0 {
		t.Fatalf("records after disabled run = %+v, %v", records, err)
	}
	// Gate opens later the same day: full budget intact.
	enabled.Store(true)
	sum, err = e.Run(ctx)
	if err != nil || !sum.AllSuccess() || briefs.Load() != 1 {
		t.Fatalf("enabled Run = %+v, %v briefs=%d", sum, err, briefs.Load())
	}
}

func TestLocalDateBoundary(t *testing.T) {
	// 00:30 Shanghai on the 14th = 16:30 UTC on the 13th.
	clock := &fakeClock{t: time.Date(2026, 12, 14, 0, 30, 0, 0, shanghai)}
	src := &mockSource{name: "115", results: []mockResult{
		{res: checkin.Result{AlreadyDone: true}},
	}}
	e := newEngine(clock, src)
	sum, err := e.RunOnce(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Date != "2026-12-14" {
		t.Fatalf("date = %q, want local 2026-12-14", sum.Date)
	}
}

// --- real PostgreSQL -------------------------------------------------

func openDB(t *testing.T) (*store.Store, *store.Settings) {
	t.Helper()
	dsn := testdb.DSN(t)
	st, err := store.Open(context.Background(), dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	_ = settings.Set(context.Background(), "checkin_enabled", "1")
	_ = settings.Set(context.Background(), "p115_checkin_enabled", "1")
	// Migration v4 (parent agent) provides checkin_records; create it
	// here with the specified shape so tests run before and after v4
	// lands (IF NOT EXISTS makes it a no-op afterwards).
	_, err = st.Pool().Exec(context.Background(), `
CREATE TABLE IF NOT EXISTS checkin_records (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source     TEXT NOT NULL,
    date       DATE NOT NULL,
    success    BOOLEAN NOT NULL DEFAULT FALSE,
    attempts   INTEGER NOT NULL DEFAULT 0,
    detail     TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(source, date)
)`)
	if err != nil {
		t.Fatal(err)
	}
	return st, settings
}

func TestDBPersistenceAcrossRestart(t *testing.T) {
	st, settings := openDB(t)
	clock := morningClock()
	ctx := context.Background()
	var briefs atomic.Int32
	newDBEngine := func(src checkin.Source) *checkin.Engine {
		return checkin.New(checkin.Options{
			Pool: st.Pool(), Settings: settings,
			Sources: []checkin.Source{src}, Location: shanghai,
			Now: clock.now, Logger: quietLogger(),
			MaxAttempts: 3, RetryInterval: 30 * time.Minute,
			SendBrief: func(context.Context, string) error {
				briefs.Add(1)
				return nil
			},
		})
	}

	src := &mockSource{name: "PT站A", results: []mockResult{
		{err: errors.New("boom")},
		{res: checkin.Result{Points: 10, Detail: "签到成功"}},
	}}
	e1 := newDBEngine(src)
	sum, err := e1.RunOnce(ctx, false) // attempt 1 fails (all-failed => error)
	if !errors.Is(err, checkin.ErrAllFailed) || sum.Outcomes[0].Attempts != 1 {
		t.Fatalf("first pass = %+v, %v", sum, err)
	}

	// Restart: attempts and retry wait survive in the DB.
	e2 := newDBEngine(src)
	sum, _ = e2.RunOnce(ctx, false)
	if sum.Outcomes[0].Status != checkin.StatusSkippedWait || src.callCount() != 1 {
		t.Fatalf("after restart = %+v calls=%d", sum.Outcomes[0], src.callCount())
	}
	clock.advance(31 * time.Minute)
	sum, _ = e2.RunOnce(ctx, false) // attempt 2 succeeds
	if sum.Outcomes[0].Status != checkin.StatusSuccess || sum.Outcomes[0].Attempts != 2 {
		t.Fatalf("retry after restart = %+v", sum.Outcomes[0])
	}
	if sent, err := e2.SendBrief(ctx, false); !sent || err != nil {
		t.Fatalf("SendBrief = %v, %v", sent, err)
	}

	// Another restart: success + brief marker both hold.
	e3 := newDBEngine(src)
	sum, _ = e3.RunOnce(ctx, true)
	if sum.Outcomes[0].Status != checkin.StatusSkippedSuccess || src.callCount() != 2 {
		t.Fatalf("third engine = %+v calls=%d", sum.Outcomes[0], src.callCount())
	}
	if sent, err := e3.SendBrief(ctx, false); sent || err != nil {
		t.Fatalf("brief resent after restart = %v, %v", sent, err)
	}
	if briefs.Load() != 1 {
		t.Fatalf("briefs = %d", briefs.Load())
	}
	if v, _ := settings.Get(ctx, checkin.BriefSentKey, ""); v != "2026-12-14" {
		t.Fatalf("brief marker = %q", v)
	}

	records, err := e3.Records(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %+v, %v", records, err)
	}
	r := records[0]
	if !r.Success || r.Attempts != 2 || r.Date != "2026-12-14" ||
		!strings.Contains(r.Detail, "+10 积分") {
		t.Fatalf("record = %+v", r)
	}
}

func TestDBConcurrentClaimSingleCall(t *testing.T) {
	st, settings := openDB(t)
	clock := morningClock()
	ctx := context.Background()
	src := &mockSource{name: "红豆饭", results: []mockResult{
		{res: checkin.Result{Detail: "签到成功"}},
	}}
	// Two engines (as after a restart overlap) racing the same source:
	// the DB claim lets exactly one attempt through per eligibility.
	mk := func() *checkin.Engine {
		return checkin.New(checkin.Options{
			Pool: st.Pool(), Settings: settings,
			Sources: []checkin.Source{src}, Location: shanghai,
			Now: clock.now, Logger: quietLogger(),
		})
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = mk().RunOnce(ctx, false)
		}()
	}
	wg.Wait()
	if src.callCount() != 1 {
		t.Fatalf("source called %d times under concurrency, want 1", src.callCount())
	}
}

// Aggregate all-fail must return ErrAllFailed (job fake success),
// while a partial failure stays a nil-error pass.
func TestRunOnceAllFailedReturnsError(t *testing.T) {
	clock := morningClock()
	fail := func(name string) *mockSource {
		return &mockSource{name: name, results: []mockResult{{err: errors.New("boom")}}}
	}
	e := newEngine(clock, fail("a"), fail("b"))
	sum, err := e.RunOnce(context.Background(), false)
	if !errors.Is(err, checkin.ErrAllFailed) || len(sum.Outcomes) != 2 {
		t.Fatalf("all-fail: err=%v outcomes=%+v", err, sum.Outcomes)
	}
	clock2 := morningClock()
	ok := &mockSource{name: "ok", results: []mockResult{{res: checkin.Result{Detail: "签到成功"}}}}
	e2 := newEngine(clock2, ok, fail("b"))
	if _, err := e2.RunOnce(context.Background(), false); err != nil {
		t.Fatalf("partial failure must not error the pass: %v", err)
	}
}
