// Package checkin is Tesea's daily check-in engine: a list of Sources
// (the four cloud drives and three PT sites are just Sources injected
// by the wiring layer) checked in once per local day, with persisted
// idempotency, bounded retries, and a once-a-day brief.
//
// Rules carried over from Tesee:
//
//   - Local-date idempotency: checkin_records has one row per
//     (source, local date). A source that succeeded today is never
//     called again today, across restarts.
//   - "Already checked in" is success, however it is reported:
//     Result.AlreadyDone, or an error/detail containing an
//     explicit already-checked-in phrase (已签到 / already signed
//     in / ...; bare 已签/already do not count).
//   - A Result.NoRetry failure (upstream 风控 restriction) is
//     terminal for the day: no retry-job re-hit after the shared
//     cooldown expires; the next local day gets one fresh attempt.
//   - Failures retry at most MaxAttempts times per day (default 3),
//     at least RetryInterval apart (default 30m). Run makes ONE pass
//     and sends the brief immediately (a failed source shows 待重试）;
//     retries are driven non-blockingly by a separate periodic
//     RunOnce (see PendingRetry), never by sleeping inside Run.
//     Attempts are claimed
//     in the database before the source is called, so concurrent
//     engines/processes cannot double-call a source, and a crash
//     mid-call still consumes the attempt (no duplicate points risk).
//   - The daily brief is sent at most once per local day
//     (settings checkin_brief_sent_date), and the marker is written
//     only after the send callback succeeds. Force resends.
//
// Write gating: Options.Enabled is consulted before any source call
// or brief send. While it reports false the engine touches nothing —
// no attempts consumed, no brief marked — so flipping the gate on
// later the same day still allows a full run. Wire it to
// cloudsvc.WriteEnabled (preferably also gate
// the scheduler job itself; see scheduler package doc).
//
// A nil Pool falls back to in-memory records and nil Settings to
// in-memory settings (idempotency then holds only within the
// process). Production wiring passes both.
package checkin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/logx"
)

// Settings is the subset of store.Settings the engine needs.
// *store.Settings satisfies it.
type Settings interface {
	Get(ctx context.Context, key, def string) (string, error)
	Set(ctx context.Context, key, value string) error
}

// BriefSentKey is the settings key holding the local date the daily
// brief was last sent successfully.
const BriefSentKey = "checkin_brief_sent_date"

var (
	ErrRunning       = errors.New("checkin: a run is already in progress")
	ErrNoBriefSender = errors.New("checkin: no brief sender configured")
	ErrNoSources     = errors.New("checkin: no sources configured")
)

// Source is one check-in target (a cloud drive, a PT site, ...).
type Source interface {
	Name() string
	Checkin(ctx context.Context) (Result, error)
}

// Result is what a Source reports. A nil error means success even
// when AlreadyDone is false; AlreadyDone marks "was already signed
// in today" (still success, typically 0 new points). Skipped marks
// "not applicable today" (source unconfigured or toggled off): a
// terminal non-failure that consumes no retries; Detail explains.
type Result struct {
	AlreadyDone bool
	Skipped     bool
	// NoRetry marks a failure/skip that must not be retried again
	// today (upstream 风控 restriction): the retry job stays quiet
	// and the next local day gets exactly one fresh attempt.
	// 2026-12-20: a check-in hit 操作行为异常 at 06:30, the 6h
	// cooldown expired at 12:30 and the retry job re-hit upstream
	// at 12:45, re-seeding the cooldown — 防续撞.
	NoRetry bool
	Points  int
	Detail  string
}

// noRetryMarker prefixes the persisted detail of a NoRetry
// outcome so PendingRetry / brief survive restarts without a
// schema change. It is human-readable on purpose (records page).
const noRetryMarker = "[风控今日停试] "

