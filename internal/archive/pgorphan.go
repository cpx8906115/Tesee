package archive

// PostgreSQL archive_orphans ledger (schema v14). See orphan.go
// for the intent/reconciliation design.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/cpx8906115/Tesee/internal/store"
)

const orphanCols = `id, kind, drive, task_id, source_path, target_path,
  strm_path, file_id, size, status, detail, attempts,
  created_at, updated_at, resolved_at, resolved_by`

func scanOrphan(row pgx.Row) (Orphan, error) {
	var o Orphan
	var raw []byte
	err := row.Scan(&o.ID, &o.Kind, &o.Drive, &o.TaskID, &o.SourcePath,
		&o.TargetPath, &o.StrmPath, &o.FileID, &o.Size, &o.Status,
		&raw, &o.Attempts, &o.CreatedAt, &o.UpdatedAt,
		&o.ResolvedAt, &o.ResolvedBy)
	if err != nil {
		return o, err
	}
	var d struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(raw, &d)
	o.Detail = d.Detail
	return o, nil
}

func orphanDetailJSON(detail string) string {
	raw, _ := json.Marshal(map[string]string{"detail": detail})
	return string(raw)
}

// BeginIntent upserts the inflight row. A previously repaired/
// dismissed row for the same paths reopens as a fresh intent
// (the file is being archived again); an open row keeps its kind
// until the new attempt resolves it, so evidence is not lost.
func (s *PGStore) BeginIntent(ctx context.Context, o Orphan) error {
	if o.Kind == "" {
		o.Kind = OrphanInflight
	}
	_, err := s.Pool.Exec(ctx, `
INSERT INTO archive_orphans(kind, drive, task_id, source_path, target_path,
                            strm_path, file_id, size, status, detail)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,'inflight',$9::jsonb)
ON CONFLICT(kind, source_path, target_path, strm_path) DO UPDATE SET
  drive=EXCLUDED.drive, task_id=EXCLUDED.task_id,
  file_id=EXCLUDED.file_id, size=EXCLUDED.size,
  status=CASE WHEN archive_orphans.status IN ('repaired','dismissed')
              THEN 'inflight' ELSE archive_orphans.status END,
  resolved_at=CASE WHEN archive_orphans.status IN ('repaired','dismissed')
                   THEN NULL ELSE archive_orphans.resolved_at END,
  attempts=archive_orphans.attempts+1, updated_at=now()`,
		o.Kind, o.Drive, o.TaskID, o.SourcePath, o.TargetPath,
		o.StrmPath, o.FileID, o.Size, orphanDetailJSON(o.Detail))
	return err
}

// MarkOpen records a post-move failure. It upserts on the
// specific kind (the intent row, kind=archive_inflight, is
// removed once the open row exists so the list shows one row
// per stuck file).
func (s *PGStore) MarkOpen(ctx context.Context, o Orphan) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
INSERT INTO archive_orphans(kind, drive, task_id, source_path, target_path,
                            strm_path, file_id, size, status, detail)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,'open',$9::jsonb)
ON CONFLICT(kind, source_path, target_path, strm_path) DO UPDATE SET
  drive=EXCLUDED.drive, task_id=EXCLUDED.task_id,
  file_id=EXCLUDED.file_id, size=EXCLUDED.size, status='open',
  detail=EXCLUDED.detail, resolved_at=NULL, resolved_by='',
  attempts=archive_orphans.attempts+1, updated_at=now()`,
		o.Kind, o.Drive, o.TaskID, o.SourcePath, o.TargetPath,
		o.StrmPath, o.FileID, o.Size, orphanDetailJSON(o.Detail)); err != nil {
		return err
	}
	if o.Kind != OrphanInflight {
		if _, err := tx.Exec(ctx, `
DELETE FROM archive_orphans
WHERE kind=$1 AND source_path=$2 AND target_path=$3 AND strm_path=$4
  AND status='inflight'`,
			OrphanInflight, o.SourcePath, o.TargetPath, o.StrmPath); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// CloseIntent deletes inflight rows for the paths (archive known
// complete or aborted before any move), plus open
// moved_strm_missing rows for the same target+strm (an idempotent
// re-run just wrote the STRM). Other open kinds are untouched:
// only repair/dismiss resolves those.
func (s *PGStore) CloseIntent(ctx context.Context,
	sourcePath, targetPath, strmPath string) error {
	_, err := s.Pool.Exec(ctx, `
