package unlock

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Ledger entry statuses, aligned with the unlock_ledger table
// (pending / unlocked; failed rows may be re-claimed).
const (
	StatusPending  = "pending"
	StatusUnlocked = "unlocked"
	StatusFailed   = "failed"
	// StatusChargedNoLink is set only by manual pending recovery
	// (operator confirmed upstream charged points but no link
	// was recovered). Like pending it is never re-claimed —
	// re-calling upstream could double-spend — until the
	// operator supplies the link via the same recovery surface.
	StatusChargedNoLink = "charged_no_link"
)

// Entry is one unlock_ledger row: UNIQUE(source, resource_key) is the
// anti-double-spend anchor.
type Entry struct {
	ID           int64
	Source       string
	ResourceKey  string
	Title        string
	PanType      string
	Link         string
	Points       int // price / measured cost
	PointsBefore *int
	PointsAfter  *int
	Status       string
	Error        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Ledger is the unlock台账. The production implementation lives in
// the upper layer over PostgreSQL unlock_ledger
// (UNIQUE(source, resource_key)); MemoryLedger below implements the
// same contract for tests and dry runs.
//
// Contract:
//   - Claim atomically inserts a pending row. If a row already
//     exists: an unlocked row is returned unclaimed (reuse its link,
//     never call upstream again); a pending row is returned unclaimed
//     (another attempt may already have spent points — do not call
//     upstream); a failed row is reset to pending and claimed
//     (retry allowed; upstream already_owned is the second line of
//     defence if the earlier failure had in fact spent points).
//     PG sketch: INSERT ... ON CONFLICT(source,resource_key)
//     DO UPDATE SET status='pending',... WHERE unlock_ledger.status='failed'
//     RETURNING ...; no row returned => fetch existing.
//   - Complete marks the row unlocked with link and points.
//   - Fail marks the row failed with the error message.
//   - CountSince counts pending+unlocked rows claimed/updated
//     at/after since (the daily gate budget; only points>0 rows
//     count — zero-point unlocks do not consume the daily quota).
//     Updated time, not creation time: a failed row
//     re-claimed today counts today even if first created days
//     ago, so the daily cap cannot be bypassed via old rows.
type Ledger interface {
	Get(ctx context.Context, source, resourceKey string) (Entry, bool, error)
	Claim(ctx context.Context, e Entry) (claimed bool, existing Entry, err error)
	Complete(ctx context.Context, source, resourceKey string, res Result, price int) error
	Fail(ctx context.Context, source, resourceKey, errMsg string) error
	CountSince(ctx context.Context, since time.Time) (int, error)
}

// PendingAnnotator is implemented by ledgers that can record why
// a row was left pending (uncertain upstream outcome) without
// changing its status. Without it the stuck row carried no error
// at all (detail={}) and neither the user nor the operator could
// tell a 403 refusal from a lost response (2026-12-18).
type PendingAnnotator interface {
	AnnotatePending(ctx context.Context, source, resourceKey, errMsg string) error
}

// BudgetLedger is implemented by ledgers that can make the gate
// budget判定 and the Claim atomic: under one lock/transaction the
// daily count is re-read, the gate re-evaluated, and only then is
// the row claimed. Without it, two concurrent unlocks can both
// pass a stale CountSince and overshoot unlock_daily_max.
type BudgetLedger interface {
	ClaimWithBudget(ctx context.Context, e Entry, gate GateConfig,
		usage Usage, manual bool, since time.Time) (
		claimed bool, existing Entry, dec Decision, err error)
}

// ---------------------------------------------------------------------
// Service: gate + points + ledger + client orchestration
// ---------------------------------------------------------------------

// ErrGateClosed is returned (wrapped in *GateError) when the gate
// refuses an unlock.
var ErrGateClosed = errors.New("unlock gate closed")

// GateError carries the gate Decision that refused the unlock.
type GateError struct{ Decision Decision }

func (e *GateError) Error() string {
	return fmt.Sprintf("%s: %s", ErrGateClosed, e.Decision.Reason)
}
func (e *GateError) Unwrap() error { return ErrGateClosed }

// ErrNeedsConfirm marks a direct unlock whose price exceeds the
// auto cap; the caller confirms with the user and retries with
// Options.Confirmed.
var ErrNeedsConfirm = errors.New("unlock needs confirmation")

// NeedsConfirmError carries price/cap/balance for the confirm prompt.
type NeedsConfirmError struct {
	Source  string
	Title   string
	Points  int
	Cap     int
	Balance *int
	// PriceUnknown: upstream gave no price; confirming spends an
	// unknown amount, so the prompt must say so.
	PriceUnknown bool
}

func (e *NeedsConfirmError) Error() string {
	if e.PriceUnknown {
		return fmt.Sprintf("%s: %s 解锁价格未知，需确认后解锁",
			ErrNeedsConfirm, e.Title)
	}
	return fmt.Sprintf("%s: %s 解锁需 %d 积分（自动上限 %d）",
		ErrNeedsConfirm, e.Title, e.Points, e.Cap)
}
func (e *NeedsConfirmError) Unwrap() error { return ErrNeedsConfirm }

// ErrLedgerStateConflict: Complete/Fail tried to move a row that is
// not pending (already unlocked/failed/charged_no_link, or gone).
// Terminal rows must never flip: a late Fail must not erase an
// unlocked link, a late Complete must not resurrect a failed row
// past the re-claim gate. Idempotent repeats of the same terminal
// outcome (Complete with the same link, Fail on a failed row) are
// still success, so bounded ledger retries stay safe.
var ErrLedgerStateConflict = errors.New("unlock ledger row is not pending")

// effectiveCompletePoints is the points value Complete persists.
// A measured cost wins; an unmeasured paid unlock (price unknown,
// or balance delta unavailable) keeps the claimed/gate price so
// the row stays points>0 and CountSince keeps counting it against
// the daily cap — writing 0 there bypassed the cap for every
// later unlock that day. already_owned/reused genuinely cost 0.
func effectiveCompletePoints(res Result, price int) int {
	// A measured/recorded cost wins even on the already_owned
	// recovery path (pending row completed from a now-visible
	// link: the earlier attempt did spend the claimed price).
	if res.PointsCost > 0 {
		return res.PointsCost
	}
	if res.Status == "already_owned" || res.Reused {
		return 0
	}
	return max0(price)
}

// ErrPriceRecheckFailed: the pre-spend price re-check (detail
// endpoint) failed or returned a different resource, so the
// unlock was deferred without spending. Callers treat it as a
// deferral, not a subscription failure streak.
var ErrPriceRecheckFailed = errors.New("unlock price recheck failed")

// ErrUnlockPending means a ledger row is pending: a previous attempt
// may already have spent points, so upstream must not be called again
// until that row resolves (unlocked => reuse, failed => re-claim).
var ErrUnlockPending = errors.New("unlock already pending in ledger")

// Options controls one Service.Unlock call.
type Options struct {
	Manual    bool // manual unlock (same gate; per-run count exempt)
	Direct    bool // direct path: source direct cap + confirm flow
	Confirmed bool // user confirmed spending above the direct cap
	Usage     Usage
	Balance   *int // known balance for the reserve check; nil = unknown
	// BudgetSince is the local-midnight boundary for the atomic
	// daily-budget recount; zero = today Asia/Shanghai.
	BudgetSince time.Time
	// SkipPriceRecheck: the caller just fetched this candidate
	// from the detail endpoint itself (TG/manual direct link
	// resolve), so Service must not fetch it again. Subscription
	// candidates (persisted, possibly stale) never set this.
	SkipPriceRecheck bool
}

// Service wires gate, points caps, ledger and a site client together
// so no path can spend points twice for the same resource.
type Service struct {
	Ledger Ledger
	Gate   GateConfig
}

// Unlock runs the full chain for one candidate:
//
//  1. Ledger hit (unlocked + link) => reuse, no gate, no upstream
//     call, no spend. Pending hit => ErrUnlockPending.
//  2. Gate判定 (manual included; 0 = paused).
//  3. Points判定 (direct cap/confirm, or per-item cap + reserve).
//  4. Claim the ledger row (atomic; losing the race => reuse/pending).
//  5. Call upstream, then Complete/Fail the ledger row.
func (s *Service) Unlock(ctx context.Context, client Client, cand Candidate, opts Options) (Result, error) {
	if s.Ledger == nil {
		return Result{}, newError(cand.Source, KindNotConfigured, "unlock ledger not configured")
	}
	if cand.Source == "" {
		cand.Source = client.Source()
	}
	key := cand.ResourceKey()
	if key == "" {
		return Result{}, newError(cand.Source, KindInvalid, "候选缺少 slug/resource id，无法解锁")
	}

	if existing, ok, err := s.Ledger.Get(ctx, cand.Source, key); err != nil {
		return Result{}, err
	} else if ok {
		if res, done := reuseResult(existing); done {
			return res, nil
		}
		if existing.Status == StatusPending ||
			existing.Status == StatusChargedNoLink {
			// Self-recovery: the earlier attempt may have spent
			// the points and only the response was lost. If the
			// freshly resolved candidate now shows the link as
			// already owned, that proves the spend landed —
			// complete the stuck row from the visible link
			// instead of blocking every retry forever behind
			// pending (2026-12-18 新西游历险记).
			if cand.Link != "" && !cand.NeedsUnlock {
				res := Result{Link: cand.Link, PanType: cand.PanType,
					Status: "already_owned", PointsCost: existing.Points}
				if err := s.completeLedger(ctx, cand.Source, key, res, existing.Points); err != nil {
					return res, fmt.Errorf("recover pending ledger row: %w", err)
				}
				return res, nil
			}
			return Result{}, pendingError(cand.Source, key, existing)
		}
		// failed row: fall through, Claim will re-claim it.
	}

	// Already-visible link: no spend, no upstream call, no gate —
	// just record it in the ledger so later rounds reuse it.
	if cand.Link != "" && !cand.NeedsUnlock {
		res := Result{Link: cand.Link, PanType: cand.PanType, Status: "already_owned"}
		claimed, existing, err := s.Ledger.Claim(ctx, Entry{
			Source: cand.Source, ResourceKey: key, Title: cand.Title,
			PanType: cand.PanType, Points: 0,
		})
		if err != nil {
			return Result{}, err
		}
		if !claimed {
			if reused, done := reuseResult(existing); done {
				return reused, nil
			}
			return Result{}, fmt.Errorf("%w: %s/%s", ErrUnlockPending, cand.Source, key)
		}
		if err := s.completeLedger(ctx, cand.Source, key, res, 0); err != nil {
			return res, fmt.Errorf("record free link in ledger: %w", err)
		}
		return res, nil
	}

	// HDHaven already-owned (is_unlocked, NeedsUnlock=false) but
	// the search/detail payload carries no link: fetching it via
	// the unlock endpoint with max_points=0 cannot spend, so it
	// must not enter the gate / direct-cap confirmation either
	// (a paid-looking Points price on an owned resource used to
	// demand confirmation forever). Scoped to HDHaven because
	// only its endpoint takes the max_points guard; other
	// sources keep the gated path.
	if cand.Source == SourceHDHaven && !cand.NeedsUnlock && cand.Link == "" {
		claimed, existing, err := s.Ledger.Claim(ctx, Entry{
			Source: cand.Source, ResourceKey: key, Title: cand.Title,
			PanType: cand.PanType, Points: 0,
		})
		if err != nil {
			return Result{}, err
		}
		if !claimed {
			if reused, done := reuseResult(existing); done {
				return reused, nil
			}
			return Result{}, pendingError(cand.Source, key, existing)
		}
		res, err := client.Unlock(ctx, cand, 0)
		if err != nil {
			if k := AsError(err).Kind; k == KindNetwork || k == KindUnknown {
				s.annotatePending(ctx, cand.Source, key, AsError(err).Message)
				return Result{}, fmt.Errorf("%w: %s/%s 已拥有链接获取结果不确定（%s），已留 pending 待人工核查",
					ErrUnlockPending, cand.Source, key, AsError(err).Message)
			}
			_ = s.failLedger(ctx, cand.Source, key, AsError(err).Message)
			return Result{}, err
		}
		if res.Link == "" {
			s.annotatePending(ctx, cand.Source, key, "已拥有但未返回链接")
			return Result{}, fmt.Errorf("%w: %s/%s 已拥有但未返回链接，已留 pending 待人工核查",
				ErrUnlockPending, cand.Source, key)
		}
		res.Status = "already_owned"
		res.PointsCost = 0
		if err := s.completeLedger(ctx, cand.Source, key, res, 0); err != nil {
			return res, fmt.Errorf("record already-owned link in ledger: %w", err)
		}
		return res, nil
	}

	// Price unknown is not free: it counts against the daily
	// budget as paid and never auto-unlocks without confirmation.
	gatePrice := cand.Points
	if cand.PriceUnknown && cand.NeedsUnlock {
		gatePrice = max(gatePrice, 1)
		if !opts.Confirmed {
			return Result{}, &NeedsConfirmError{
				Source: cand.Source, Title: cand.Title,
				Points: cand.Points, Balance: opts.Balance,
				PriceUnknown: true,
			}
		}
	}
	if dec := EvaluateGateForPrice(s.Gate, opts.Usage, opts.Manual, gatePrice); !dec.Allowed {
		return Result{}, &GateError{Decision: dec}
	}

	// Per-source direct cap on EVERY path (2026-12-18 audit
	// P1-1): subscription unlocks used to check only
	// MaxPointsPerItem alone, so paid
	// candidates auto-spent far above the direct cap 用户 set.
	// Above cap without
	// explicit confirmation defers as NeedsConfirm, no spend.
	cap := s.Gate.DirectMaxPoints(cand.Source)
	points := CheckDirectPoints(cand.Points, cap, opts.Confirmed)
	if points.NeedsConfirm {
		return Result{}, &NeedsConfirmError{
			Source: cand.Source, Title: cand.Title,
			Points: cand.Points, Cap: cap, Balance: opts.Balance,
		}
	}
	if !opts.Direct {
		item := CheckItemPoints(cand.Points, s.Gate.MaxPointsPerItem, s.Gate.MaxPointsUnlimited)
		if !item.Allowed {
			return Result{}, &Error{
				Kind: KindInvalid, Provider: cand.Source,
				Code: "PRICE_EXCEEDS_LIMIT", Message: item.Reason,
			}
		}
		// Tighten the upstream max_points guard to the actual
		// price (item.MaxPoints == price when allowed): the
		// direct decision alone would pass max(price, cap).
		if item.MaxPoints < points.MaxPoints {
			points.MaxPoints = item.MaxPoints
		}
		if reserve := CheckBalanceReserve(opts.Balance, cand.Points, s.Gate.MinBalanceReserve); !reserve.Allowed {
			return Result{}, &Error{
				Kind: KindInvalid, Provider: cand.Source,
				Code: "INSUFFICIENT_POINTS", Message: reserve.Reason,
			}
		}
	}

	// Pre-spend price re-check (2026-12-18 audit P2-3): a
	// persisted candidate's price can be stale, so a price
	// rise since search would silently overspend.
	// Re-fetch the detail once (only for candidates that
	// already passed the gate/caps above, so deferred paid
	// candidates never generate upstream traffic): failure
	// defers, a price rise (or newly-unknown price) needs
	// fresh confirmation at the new price, a fall proceeds
	// at the lower price with max_points tightened to it.
	if cand.NeedsUnlock && !opts.SkipPriceRecheck {
		if refresher, ok := client.(PriceRefresher); ok {
			fresh, err := refresher.RefreshCandidate(ctx, cand)
			if err != nil {
				return Result{}, fmt.Errorf("%w: %s/%s 价格复查失败，未扣分（%s）",
					ErrPriceRecheckFailed, cand.Source, key,
					AsError(err).Message)
			}
			if fresh.ResourceKey() != key {
				return Result{}, fmt.Errorf("%w: %s/%s 价格复查返回了不同资源，未扣分",
					ErrPriceRecheckFailed, cand.Source, key)
			}
			if fresh.NeedsUnlock && fresh.PriceUnknown && !cand.PriceUnknown {
				return Result{}, &NeedsConfirmError{
					Source: cand.Source, Title: cand.Title,
					Points: fresh.Points, Cap: cap, Balance: opts.Balance,
					PriceUnknown: true,
				}
			}
			if fresh.NeedsUnlock && !cand.PriceUnknown &&
				fresh.Points > cand.Points {
				// 2026-12-31 全自动预算包: a rise that stays
				// within the approved auto cap (and the
				// per-item cap on the subscription path)
				// proceeds without re-confirmation; only a
				// rise past the budget asks the user.
				within := opts.Confirmed || fresh.Points <= cap
				if within && !opts.Direct && !s.Gate.MaxPointsUnlimited &&
					fresh.Points > s.Gate.MaxPointsPerItem {
					within = false
				}
				if !within {
					return Result{}, &NeedsConfirmError{
						Source: cand.Source, Title: cand.Title,
						Points: fresh.Points, Cap: cap, Balance: opts.Balance,
					}
				}
			}
			cand.Points = fresh.Points
			cand.PriceUnknown = fresh.PriceUnknown
			cand.NeedsUnlock = fresh.NeedsUnlock
			if fresh.Link != "" {
				cand.Link = fresh.Link
			}
			if fresh.PanType != "" {
				cand.PanType = fresh.PanType
			}
			if cand.NeedsUnlock && !cand.PriceUnknown {
				points.MaxPoints = cand.Points
				if gatePrice < cand.Points {
					gatePrice = cand.Points
				}
			}
		}
	}

	entry := Entry{
		Source: cand.Source, ResourceKey: key, Title: cand.Title,
		PanType: cand.PanType, Points: gatePrice,
	}
	var claimed bool
	var existing Entry
	var err error
	if bl, ok := s.Ledger.(BudgetLedger); ok {
		// Atomic budget+claim: the daily count is re-read under
		// the ledger lock, closing the stale-Usage race.
		var dec Decision
		claimed, existing, dec, err = bl.ClaimWithBudget(ctx, entry,
			s.Gate, opts.Usage, opts.Manual, budgetSince(opts))
		if err == nil && !claimed && !dec.Allowed && dec.Reason != "" {
			return Result{}, &GateError{Decision: dec}
		}
	} else {
		claimed, existing, err = s.Ledger.Claim(ctx, entry)
	}
	if err != nil {
		return Result{}, err
	}
	if !claimed {
		if res, done := reuseResult(existing); done {
			return res, nil
		}
		return Result{}, pendingError(cand.Source, key, existing)
	}

	res, err := client.Unlock(ctx, cand, points.MaxPoints)
	if err != nil {
		// Uncertain outcome (network/timeout/5xx/unclassified):
		// upstream may already have spent the points and only
		// the response was lost. Leave the row pending for
		// manual recovery instead of marking failed, which
		// would allow a re-claim and possible double spend.
		// Deterministic refusals (invalid/auth/manual/throttle/
		// not-configured) prove no spend and may retry.
		if k := AsError(err).Kind; k == KindNetwork || k == KindUnknown {
			s.annotatePending(ctx, cand.Source, key, AsError(err).Message)
			return Result{}, fmt.Errorf("%w: %s/%s 解锁结果不确定（%s），已留 pending 待人工核查，防双扣",
				ErrUnlockPending, cand.Source, key, AsError(err).Message)
		}
		_ = s.failLedger(ctx, cand.Source, key, AsError(err).Message)
		return Result{}, err
	}
	if res.Link == "" {
		// Possibly spent but no link: same uncertainty, leave
		// pending for manual recovery.
		s.annotatePending(ctx, cand.Source, key, "解锁未返回链接（暂时无法确认）")
		return Result{}, fmt.Errorf("%w: %s/%s 解锁未返回链接（暂时无法确认），已留 pending 待人工核查，防双扣",
			ErrUnlockPending, cand.Source, key)
	}
	res.PointsCost = pointsCost(res, cand.Points)
	// gatePrice, not cand.Points: a price-unknown unlock claimed
	// with gatePrice>=1 must Complete with points>0 even when the
	// measured cost is unavailable (PointsCost 0), or CountSince
	// stops counting it and the daily cap is bypassed.
	if err := s.completeLedger(ctx, cand.Source, key, res, gatePrice); err != nil {
		// The spend already happened; surface the link anyway and let
		// the caller log the ledger failure. Returning an error here
		// would invite a retry that double-spends.
		res.Status = firstNonEmpty(res.Status, "ok")
		return res, fmt.Errorf("unlock succeeded but ledger complete failed: %w", err)
	}
	if res.Status == "" {
		res.Status = "ok"
	}
	return res, nil
}

// pendingError makes a stuck pending row observable (age) without
// auto-reclaiming it: the earlier attempt may already have spent
// points, so recovery is a human decision, never automatic.
func pendingError(source, key string, e Entry) error {
	detail := ""
	if e.Error != "" {
		detail = "，上次结果：" + e.Error
	}
	if !e.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: %s/%s（%s 自 %s%s，需在解锁记录页人工核查回收，不自动重claim防双扣）",
			ErrUnlockPending, source, key, e.Status,
			e.UpdatedAt.Format("01-02 15:04:05"), detail)
	}
	return fmt.Errorf("%w: %s/%s%s", ErrUnlockPending, source, key, detail)
}