// Outcome statuses.
const (
	StatusSuccess          = "success"           // signed in by this attempt
	StatusAlready          = "already"           // was already signed in
	StatusFailed           = "failed"            // attempt failed, may retry
	StatusSkippedSuccess   = "skipped_success"   // already succeeded today
	StatusSkippedExhausted = "skipped_exhausted" // daily attempt cap hit
	StatusSkippedWait      = "skipped_wait"      // retry interval not elapsed
	StatusDisabled         = "disabled"          // write gate closed
	StatusSkipped          = "skipped"           // source unconfigured / toggled off
)

// Outcome is one source's result within a pass.
type Outcome struct {
	Source      string
	Status      string
	Points      int
	Attempts    int // attempts used today, including this pass
	Detail      string
	NextRetryAt time.Time // for StatusFailed / StatusSkippedWait
	Err         error
}

// Terminal reports whether no further attempt will happen today.
// A failed attempt that exhausted the daily cap has no NextRetryAt
// and is terminal too.
func (o Outcome) Terminal() bool {
	switch o.Status {
	case StatusSuccess, StatusAlready, StatusSkippedSuccess, StatusSkippedExhausted, StatusSkipped:
		return true
	case StatusFailed:
		return o.NextRetryAt.IsZero()
	}
	return false
}

// ErrAllFailed: every attempted source failed this pass. The
// Summary is still returned; the error keeps the scheduler job
// from reporting a fake success (retry spacing/cap still apply
// via the claim, so returning it cannot hammer sources).
var ErrAllFailed = errors.New("checkin: 本轮签到全部失败")

// Summary is the result of one pass over all sources.
type Summary struct {
	Date     string // local date "2006-01-02"
	Disabled bool
	Outcomes []Outcome
}

// AllSuccess reports whether every source is signed in for the day.
func (s Summary) AllSuccess() bool {
	if len(s.Outcomes) == 0 {
		return false
	}
	for _, o := range s.Outcomes {
		switch o.Status {
		case StatusSuccess, StatusAlready, StatusSkippedSuccess:
		default:
			return false
		}
	}
	return true
}

// AllTerminal reports whether every source is done for the day
// (signed in or out of attempts).
func (s Summary) AllTerminal() bool {
	if len(s.Outcomes) == 0 {
		return false
	}
	for _, o := range s.Outcomes {
		if !o.Terminal() {
			return false
		}
	}
	return true
}

