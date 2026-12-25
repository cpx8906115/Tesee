package store_test

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func openStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dsn := testdb.DSN(t)
	st, err := store.Open(context.Background(), dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st, dsn
}

func TestMigrationsIdempotent(t *testing.T) {
	st, dsn := openStore(t)
	ctx := context.Background()
	v, err := st.SchemaVersion(ctx)
	if err != nil || v != 45 {
		t.Fatalf("schema version = %d, %v; want 45", v, err)
	}
	// Reopening the same database must not re-apply migrations.
	st2, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if v2, _ := st2.SchemaVersion(ctx); v2 != 45 {
		t.Fatalf("schema version after reopen = %d", v2)
	}
	// v22 dropped direct_url_cache / sso_used_tokens; v43
	// dropped hot_auto_subscribe_seen.
	for _, table := range []string{"direct_url_cache", "sso_used_tokens", "hot_auto_subscribe_seen"} {
		var exists bool
		if err := st.Pool().QueryRow(ctx,
			"SELECT to_regclass('public.' || $1) IS NOT NULL", table).Scan(&exists); err != nil || exists {
			t.Fatalf("table %s exists=%v err=%v, want dropped", table, exists, err)
		}
	}
	// v22 also dropped the v16 sync watermark indexes, touch
	// triggers and touch_updated_at() (single app/database: no
	// sync consumer), plus 35 dead settings keys.
	var syncLeft int
	if err := st.Pool().QueryRow(ctx, `
SELECT
  (SELECT count(*) FROM pg_indexes WHERE schemaname='public' AND indexname IN
    ('idx_items_updated','idx_people_updated',
     'idx_media_streams_updated','idx_play_states_updated'))
+ (SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname IN
    ('trg_items_touch','trg_people_touch','trg_libraries_touch',
     'trg_media_streams_touch','trg_play_states_touch'))
+ (SELECT count(*) FROM pg_proc WHERE proname='touch_updated_at')`).
		Scan(&syncLeft); err != nil || syncLeft != 0 {
		t.Fatalf("v22 sync machinery left = %d, %v; want 0", syncLeft, err)
	}
	var deadKeys int
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM settings WHERE key IN (
  'checkin_hour','guangya_token','jying_password','p115_userid',
  'tg_link_bot_recent','transfer_retry_max')`).Scan(&deadKeys); err != nil || deadKeys != 0 {
		t.Fatalf("v22 dead settings keys left = %d, %v; want 0", deadKeys, err)
	}
	var n int
	if err := st.Pool().QueryRow(ctx,
		"SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil || n != 45 {
		t.Fatalf("schema_migrations rows = %d, %v", n, err)
	}
}

func TestSettingsSecretEncryptedAtRest(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, "pt_cookie_1", "sensitive-value"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "media_auto_scan_hours", "24"); err != nil {
		t.Fatal(err)
	}
	// Raw row: secret is ciphertext with the enc:v1: prefix, flag true.
	var raw string
	var secret bool
	if err := st.Pool().QueryRow(ctx,
		"SELECT value, secret FROM settings WHERE key=$1", "pt_cookie_1").Scan(&raw, &secret); err != nil {
		t.Fatal(err)
	}
	if !secret || !strings.HasPrefix(raw, "enc:v1:") || strings.Contains(raw, "sensitive-value") {
		t.Fatalf("secret at rest = %q secret=%v", raw, secret)
	}
	if got, err := settings.Get(ctx, "pt_cookie_1", ""); err != nil || got != "sensitive-value" {
		t.Fatalf("secret roundtrip = %q, %v", got, err)
	}
	if got, _ := settings.Get(ctx, "missing", "def"); got != "def" {
		t.Fatalf("missing key = %q", got)
	}
	entries, err := settings.List(ctx)
	if err != nil || len(entries) != 2 {
		t.Fatalf("list = %+v, %v", entries, err)
	}
	for _, e := range entries {
		if e.Secret && e.Value != "" {
			t.Fatalf("secret leaked in list: %+v", e)
		}
	}
	// Upsert overwrites in place.
	if err := settings.Set(ctx, "media_auto_scan_hours", "12"); err != nil {
		t.Fatal(err)
	}
	if got, _ := settings.Get(ctx, "media_auto_scan_hours", ""); got != "12" {
		t.Fatalf("upsert = %q", got)
	}
}

func TestUserAndSessionLifecycle(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	if n, err := st.CountUsers(ctx); err != nil || n != 0 {
		t.Fatalf("count = %d, %v", n, err)
	}
	u, err := st.CreateUser(ctx, "admin", "hash")
	if err != nil || u.ID == 0 || !u.IsAdmin {
		t.Fatalf("create user = %+v, %v", u, err)
	}
	if _, err := st.CreateUser(ctx, "admin", "hash2"); err == nil {
		t.Fatal("duplicate username should fail")
	}
	token, err := st.CreateSession(ctx, u.ID, time.Hour, "test-agent")
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.SessionUser(ctx, token)
	if err != nil || got.Username != "admin" {
		t.Fatalf("session user = %+v, %v", got, err)
	}
	// Expired sessions are rejected by the database clock check.
	expired, err := st.CreateSession(ctx, u.ID, -time.Minute, "test-agent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, expired); err != store.ErrNotFound {
		t.Fatalf("expired session err = %v", err)
	}
	if err := st.DeleteSession(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, token); err != store.ErrNotFound {
		t.Fatalf("revoked session err = %v", err)
	}
}

func TestConcurrentSettingsWrites(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	// MVCC pool: parallel writers/readers must not serialize or error
	// (the SQLite single-writer shape this replaces).
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "k" + string(rune('a'+i))
			if err := settings.Set(ctx, key, "v"); err != nil {
				t.Error(err)
			}
			if _, err := settings.Get(ctx, key, ""); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	entries, err := settings.List(ctx)
	if err != nil || len(entries) != 16 {
		t.Fatalf("entries = %d, %v", len(entries), err)
	}
}

// TestIndexSlimmingV15: the six v15 drops are gone and the
// verified sort/favorite/played/resume/housekeeping indexes stay.
func TestIndexSlimmingV15(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	rows, err := st.Pool().Query(ctx,
		`SELECT indexname FROM pg_indexes WHERE schemaname='public'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, dropped := range []string{
		"idx_items_library_type", "idx_items_parent", "idx_items_tmdb",
		"idx_unlock_created", "idx_import_id_map_target",
		"idx_media_streams_probed", "idx_items_people_fetch",
		// v24: no remaining query (code-reference audit).
		"idx_transfer_resource", "idx_rapid_history_sha1",
		"idx_rapid_states_status", "idx_archive_stability_updated",
		"idx_subtitle_completion_created",
		"idx_pt_download_ledger_created", "idx_unlock_pending",
		// v45 (B组 B2): people trgm index had idx_scan=0 over
		// the never-reset stats window and no query path
		// (Persons list/search uses idx_people_name).
		"idx_people_name_trgm",
	} {
		if have[dropped] {
			t.Errorf("index %s should have been dropped", dropped)
		}
	}
	for _, kept := range []string{
		"idx_items_lib_type_added", "idx_items_parent_ep",
		"idx_items_tmdb_type_ep", "idx_items_lib_top_added",
		"idx_items_lib_top_name", "idx_items_lib_top_year",
		"idx_items_lib_top_rating", "idx_items_top_name",
		"idx_items_top_year", "idx_items_top_rating",
		"idx_play_states_favorite", "idx_play_states_played",
		"idx_play_states_resume", "idx_play_states_last",
		"idx_items_name_trgm", "idx_items_name_chars",
		"idx_sessions_expires",
		"idx_unlock_updated_budget", "idx_unlock_records_created",
		"idx_file_index_item", "idx_play_states_item",
		"idx_subtitle_completion_item",
		// v24 audit kept: live query / FK / exact-predicate badge.
		"idx_transfer_idem", "idx_transfer_pending",
		"idx_archive_failed", "idx_rapid_history_task_created",
		"idx_subtitle_completion_status_created",
		"idx_pt_download_ledger_site_torrent",
		"idx_pt_download_ledger_sub", "idx_pt_download_ledger_failed",
		"idx_items_genres", "idx_items_sort_name_trgm",
		"idx_items_type_name_year", "idx_people_name",
		"idx_items_top_added_live",
		"idx_play_records_event_created", "idx_play_records_item",
		"idx_play_records_user", "idx_items_episode_group_cover",
	} {
		if !have[kept] {
			t.Errorf("verified index %s missing after v15", kept)
		}
	}
	t.Logf("public indexes after v15: %d", len(have))
}

