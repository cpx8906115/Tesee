package playback

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/drives"
)

// pgPathCache persists drive path -> entry mappings in
// PostgreSQL, scoped by drive (115 / guangya / 123 share the
// table; the same cloud path exists independently per drive).
// Entry's direct-link fields (115 pickcode, 123 etag/s3keyFlag)
// are stored so a cached hit needs no listing at all. TTL is
// enforced by the drives client via ExpiresAt (7d); expired
// rows are filtered on read and pruned hourly on write.
//
// The table keeps its historical name guangya_path_cache and is
// created/migrated lazily (CREATE/ALTER ... IF NOT EXISTS) on
// first use instead of a store migration: the cache is an
// optimisation owned by playback, and a missing/failed table
// must degrade to in-process caching, never break playback.
// Pre-drive rows default to drive='guangya', so the warmed
// Guangya cache survives the upgrade. All operations are
// best-effort; the drives client treats errors as misses.
type pgPathCache struct {
	pool *pgxpool.Pool
	log  *slog.Logger

	mu        sync.Mutex
	ready     bool
	lastPrune time.Time
}

// NewPathCacheStore builds the PG-backed persistent path cache
// for drive clients constructed outside the Resolver (archive
// executor), so their Resolve walks warm the same 115/光鸭
// persistent layer first-play reads. Nil pool = nil store
// (in-process cache only).
func NewPathCacheStore(pool *pgxpool.Pool, log *slog.Logger) drives.PathCacheStore {
	if pool == nil {
		return nil
	}
	return newPGPathCache(pool, log)
}

func newPGPathCache(pool *pgxpool.Pool, log *slog.Logger) *pgPathCache {
	if log == nil {
		log = slog.Default()
	}
	return &pgPathCache{pool: pool, log: log}
}

// maxRows bounds the persistent cache: sibling warming persists
// up to 20k rows per root walk and TTL refresh keeps hot roots
// alive forever, so expiry alone does not bound the table.
const maxRows = 300000

func (s *pgPathCache) ensure(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS guangya_path_cache (
    drive      TEXT NOT NULL DEFAULT 'guangya',
    path       TEXT NOT NULL,
    file_id    TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    size       BIGINT NOT NULL DEFAULT 0,
    is_dir     BOOLEAN NOT NULL DEFAULT FALSE,
    pickcode   TEXT NOT NULL DEFAULT '',
    etag       TEXT NOT NULL DEFAULT '',
    s3_key_flag TEXT NOT NULL DEFAULT '',
    parent_id  TEXT NOT NULL DEFAULT '',
    expires_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (drive, path)
);
ALTER TABLE guangya_path_cache
    ADD COLUMN IF NOT EXISTS drive TEXT NOT NULL DEFAULT 'guangya',
    ADD COLUMN IF NOT EXISTS pickcode TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS etag TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS s3_key_flag TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS parent_id TEXT NOT NULL DEFAULT '';
DO $$
DECLARE pk TEXT;
BEGIN
    SELECT conname INTO pk FROM pg_constraint
    WHERE conrelid = 'guangya_path_cache'::regclass AND contype = 'p'
      AND array_length(conkey, 1) = 1;
    IF pk IS NOT NULL THEN
        EXECUTE 'ALTER TABLE guangya_path_cache DROP CONSTRAINT ' || quote_ident(pk);
        ALTER TABLE guangya_path_cache ADD PRIMARY KEY (drive, path);
    END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_guangya_path_cache_expires
    ON guangya_path_cache(expires_at)`); err != nil {
		return err
	}
	s.ready = true
	return nil
}

func (s *pgPathCache) GetPaths(ctx context.Context, drive string, paths []string) (map[string]drives.CachedPath, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if drive == "" {
		drive = DriveGuangya
	}
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
SELECT path, file_id, name, size, is_dir, pickcode, etag,
       s3_key_flag, parent_id, expires_at
FROM guangya_path_cache
WHERE drive = $1 AND path = ANY($2) AND expires_at > now()`, drive, paths)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]drives.CachedPath{}
	for rows.Next() {
		cp := drives.CachedPath{Drive: drive}
		if err := rows.Scan(&cp.Path, &cp.Entry.ID, &cp.Entry.Name,
			&cp.Entry.Size, &cp.Entry.IsDir, &cp.Entry.Pickcode,
			&cp.Entry.Etag, &cp.Entry.S3KeyFlag, &cp.Entry.ParentID,
			&cp.ExpiresAt); err != nil {
			return nil, err
		}
		out[cp.Path] = cp
	}
	return out, rows.Err()
}

