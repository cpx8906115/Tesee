package store

// Append-only operator audit trail (schema v14). Manual recovery
// actions that change write-path ledgers — resolving a stuck
// unlock pending row, repairing/cleaning an archive orphan —
// record who did what in the same transaction as the change, so
// the trail can never claim an action that did not commit (or
// miss one that did). Detail must never carry secrets or share
// links with extraction codes; callers pass ids/statuses only.

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgconn"
)

// Execer is the Exec subset shared by pgxpool.Pool and pgx.Tx.
type Execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// WriteAudit appends one audit_log row via q (pool or tx).
func WriteAudit(ctx context.Context, q Execer, actor, action,
	targetKind, targetID string, detail map[string]any) error {
	raw := []byte("{}")
	if len(detail) > 0 {
		if b, err := json.Marshal(detail); err == nil {
			raw = b
		}
	}
	_, err := q.Exec(ctx, `
INSERT INTO audit_log(actor, action, target_kind, target_id, detail)
VALUES($1,$2,$3,$4,$5::jsonb)`, actor, action, targetKind, targetID, string(raw))
	return err
}
