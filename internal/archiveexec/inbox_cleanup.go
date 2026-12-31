package archiveexec

// Failure-inbox noise cleanup (全自动，2026-12-31 用户批准
// 「失败收件箱噪声自动隐藏」): archive_records rows that can no
// longer lead to any operator action are soft-hidden
// (hidden=TRUE, the same flag RecordArchive's superseded-failure
// hiding uses) so the failure inbox (ops.go archiveFailures)
// only shows work that is still actionable. Rows are never
// deleted and no file is touched — hiding only removes the row
// from the inbox/badge surfaces, history stays auditable.
//
// CleanupInboxNoise is not wired into a job here; the caller
// (jobs) decides the cadence.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Inbox-noise buckets, in the order they are applied. A row is
// counted once, under the first bucket that hides it.
const (
	// InboxNoiseSkippedConflict: every visible
	// skipped_conflict row. The target already exists in the
	// library, so the outcome is terminal — there is nothing
	// to retry or fix, it is pure inbox noise.
	InboxNoiseSkippedConflict = "skipped_conflict"
	// InboxNoiseSuperseded: visible unmatched/failed rows
	// whose exact title later (higher id) archived
	// successfully (success/archived). The work landed; the
	// earlier failure is history. Title must be non-empty so
	// an untitled success never hides unrelated failures.
	InboxNoiseSuperseded = "superseded"
	// InboxNoiseExpired: remaining visible unmatched/failed
	// rows older than inboxNoiseMaxAge. A week-old failure
	// with no later success is stale noise; actively
	// repeating unmatched rows stay fresh because
	// RecordArchive's dedupe merge bumps created_at.
	InboxNoiseExpired = "expired"
)

// inboxNoiseMaxAge bounds how long an unmatched/failed record
// stays in the failure inbox without a later success.
const inboxNoiseMaxAge = "7 days"

var inboxNoiseSQL = []struct {
	bucket string
	sql    string
}{
	{InboxNoiseSkippedConflict, `
UPDATE archive_records SET hidden = TRUE
WHERE NOT hidden AND status = 'skipped_conflict'`},
	{InboxNoiseSuperseded, `
UPDATE archive_records r SET hidden = TRUE
WHERE NOT r.hidden
  AND r.status IN ('unmatched', 'failed')
  AND r.title <> ''
  AND EXISTS (
      SELECT 1 FROM archive_records s
      WHERE s.title = r.title
        AND s.status IN ('success', 'archived')
        AND s.id > r.id)`},
	{InboxNoiseExpired, `
UPDATE archive_records SET hidden = TRUE
WHERE NOT hidden
  AND status IN ('unmatched', 'failed')
  AND created_at < now() - interval '` + inboxNoiseMaxAge + `'`},
}

// CleanupInboxNoise hides terminal/stale archive failure
// records in one transaction and returns the per-bucket hidden
// counts (all three buckets always present, zero when nothing
// matched). It only flips archive_records.hidden; files,
// STRMs and history rows are never deleted.
func CleanupInboxNoise(ctx context.Context, pool *pgxpool.Pool) (map[string]int, error) {
	if pool == nil {
		return nil, errors.New("archiveexec: CleanupInboxNoise 需要数据库连接池")
	}
	counts := map[string]int{
		InboxNoiseSkippedConflict: 0,
		InboxNoiseSuperseded:      0,
		InboxNoiseExpired:         0,
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("archiveexec: 收件箱噪声清理开启事务: %w", err)
	}
	defer tx.Rollback(ctx)
	for _, step := range inboxNoiseSQL {
		tag, err := tx.Exec(ctx, step.sql)
		if err != nil {
			return nil, fmt.Errorf("archiveexec: 收件箱噪声清理 %s: %w", step.bucket, err)
		}
		counts[step.bucket] = int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("archiveexec: 收件箱噪声清理提交: %w", err)
	}
	total := counts[InboxNoiseSkippedConflict] + counts[InboxNoiseSuperseded] +
		counts[InboxNoiseExpired]
	if total > 0 {
		slog.Default().Info("archiveexec: 失败收件箱噪声已自动隐藏",
			"skipped_conflict", counts[InboxNoiseSkippedConflict],
			"superseded", counts[InboxNoiseSuperseded],
			"expired", counts[InboxNoiseExpired])
	}
	return counts, nil
}
