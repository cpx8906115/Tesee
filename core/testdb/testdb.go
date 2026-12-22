// Package testdb gives each DB-backed test its own throwaway
// PostgreSQL database, so tests exercise the real driver, types and
// migrations (no mocks, no SQLite stand-in).
//
// It reads TESEA_TEST_DATABASE_URL, an admin DSN pointing at any
// database on a disposable PostgreSQL (usually "postgres"), e.g.
//
//	postgres://core@127.0.0.1:55433/postgres?sslmode=disable
//
// `make test-pg` (scripts/test-pg.sh) starts a throwaway local
// PostgreSQL and sets this for you — the testcontainers alternative
// for machines without Docker. When the variable is unset, DB tests
// skip with a clear message instead of failing.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// DSN creates a fresh database for the test and returns its DSN.
// The database is dropped (WITH FORCE) when the test ends.
func DSN(t testing.TB) string {
	t.Helper()
	admin := os.Getenv("TESEA_TEST_DATABASE_URL")
	if admin == "" {
		// CI / test-pg set TESEA_REQUIRE_TEST_DB=1: a missing
		// DSN there is a broken pipeline, not a skip — DB tests
		// silently skipping is exactly how假绿 happens.
		if os.Getenv("TESEA_REQUIRE_TEST_DB") == "1" {
			t.Fatal("TESEA_REQUIRE_TEST_DB=1 but no test database URL set")
		}
		t.Skip("TESEA_TEST_DATABASE_URL unset; run `make test-pg` for DB tests")
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("TESEA_TEST_DATABASE_URL: %v", err)
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "core_test_" + hex.EncodeToString(suffix)

	// CI runs every package in parallel against one PostgreSQL;
	// bursts of CREATE DATABASE can transiently hit
	// max_connections / lock contention and fail an otherwise
	// green run (CI #186 flaked this way on an identical tree).
	// Retry with backoff instead of failing the test outright.
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		conn, err := pgx.Connect(ctx, admin)
		if err == nil {
			// name is generated above from hex only; safe to interpolate.
			_, err = conn.Exec(ctx, `CREATE DATABASE "`+name+`"`)
			conn.Close(ctx)
		}
		cancel()
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = err
	}
	if lastErr != nil {
		t.Fatalf("create test database %s: %v", name, lastErr)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, admin)
		if err != nil {
			t.Logf("drop test database %s: connect: %v", name, err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`); err != nil {
			t.Logf("drop test database %s: %v", name, err)
		}
	})

	u.Path = "/" + name
	// pgx pool_* params belong to the app DSN, not the admin one; a
	// stray pool param would break pgx.Connect above, so tests keep
	// the admin DSN plain. Preserve sslmode etc. as given.
	return strings.TrimSuffix(u.String(), "?")
}