// Record is one checkin_records row.
type Record struct {
	Source    string
	Date      string // local date "2006-01-02"
	Success   bool
	Attempts  int
	Detail    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Options configures an Engine. Zero values get sane defaults.
type Options struct {
	Pool     *pgxpool.Pool // nil = in-memory records
	Settings Settings      // nil = in-memory settings
	Sources  []Source
	// Location for the local check-in date. Default: Asia/Shanghai
	// if loadable, else time.Local. Pass the same location the
	// scheduler uses.
	Location *time.Location
	// Now is the engine clock (injectable for tests). Default time.Now.
	Now    func() time.Time
	Logger *slog.Logger
	// MaxAttempts caps attempts per source per day. Default 3.
	MaxAttempts int
	// RetryInterval is the minimum gap between attempts of one
	// source. Default 30m.
	RetryInterval time.Duration
	// SourceTimeout bounds one Source.Checkin call. Default 90s;
	// negative disables it.
	SourceTimeout time.Duration
	// Enabled gates all execution (see package doc). Nil = always on.
	Enabled func(ctx context.Context) bool
	// SendBrief delivers the daily brief text (e.g. Telegram).
	// Nil = briefs are never sent.
	SendBrief func(ctx context.Context, text string) error
}

// Engine runs check-ins for a fixed source list.
type Engine struct {
	store         recordStore
	settings      Settings
	sources       []Source
	loc           *time.Location
	now           func() time.Time
	log           *slog.Logger
	maxAttempts   int
	retryInterval time.Duration
	sourceTimeout time.Duration
	enabled       func(ctx context.Context) bool
	sendBrief     func(ctx context.Context, text string) error

	runMu   sync.Mutex // one Run/RunOnce pass at a time (try-lock)
	briefMu sync.Mutex // one brief send at a time
}

func New(opts Options) *Engine {
	// Batch-6 wiring: with real settings and no explicit sources,
	// default to the cloud/resource sites （聚影/HDHaven/115)
	// and gate execution on cloud_write_enabled unless the
	// caller supplied its own gate.
	if len(opts.Sources) == 0 && opts.Settings != nil {
		if sources, enabled := defaultWiring(opts.Settings); len(sources) > 0 {
			opts.Sources = sources
			if opts.Enabled == nil {
				opts.Enabled = enabled
			}
		}
	}
	e := &Engine{
		settings:      opts.Settings,
		sources:       append([]Source(nil), opts.Sources...),
		loc:           opts.Location,
		now:           opts.Now,
		log:           opts.Logger,
		maxAttempts:   opts.MaxAttempts,
		retryInterval: opts.RetryInterval,
		sourceTimeout: opts.SourceTimeout,
		enabled:       opts.Enabled,
		sendBrief:     opts.SendBrief,
	}
	if opts.Pool != nil {
		e.store = &pgStore{pool: opts.Pool}
	} else {
		e.store = newMemStore()
	}
	if e.settings == nil {
		e.settings = newMemSettings()
	}
	if e.loc == nil {
		if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
			e.loc = loc
		} else {
			e.loc = time.Local
		}
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.log == nil {
		e.log = slog.Default()
	}
	if e.maxAttempts <= 0 {
		e.maxAttempts = 3
	}
	if e.retryInterval <= 0 {
		e.retryInterval = 30 * time.Minute
	}
	if e.sourceTimeout == 0 {
		e.sourceTimeout = 90 * time.Second
	}
	return e
}

// AddSource appends a source. Call before Run; not safe to race with
// a running pass.
func (e *Engine) AddSource(src Source) { e.sources = append(e.sources, src) }

// Sources returns the configured source names in order.
func (e *Engine) Sources() []string {
	names := make([]string, 0, len(e.sources))
	for _, s := range e.sources {
		names = append(names, s.Name())
	}
	return names
}

func (e *Engine) today() (string, time.Time) {
	now := e.now()
	return now.In(e.loc).Format("2006-01-02"), now
}

func (e *Engine) isEnabled(ctx context.Context) bool {
	return e.enabled == nil || e.enabled(ctx)
}

// RunOnce makes a single pass: each source that is eligible (not yet
// succeeded, attempts left, retry interval elapsed) gets one attempt.
// force bypasses only the retry-interval wait — never the success
// stop or the daily attempt cap. Sources are called sequentially.
func (e *Engine) RunOnce(ctx context.Context, force bool) (Summary, error) {
	if !e.runMu.TryLock() {
		return Summary{}, ErrRunning
	}
	defer e.runMu.Unlock()
	return e.runOnce(ctx, force)
}

func (e *Engine) runOnce(ctx context.Context, force bool) (Summary, error) {
	date, _ := e.today()
	sum := Summary{Date: date}
	if len(e.sources) == 0 {
		return sum, ErrNoSources
	}
	if !e.isEnabled(ctx) {
		sum.Disabled = true
		for _, src := range e.sources {
			sum.Outcomes = append(sum.Outcomes,
				Outcome{Source: src.Name(), Status: StatusDisabled})
		}
		e.log.Info("checkin: disabled by gate, not running")
		return sum, nil
	}
	for _, src := range e.sources {
		sum.Outcomes = append(sum.Outcomes, e.attempt(ctx, src, date, force))
	}
	attempted, failed := 0, 0
	var msgs []string
	for _, o := range sum.Outcomes {
		switch o.Status {
		case StatusSuccess, StatusAlready:
			attempted++
		case StatusFailed:
			attempted++
			failed++
			msgs = append(msgs, o.Source+": "+o.Detail)
		}
	}
	if attempted > 0 && failed == attempted {
		return sum, fmt.Errorf("%w（%d 个源）：%s",
			ErrAllFailed, attempted, strings.Join(msgs, "；"))
	}
	return sum, nil
}

// attempt claims and performs one attempt for a source, or explains
// why it was skipped.
func (e *Engine) attempt(ctx context.Context, src Source, date string, force bool) Outcome {
	name := src.Name()
	now := e.now()
	attempts, claimed, existing, err := e.store.claim(ctx, name, date, now,
		e.maxAttempts, force, e.retryInterval)
	if err != nil {
		e.log.Warn("checkin: claim failed", "source", name, "err", err)
		return Outcome{Source: name, Status: StatusFailed,
			Detail: "claim: " + err.Error(), Err: err,
			NextRetryAt: now.Add(e.retryInterval)}
	}
	if !claimed {
		switch {
		case existing.Success:
			return Outcome{Source: name, Status: StatusSkippedSuccess,
				Attempts: existing.Attempts, Detail: existing.Detail}
		case existing.Attempts >= e.maxAttempts:
			return Outcome{Source: name, Status: StatusSkippedExhausted,
				Attempts: existing.Attempts, Detail: existing.Detail}
		default:
			return Outcome{Source: name, Status: StatusSkippedWait,
				Attempts:    existing.Attempts,
				Detail:      existing.Detail,
				NextRetryAt: existing.UpdatedAt.Add(e.retryInterval)}
		}
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if e.sourceTimeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, e.sourceTimeout)
		defer cancel()
	}
	result, callErr := callSafely(callCtx, src)

	already := result.AlreadyDone ||
		containsAlready(result.Detail) ||
		(callErr != nil && containsAlready(callErr.Error()))
	// Skipped (unconfigured/toggled off) must NOT record as
	// success: that was a terminal state, so fixing the login
	// later the same day could never check in (and the brief
	// showed ✅). It also must not consume an attempt: the
	// claimed attempt is refunded.
	skipped := result.Skipped && callErr == nil && !already
	success := (callErr == nil && !result.Skipped) || already
	detail := composeDetail(result, callErr, already)
	if result.NoRetry && !success && !strings.HasPrefix(detail, noRetryMarker) {
		detail = noRetryMarker + detail
	}

	bg, bgCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	var ferr error
	if skipped {
		ferr = e.store.release(bg, name, date, detail, e.now())
		if ferr == nil && attempts > 0 {
			attempts--
		}
	} else {
		ferr = e.store.finish(bg, name, date, success, detail, e.now())
	}
	if ferr != nil {
		// The attempt was consumed at claim time; a lost finish write
		// means a later pass may retry — safe, but surface it.
		e.log.Warn("checkin: record finish failed", "source", name, "err", ferr)
	}
	bgCancel()

	out := Outcome{Source: name, Points: result.Points,
		Attempts: attempts, Detail: detail}
	switch {
	case result.Skipped && callErr == nil:
		out.Status = StatusSkipped
	case success && already:
		out.Status = StatusAlready
	case success:
		out.Status = StatusSuccess
	default:
		out.Status = StatusFailed
		out.Err = callErr
		if attempts < e.maxAttempts && !result.NoRetry {
			out.NextRetryAt = e.now().Add(e.retryInterval)
		}
	}
	e.log.Info("checkin: attempt finished", "source", name,
		"status", out.Status, "attempts", attempts, "detail", detail)
	return out
}

