// Package testdb gives each DB-backed test its own throwaway
// PostgreSQL database, so tests exercise the real driver, types and
// migrations (no mocks, no SQLite stand-in).
//
// It reads TESEO_CORE_TEST_DATABASE_URL (falling back to the
// historical TESEA_/TESEO_ spellings so each app's test-pg.sh and
// CI keep working unchanged), an admin DSN pointing at any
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
	admin := os.Getenv("TESEO_CORE_TEST_DATABASE_URL")
	if admin == "" {
		admin = os.Getenv("TESEA_TEST_DATABASE_URL")
	}
	if admin == "" {
		admin = os.Getenv("TESEO_TEST_DATABASE_URL")
	}
	if admin == "" {
		// CI / test-pg set TESEO_CORE_REQUIRE_TEST_DB=1: a missing
		// DSN there is a broken pipeline, not a skip — DB tests
		// silently skipping is exactly how假绿 happens.
		if os.Getenv("TESEO_CORE_REQUIRE_TEST_DB") == "1" {
			t.Fatal("TESEO_CORE_REQUIRE_TEST_DB=1 but no test database URL set")
		}
		t.Skip("TESEO_CORE_TEST_DATABASE_URL unset; run `make test-pg` for DB tests")
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("TESEO_CORE_TEST_DATABASE_URL: %v", err)
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "core_test_" + hex.EncodeToString(suffix)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect test PostgreSQL: %v", err)
	}
	defer conn.Close(ctx)
	// name is generated above from hex only; safe to interpolate.
	if _, err := conn.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatalf("create test database: %v", err)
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
