package unlock

// Production Ledger over PostgreSQL unlock_ledger. This is the
// single ledger implementation: subs, tgbot and cloudsvc all use
// it (cloudsvc previously carried a duplicate Claim/Finish pair).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/internal/store"
)

// PGLedger is the production Ledger over unlock_ledger
// (UNIQUE(source, resource_key) anti-double-spend anchor; link /
// pan type / points balance ride in the detail JSONB).
type PGLedger struct {
	Pool *pgxpool.Pool
}

type ledgerDetail struct {
	Link         string `json:"link,omitempty"`
	PanType      string `json:"pan_type,omitempty"`
	PointsBefore *int   `json:"points_before,omitempty"`
	PointsAfter  *int   `json:"points_after,omitempty"`
	Error        string `json:"error,omitempty"`
}

const ledgerCols = `id, source, resource_key, title, points, status, detail, created_at, updated_at`

func scanLedgerEntry(row pgx.Row) (Entry, error) {
	var e Entry
	var raw []byte
	err := row.Scan(&e.ID, &e.Source, &e.ResourceKey, &e.Title, &e.Points,
		&e.Status, &raw, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return e, err
	}
	var d ledgerDetail
	_ = json.Unmarshal(raw, &d)
	e.Link, e.PanType = d.Link, d.PanType
	e.PointsBefore, e.PointsAfter = d.PointsBefore, d.PointsAfter
	e.Error = d.Error
	return e, nil
}

