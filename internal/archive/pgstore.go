package archive

// PostgreSQL adapters for the monitor/engine state, on the tables
// migration v3 already created:
//
//   - archive_stability(watch_key, signature, seen_count): poll
//     FileState rows. The structured state (size/mtime/processed/
//     failure throttle) is JSON in signature; seen_count mirrors
//     StableCount for cheap SQL inspection. CloudFirst retry
//     records share the table under a "retry:" key prefix.
//   - qb_archive_state(hash, ...): qB monitor state, keyed by
//     torrent hash (the idempotency ledger: "archived" is terminal).
//   - archive_records: outcome history for the records UI. A
//     success row for the same source+target is inserted at most
//     once, so a re-run after a crash cannot duplicate history.
//   - TryLock: pg_try_advisory_lock on a pooled connection, held
//     for the run — cross-process mutual exclusion on top of the
//     scheduler's per-job mutex.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore implements StateStore, QBStateStore, RetryStore and Locker.
type PGStore struct {
	Pool *pgxpool.Pool
}

type fileStateJSON struct {
	Size         int64     `json:"size"`
	MtimeUnixNs  int64     `json:"mtime_ns"`
	Processed    bool      `json:"processed"`
	FailCount    int       `json:"fail_count,omitempty"`
	LastFailedAt time.Time `json:"last_failed_at,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	FirstSeenAt  time.Time `json:"first_seen_at,omitempty"`
}

func (s *PGStore) GetState(ctx context.Context, path string) (FileState, bool, error) {
	var signature string
	var seen int
	var updatedAt time.Time
	err := s.Pool.QueryRow(ctx, `
SELECT signature, seen_count, updated_at FROM archive_stability WHERE watch_key=$1`,
		path).Scan(&signature, &seen, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return FileState{}, false, nil
	}
	if err != nil {
		return FileState{}, false, err
	}
	var j fileStateJSON
	if json.Unmarshal([]byte(signature), &j) != nil {
		// Legacy/foreign signature: treat as unseen so the file
		// re-registers through the stability gate instead of being
		// archived on unknown state.
		return FileState{}, false, nil
	}
	st := FileState{
		Path: path, Size: j.Size, StableCount: seen,
		Processed: j.Processed, FailCount: j.FailCount,
		LastFailedAt: j.LastFailedAt, LastError: j.LastError,
		FirstSeenAt: j.FirstSeenAt, UpdatedAt: updatedAt,
	}
	if j.MtimeUnixNs != 0 {
		st.Mtime = time.Unix(0, j.MtimeUnixNs).UTC()
	}
	return st, true, nil
}

// GetStates fetches many file states in one query.
func (s *PGStore) GetStates(ctx context.Context, paths []string) (map[string]FileState, error) {
	out := map[string]FileState{}
	if len(paths) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `
SELECT watch_key, signature, seen_count, updated_at FROM archive_stability
WHERE watch_key = ANY($1)`, paths)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var path, signature string
		var seen int
		var updatedAt time.Time
		if err := rows.Scan(&path, &signature, &seen, &updatedAt); err != nil {
			return nil, err
		}
		var j fileStateJSON
		if json.Unmarshal([]byte(signature), &j) != nil {
			continue // legacy signature: treat as unseen
		}
		st := FileState{
			Path: path, Size: j.Size, StableCount: seen,
			Processed: j.Processed, FailCount: j.FailCount,
			LastFailedAt: j.LastFailedAt, LastError: j.LastError,
			FirstSeenAt: j.FirstSeenAt, UpdatedAt: updatedAt,
		}
		if j.MtimeUnixNs != 0 {
			st.Mtime = time.Unix(0, j.MtimeUnixNs).UTC()
		}
		out[path] = st
	}
	return out, rows.Err()
}

func (s *PGStore) PutState(ctx context.Context, st FileState) error {
	firstSeen := st.FirstSeenAt
	if firstSeen.IsZero() {
		// Stamp first observation here (DecideStability is
		// pure and the drive may expose no mtime); later
		// writes carry it forward unchanged.
		firstSeen = time.Now().UTC()
	}
	j := fileStateJSON{
		Size: st.Size, Processed: st.Processed, FailCount: st.FailCount,
		LastFailedAt: st.LastFailedAt, LastError: st.LastError,
		FirstSeenAt: firstSeen,
	}
	if !st.Mtime.IsZero() {
		j.MtimeUnixNs = st.Mtime.UnixNano()
	}
	signature, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `
INSERT INTO archive_stability(watch_key, signature, seen_count, updated_at)
VALUES($1,$2,$3,now())
ON CONFLICT(watch_key) DO UPDATE
SET signature=EXCLUDED.signature, seen_count=EXCLUDED.seen_count,
    updated_at=now()`, st.Path, string(signature), st.StableCount)
	return err
}

func (s *PGStore) GetQBState(ctx context.Context, hash string) (QBState, bool, error) {
	var st QBState
	err := s.Pool.QueryRow(ctx, `
SELECT hash, name, status,
       COALESCE(detail#>>'{}', detail::text, ''),
       attempts, last_attempt, updated_at
FROM qb_archive_state WHERE hash=$1`, hash).Scan(
		&st.Hash, &st.Name, &st.Status, &st.Detail,
		&st.Attempts, &st.LastAttempt, &st.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return QBState{}, false, nil
	}
	if err != nil {
		return QBState{}, false, err
	}
	return st, true, nil
}

func (s *PGStore) PutQBState(ctx context.Context, st QBState) error {
	_, err := s.Pool.Exec(ctx, `
INSERT INTO qb_archive_state(hash, name, status, detail, attempts,
                             last_attempt, updated_at)
VALUES($1,$2,$3,to_jsonb($4::text),$5,$6,now())
ON CONFLICT(hash) DO UPDATE
SET name=EXCLUDED.name, status=EXCLUDED.status, detail=EXCLUDED.detail,
    attempts=EXCLUDED.attempts, last_attempt=EXCLUDED.last_attempt,
    updated_at=now()`,
		st.Hash, st.Name, st.Status, st.Detail, st.Attempts, st.LastAttempt)
	return err
}

const retryKeyPrefix = "retry:"

func (s *PGStore) GetRetry(ctx context.Context, key string) (RetryRecord, bool, error) {
	var signature string
	err := s.Pool.QueryRow(ctx, `
SELECT signature FROM archive_stability WHERE watch_key=$1`,
		retryKeyPrefix+key).Scan(&signature)
	if errors.Is(err, pgx.ErrNoRows) {
		return RetryRecord{}, false, nil
	}
	if err != nil {
		return RetryRecord{}, false, err
	}
	var rec RetryRecord
	if json.Unmarshal([]byte(signature), &rec) != nil {
		return RetryRecord{}, false, nil
	}
	rec.Key = key
	return rec, true, nil
}

func (s *PGStore) PutRetry(ctx context.Context, rec RetryRecord) error {
	signature, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `
INSERT INTO archive_stability(watch_key, signature, seen_count, updated_at)
VALUES($1,$2,$3,now())
ON CONFLICT(watch_key) DO UPDATE
SET signature=EXCLUDED.signature, seen_count=EXCLUDED.seen_count,
    updated_at=now()`, retryKeyPrefix+rec.Key, string(signature), rec.Attempts)
	return err
}

func (s *PGStore) ClearRetry(ctx context.Context, key string) error {
	_, err := s.Pool.Exec(ctx, `
DELETE FROM archive_stability WHERE watch_key=$1`, retryKeyPrefix+key)
	return err
}

// TryLock takes a session-level advisory lock; the pooled connection
// is held until release. ok=false means another process/run holds it.
func (s *PGStore) TryLock(ctx context.Context, key string) (func(), bool, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var locked bool
	err = conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, key).Scan(&locked)
	if err != nil {
		conn.Release()
		return nil, false, err
	}
	if !locked {
		conn.Release()
		return nil, false, nil
	}
	release := func() {
		// Detach from the (possibly cancelled) run context so the
		// unlock always lands; session locks also die with the conn.
		unlockCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlockCtx,
			`SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
			slog.Default().Warn("archive advisory unlock failed", "err", err)
		}
		conn.Release()
	}
	return release, true, nil
}