func callSafely(ctx context.Context, src Source) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return src.Checkin(ctx)
}

// alreadyPhrases are the explicit "already checked in" wordings.
// Bare 已签 / already are NOT enough: 已签约, "already expired"
// and friends used to count as a successful check-in.
var alreadyPhrases = []string{
	"已签到", "已经签到", "今日已签", "今天已签", "已完成签到",
	"签到过了", "重复签到", "请勿重复",
	"already checked in", "already checked-in", "already check-in",
	"already signed in", "already signed", "already checkin",
}

// containsAlready recognises explicit "already checked in" wording.
func containsAlready(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, phrase := range alreadyPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func composeDetail(result Result, callErr error, already bool) string {
	detail := strings.TrimSpace(result.Detail)
	if callErr != nil && !already {
		if detail == "" {
			detail = callErr.Error()
		} else {
			detail = detail + ": " + callErr.Error()
		}
	}
	if detail == "" && already {
		detail = "已签到"
	}
	if result.Points != 0 && !strings.Contains(detail, "积分") {
		pts := fmt.Sprintf("+%d 积分", result.Points)
		if detail == "" {
			detail = pts
		} else {
			detail = detail + "（" + pts + "）"
		}
	}
	return truncate(logx.Redact(detail), 500)
}

// Run is the daily scheduler-job entry point: ONE pass, then the
// daily brief immediately — a failed source is reported as 待重试
// in the brief instead of holding it hostage for up to two
// RetryInterval sleeps. Remaining attempts are picked up
// non-blockingly by the periodic retry job (RunOnce gated on
// PendingRetry); the ≤MaxAttempts/day cap and the RetryInterval
// spacing are enforced by the claim either way, and the brief
// marker keeps it to once per local day. A brief-send failure is
// returned as error but does not undo check-ins, and the brief
// stays unmarked so a later Run resends it. While the write gate
// is closed Run is a no-op success.
func (e *Engine) Run(ctx context.Context) (Summary, error) {
	if !e.runMu.TryLock() {
		return Summary{}, ErrRunning
	}
	defer e.runMu.Unlock()

	sum, err := e.runOnce(ctx, false)
	if sum.Disabled {
		return sum, err
	}
	if err != nil && !errors.Is(err, ErrAllFailed) {
		return sum, err
	}
	// All-failed still briefs (待重试 wording) before the job
	// reports failure.
	if e.sendBrief != nil {
		if _, berr := e.sendBriefOnce(ctx, false); berr != nil {
			return sum, errors.Join(err, fmt.Errorf("checkin brief: %w", berr))
		}
	}
	return sum, err
}

// PendingRetry reports whether some source attempted today, failed,
// and still has attempts left. The periodic retry job gates on it
// so it never fires before the daily pass (no record yet today)
// and goes quiet once every source is terminal. Eligibility
// spacing (RetryInterval) is still enforced per attempt by claim.
func (e *Engine) PendingRetry(ctx context.Context) (bool, error) {
	records, err := e.Records(ctx)
	if err != nil {
		return false, err
	}
	for _, r := range records {
		if !r.Success && r.Attempts > 0 && r.Attempts < e.maxAttempts &&
			!strings.HasPrefix(r.Detail, noRetryMarker) {
			return true, nil
		}
	}
	return false, nil
}

// Records returns today's records for the configured sources, in
// source order; sources without a record yet get a zero Record.
func (e *Engine) Records(ctx context.Context) ([]Record, error) {
	date, _ := e.today()
	return e.RecordsOn(ctx, date)
}

// RecordsOn is Records for an explicit local date "2006-01-02".
func (e *Engine) RecordsOn(ctx context.Context, date string) ([]Record, error) {
	stored, err := e.store.list(ctx, date)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]Record, len(stored))
	for _, r := range stored {
		byName[r.Source] = r
	}
	out := make([]Record, 0, len(e.sources))
	for _, src := range e.sources {
		if r, ok := byName[src.Name()]; ok {
			out = append(out, r)
		} else {
			out = append(out, Record{Source: src.Name(), Date: date})
		}
	}
	return out, nil
}

