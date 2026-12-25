package store

// Retention pruning for append-only tables that previously had
// no cleanup at all (优化 C 组, 2026-12-25): audit_log,
// search_terms and subtitle_completion_records grow forever
// otherwise. The daily housekeeping job calls this with a
// 90-day cutoff; play_records / check-in / ledger history is
// deliberately NOT touched here.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RetentionTables are the tables PruneRetentionTables cleans,
// all keyed by created_at.
var RetentionTables = []string{
	"audit_log",
	"search_terms",
	"subtitle_completion_records",
}

// PruneRetentionTables deletes rows created before cutoff from
// each retention table and returns per-table deleted counts.
// Tables are pruned independently: one failure does not stop
// the others, and the first error is returned alongside the
// counts that did succeed.
func PruneRetentionTables(ctx context.Context, pool *pgxpool.Pool, cutoff time.Time) (map[string]int64, error) {
	counts := map[string]int64{}
	var firstErr error
	for _, table := range RetentionTables {
		// Table names are from the fixed list above, never
		// user input.
		tag, err := pool.Exec(ctx,
			"DELETE FROM "+table+" WHERE created_at < $1", cutoff)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", table, err)
			}
			continue
		}
		counts[table] = tag.RowsAffected()
	}
	return counts, firstErr
}
