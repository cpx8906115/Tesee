package storebase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
func OpenPool(ctx context.Context, envPrefix, dsn string, maxConns int,
	migrations []string, lockKey int64) (*pgxpool.Pool, int, error) {
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, 0, errors.New("parse " + envPrefix + "_DATABASE_URL: invalid DSN")
	}
	if maxConns > 0 {
		poolCfg.MaxConns = int32(maxConns)
	}
	poolCfg.MinConns = 1
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnLifetimeJitter = 5 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, 0, fmt.Errorf("connect db: %w", err)
	}
	if err := waitReady(ctx, pool); err != nil {
		pool.Close()
		return nil, 0, err
	}
	ver, err := migrate(ctx, pool, migrations, lockKey)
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
	migrations []string, lockKey int64) (int, error) {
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

// ClaimSSOToken records a consumed SSO token id (jti) exactly
// once: true for the first claim, false on replay. Expired claims
// are swept opportunistically (tokens live 60s).
func ClaimSSOToken(ctx context.Context, pool *pgxpool.Pool,
	jti string, expiresAt time.Time) (bool, error) {
	if _, err := pool.Exec(ctx,
		"DELETE FROM sso_used_tokens WHERE expires_at < now() - interval '1 hour'"); err != nil {
		slog.Default().Warn("sso token sweep failed", "err", err)
	}
	tag, err := pool.Exec(ctx, `
INSERT INTO sso_used_tokens(jti, expires_at) VALUES($1, $2)
ON CONFLICT(jti) DO NOTHING`, jti, expiresAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
