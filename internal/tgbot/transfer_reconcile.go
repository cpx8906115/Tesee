package tgbot

// Pending-transfer reconciler (A1, 2026-12-30).
//
// A transfer the upstream accepted but whose landing was not yet
// visible leaves its transfer_records row pending. Before this,
// nothing ever re-checked that row: after 30 minutes the stale
// pending was reclaimed and the WHOLE pack re-transferred
// (duplicates in 最近接收/来自：分享）, even though the original
// had long landed and been archived.
//
// The reconciler closes the loop: for each pending row it checks
// the expected entry names (recorded in detail.expected at
// finish time; legacy whole-pack rows re-read the share tree)
// against (a) the target directory listing and (b) archive
// records — landed files are usually staged/archived away from
// the landing dir within minutes, so target-dir presence alone
// would miss them. All expected present => mark ok. Positively
// absent (listing succeeded, nothing present, no archive
// evidence) => not landed, the only state in which a stale
// pending may be reclaimed. Anything else (partial landing,
// listing/login failure, unknown expected set) stays pending:
// never re-transfer on inconclusive evidence.

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

// reconcileOutcome is one pending row's verdict.
type reconcileOutcome int

const (
	reconcileUnknown   reconcileOutcome = iota // inconclusive: stay pending
	reconcileLanded                            // all expected present: marked ok
	reconcileNotLanded                         // positively absent: reclaimable
)

type pendingTransferRow struct {
	id        int64
	pan       string
	link      string
	title     string
	target    string
	idemKey   string
	detail    string
	landed    []string
	expected  []string
	createdAt time.Time
	updatedAt time.Time
}

func (w *linkWiring) loadPendingRow(ctx context.Context, key string) (pendingTransferRow, bool, error) {
	var r pendingTransferRow
	var raw []byte
	err := w.store.Pool().QueryRow(ctx, `
SELECT id, drive, resource_key, title, target_path, idem_key,
       detail, created_at, updated_at
FROM transfer_records WHERE idem_key=$1 AND status='pending'`, key).
		Scan(&r.id, &r.pan, &r.link, &r.title, &r.target, &r.idemKey,
			&raw, &r.createdAt, &r.updatedAt)
	if err != nil {
		return r, false, nil // no pending row (or unreadable): caller decides
	}
	var d struct {
		Detail   string   `json:"detail"`
		Landed   []string `json:"landed"`
		Expected []string `json:"expected"`
	}
	_ = json.Unmarshal(raw, &d)
	r.detail, r.landed, r.expected = d.Detail, d.Landed, d.Expected
	return r, true, nil
}

// expectedNames resolves the row's expected entry set. Legacy
// whole-pack rows (no detail.expected) re-read the share tree
// root; legacy selected rows cannot be reconstructed (the
// selection is not stored) and stay unknown — pending forever
// beats a duplicate whole-pack re-transfer, and the operator
// can resolve them from the records UI.
func (w *linkWiring) expectedNames(ctx context.Context, r pendingTransferRow) []string {
	if len(r.expected) > 0 {
		return r.expected
	}
	if strings.Contains(r.idemKey, ":sel:") {
		return nil
	}
	tree, err := w.previewShare(ctx, r.pan, r.link)
	if err != nil || tree.Truncated {
		return nil
	}
	var names []string
	for _, n := range tree.Root {
		if n.Name != "" {
			names = append(names, n.Name)
		}
	}
	return names
}

// listTargetNames lists entry names in the transfer target dir.
// Test seam: w.listTargetNamesFunc.
func (w *linkWiring) listTargetNames(ctx context.Context, pan, target string) ([]string, error) {
	if w.listTargetNamesFunc != nil {
		return w.listTargetNamesFunc(ctx, pan, target)
	}
	if strings.TrimSpace(target) == "" {
		target = w.targetDir(ctx, pan)
	}
	var entries []drives.Entry
	switch pan {
	case Kind115:
		client, err := w.p115Client(ctx)
		if err != nil {
			return nil, err
		}
		ref, err := client.Resolve(ctx, target, drives.PriorityBatch)
		if err != nil {
			return nil, err
		}
		entries, err = client.ListDir(ctx, ref.FileID, drives.PriorityBatch)
		if err != nil {
			return nil, err
		}
	case KindGuangya:
		client, err := w.guangyaClient(ctx)
		if err != nil {
			return nil, err
		}
		dirID := target
		if !isAllDigitsText(target) {
			ref, err := client.Resolve(ctx, target, drives.PriorityBatch)
			if err != nil {
				return nil, err
			}
			dirID = ref.FileID
		}
		entries, err = client.ListDir(ctx, dirID, drives.PriorityBatch)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("不支持的网盘 %q", pan)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name != "" {
			names = append(names, e.Name)
		}
	}
	return names, nil
}