func (s *pgPathCache) PutPaths(ctx context.Context, entries []drives.CachedPath) error {
	if len(entries) == 0 {
		return nil
	}
	if err := s.ensure(ctx); err != nil {
		return err
	}
	// Chunked multi-row upsert: a root walk can warm ~10k
	// sibling directories; 200 rows/statement keeps parameter
	// count (11/row) far below the protocol limit.
	const chunk = 200
	for start := 0; start < len(entries); start += chunk {
		end := start + chunk
		if end > len(entries) {
			end = len(entries)
		}
		var sb strings.Builder
		sb.WriteString(`
INSERT INTO guangya_path_cache(drive, path, file_id, name, size, is_dir,
    pickcode, etag, s3_key_flag, parent_id, expires_at, updated_at)
VALUES `)
		args := make([]any, 0, (end-start)*11)
		for i, e := range entries[start:end] {
			if i > 0 {
				sb.WriteString(",")
			}
			drive := e.Drive
			if drive == "" {
				drive = DriveGuangya
			}
			base := i * 11
			fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,now())",
				base+1, base+2, base+3, base+4, base+5, base+6,
				base+7, base+8, base+9, base+10, base+11)
			args = append(args, drive, e.Path, e.Entry.ID, e.Entry.Name,
				e.Entry.Size, e.Entry.IsDir, e.Entry.Pickcode,
				e.Entry.Etag, e.Entry.S3KeyFlag, e.Entry.ParentID,
				e.ExpiresAt)
		}
		sb.WriteString(`
ON CONFLICT(drive, path) DO UPDATE SET
    file_id=EXCLUDED.file_id, name=EXCLUDED.name, size=EXCLUDED.size,
    is_dir=EXCLUDED.is_dir, pickcode=EXCLUDED.pickcode,
    etag=EXCLUDED.etag, s3_key_flag=EXCLUDED.s3_key_flag,
    parent_id=EXCLUDED.parent_id, expires_at=EXCLUDED.expires_at,
    updated_at=now()`)
		if _, err := s.pool.Exec(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	s.prune(ctx)
	return nil
}

// prune deletes expired rows at most hourly (Tesee口径).
func (s *pgPathCache) prune(ctx context.Context) {
	s.mu.Lock()
	if time.Since(s.lastPrune) < time.Hour {
		s.mu.Unlock()
		return
	}
	s.lastPrune = time.Now()
	s.mu.Unlock()
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM guangya_path_cache WHERE expires_at <= now()`); err != nil {
		s.log.Warn("path cache prune failed", "err", err)
		return
	}
	// Row cap: drop least-recently-updated beyond maxRows.
	if _, err := s.pool.Exec(ctx, `
DELETE FROM guangya_path_cache WHERE ctid IN (
  SELECT ctid FROM guangya_path_cache
  ORDER BY updated_at DESC OFFSET $1)`, maxRows); err != nil {
		s.log.Warn("path cache cap prune failed", "err", err)
	}
}

func (s *pgPathCache) DeletePaths(ctx context.Context, drive string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if drive == "" {
		drive = DriveGuangya
	}
	if err := s.ensure(ctx); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx,
		`DELETE FROM guangya_path_cache WHERE drive = $1 AND path = ANY($2)`,
		drive, paths)
	return err
}