DELETE FROM archive_orphans
WHERE target_path=$1 AND strm_path=$2
  AND ($3='' OR source_path=$3)
  AND (status='inflight'
       OR (status='open' AND kind='moved_strm_missing'))`,
		targetPath, strmPath, sourcePath)
	return err
}

// ListOrphans returns unresolved rows (open + inflight), newest
// activity first. Inflight rows younger than a run are normal;
// the UI shows their age so stale ones stand out.
func (s *PGStore) ListOrphans(ctx context.Context, limit int) ([]Orphan, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.Pool.Query(ctx, `
SELECT `+orphanCols+` FROM archive_orphans
WHERE status IN ('open','inflight')
ORDER BY (status='open') DESC, updated_at DESC, id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Orphan{}
	for rows.Next() {
		o, err := scanOrphan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// GetOrphan fetches one row by id.
func (s *PGStore) GetOrphan(ctx context.Context, id int64) (Orphan, bool, error) {
	o, err := scanOrphan(s.Pool.QueryRow(ctx,
		`SELECT `+orphanCols+` FROM archive_orphans WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Orphan{}, false, nil
	}
	if err != nil {
		return Orphan{}, false, err
	}
	return o, true, nil
}

// ErrOrphanResolved: repair/cleanup/dismiss raced a resolution.
var ErrOrphanResolved = errors.New("archive orphan already resolved")

// ResolveOrphan marks a row repaired/dismissed and writes the
// audit row in the same transaction. The status guard makes
// concurrent resolves safe (exactly one wins).
func (s *PGStore) ResolveOrphan(ctx context.Context, id int64,
	status, actor, action, note string) (Orphan, error) {
	if status != OrphanStatusRepaired && status != OrphanStatusDismissed {
		return Orphan{}, fmt.Errorf("invalid orphan status %q", status)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Orphan{}, err
	}
	defer tx.Rollback(ctx)
	cur, err := scanOrphan(tx.QueryRow(ctx,
		`SELECT `+orphanCols+` FROM archive_orphans WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Orphan{}, ErrOrphanResolved
	}
	if err != nil {
		return Orphan{}, err
	}
	if cur.Status != OrphanStatusOpen && cur.Status != OrphanStatusInflight {
		return Orphan{}, ErrOrphanResolved
	}
	detail := cur.Detail
	if note != "" {
		detail = note
	}
	updated, err := scanOrphan(tx.QueryRow(ctx, `
UPDATE archive_orphans SET status=$2, detail=$3::jsonb,
  resolved_at=now(), resolved_by=$4, updated_at=now()
WHERE id=$1 AND status IN ('open','inflight')
RETURNING `+orphanCols, id, status, orphanDetailJSON(detail), actor))
	if errors.Is(err, pgx.ErrNoRows) {
		return Orphan{}, ErrOrphanResolved
	}
	if err != nil {
		return Orphan{}, err
	}
	if err := store.WriteAudit(ctx, tx, actor, action,
		"archive_orphan", strconv.FormatInt(id, 10), map[string]any{
			"kind": cur.Kind, "drive": cur.Drive,
			"source_path": cur.SourcePath, "target_path": cur.TargetPath,
			"strm_path": cur.StrmPath, "from_status": cur.Status,
			"to_status": status, "note": note,
		}); err != nil {
		return Orphan{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Orphan{}, err
	}
	return updated, nil
}

// TouchOrphan records a failed repair attempt (detail + attempts)
// without resolving the row.
func (s *PGStore) TouchOrphan(ctx context.Context, id int64, detail string) error {
	_, err := s.Pool.Exec(ctx, `
UPDATE archive_orphans SET detail=$2::jsonb,
  attempts=attempts+1, updated_at=now()
WHERE id=$1 AND status IN ('open','inflight')`,
		id, orphanDetailJSON(detail))
	return err
}