// RecordArchive appends one archive_records history row. Success
// rows are deduplicated on (source, target_path) so idempotent
// re-runs do not duplicate history; failures always append (each
// attempt is evidence, throttling bounds the volume). A success
// also closes the matching archive intent row (archive_orphans
// inflight, same target+strm) in the same transaction: intent
// written before the move + success record after it = the move
// is fully accounted; either write failing leaves the intent
// visible for reconciliation. A success likewise soft-hides
// earlier failed/unmatched/conflict rows for the same
// target_path or (v55) the same source_path: a transient
// failure (cloud network blip, match miss) that a later run
// superseded must not stay in the pending badge forever.
// Keyed by target_path, not title (2026-12-18 audit P3-15):
// same-title different-episode failures are distinct work and
// must not be hidden by another episode's success. A staged
// record (two-stage flow: landing -> sylink, no STRM yet) also
// closes its intent: that move is complete and accounted, and
// the sylink stage writes its own intent for the archive move.
// Without this every staged file surfaced an hour later as a
// stuck pending item even though it had long been archived
// (2026-12-20: 攻壳机动队 S01E03-E07, pending 5).
func (s *PGStore) RecordArchive(ctx context.Context, ev RecordEvent) error {
	detail, err := json.Marshal(map[string]string{"detail": ev.Detail})
	if err != nil {
		return err
	}
	success := ev.Status == string(StatusSuccess) || ev.Status == "archived"
	closesIntent := success || ev.Status == string(StatusStaged)
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	duplicate := false
	// unmatched/skipped_conflict for the same title repeat every
	// poll round (production: 60/35 rows = 12/7 titles x5).
	// Collapse same source+title+status within a day into the
	// existing row, bumping its repeat count + timestamp. With
	// provenance (v55 source_path) the collapse only merges the
	// same source file (or a legacy row without a path, which
	// then adopts it): same-title different files stay distinct
	// rows so exact retry never points at the wrong file.
	if ev.Status == string(StatusUnmatched) || ev.Status == string(StatusSkippedConflict) {
		var existingID int64
		var existingDetail []byte
		err := tx.QueryRow(ctx, `
SELECT id, detail FROM archive_records
WHERE source=$1 AND title=$2 AND status=$3 AND NOT hidden
  AND created_at >= date_trunc('day', now())
  AND ($4='' OR source_path=$4 OR source_path='')
ORDER BY id DESC LIMIT 1`, ev.Source, ev.Title, ev.Status,
			ev.SourcePath).Scan(&existingID, &existingDetail)
		if err == nil {
			var prev map[string]any
			_ = json.Unmarshal(existingDetail, &prev)
			repeats := 1
			if v, ok := prev["repeats"].(float64); ok {
				repeats = int(v) + 1
			}
			merged, _ := json.Marshal(map[string]any{"detail": ev.Detail, "repeats": repeats})
			if _, err := tx.Exec(ctx, `
UPDATE archive_records SET created_at=now(), detail=$2::jsonb,
  target_path=$3, strm_path=$4,
  source_path=CASE WHEN $5<>'' THEN $5 ELSE source_path END,
  task_id=CASE WHEN $6<>0 THEN $6 ELSE task_id END
WHERE id=$1`,
				existingID, string(merged), ev.TargetPath, ev.StrmPath,
				ev.SourcePath, ev.TaskID); err != nil {
				return fmt.Errorf("archive: record dedupe: %w", err)
			}
			return tx.Commit(ctx)
		}
	}
	if success {
		var exists bool
		err = tx.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM archive_records
              WHERE source=$1 AND target_path=$2 AND status=$3)`,
			ev.Source, ev.TargetPath, ev.Status).Scan(&exists)
		if err != nil {
			return err
		}
		duplicate = exists && ev.TargetPath != ""
	}
	if !duplicate {
		if _, err := tx.Exec(ctx, `
INSERT INTO archive_records(source, drive, title, target_path, strm_path,
                            file_count, total_size, status, detail,
                            source_path, task_id)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11)`,
			ev.Source, ev.Drive, ev.Title, ev.TargetPath, ev.StrmPath,
			ev.FileCount, ev.TotalSize, ev.Status, string(detail),
			ev.SourcePath, ev.TaskID); err != nil {
			return fmt.Errorf("archive: record: %w", err)
		}
	}
	if closesIntent && ev.TargetPath != "" {
		if _, err := tx.Exec(ctx, `
DELETE FROM archive_orphans
WHERE status='inflight' AND target_path=$1 AND strm_path=$2`,
			ev.TargetPath, ev.StrmPath); err != nil {
			return fmt.Errorf("archive: close intent: %w", err)
		}
	}
	if success && (ev.TargetPath != "" || ev.SourcePath != "") {
		// Hide superseded failures for the same target, and
		// (v55 provenance) for the same source file even when
		// the failure never got a target_path (unmatched).
		if _, err := tx.Exec(ctx, `
UPDATE archive_records SET hidden=TRUE
WHERE status IN ('failed','unmatched','skipped_conflict') AND NOT hidden
  AND (($1<>'' AND target_path=$1) OR ($2<>'' AND source_path=$2))`,
			ev.TargetPath, ev.SourcePath); err != nil {
			return fmt.Errorf("archive: hide superseded failures: %w", err)
		}
	}
	return tx.Commit(ctx)
}
