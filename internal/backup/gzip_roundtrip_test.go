package backup_test

// C5 (优化 C 组): compressed backup format round-trip.
// Create now lands .sql.gz; preview+restore must read it,
// and a legacy plain .sql backup must still restore.

import (
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/backup"
)

func TestGzipBackupRoundTripAndLegacyPlain(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	svc, st, _, dir := newService(t)
	ctx := context.Background()
	seed(t, st)
	pool := st.Pool()

	ent, err := svc.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ent.Name, ".sql.gz") {
		t.Fatalf("backup name = %q, want .sql.gz", ent.Name)
	}
	if !strings.Contains(ent.Generator, "+gzip") {
		t.Fatalf("generator = %q, want +gzip", ent.Generator)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ent.Name))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		t.Fatal("backup file is not gzip")
	}
	if !backup.ValidName(ent.Name) {
		t.Fatalf("ValidName(%q) = false", ent.Name)
	}
	// Listed alongside legacy names.
	entries, err := svc.List(ctx)
	if err != nil || len(entries) != 1 || entries[0].Name != ent.Name {
		t.Fatalf("List = %v, %v", entries, err)
	}

	// Diverge then restore from the .gz.
	if _, err := pool.Exec(ctx,
		`UPDATE subscriptions SET status='paused' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	preview, err := svc.PreviewRestore(ctx, ent.Name, backup.ModeMerge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Restore(ctx, ent.Name, backup.ModeMerge, preview.Token); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM subscriptions WHERE id=1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "following" {
		t.Fatalf("status = %q after gz restore, want following", status)
	}

	// Legacy plain .sql: decompress to a plain-named file and
	// restore from that (pre-C组 backups on disk).
	gr, err := gzip.NewReader(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(gr)
	if err != nil {
		t.Fatal(err)
	}
	legacyName := "tesea-20260101-000000.sql"
	if err := os.WriteFile(filepath.Join(dir, legacyName), plain, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE subscriptions SET status='paused' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	preview, err = svc.PreviewRestore(ctx, legacyName, backup.ModeMerge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Restore(ctx, legacyName, backup.ModeMerge, preview.Token); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT status FROM subscriptions WHERE id=1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "following" {
		t.Fatalf("status = %q after legacy plain restore, want following", status)
	}
	// Delete works for both forms.
	if err := svc.Delete(ent.Name); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(legacyName); err != nil {
		t.Fatal(err)
	}
}