// annotatePending records why the row stays pending, best-effort
// on a detached context (same rationale as complete/failLedger).
func (s *Service) annotatePending(ctx context.Context, source, key, msg string) {
	ann, ok := s.Ledger.(PendingAnnotator)
	if !ok {
		return
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = ann.AnnotatePending(bg, source, key, msg)
}

func budgetSince(opts Options) time.Time {
	if !opts.BudgetSince.IsZero() {
		return opts.BudgetSince
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
}

// completeLedger / failLedger persist the terminal ledger state
// with bounded retries on a detached context. The spend (or the
// failure) has already happened upstream; a cancelled request
// context or a transient DB error must not lose the link or
// leave the row pending forever.
func (s *Service) completeLedger(ctx context.Context, source, key string, res Result, price int) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = s.Ledger.Complete(bg, source, key, res, price)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

func (s *Service) failLedger(ctx context.Context, source, key, msg string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = s.Ledger.Fail(bg, source, key, msg)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

func reuseResult(e Entry) (Result, bool) {
	if e.Status == StatusUnlocked && e.Link != "" {
		return Result{
			Link: e.Link, PanType: e.PanType, Status: "reused",
			PointsBefore: e.PointsBefore, PointsAfter: e.PointsAfter,
			PointsCost: 0, Reused: true,
		}, true
	}
	return Result{}, false
}

func pointsCost(res Result, price int) int {
	if res.Status == "already_owned" || res.Reused {
		return 0
	}
	if res.PointsBefore != nil && res.PointsAfter != nil {
		if d := *res.PointsBefore - *res.PointsAfter; d > 0 {
			return d
		}
		return 0
	}
	return max0(price)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
