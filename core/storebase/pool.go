package storebase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errNoRows = pgx.ErrNoRows

// OpenPool connects to PostgreSQL, waits for it to accept
// connections (compose starts the database beside us; first init
// takes a few seconds), runs pending migrations and returns the
// pool plus the applied schema version. maxConns <= 0 uses the pgx
// default. envPrefix names the DSN variable in parse errors
// (which must never echo the DSN: it contains a password).
// lockKey serializes migrations across instances (pg advisory
// lock); each app keeps its historical key.
// BeforeMigrateFunc runs after the applied schema version is
// known and before any pending migration executes, under the
// migration advisory lock. Returning an error aborts the
// migration (schema untouched). It receives the pool so it
// can take the pre-migration permanent backup; the pool is
// guaranteed at least 2 connections when a hook is set (the
// lock holder plus the backup's own queries).
type BeforeMigrateFunc func(ctx context.Context, pool *pgxpool.Pool, fromVersion, toVersion int) error

func OpenPool(ctx context.Context, envPrefix, dsn string, maxConns int,
	migrations []string, lockKey int64) (*pgxpool.Pool, int, error) {
	return OpenPoolWithHook(ctx, envPrefix, dsn, maxConns, migrations, lockKey, nil)
}

// OpenPoolWithHook is OpenPool with a pre-migration hook
// (permanent backup before schema upgrade; nil = no hook).
func OpenPoolWithHook(ctx context.Context, envPrefix, dsn string, maxConns int,
	migrations []string, lockKey int64, beforeMigrate BeforeMigrateFunc) (*pgxpool.Pool, int, error) {
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, 0, errors.New("parse " + envPrefix + "_DATABASE_URL: invalid DSN")
	}
	if maxConns > 0 {
		poolCfg.MaxConns = int32(maxConns)
	}
	if beforeMigrate != nil && poolCfg.MaxConns < 2 {
		poolCfg.MaxConns = 2
	}
	poolCfg.MinConns = 1
	// Lock waits and idle-in-transaction sessions are bounded
	// (B9, 2026-12-25): a wedged writer must surface as an
	// error in seconds, not hang playback reads behind it,
	// and a leaked transaction must not pin vacuum forever.
	// statement_timeout is deliberately NOT set globally:
	// scans, backups and migrations legitimately run long.
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = "10s"
	poolCfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "60s"
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnLifetimeJitter = 5 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, 0, fmt.Errorf("connect db: %w", err)
	}
	// Waiting for PostgreSQL to accept connections is capped
	// at a minute even when the caller allows longer overall
	// (the pre-migration backup may legitimately take
	// minutes; a database that never comes up must not).
	waitCtx, waitCancel := context.WithTimeout(ctx, time.Minute)
	err = waitReady(waitCtx, pool)
	waitCancel()
	if err != nil {
		pool.Close()
		return nil, 0, err
	}
	ver, err := migrate(ctx, pool, migrations, lockKey, beforeMigrate)
	if err != nil {
		pool.Close()
		return nil, 0, err
	}
	return pool, ver, nil
}

func waitReady(ctx context.Context, pool *pgxpool.Pool) error {
	var lastErr error
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		lastErr = pool.Ping(pingCtx)
		cancel()
		if lastErr == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("database not reachable: %w", lastErr)
		case <-time.After(time.Second):
		}
	}
}

func migrate(ctx context.Context, pool *pgxpool.Pool,
	migrations []string, lockKey int64, beforeMigrate BeforeMigrateFunc) (int, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		return 0, fmt.Errorf("migration lock: %w", err)
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockKey)

	if _, err := conn.Exec(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    INTEGER PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`); err != nil {
		return 0, fmt.Errorf("schema_migrations: %w", err)
	}
	var version int
	if err := conn.QueryRow(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		return 0, err
	}
	if version > len(migrations) {
		// Old binary on a newer schema (rollback past a
		// migration): refuse to start. The old code silently
		// ran against tables/columns it does not know, which
		// can corrupt data the new schema maintains (A7).
		// Downgrade path: restore the pre-migration permanent
		// backup, or deploy a binary that knows this schema.
		return 0, fmt.Errorf("数据库 schema v%d 高于本二进制支持的 v%d，拒绝启动（旧二进制不得运行在新 schema 上；请部署新版或用迁移前永久备份回滚数据库）",
			version, len(migrations))
	}
	if beforeMigrate != nil && version > 0 && version < len(migrations) {
		// Schema upgrade of an existing database: the hook
		// (permanent backup) must succeed first. A fresh
		// install (version 0) has nothing to protect and
		// skips it; an up-to-date database never calls it.
		if err := beforeMigrate(ctx, pool, version, len(migrations)); err != nil {
			return 0, fmt.Errorf("迁移前永久备份失败，已中止迁移（schema 仍为 v%d，未执行 v%d 升级）: %w",
				version, len(migrations), err)
		}
	}
	for i := version; i < len(migrations); i++ {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, migrations[i]); err != nil {
			tx.Rollback(ctx)
			return 0, fmt.Errorf("migration v%d: %w", i+1, err)
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO schema_migrations(version) VALUES($1)", i+1); err != nil {
			tx.Rollback(ctx)
			return 0, fmt.Errorf("migration v%d record: %w", i+1, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("migration v%d commit: %w", i+1, err)
		}
	}
	return len(migrations), nil
}

// SchemaVersion queries the applied migration version.
func SchemaVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var v int
	err := pool.QueryRow(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v)
	return v, err
}
