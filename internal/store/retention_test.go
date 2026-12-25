package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// C6: audit_log / search_terms / subtitle_completion_records
// 90-day retention — old rows deleted, recent rows kept.
func TestPruneRetentionTables(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := st.Pool()
	old := time.Now().AddDate(0, 0, -100)
	recent := time.Now().AddDate(0, 0, -10)
	stmts := []struct {
		q   string
		arg time.Time
	}{
		{`INSERT INTO audit_log(action, created_at) VALUES('old', $1)`, old},
		{`INSERT INTO audit_log(action, created_at) VALUES('recent', $1)`, recent},
		{`INSERT INTO search_terms(user_id, term, created_at)
		  SELECT id, 'old', $1 FROM users WHERE username='u1'`, old},
		{`INSERT INTO search_terms(user_id, term, created_at)
		  SELECT id, 'recent', $1 FROM users WHERE username='u1'`, recent},
		{`INSERT INTO subtitle_completion_records(title, created_at) VALUES('old', $1)`, old},
		{`INSERT INTO subtitle_completion_records(title, created_at) VALUES('recent', $1)`, recent},
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users(username, password_hash) VALUES('u1','h')`); err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.q, s.arg); err != nil {
			t.Fatalf("seed %q: %v", s.q, err)
		}
	}
	counts, err := store.PruneRetentionTables(ctx, pool, time.Now().AddDate(0, 0, -90))
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range store.RetentionTables {
		if counts[table] != 1 {
			t.Fatalf("%s deleted %d, want 1 (counts=%v)", table, counts[table], counts)
		}
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("%s rows left %d, want 1 recent", table, n)
		}
	}
	// Idempotent: second run deletes nothing.
	counts, err = store.PruneRetentionTables(ctx, pool, time.Now().AddDate(0, 0, -90))
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range store.RetentionTables {
		if counts[table] != 0 {
			t.Fatalf("second prune %s deleted %d, want 0", table, counts[table])
		}
	}
}