// BuildBrief renders today's brief text from stored records.
func (e *Engine) BuildBrief(ctx context.Context) (string, error) {
	date, _ := e.today()
	records, err := e.RecordsOn(ctx, date)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "签到简报（%s）", date)
	for _, r := range records {
		b.WriteByte('\n')
		switch {
		case r.Success:
			detail := r.Detail
			if detail == "" {
				detail = "签到成功"
			}
			fmt.Fprintf(&b, "✅ %s：%s", r.Source, detail)
		case strings.HasPrefix(r.Detail, noRetryMarker):
			fmt.Fprintf(&b, "❌ %s：风控限制，今日不再重试%s",
				r.Source, suffixDetail(strings.TrimPrefix(r.Detail, noRetryMarker)))
		case r.Attempts >= e.maxAttempts:
			fmt.Fprintf(&b, "❌ %s：失败（%d/%d）%s",
				r.Source, r.Attempts, e.maxAttempts, suffixDetail(r.Detail))
		case r.Attempts > 0:
			fmt.Fprintf(&b, "⏳ %s：待重试（%d/%d）%s",
				r.Source, r.Attempts, e.maxAttempts, suffixDetail(r.Detail))
		default:
			fmt.Fprintf(&b, "⏳ %s：未签到", r.Source)
		}
	}
	return b.String(), nil
}

