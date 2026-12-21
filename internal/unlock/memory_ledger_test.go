package unlock

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Test-only in-memory ledger (production uses PGLedger).

// MemoryLedger is an in-memory Ledger with the same semantics as the
// PG one. Safe for concurrent use.
type MemoryLedger struct {
	mu   sync.Mutex
	rows map[string]Entry
	now  func() time.Time
}

func NewMemoryLedger() *MemoryLedger {
	return &MemoryLedger{rows: map[string]Entry{}, now: time.Now}
}

func ledgerKey(source, resourceKey string) string { return source + "\x00" + resourceKey }

func (m *MemoryLedger) Get(_ context.Context, source, resourceKey string) (Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.rows[ledgerKey(source, resourceKey)]
	return e, ok, nil
}

func (m *MemoryLedger) Claim(_ context.Context, e Entry) (bool, Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ledgerKey(e.Source, e.ResourceKey)
	if old, ok := m.rows[k]; ok && old.Status != StatusFailed {
		return false, old, nil
	}
	now := m.now()
	e.Status = StatusPending
	e.Link, e.Error = "", ""
	e.CreatedAt, e.UpdatedAt = now, now
	if old, ok := m.rows[k]; ok {
		e.CreatedAt = old.CreatedAt // re-claim keeps original creation
	}
	m.rows[k] = e
	return true, e, nil
}

func (m *MemoryLedger) Complete(_ context.Context, source, resourceKey string, res Result, price int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ledgerKey(source, resourceKey)
	e, ok := m.rows[k]
	if !ok || (e.Status != StatusPending && e.Status != StatusChargedNoLink) {
		if ok && e.Status == StatusUnlocked && e.Link == res.Link {
			return nil
		}
		return fmt.Errorf("%w: %s/%s status=%q", ErrLedgerStateConflict, source, resourceKey, e.Status)
	}
	e.Status = StatusUnlocked
	e.Link = res.Link
	e.PanType = res.PanType
	e.Points = effectiveCompletePoints(res, price)
	if res.PointsBefore != nil {
		e.PointsBefore = res.PointsBefore
	}
	if res.PointsAfter != nil {
		e.PointsAfter = res.PointsAfter
	}
	e.Error = ""
	e.UpdatedAt = m.now()
	m.rows[k] = e
	return nil
}

func (m *MemoryLedger) Fail(_ context.Context, source, resourceKey, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ledgerKey(source, resourceKey)
	e, ok := m.rows[k]
	if !ok || e.Status != StatusPending {
		if ok && e.Status == StatusFailed {
			return nil
		}
		return fmt.Errorf("%w: %s/%s status=%q", ErrLedgerStateConflict, source, resourceKey, e.Status)
	}
	e.Status = StatusFailed
	e.Error = errMsg
	e.UpdatedAt = m.now()
	m.rows[k] = e
	return nil
}

func (m *MemoryLedger) AnnotatePending(_ context.Context, source, resourceKey, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ledgerKey(source, resourceKey)
	if e, ok := m.rows[k]; ok && e.Status == StatusPending {
		e.Error = errMsg
		m.rows[k] = e
	}
	return nil
}

func (m *MemoryLedger) CountSince(_ context.Context, since time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.rows {
		if e.Points > 0 && (e.Status == StatusPending || e.Status == StatusUnlocked || e.Status == StatusChargedNoLink) &&
			!e.UpdatedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

// ClaimWithBudget mirrors PGLedger: recount + gate + claim under
// the same mutex.
func (m *MemoryLedger) ClaimWithBudget(_ context.Context, e Entry,
	gate GateConfig, usage Usage, manual bool, since time.Time) (
	bool, Entry, Decision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ledgerKey(e.Source, e.ResourceKey)
	if old, ok := m.rows[k]; ok && old.Status != StatusFailed {
		return false, old, Decision{Allowed: true}, nil
	}
	today := 0
	for _, r := range m.rows {
		if r.Points > 0 && (r.Status == StatusPending || r.Status == StatusUnlocked || r.Status == StatusChargedNoLink) &&
			!r.UpdatedAt.Before(since) {
			today++
		}
	}
	usage.Today = today
	dec := EvaluateGateForPrice(gate, usage, manual, e.Points)
	if !dec.Allowed {
		return false, Entry{}, dec, nil
	}
	now := m.now()
	e.Status = StatusPending
	e.Link, e.Error = "", ""
	e.CreatedAt, e.UpdatedAt = now, now
	if old, ok := m.rows[k]; ok {
		e.CreatedAt = old.CreatedAt
	}
	m.rows[k] = e
	return true, e, dec, nil
}
