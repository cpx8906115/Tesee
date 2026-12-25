package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/backup"
	"github.com/cpx8906115/Tesee/internal/store"
)

func newService(t *testing.T) (*backup.Service, *store.Store, *store.Settings, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	// Tests hide pg_dump from PATH (see each test) so the built-in
	// exporter is exercised deterministically; where a system
	// pg_dump exists in a well-known location it is used instead and
	// the same COPY contract is verified.
	clock := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local)
	svc := backup.New(st, settings, backup.Options{
		Dir: filepath.Join(dir, "backups"), Version: "test",
		Now: func() time.Time { clock = clock.Add(time.Second); return clock },
	})
	t.Setenv("TESEA_PG_DUMP", "")
	return svc, st, settings, filepath.Join(dir, "backups")
}

func seed(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	pool := st.Pool()
	stmts := []string{
		`INSERT INTO libraries(name, type) VALUES('电影','movies')`,
		`INSERT INTO library_roots(library_id, path) VALUES(1,'/media/movies')`,
		// Series + season + episode exercise self-referencing FKs.
		`INSERT INTO items(id, library_id, root_id, type, name, year, genres, path)
		 OVERRIDING SYSTEM VALUE VALUES(10,1,1,'series','Show',2024,'["剧情"]','/media/show')`,
		`INSERT INTO items(id, library_id, root_id, parent_id, series_id, type, name, season_no, path)
		 OVERRIDING SYSTEM VALUE VALUES(11,1,1,10,10,'season','Season 1',1,'/media/show/s1')`,
		`INSERT INTO items(id, library_id, root_id, parent_id, series_id, type, name, season_no, episode_no, path, overview)
		 OVERRIDING SYSTEM VALUE VALUES(12,1,1,11,10,'episode','Pilot',1,1,'/media/show/s01e01.strm','line1
line2	tab\back')`,
		`INSERT INTO subscriptions(title, tmdb_id, status, season, total_episodes)
		 VALUES('Show', 42, 'following', 1, 8)`,
		`INSERT INTO users(username, password_hash) VALUES('admin','hash')`,
	}
	for _, q := range stmts {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
}

func TestCreatePreviewMergeRestore(t *testing.T) {
	// Only run the builtin path deterministically: hide pg_dump.
	t.Setenv("PATH", t.TempDir())
	svc, st, settings, dir := newService(t)
	ctx := context.Background()
	seed(t, st)
	if err := settings.SetSecret(ctx, "tmdb_api_key", "fake-key-for-test"); err != nil {
		t.Fatal(err)
	}

	ent, err := svc.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ent.Generator, "builtin") && !strings.HasPrefix(ent.Generator, "pg_dump") {
		t.Fatalf("generator = %q", ent.Generator)
	}
	if ent.Tables["items"] != 3 || ent.Tables["subscriptions"] != 1 {
		t.Fatalf("manifest tables = %v", ent.Tables)
	}
	if _, err := os.Stat(filepath.Join(dir, ent.Name)); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ent.Name))
	if strings.Contains(string(raw), "fake-key-for-test") {
		t.Fatal("secret plaintext leaked into backup")
	}

	// Diverge: change a row, delete a row, add a current-only row.
	pool := st.Pool()
	if _, err := pool.Exec(ctx, `UPDATE subscriptions SET status='paused' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM items WHERE id=12`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO subscriptions(title, status) VALUES('OnlyCurrent','following')`); err != nil {
		t.Fatal(err)
	}

	preview, err := svc.PreviewRestore(ctx, ent.Name, backup.ModeMerge)
	if err != nil {
		t.Fatal(err)
	}
	byTable := map[string]backup.TableDiff{}
	for _, d := range preview.Tables {
		byTable[d.Table] = d
	}
	if d := byTable["items"]; d.Insert != 1 || d.Identical != 2 || d.Overwrite != 0 {
		t.Fatalf("items diff = %+v", d)
	}
	if d := byTable["subscriptions"]; d.Overwrite != 1 || d.CurrentOnly != 1 || d.Insert != 0 {
		t.Fatalf("subscriptions diff = %+v", d)
	}
	if d := byTable["schema_migrations"]; d.Skipped == "" {
		t.Fatalf("schema_migrations should be skipped: %+v", d)
	}
	if preview.Token == "" {
		t.Fatal("preview token empty")
	}

	// Wrong token must not restore.
	if _, err := svc.Restore(ctx, ent.Name, backup.ModeMerge, "bogus"); err == nil {
		t.Fatal("restore with bogus token succeeded")
	}
	result, err := svc.Restore(ctx, ent.Name, backup.ModeMerge, preview.Token)
	if err != nil {
		t.Fatal(err)
	}
	if result.Applied["items"] != 3 {
		t.Fatalf("applied = %v", result.Applied)
	}
	// Token is single-use.
	if _, err := svc.Restore(ctx, ent.Name, backup.ModeMerge, preview.Token); err == nil {
		t.Fatal("token replay succeeded")
	}
	var status, overview string
	var parentID int64
	if err := pool.QueryRow(ctx, `SELECT status FROM subscriptions WHERE id=1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "following" {
		t.Fatalf("subscription status = %q, want following (overwrite applied)", status)
	}
	if err := pool.QueryRow(ctx, `SELECT overview, parent_id FROM items WHERE id=12`).
		Scan(&overview, &parentID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(overview, "line1\nline2") || parentID != 11 {
		t.Fatalf("episode restored wrong: overview=%q parent=%d", overview, parentID)
	}
	// Merge keeps current-only rows.
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subscriptions`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("subscriptions count = %d err=%v, want 2", n, err)
	}
	// Identity sequence advanced past restored ids.
	var newID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO items(library_id, type, name) VALUES(1,'movie','Next') RETURNING id`).Scan(&newID); err != nil {
		t.Fatal(err)
	}
	if newID <= 12 {
		t.Fatalf("new item id = %d, want > 12", newID)
	}
}