func suffixDetail(detail string) string {
	if detail == "" {
		return ""
	}
	return "：" + detail
}

// SendBrief sends today's brief unless it already went out today.
// force resends regardless. The sent marker is written only after
// the send callback succeeds, so a failed send is retried by the
// next call. Returns whether a brief was actually sent. While the
// write gate is closed nothing is sent or marked.
func (e *Engine) SendBrief(ctx context.Context, force bool) (bool, error) {
	if !e.isEnabled(ctx) {
		return false, nil
	}
	return e.sendBriefOnce(ctx, force)
}

func (e *Engine) sendBriefOnce(ctx context.Context, force bool) (bool, error) {
	if e.sendBrief == nil {
		return false, ErrNoBriefSender
	}
	e.briefMu.Lock()
	defer e.briefMu.Unlock()

	date, _ := e.today()
	if !force {
		sent, err := e.settings.Get(ctx, BriefSentKey, "")
		if err != nil {
			return false, fmt.Errorf("read brief marker: %w", err)
		}
		if sent == date {
			return false, nil
		}
	}
	text, err := e.BuildBrief(ctx)
	if err != nil {
		return false, err
	}
	if err := e.sendBrief(ctx, text); err != nil {
		return false, err // unmarked: next call retries
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := e.settings.Set(bg, BriefSentKey, date); err != nil {
		// Sent but unmarked: a later call may resend. Surface it.
		return true, fmt.Errorf("brief sent but marker write failed: %w", err)
	}
	return true, nil
}

func truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// --- record storage -------------------------------------------------

type recordStore interface {
	// claim atomically consumes one attempt if the source is eligible
	// (not succeeded, under cap, retry interval elapsed or force).
	// When not claimed, existing holds the current row (zero Record
	// with Attempts==0 only if claim raced a delete; not expected).
	claim(ctx context.Context, source, date string, now time.Time,
		maxAttempts int, force bool, retryInterval time.Duration) (
		attempts int, claimed bool, existing Record, err error)
	finish(ctx context.Context, source, date string, success bool,
		detail string, now time.Time) error
	// release refunds the claimed attempt (Skipped source: not
	// configured / toggled off must not burn the daily budget).
	// updated_at still stamps now, so the retry interval bounds
	// re-checks of a still-unconfigured source; a manual force
	// run after fixing the login bypasses the interval.
	release(ctx context.Context, source, date, detail string,
		now time.Time) error
	list(ctx context.Context, date string) ([]Record, error)
}

type pgStore struct{ pool *pgxpool.Pool }

func dateArg(date string) time.Time {
	t, _ := time.Parse("2006-01-02", date)
	return t // midnight UTC; pgx encodes DATE from the calendar fields
}

func (p *pgStore) claim(ctx context.Context, source, date string, now time.Time,
	maxAttempts int, force bool, retryInterval time.Duration) (int, bool, Record, error) {
	var attempts int
	err := p.pool.QueryRow(ctx, `
INSERT INTO checkin_records(source, date, success, attempts, detail, created_at, updated_at)
VALUES($1,$2,false,1,'',$3,$3)
ON CONFLICT(source, date) DO UPDATE
SET attempts=checkin_records.attempts+1, updated_at=$3
WHERE checkin_records.success=false
  AND checkin_records.attempts<$4
  AND ($5 OR checkin_records.updated_at <= $6)
RETURNING attempts`,
		source, dateArg(date), now, maxAttempts, force,
		now.Add(-retryInterval)).Scan(&attempts)
	if err == nil {
		return attempts, true, Record{}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, Record{}, err
	}
	// Not eligible: read the row to explain why.
	var rec Record
	var d time.Time
	err = p.pool.QueryRow(ctx, `
SELECT source, date, success, attempts, detail, created_at, updated_at
FROM checkin_records WHERE source=$1 AND date=$2`,
		source, dateArg(date)).Scan(&rec.Source, &d, &rec.Success,
		&rec.Attempts, &rec.Detail, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		return 0, false, Record{}, err
	}
	rec.Date = d.Format("2006-01-02")
	return 0, false, rec, nil
}

func (p *pgStore) finish(ctx context.Context, source, date string, success bool,
	detail string, now time.Time) error {
	_, err := p.pool.Exec(ctx, `
UPDATE checkin_records SET success=$3, detail=$4, updated_at=$5
WHERE source=$1 AND date=$2`,
		source, dateArg(date), success, detail, now)
	return err
}

func (p *pgStore) release(ctx context.Context, source, date, detail string,
	now time.Time) error {
	_, err := p.pool.Exec(ctx, `
UPDATE checkin_records
SET success=false, attempts=GREATEST(attempts-1,0), detail=$3,
    updated_at=$4
WHERE source=$1 AND date=$2`,
		source, dateArg(date), detail, now)
	return err
}

func (p *pgStore) list(ctx context.Context, date string) ([]Record, error) {
	rows, err := p.pool.Query(ctx, `
SELECT source, date, success, attempts, detail, created_at, updated_at
FROM checkin_records WHERE date=$1 ORDER BY source`, dateArg(date))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var rec Record
		var d time.Time
		if err := rows.Scan(&rec.Source, &d, &rec.Success, &rec.Attempts,
			&rec.Detail, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		rec.Date = d.Format("2006-01-02")
		out = append(out, rec)
	}
	return out, rows.Err()
}

// memStore mirrors pgStore semantics in memory (tests / no-DB wiring).
type memStore struct {
	mu   sync.Mutex
	rows map[string]Record // source+"\x00"+date
}

func newMemStore() *memStore { return &memStore{rows: map[string]Record{}} }

func (m *memStore) claim(_ context.Context, source, date string, now time.Time,
	maxAttempts int, force bool, retryInterval time.Duration) (int, bool, Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := source + "\x00" + date
	rec, ok := m.rows[key]
	if !ok {
		rec = Record{Source: source, Date: date, Attempts: 1,
			CreatedAt: now, UpdatedAt: now}
		m.rows[key] = rec
		return 1, true, Record{}, nil
	}
	if rec.Success || rec.Attempts >= maxAttempts ||
		(!force && rec.UpdatedAt.After(now.Add(-retryInterval))) {
		return 0, false, rec, nil
	}
	rec.Attempts++
	rec.UpdatedAt = now
	m.rows[key] = rec
	return rec.Attempts, true, Record{}, nil
}

func (m *memStore) finish(_ context.Context, source, date string, success bool,
	detail string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := source + "\x00" + date
	rec := m.rows[key]
	rec.Source, rec.Date = source, date
	rec.Success, rec.Detail, rec.UpdatedAt = success, detail, now
	m.rows[key] = rec
	return nil
}

func (m *memStore) release(_ context.Context, source, date, detail string,
	now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := source + "\x00" + date
	rec := m.rows[key]
	rec.Source, rec.Date = source, date
	rec.Success = false
	if rec.Attempts > 0 {
		rec.Attempts--
	}
	rec.Detail, rec.UpdatedAt = detail, now
	m.rows[key] = rec
	return nil
}

func (m *memStore) list(_ context.Context, date string) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Record
	for _, rec := range m.rows {
		if rec.Date == date {
			out = append(out, rec)
		}
	}
	return out, nil
}

// memSettings is the in-memory Settings fallback (no restart safety).
type memSettings struct {
	mu sync.Mutex
	kv map[string]string
}

func newMemSettings() *memSettings { return &memSettings{kv: map[string]string{}} }

func (m *memSettings) Get(_ context.Context, key, def string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.kv[key]; ok {
		return v, nil
	}
	return def, nil
}

func (m *memSettings) Set(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kv[key] = value
	return nil
}