// TestSessionCache: SessionUser caches the user snapshot (no
// password hash) for a short TTL; logout / kick-others /
// credential change invalidate immediately, not at TTL expiry.
func TestSessionCache(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUser(ctx, "admin", "stored-hash")
	if err != nil {
		t.Fatal(err)
	}
	tokA, err := st.CreateSession(ctx, u.ID, time.Hour, "a")
	if err != nil {
		t.Fatal(err)
	}
	tokB, err := st.CreateSession(ctx, u.ID, time.Hour, "b")
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.SessionUser(ctx, tokA)
	if err != nil || got.Username != "admin" {
		t.Fatalf("session user = %+v, %v", got, err)
	}
	if got.PasswordHash != "" {
		t.Fatal("SessionUser must not return the password hash")
	}
	if _, err := st.SessionUser(ctx, tokB); err != nil {
		t.Fatal(err)
	}
	// Rename behind the cache's back: a hit still serves the
	// snapshot (proves caching), within the short TTL.
	if _, err := st.Pool().Exec(ctx,
		`UPDATE users SET username='renamed' WHERE id=$1`, u.ID); err != nil {
		t.Fatal(err)
	}
	got, err = st.SessionUser(ctx, tokA)
	if err != nil || got.Username != "admin" {
		t.Fatalf("expected cached snapshot, got %+v, %v", got, err)
	}
	// Credential change invalidates every cached session of the
	// user, including the current one: next resolve is fresh.
	if err := st.UpdateUserCredentials(ctx, u.ID, "renamed", "new-hash"); err != nil {
		t.Fatal(err)
	}
	got, err = st.SessionUser(ctx, tokA)
	if err != nil || got.Username != "renamed" {
		t.Fatalf("after credential change: %+v, %v", got, err)
	}
	// Kick-other-sessions: B dies immediately, A (kept) survives.
	if err := st.DeleteOtherSessions(ctx, u.ID, tokA); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, tokB); err != store.ErrNotFound {
		t.Fatalf("kicked session err = %v, want ErrNotFound", err)
	}
	if _, err := st.SessionUser(ctx, tokA); err != nil {
		t.Fatalf("kept session should survive: %v", err)
	}
	// Logout invalidates immediately even though A was cached.
	if err := st.DeleteSession(ctx, tokA); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, tokA); err != store.ErrNotFound {
		t.Fatalf("logged-out session err = %v, want ErrNotFound", err)
	}
	// Delete-all-sessions path.
	tokC, err := st.CreateSession(ctx, u.ID, time.Hour, "c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, tokC); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserSessions(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SessionUser(ctx, tokC); err != store.ErrNotFound {
		t.Fatalf("delete-all session err = %v, want ErrNotFound", err)
	}
	// Unknown tokens are never negatively cached into existence.
	if _, err := st.SessionUser(ctx, "no-such-token"); err != store.ErrNotFound {
		t.Fatalf("unknown token err = %v", err)
	}
}