func TestOverwriteRestoreAndRetention(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	svc, st, settings, _ := newService(t)
	ctx := context.Background()
	seed(t, st)
	if err := settings.Set(ctx, backup.SettingKeep, "2"); err != nil {
		t.Fatal(err)
	}
	var first backup.Entry
	for i := 0; i < 3; i++ {
		ent, err := svc.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = ent
		}
	}
	entries, err := svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("retention kept %d backups, want 2", len(entries))
	}
	for _, e := range entries {
		if e.Name == first.Name {
			t.Fatal("oldest backup was not pruned")
		}
	}

	// Overwrite: current-only row must be deleted, pre-backup taken.
	target := entries[0].Name
	if _, err := st.Pool().Exec(ctx,
		`INSERT INTO subscriptions(title, status) VALUES('OnlyCurrent','following')`); err != nil {
		t.Fatal(err)
	}
	// A live session must not block overwrite (FK to users).
	if _, err := st.Pool().Exec(ctx, `
INSERT INTO sessions(token_hash, user_id, expires_at) VALUES('tok', 1, now() + interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	preview, err := svc.PreviewRestore(ctx, target, backup.ModeOverwrite)
	if err != nil {
		t.Fatal(err)
	}
	result, err := svc.Restore(ctx, target, backup.ModeOverwrite, preview.Token)
	if err != nil {
		t.Fatal(err)
	}
	if result.PreBackup == "" {
		t.Fatal("overwrite restore took no pre-restore backup")
	}
	var subs, sessions int
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FROM subscriptions`).Scan(&subs); err != nil {
		t.Fatal(err)
	}
	if subs != 1 {
		t.Fatalf("subscriptions = %d, want 1 after overwrite", subs)
	}
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("sessions = %d, want 0 after overwrite", sessions)
	}
	// Self-referencing items survived the overwrite.
	var parentID int64
	if err := st.Pool().QueryRow(ctx, `SELECT parent_id FROM items WHERE id=12`).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if parentID != 11 {
		t.Fatalf("episode parent = %d, want 11", parentID)
	}
}

func TestNameValidation(t *testing.T) {
	svc, _, _, _ := newService(t)
	for _, bad := range []string{"../etc/passwd", "x.sql", "tesea-20260101-000000.txt", "/tmp/tesea-20260101-000000.sql"} {
		if err := svc.Delete(bad); err == nil {
			t.Errorf("Delete(%q) succeeded", bad)
		}
	}
	if !backup.ValidName("tesea-20261214-120000.sql") ||
		!backup.ValidName("tesea-prerestore-20261214-120000-2.sql") {
		t.Error("valid names rejected")
	}
}

// Restore safety (stage-3 B): a backup tampered after preview, a
// reused token, and a corrupt file must all fail without touching
// current data.
func TestRestoreSafetyGuards(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	svc, st, _, dir := newService(t)
	ctx := context.Background()
	seed(t, st)
	ent, err := svc.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	countSubs := func() int {
		var n int
		if err := st.Pool().QueryRow(ctx,
			`SELECT count(*) FROM subscriptions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Tamper after preview: sha mismatch must refuse.
	preview, err := svc.PreviewRestore(ctx, ent.Name, backup.ModeMerge)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ent.Name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, []byte("\n-- tampered\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Restore(ctx, ent.Name, backup.ModeMerge, preview.Token); err == nil {
		t.Fatal("tampered backup restored")
	}
	if countSubs() != 1 {
		t.Fatalf("data changed by refused restore: subs=%d", countSubs())
	}
	// Token is single-use even after the failed attempt.
	if _, err := svc.Restore(ctx, ent.Name, backup.ModeMerge, preview.Token); err == nil {
		t.Fatal("preview token reused")
	}
	// Wrong token / wrong mode.
	preview2, err := svc.PreviewRestore(ctx, ent.Name, backup.ModeMerge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Restore(ctx, ent.Name, backup.ModeOverwrite, preview2.Token); err == nil {
		t.Fatal("mode-mismatched token accepted")
	}

	// Corrupt file: preview itself must fail, data intact.
	bad := filepath.Join(dir, "tesea-20261214-130000.sql")
	if err := os.WriteFile(bad, []byte("not a backup at all\x00\x01"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PreviewRestore(ctx, "tesea-20261214-130000.sql", backup.ModeMerge); err == nil {
		t.Fatal("corrupt backup previewed ok")
	}
	if countSubs() != 1 {
		t.Fatalf("data changed: subs=%d", countSubs())
	}
}