func (l *PGLedger) Get(ctx context.Context, source, resourceKey string) (Entry, bool, error) {
	e, err := scanLedgerEntry(l.Pool.QueryRow(ctx,
		`SELECT `+ledgerCols+` FROM unlock_ledger WHERE source=$1 AND resource_key=$2`,
		source, resourceKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	return e, true, nil
}

// Claim atomically inserts a pending row, or re-claims a failed row
// (updated_at moves to now, so the daily budget counts it today).
// An unlocked/pending row is returned unclaimed.
func (l *PGLedger) Claim(ctx context.Context, e Entry) (bool, Entry, error) {
	claimed, err := scanLedgerEntry(l.Pool.QueryRow(ctx, `
INSERT INTO unlock_ledger(source, resource_key, title, points, status, detail)
VALUES($1,$2,$3,$4,'pending','{}'::jsonb)
ON CONFLICT(source, resource_key) DO UPDATE SET
  status='pending', title=EXCLUDED.title, points=EXCLUDED.points,
  detail='{}'::jsonb, updated_at=now()
WHERE unlock_ledger.status='failed'
RETURNING `+ledgerCols, e.Source, e.ResourceKey, e.Title, e.Points))
	if err == nil {
		return true, claimed, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, Entry{}, err
	}
	existing, ok, err := l.Get(ctx, e.Source, e.ResourceKey)
	if err != nil || !ok {
		return false, existing, err
	}
	return false, existing, nil
}

func (l *PGLedger) Complete(ctx context.Context, source, resourceKey string, res Result, price int) error {
	raw, _ := json.Marshal(ledgerDetail{
		Link: res.Link, PanType: res.PanType,
		PointsBefore: res.PointsBefore, PointsAfter: res.PointsAfter,
	})
	// Status guard: only a pending/charged_no_link row may
	// complete (the latter via the visible-link self-recovery in
	// Service.Unlock). Points keep the claimed/gate price when
	// the measured cost is unknown (effectiveCompletePoints),
	// never dropping a paid row to 0.
	tag, err := l.Pool.Exec(ctx, `
UPDATE unlock_ledger SET status='unlocked', points=$3, detail=$4::jsonb, updated_at=now()
WHERE source=$1 AND resource_key=$2 AND status IN ('pending','charged_no_link')`,
		source, resourceKey, effectiveCompletePoints(res, price), string(raw))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	existing, ok, err := l.Get(ctx, source, resourceKey)
	if err != nil {
		return err
	}
	if ok && existing.Status == StatusUnlocked && existing.Link == res.Link {
		return nil // idempotent repeat of the same completion
	}
	return fmt.Errorf("%w: %s/%s status=%q", ErrLedgerStateConflict,
		source, resourceKey, existing.Status)
}

// AnnotatePending records the uncertain outcome on a pending row
// without touching status or updated_at (claim time / daily
// budget attribution stay put).
func (l *PGLedger) AnnotatePending(ctx context.Context, source, resourceKey, errMsg string) error {
	_, err := l.Pool.Exec(ctx, `
UPDATE unlock_ledger
SET detail = detail || jsonb_build_object('error', $3::text)
WHERE source=$1 AND resource_key=$2 AND status='pending'`,
		source, resourceKey, errMsg)
	return err
}

func (l *PGLedger) Fail(ctx context.Context, source, resourceKey, errMsg string) error {
	raw, _ := json.Marshal(ledgerDetail{Error: errMsg})
	// Status guard: only pending may fail; an unlocked row must
	// never be flipped to failed (that would allow a re-claim and
	// a possible double spend, and erase the stored link).
	tag, err := l.Pool.Exec(ctx, `
UPDATE unlock_ledger SET status='failed', detail=$3::jsonb, updated_at=now()
WHERE source=$1 AND resource_key=$2 AND status='pending'`,
		source, resourceKey, string(raw))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	existing, ok, err := l.Get(ctx, source, resourceKey)
	if err != nil {
		return err
	}
	if ok && existing.Status == StatusFailed {
		return nil // idempotent repeat
	}
	return fmt.Errorf("%w: %s/%s status=%q", ErrLedgerStateConflict,
		source, resourceKey, existing.Status)
}

// CountSince counts paid rows by claimed/updated time (see Ledger doc).
func (l *PGLedger) CountSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := l.Pool.QueryRow(ctx, `
SELECT count(*) FROM unlock_ledger
WHERE updated_at >= $1 AND points > 0 AND status IN ('pending','unlocked','charged_no_link')`, since).Scan(&n)
	return n, err
}

// budgetLockKey serializes budget判定+Claim across processes.
const budgetLockKey = 0x756e6c6f636b // "unlock"

// ClaimWithBudget re-counts today's budget and re-evaluates the
// gate inside the same transaction (advisory xact lock) that
// claims the row, so concurrent unlocks cannot both pass a stale
// count and overshoot the daily cap. An existing unlocked/pending
// row short-circuits before the budget check (reuse/pending must
// not be reported as gate-closed); dec.Allowed is true in that
// case. A failed row is re-claimed only if the budget allows.
func (l *PGLedger) ClaimWithBudget(ctx context.Context, e Entry,
	gate GateConfig, usage Usage, manual bool, since time.Time) (
	bool, Entry, Decision, error) {
	tx, err := l.Pool.Begin(ctx)
	if err != nil {
		return false, Entry{}, Decision{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1)`, budgetLockKey); err != nil {
		return false, Entry{}, Decision{}, err
	}
	// Existing terminal/pending row wins over the budget verdict.
	existing, err := scanLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+ledgerCols+` FROM unlock_ledger
		 WHERE source=$1 AND resource_key=$2 FOR UPDATE`,
		e.Source, e.ResourceKey))
	if err == nil && existing.Status != StatusFailed {
		if err := tx.Commit(ctx); err != nil {
			return false, Entry{}, Decision{}, err
		}
		return false, existing, Decision{Allowed: true}, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, Entry{}, Decision{}, err
	}
	var today int
	if err := tx.QueryRow(ctx, `
SELECT count(*) FROM unlock_ledger
WHERE updated_at >= $1 AND points > 0 AND status IN ('pending','unlocked','charged_no_link')`,
		since).Scan(&today); err != nil {
		return false, Entry{}, Decision{}, err
	}
	usage.Today = today
	dec := EvaluateGateForPrice(gate, usage, manual, e.Points)
	if !dec.Allowed {
		if err := tx.Commit(ctx); err != nil {
			return false, Entry{}, Decision{}, err
		}
		return false, Entry{}, dec, nil
	}
	claimed, err := scanLedgerEntry(tx.QueryRow(ctx, `
INSERT INTO unlock_ledger(source, resource_key, title, points, status, detail)
VALUES($1,$2,$3,$4,'pending','{}'::jsonb)
ON CONFLICT(source, resource_key) DO UPDATE SET
  status='pending', title=EXCLUDED.title, points=EXCLUDED.points,
  detail='{}'::jsonb, updated_at=now()
WHERE unlock_ledger.status='failed'
RETURNING `+ledgerCols, e.Source, e.ResourceKey, e.Title, e.Points))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Raced a non-failed row despite the lock (should not
			// happen); report it as existing.
			existing, gerr := scanLedgerEntry(tx.QueryRow(ctx,
				`SELECT `+ledgerCols+` FROM unlock_ledger
				 WHERE source=$1 AND resource_key=$2`,
				e.Source, e.ResourceKey))
			if gerr != nil {
				return false, Entry{}, Decision{}, gerr
			}
			if err := tx.Commit(ctx); err != nil {
				return false, Entry{}, Decision{}, err
			}
			return false, existing, Decision{Allowed: true}, nil
		}
		return false, Entry{}, Decision{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, Entry{}, Decision{}, err
	}
	return true, claimed, dec, nil
}

// --- manual pending recovery ----------------------------------------
//
// A pending row means an earlier attempt may already have spent
// points (crash/timeout between Claim and Complete/Fail). It is
// NEVER auto-reclaimed: only an operator who checked the site's
// own history/balance may resolve it, via ResolvePending below.
// Every resolution writes an audit_log row in the same
// transaction.

// Resolve actions for ResolvePending.
const (
	// ResolveCharged: operator confirmed points were charged.
	// With a recovered link the row completes as unlocked (later
	// rounds reuse the link); without one it parks in
	// charged_no_link, still blocking any re-claim.
	ResolveCharged = "charged"
	// ResolveNotCharged: operator confirmed nothing was charged;
	// the row is released to failed so a later attempt may
	// re-claim it.
	ResolveNotCharged = "not_charged"
)

// ErrNotResolvable: the row is not pending/charged_no_link (already
// resolved, unlocked, or gone) — resolving twice must not flip a
// settled row.
var ErrNotResolvable = errors.New("unlock ledger row is not pending")

// ListPending returns stuck rows (pending + charged_no_link),
// oldest first so the longest-stuck surface first.
func (l *PGLedger) ListPending(ctx context.Context, limit int) ([]Entry, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := l.Pool.Query(ctx, `
SELECT `+ledgerCols+` FROM unlock_ledger
WHERE status IN ('pending','charged_no_link') AND NOT hidden
ORDER BY updated_at ASC, id ASC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		e, err := scanLedgerEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ResolvePending applies one operator decision to a stuck row.
// link/panType/points are only used by ResolveCharged (points<0
// keeps the recorded price). The status guard in the UPDATE makes
// concurrent resolves safe: exactly one wins, the other gets
// ErrNotResolvable. Upstream is never called here.
func (l *PGLedger) ResolvePending(ctx context.Context, id int64,
	action, actor, link, panType string, points int, note string) (Entry, error) {
	link = strings.TrimSpace(link)
	note = strings.TrimSpace(note)
	var newStatus string
	switch action {
	case ResolveCharged:
		if link != "" {
			newStatus = StatusUnlocked
		} else {
			newStatus = StatusChargedNoLink
		}
	case ResolveNotCharged:
		newStatus = StatusFailed
	default:
		return Entry{}, fmt.Errorf("unknown resolve action %q", action)
	}
	tx, err := l.Pool.Begin(ctx)
	if err != nil {
		return Entry{}, err
	}
	defer tx.Rollback(ctx)
	cur, err := scanLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+ledgerCols+` FROM unlock_ledger WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotResolvable
	}
	if err != nil {
		return Entry{}, err
	}
	if cur.Status != StatusPending && cur.Status != StatusChargedNoLink {
		return Entry{}, ErrNotResolvable
	}
	if action == ResolveNotCharged && cur.Status == StatusChargedNoLink {
		// Already confirmed charged once; releasing it now would
		// invite a double spend. Supply the link instead.
		return Entry{}, fmt.Errorf(
			"%w: 已确认扣分，不能按未扣释放（请补链接完成）", ErrNotResolvable)
	}
	detail := ledgerDetail{Link: cur.Link, PanType: cur.PanType,
		PointsBefore: cur.PointsBefore, PointsAfter: cur.PointsAfter,
		Error: cur.Error}
	if action == ResolveCharged && link != "" {
		detail.Link = link
		if panType != "" {
			detail.PanType = panType
		} else if detail.PanType == "" {
			detail.PanType = NormalizePan("", link)
		}
		detail.Error = ""
	}
	if note != "" {
		detail.Error = note
	}
	newPoints := cur.Points
	if action == ResolveCharged && points >= 0 {
		newPoints = points
	}
	raw, _ := json.Marshal(detail)
	updated, err := scanLedgerEntry(tx.QueryRow(ctx, `
UPDATE unlock_ledger SET status=$2, points=$3, detail=$4::jsonb, updated_at=now()
WHERE id=$1 AND status IN ('pending','charged_no_link')
RETURNING `+ledgerCols, id, newStatus, newPoints, string(raw)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotResolvable
	}
	if err != nil {
		return Entry{}, err
	}
	if err := store.WriteAudit(ctx, tx, actor, "unlock_resolve_pending",
		"unlock_ledger", strconv.FormatInt(id, 10), map[string]any{
			"source": cur.Source, "resource_key": cur.ResourceKey,
			"action": action, "from_status": cur.Status,
			"to_status": newStatus, "points": newPoints,
			"has_link": detail.Link != "", "note": note,
		}); err != nil {
		return Entry{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Entry{}, err
	}
	return updated, nil
}