func TestSettingsGetManyPresentMany(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "plain_a", "1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, "secret_b", "s3cr3t"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "empty_c", ""); err != nil {
		t.Fatal(err)
	}
	vals, err := settings.GetMany(ctx, []string{"plain_a", "secret_b", "missing_d"})
	if err != nil {
		t.Fatal(err)
	}
	if vals["plain_a"] != "1" || vals["secret_b"] != "s3cr3t" {
		t.Fatalf("GetMany = %v", vals)
	}
	if _, ok := vals["missing_d"]; ok {
		t.Fatalf("GetMany returned missing key: %v", vals)
	}
	present, err := settings.PresentMany(ctx,
		[]string{"plain_a", "secret_b", "empty_c", "missing_d"})
	if err != nil {
		t.Fatal(err)
	}
	if !present["plain_a"] || !present["secret_b"] ||
		present["empty_c"] || present["missing_d"] {
		t.Fatalf("PresentMany = %v", present)
	}
	// Cache populated by GetMany must not serve stale values after Set.
	if err := settings.Set(ctx, "plain_a", "2"); err != nil {
		t.Fatal(err)
	}
	vals, err = settings.GetMany(ctx, []string{"plain_a"})
	if err != nil || vals["plain_a"] != "2" {
		t.Fatalf("GetMany after Set = %v, %v", vals, err)
	}
}
