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
	if err != nil || v != 57 {
		t.Fatalf("schema version = %d, %v; want 57", v, err)
	}
	// Reopening the same database must not re-apply migrations.
	st2, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if v2, _ := st2.SchemaVersion(ctx); v2 != 57 {
		t.Fatalf("schema version after reopen = %d", v2)
	}
	// v22 dropped direct_url_cache / sso_used_tokens. (v43
	// dropped hot_auto_subscribe_seen; v57 re-created it for
	// hot-drama auto-subscribe seen-tracking, so it exists.)
	for _, table := range []string{"direct_url_cache", "sso_used_tokens"} {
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
		"SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil || n != 57 {
		t.Fatalf("schema_migrations rows = %d, %v", n, err)
	}
	// v55 B1/B3 columns: naming_templates JSONB on tasks,
	// source_path/task_id provenance on records, with the
	// additive defaults old rows adopt.
	var namingType, sourceType, taskType string
	if err := st.Pool().QueryRow(ctx, `
SELECT (SELECT data_type FROM information_schema.columns
         WHERE table_name='archive_tasks' AND column_name='naming_templates'),
       (SELECT data_type FROM information_schema.columns
         WHERE table_name='archive_records' AND column_name='source_path'),
       (SELECT data_type FROM information_schema.columns
         WHERE table_name='archive_records' AND column_name='task_id')`).
		Scan(&namingType, &sourceType, &taskType); err != nil ||
		namingType != "jsonb" || sourceType != "text" || taskType != "bigint" {
		t.Fatalf("v55 columns %q/%q/%q err=%v", namingType, sourceType, taskType, err)
	}
	if _, err := st.Pool().Exec(ctx, `
INSERT INTO archive_tasks(name,drive,watch_dir,target_root)
VALUES('v55','local','/w','/t');
INSERT INTO archive_records(source,title,status) VALUES('poll','x.mkv','failed')`); err != nil {
		t.Fatal(err)
	}
	var naming string
	var srcPath string
	var taskID int64
	if err := st.Pool().QueryRow(ctx,
		`SELECT naming_templates::text FROM archive_tasks WHERE name='v55'`).
		Scan(&naming); err != nil || naming != "{}" {
		t.Fatalf("naming default %q err=%v", naming, err)
	}
	if err := st.Pool().QueryRow(ctx,
		`SELECT source_path, task_id FROM archive_records WHERE title='x.mkv'`).
		Scan(&srcPath, &taskID); err != nil || srcPath != "" || taskID != 0 {
		t.Fatalf("provenance defaults %q/%d err=%v", srcPath, taskID, err)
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

// v49 (0.10.64): identity_key normalization — the key is the
// only query-time identity, so stock shells must always carry
// it materialized: confirmed tmdb_id overwrites stale/local/
// empty keys, hint/local backfill fills keyless shells, leaves
// stay ”. Simulated by rewinding schema_migrations to 48 and
// reopening (reruns only v49).
func TestMigrationV49IdentityKeyNormalize(t *testing.T) {
	st, dsn := openStore(t)
	ctx := context.Background()
	var libID, rootID int64
	if err := st.Pool().QueryRow(ctx,
		`INSERT INTO libraries(name,type) VALUES('电影','movies') RETURNING id`).
		Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool().QueryRow(ctx,
		`INSERT INTO library_roots(library_id,path) VALUES($1,'/v49') RETURNING id`,
		libID).Scan(&rootID); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, typ, key string
		year           int
		tmdb, hint     int64
		want           string // exact, or "local:" prefix when wantPrefix
		wantPrefix     bool
	}{
		{"无键剧", "series", "", 2023, 111, 0, "tmdb:tv:111", false},
		{"本地键电影", "movie", "local:movie:abc", 2024, 222, 0, "tmdb:movie:222", false},
		{"错键剧", "series", "tmdb:tv:999", 2023, 444, 0, "tmdb:tv:444", false},
		{"提示剧", "series", "", 2025, 0, 333, "tmdb:tv:333", false},
		{"本地电影", "movie", "", 2020, 0, 0, "local:movie:", true},
		{"正键剧", "series", "tmdb:tv:555", 2023, 555, 0, "tmdb:tv:555", false},
		{"集叶", "episode", "", 2023, 111, 0, "", false},
	}
	ids := make([]int64, len(cases))
	for i, c := range cases {
		if err := st.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
  tmdb_hint,identity_key,path)
VALUES($1,$2,$3,$4,$4,$5,$6,$7,$8,$9) RETURNING id`,
			libID, rootID, c.typ, c.name, c.year, c.tmdb, c.hint, c.key,
			"/v49/"+c.name).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Pool().Exec(ctx,
		`DELETE FROM schema_migrations WHERE version IN (49,50,51,52,53,54,55,56,57)`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if v, _ := st2.SchemaVersion(ctx); v != 57 {
		t.Fatalf("schema version after v49 rerun = %d, want 57", v)
	}
	for i, c := range cases {
		var got string
		if err := st2.Pool().QueryRow(ctx,
			`SELECT identity_key FROM items WHERE id=$1`, ids[i]).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if c.wantPrefix {
			if !strings.HasPrefix(got, c.want) || len(got) <= len(c.want) {
				t.Errorf("%s identity_key = %q, want prefix %q + hash", c.name, got, c.want)
			}
		} else if got != c.want {
			t.Errorf("%s identity_key = %q, want %q", c.name, got, c.want)
		}
	}
}

// v50 (0.10.66 BoxSet 货架折叠): collapse_shelf/display_name
// columns plus marks for the five verified two-part sets,
// keyed by TMDB collection id. A set with a third part
// （魔法少女小圆 212166) stays unmarked. Simulated by rewinding
// schema_migrations to 49 and reopening.
func TestMigrationV50CollapseMarks(t *testing.T) {
	st, dsn := openStore(t)
	ctx := context.Background()
	seed := []struct {
		name string
		tmdb int64
	}{
		{"National Theatre Live: Angels In America Collection", 1485296},
		{"赤壁（系列）", 96677},
		{"魔法少女小圆 剧场版（系列）", 212166},
		{"手动合集", 0},
	}
	for _, c := range seed {
		if _, err := st.Pool().Exec(ctx, `
INSERT INTO collections(name, source, tmdb_collection_id)
VALUES($1,'tmdb',$2)`, c.name, c.tmdb); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Pool().Exec(ctx,
		`DELETE FROM schema_migrations WHERE version IN (50,51,52,53,54,55,56,57)`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if v, _ := st2.SchemaVersion(ctx); v != 57 {
		t.Fatalf("schema version after v50 rerun = %d, want 57", v)
	}
	want := map[int64]struct {
		collapse bool
		display  string
	}{
		1485296: {true, "天使在美国"},
		96677:   {true, "赤壁"},
		212166:  {false, ""},
		0:       {false, ""},
	}
	for tmdb, w := range want {
		var collapse bool
		var display string
		if err := st2.Pool().QueryRow(ctx, `
SELECT collapse_shelf, display_name FROM collections
WHERE tmdb_collection_id=$1`, tmdb).Scan(&collapse, &display); err != nil {
			t.Fatal(err)
		}
		if collapse != w.collapse || display != w.display {
			t.Errorf("tmdb_collection %d marks = %v/%q, want %v/%q",
				tmdb, collapse, display, w.collapse, w.display)
		}
	}
}

// v51 (0.10.70 B3): tg_watch_enabled default flipped on->off;
// an already-activated instance (api_id/session stored, switch
// never stored) is seeded '1' so the flip cannot silently stop
// group listening. Unconfigured instances stay unset (=off).
func TestMigrationV51TGWatchSeed(t *testing.T) {
	st, dsn := openStore(t)
	ctx := context.Background()
	if _, err := st.Pool().Exec(ctx, `
INSERT INTO settings(key,value) VALUES('tg_watch_api_id','12345')
ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx, `
DELETE FROM settings WHERE key='tg_watch_enabled';
DELETE FROM schema_migrations WHERE version IN (51,52,53,54,55,56,57)`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	var got string
	if err := st2.Pool().QueryRow(ctx,
		`SELECT value FROM settings WHERE key='tg_watch_enabled'`).Scan(&got); err != nil || got != "1" {
		t.Fatalf("tg_watch_enabled = %q, %v; want seeded 1", got, err)
	}
}

