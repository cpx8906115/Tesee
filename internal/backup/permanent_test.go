package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/backup"
)

// Permanent pre-migration backup: created once with a SHA256
// sidecar, kept (not recreated) on retry, and a corrupt or
// unverifiable existing file is an error, never overwritten.
func TestPermanentPreMigrationBackup(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	svc, st, _, _ := newService(t)
	_ = svc
	ctx := context.Background()
	seed(t, st)
	dir := filepath.Join(t.TempDir(), "backups", "permanent")
	perm := backup.NewWithPool(st.Pool(), backup.Options{
		Dir: dir, Version: "test",
	})

	ent, created, err := perm.CreatePermanentPreMigration(ctx, 27, 28)
	if err != nil || !created {
		t.Fatalf("create: created=%v err=%v", created, err)
	}
	if ent.Name != "tesea-pre-migration-v27-to-v28.sql.gz" ||
		ent.Kind != "pre-migration" || ent.SHA256 == "" || ent.Size == 0 {
		t.Fatalf("entry = %+v", ent)
	}
	shaRaw, err := os.ReadFile(filepath.Join(dir, ent.Name+".sha256"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(shaRaw), ent.SHA256+"  "+ent.Name) {
		t.Fatalf("sha256 sidecar = %q", shaRaw)
	}
	if _, err := os.Stat(filepath.Join(dir,
		"tesea-pre-migration-v27-to-v28.json")); err != nil {
		t.Fatalf("manifest missing: %v", err)
	}
	// Plain dump is gone after compression; .gz is a gzip stream.
	if _, err := os.Stat(filepath.Join(dir,
		"tesea-pre-migration-v27-to-v28.sql")); !os.IsNotExist(err) {
		t.Fatalf("plain permanent backup should be removed, stat err=%v", err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, ent.Name))
	if len(before) < 2 || before[0] != 0x1f || before[1] != 0x8b {
		t.Fatal("permanent backup is not gzip")
	}

	// Retry (restart during upgrade): same file, not recreated.
	ent2, created, err := perm.CreatePermanentPreMigration(ctx, 27, 28)
	if err != nil || created {
		t.Fatalf("retry: created=%v err=%v", created, err)
	}
	if ent2.SHA256 != ent.SHA256 {
		t.Fatalf("retry sha changed: %s -> %s", ent.SHA256, ent2.SHA256)
	}
	after, _ := os.ReadFile(filepath.Join(dir, ent.Name))
	if string(before) != string(after) {
		t.Fatal("existing permanent backup was rewritten")
	}

	// Corrupt the checksum: error, file untouched.
	if err := os.WriteFile(filepath.Join(dir, ent.Name+".sha256"),
		[]byte(strings.Repeat("0", 64)+"  "+ent.Name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := perm.CreatePermanentPreMigration(ctx, 27, 28); err == nil ||
		!strings.Contains(err.Error(), "SHA256 不一致") {
		t.Fatalf("corrupt checksum err = %v", err)
	}
	after, _ = os.ReadFile(filepath.Join(dir, ent.Name))
	if string(before) != string(after) {
		t.Fatal("corrupt permanent backup was overwritten")
	}

	// Missing checksum: also an error.
	if err := os.Remove(filepath.Join(dir, ent.Name+".sha256")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := perm.CreatePermanentPreMigration(ctx, 27, 28); err == nil ||
		!strings.Contains(err.Error(), "缺少 SHA256") {
		t.Fatalf("missing checksum err = %v", err)
	}

	// Invalid upgrade ranges are refused.
	if _, _, err := perm.CreatePermanentPreMigration(ctx, 28, 28); err == nil {
		t.Fatal("v28->v28 should be refused")
	}
	if _, _, err := perm.CreatePermanentPreMigration(ctx, 0, 28); err == nil {
		t.Fatal("v0 (fresh install) should be refused here; hook skips it")
	}
}
