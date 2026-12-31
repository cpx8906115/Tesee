package server

// D2 backup freshness + secret.key 体检 items.
import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeBackup(t *testing.T, dir, name string, age time.Duration, now time.Time) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("dump"), 0o600); err != nil {
		t.Fatal(err)
	}
	mt := now.Add(-age)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
}

func TestCheckBackupFreshness(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	if it := checkBackupFreshness(dir, now); it.Status != checkError {
		t.Fatalf("no backup: %+v", it)
	}
	writeBackup(t, filepath.Join(dir, "backups"),
		"tesea-20261230-042000.sql.gz", time.Hour, now)
	if it := checkBackupFreshness(dir, now); it.Status != checkOK {
		t.Fatalf("1h backup: %+v", it)
	}
	// Manifest sidecar alone must not count as fresh.
	writeBackup(t, filepath.Join(dir, "backups"),
		"tesea-20261230-042000.json", time.Minute, now)
	// Age the real backup past 48h -> yellow.
	old := now.Add(-72 * time.Hour)
	p := filepath.Join(dir, "backups", "tesea-20261230-042000.sql.gz")
	_ = os.Chtimes(p, old, old)
	if it := checkBackupFreshness(dir, now); it.Status != checkWarn {
		t.Fatalf("72h backup: %+v", it)
	}
	// A fresher permanent backup rescues freshness.
	writeBackup(t, filepath.Join(dir, "backups", "permanent"),
		"tesea-pre-migration-v56-to-v57.sql.gz", 2*time.Hour, now)
	if it := checkBackupFreshness(dir, now); it.Status != checkOK {
		t.Fatalf("permanent fresh: %+v", it)
	}
	// Everything older than 7d -> red.
	older := now.Add(-8 * 24 * time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "backups", "permanent",
		"tesea-pre-migration-v56-to-v57.sql.gz"), older, older)
	_ = os.Chtimes(p, older, older)
	if it := checkBackupFreshness(dir, now); it.Status != checkError {
		t.Fatalf("8d backup: %+v", it)
	}
}

func TestCheckSecretKey(t *testing.T) {
	t.Setenv("TESEA_SECRET_KEY", "")
	dir := t.TempDir()
	if it := checkSecretKey(dir); it.Status != checkError {
		t.Fatalf("missing key: %+v", it)
	}
	p := filepath.Join(dir, "secret.key")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil { // umask-proof
		t.Fatal(err)
	}
	if it := checkSecretKey(dir); it.Status != checkWarn ||
		!strings.Contains(it.Detail, "0644") {
		t.Fatalf("wide perm: %+v", it)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	it := checkSecretKey(dir)
	if it.Status != checkOK || strings.Contains(it.Detail, "x") && len(it.Detail) < 10 {
		t.Fatalf("0600 key: %+v", it)
	}
	// Env-provided key wins even without the file.
	t.Setenv("TESEA_SECRET_KEY", "dummy-not-a-real-key")
	if it := checkSecretKey(t.TempDir()); it.Status != checkOK {
		t.Fatalf("env key: %+v", it)
	}
}

func TestNormalizeSlowQueryRedacts(t *testing.T) {
	got := normalizeSlowQuery(
		"SELECT * FROM settings WHERE key='hdhaven_token' AND id=42 AND v='a''b'")
	if strings.Contains(got, "hdhaven") || strings.Contains(got, "42") {
		t.Fatalf("literals leaked: %q", got)
	}
	s := &slowSampler{shapes: map[string]*slowShape{}}
	s.record("SELECT 1 FROM items WHERE id=1", 900, "IO:DataFileRead", time.Now())
	s.record("SELECT 2 FROM items WHERE id=2", 1500, "", time.Now())
	rep := s.report()
	if rep.Running || len(rep.Shapes) != 1 || rep.Shapes[0].Samples != 2 ||
		rep.Shapes[0].MaxMs != 1500 {
		t.Fatalf("sampler aggregate: %+v", rep)
	}
}