func isAllDigitsText(s string) bool {
	if len(s) < 10 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// archivedEvidence returns the subset of expected names with a
// success/staged archive record at/after the transfer row was
// created (the file landed and was already moved on).
func (w *linkWiring) archivedEvidence(ctx context.Context, r pendingTransferRow, expected []string) map[string]bool {
	found := map[string]bool{}
	if w.store == nil || len(expected) == 0 {
		return found
	}
	drive := r.pan
	if drive == Kind115 {
		drive = "p115"
	}
	rows, err := w.store.Pool().Query(ctx, `
SELECT source_path, target_path FROM archive_records
WHERE drive=$1 AND status IN ('success','staged')
  AND created_at >= $2
ORDER BY id DESC LIMIT 5000`, drive, r.createdAt.Add(-time.Minute))
	if err != nil {
		return found
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var src, tgt string
		if rows.Scan(&src, &tgt) == nil {
			paths = append(paths, src, tgt)
		}
	}
	for _, name := range expected {
		for _, p := range paths {
			if p == "" {
				continue
			}
			if path.Base(p) == name || strings.Contains(p, "/"+name+"/") {
				found[name] = true
				break
			}
		}
	}
	return found
}

// reconcileRow judges one pending row and marks it ok when the
// full expected set is present. It never deletes anything and
// never re-executes a transfer.
func (w *linkWiring) reconcileRow(ctx context.Context, r pendingTransferRow) (reconcileOutcome, error) {
	expected := w.expectedNames(ctx, r)
	if len(expected) == 0 {
		return reconcileUnknown, nil
	}
	present := w.archivedEvidence(ctx, r, expected)
	names, listErr := w.listTargetNames(ctx, r.pan, r.target)
	if listErr != nil {
		// Login/listing failure is inconclusive (and, for auth,
		// an explicit failure the caller must surface — A6).
		if drives.KindOf(listErr) == drives.KindAuth ||
			strings.Contains(listErr.Error(), "未登录") {
			drives.RecordAuthFailure(r.pan, listErr)
		}
		if len(present) == len(expected) {
			// Archive evidence alone is conclusive.
			return w.markReconciledOK(ctx, r, expected)
		}
		return reconcileUnknown, listErr
	}
	for _, n := range names {
		present[n] = true
	}
	var landed []string
	for _, name := range expected {
		if present[name] {
			landed = append(landed, name)
		}
	}
	switch {
	case len(landed) == len(expected):
		return w.markReconciledOK(ctx, r, expected)
	case len(landed) == 0:
		return reconcileNotLanded, nil
	default:
		// Partial landing: refresh the landed list in detail
		// WITHOUT touching updated_at (the 30-minute reclaim
		// clock must not be reset by bookkeeping).
		if w.store != nil {
			_, _ = w.store.Pool().Exec(ctx, `
UPDATE transfer_records
SET detail = jsonb_set(detail, '{landed}', $2::jsonb)
WHERE id=$1 AND status='pending' AND updated_at=$3`,
				r.id, mustJSON(landed), r.updatedAt)
		}
		return reconcileUnknown, nil
	}
}

func (w *linkWiring) markReconciledOK(ctx context.Context, r pendingTransferRow, expected []string) (reconcileOutcome, error) {
	if w.store == nil {
		return reconcileLanded, nil
	}
	detail := mustJSON(map[string]any{
		"detail":   "对账确认已落盘（目标目录/归档记录核实），未重复转存",
		"landed":   expected,
		"expected": expected,
	})
	tag, err := w.store.Pool().Exec(ctx, `
UPDATE transfer_records SET status='ok', detail=$2::jsonb, updated_at=now()
WHERE id=$1 AND status='pending' AND updated_at=$3`,
		r.id, detail, r.updatedAt)
	if err != nil {
		return reconcileUnknown, err
	}
	if tag.RowsAffected() == 0 {
		return reconcileUnknown, nil // raced another resolver
	}
	w.log.Info("transfer reconciler: pending marked ok (landed, no re-transfer)",
		"id", r.id, "pan", r.pan, "title", r.title, "files", len(expected))
	return reconcileLanded, nil
}

// ReconcilePendingTransfers is the periodic reconciler body
// (transfer-reconcile job, 5m): judge every pending row older
// than 90s (younger ones may still be executing), oldest first,
// bounded batch. Returns how many rows were marked ok. A login
// failure is returned as an explicit error (A6: the job fails
// visibly instead of reporting a silent success).
func (s *LinkService) ReconcilePendingTransfers(ctx context.Context) (int, error) {
	if s == nil || s.w == nil || s.w.store == nil {
		return 0, nil
	}
	return s.w.reconcilePending(ctx)
}

func (w *linkWiring) reconcilePending(ctx context.Context) (int, error) {
	rows, err := w.store.Pool().Query(ctx, `
SELECT idem_key FROM transfer_records
WHERE status='pending' AND NOT hidden
  AND updated_at < now() - interval '90 seconds'
ORDER BY updated_at ASC LIMIT 20`)
	if err != nil {
		return 0, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil && k != "" {
			keys = append(keys, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	marked := 0
	var firstErr error
	for _, key := range keys {
		r, ok, _ := w.loadPendingRow(ctx, key)
		if !ok {
			continue
		}
		outcome, rerr := w.reconcileRow(ctx, r)
		if outcome == reconcileLanded {
			marked++
		}
		if rerr != nil && firstErr == nil &&
			(drives.KindOf(rerr) == drives.KindAuth ||
				strings.Contains(rerr.Error(), "未登录")) {
			firstErr = fmt.Errorf("转存对账失败（%s 登录态丢失）：%w", r.pan, rerr)
		} else if rerr != nil {
			w.log.Warn("transfer reconciler: row inconclusive",
				"id", r.id, "pan", r.pan, "err", rerr)
		}
	}
	return marked, firstErr
}

