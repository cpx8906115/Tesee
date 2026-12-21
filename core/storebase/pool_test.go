package storebase_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/storebase"
	"github.com/cpx8906115/Tesee/core/testdb"
)

var testMigrations = []string{
	`CREATE TABLE t1 (id INT)`,
	`CREATE TABLE t2 (id INT)`,
	`CREATE TABLE t3 (id INT)`,
}

// The pre-migration hook runs only for an existing database
// with pending migrations; its failure aborts the migration
// with the schema untouched, and a later retry can proceed.
func TestBeforeMigrateHook(t *testing.T) {
	dsn := testdb.DSN(t)
	ctx := context.Background()

	// Fresh install: hook not called (nothing to protect).
	calls := 0
	hook := func(_ context.Context, _ *pgxpool.Pool, from, to int) error {
		calls++
		return nil
	}
	pool, ver, err := storebase.OpenPoolWithHook(ctx, "TESEA", dsn, 2,
		testMigrations[:2], 424242, hook)
	if err != nil || ver != 2 {
		t.Fatalf("fresh: ver=%d err=%v", ver, err)
	}
	if calls != 0 {
		t.Fatalf("hook called %d times on fresh install", calls)
	}
	pool.Close()

	// Upgrade with a failing hook: aborted, schema stays v2,
	// error says so explicitly.
	boom := errors.New("disk full")
	failHook := func(_ context.Context, _ *pgxpool.Pool, from, to int) error {
		calls++
		if from != 2 || to != 3 {
			t.Errorf("hook from/to = %d/%d, want 2/3", from, to)
		}
		return boom
	}
	_, _, err = storebase.OpenPoolWithHook(ctx, "TESEA", dsn, 2,
		testMigrations, 424242, failHook)
	if err == nil || !strings.Contains(err.Error(), "已中止迁移") ||
		!strings.Contains(err.Error(), "disk full") {
		t.Fatalf("failing hook err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}

	// Schema really is still v2 (t3 absent), then a working
	// hook lets the same upgrade through.
	pool, ver, err = storebase.OpenPoolWithHook(ctx, "TESEA", dsn, 2,
		testMigrations[:2], 424242, hook)
	if err != nil || ver != 2 {
		t.Fatalf("after abort: ver=%d err=%v", ver, err)
	}
	var t3 bool
	if err := pool.QueryRow(ctx,
		`SELECT to_regclass('public.t3') IS NOT NULL`).Scan(&t3); err != nil || t3 {
		t.Fatalf("t3 exists=%v err=%v after aborted migration", t3, err)
	}
	pool.Close()

	pool, ver, err = storebase.OpenPoolWithHook(ctx, "TESEA", dsn, 2,
		testMigrations, 424242, hook)
	if err != nil || ver != 3 {
		t.Fatalf("upgrade: ver=%d err=%v", ver, err)
	}
	pool.Close()
	if calls != 2 {
		t.Fatalf("hook calls = %d, want 2 (abort + success; up-to-date open skipped)", calls)
	}
}