// v52 (2026-12-26 设置架构优化 A/B): key merges preserve
// values (AND merge, any explicit off wins), media_url is
// deleted, the discover rating key is renamed, and an existing
// install relying on unlock_max_points_per_item=0=unlimited is
// seeded unlock_max_points_unlimited='1' (B1 equal-value).
func TestMigrationV52SettingsMerge(t *testing.T) {
	st, dsn := openStore(t)
	ctx := context.Background()
	seed := map[string]string{
		"media_url":                      "http://example:8320",
		"hot_auto_subscribe_min_rating":  "7.0",
		"collection_auto_backfill":       "1",
		"media_runtime_backfill_enabled": "0",
		"scan_warm_115_cache":            "1",
		"scan_warm_guangya_cache":        "1",
		"archive_api_115":                "0",
		"unlock_max_points_per_item":     "0",
		"auto_unlock":                    "1",
	}
	for k, v := range seed {
		if _, err := st.Pool().Exec(ctx, `
INSERT INTO settings(key,value) VALUES($1,$2)
ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Pool().Exec(ctx, `
DELETE FROM settings WHERE key IN ('discover_hot_min_rating',
  'metadata_auto_backfill_enabled','scan_warm_cache_enabled',
  'archive_api_enabled','unlock_max_points_unlimited');
DELETE FROM schema_migrations WHERE version IN (52,53,54,55,56,57)`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	get := func(key string) (string, bool) {
		var v string
		err := st2.Pool().QueryRow(ctx,
			`SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
		return v, err == nil
	}
	for key, want := range map[string]string{
		"discover_hot_min_rating":        "7.0",
		"metadata_auto_backfill_enabled": "0", // runtime was off
		"scan_warm_cache_enabled":        "1",
		"archive_api_enabled":            "0", // 115 was off
		"unlock_max_points_unlimited":    "1", // B1 equal-value seed
		"unlock_max_points_per_item":     "0",
	} {
		if got, ok := get(key); !ok || got != want {
			t.Errorf("%s = %q,%v; want %q", key, got, ok, want)
		}
	}
	for _, key := range []string{"media_url",
		"hot_auto_subscribe_min_rating", "collection_auto_backfill",
		"media_runtime_backfill_enabled", "scan_warm_115_cache",
		"scan_warm_guangya_cache", "archive_api_115"} {
		if _, ok := get(key); ok {
			t.Errorf("legacy key %s must be deleted", key)
		}
	}
}
