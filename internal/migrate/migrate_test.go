package migrate_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/migrate"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

const fixtureDB = "testdata/source.db"

func TestOpenSourceFixture(t *testing.T) {
	src, err := migrate.OpenSource(fixtureDB)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if src.WALFrames == 0 {
		t.Fatal("expected WAL frames applied")
	}
	// Definitions only at open; rows are read on demand.
	if !src.HasTable("ms_items") || src.HasTable("no_such_table") {
		t.Fatalf("table names = %v", src.TableNames())
	}
	if n, present, err := src.RowCount("ms_items"); err != nil || !present || n != 306 {
		t.Fatalf("RowCount(ms_items) = %d present=%v err=%v, want 306", n, present, err)
	}
	if n, present, err := src.RowCount("no_such_table"); err != nil || present || n != 0 {
		t.Fatalf("RowCount(absent) = %d present=%v err=%v", n, present, err)
	}
	items, err := src.Table("ms_items")
	if err != nil {
		t.Fatal(err)
	}
	if items == nil || len(items.Rows) != 306 {
		t.Fatalf("ms_items rows = %v, want 306", items)
	}
	if absent, err := src.Table("no_such_table"); err != nil || absent != nil {
		t.Fatalf("Table(absent) = %v, %v", absent, err)
	}
	byID := map[int64]migrate.Row{}
	for _, r := range items.Rows {
		byID[r.RowID] = r
	}
	// Overflow: long overview spans overflow pages at 512B pages.
	ov, _ := byID[1].Col("overview").(string)
	if len([]rune(ov)) != 1200 {
		t.Fatalf("overview runes = %d, want 1200 (overflow decode)", len([]rune(ov)))
	}
	// WAL overlay: rename only exists in the -wal file.
	if name, _ := byID[5].Col("name").(string); name != "示例电影（WAL改名）" {
		t.Fatalf("WAL overlay name = %q", name)
	}
	found := false
	// Streaming scan sees the same WAL overlay as materialisation.
	scanned := 0
	if _, _, err := src.Scan("settings", func(r migrate.Row) error {
		scanned++
		if r.Col("key") == "wal_only_setting" && r.Col("value") == "from-wal" {
			found = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("settings scan saw no rows")
	}
	if !found {
		t.Fatal("wal_only_setting missing: WAL not applied")
	}
	// INTEGER PRIMARY KEY alias resolves to rowid.
	if id, _ := byID[3].Col("id").(int64); id != 3 {
		t.Fatalf("id alias = %v", byID[3].Col("id"))
	}
}

func TestFernetDecryptFixture(t *testing.T) {
	fk, err := migrate.LoadFernetKey("testdata/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	src, err := migrate.OpenSource(fixtureDB)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var enc string
	if _, _, err := src.Scan("settings", func(r migrate.Row) error {
		if r.Col("key") == "p115_cookie" {
			enc, _ = r.Col("value").(string)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	plain, err := fk.Decrypt(enc)
	if err != nil || plain != "UID=fake; CID=fake" {
		t.Fatalf("decrypt = %q, %v", plain, err)
	}
	if got, err := fk.Decrypt("plain-value"); err != nil || got != "plain-value" {
		t.Fatalf("legacy plaintext = %q, %v", got, err)
	}
	wrong, err := migrate.ParseFernetKey(
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Decrypt(enc); err == nil {
		t.Fatal("wrong key must fail HMAC")
	}
}

func openImporter(t *testing.T) (*migrate.Importer, *store.Store, *store.Settings) {
	t.Helper()
	dsn := testdb.DSN(t)
	st, err := store.Open(context.Background(), dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	return &migrate.Importer{Store: st, Settings: settings}, st, settings
}

func tableRep(t *testing.T, rep *migrate.Report, source string) migrate.TableReport {
	t.Helper()
	for _, tr := range rep.Tables {
		if tr.Source == source {
			return tr
		}
	}
	t.Fatalf("no report for %s in %+v", source, rep.Tables)
	return migrate.TableReport{}
}

func TestPreviewExecuteIdempotent(t *testing.T) {
	im, st, settings := openImporter(t)
	ctx := context.Background()
	opts := migrate.Options{SourcePath: fixtureDB}

	// Preview: counts, and provably no writes.
	rep, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DryRun {
		t.Fatal("preview must be dry run")
	}
	if tr := tableRep(t, rep, "ms_items"); tr.Insert != 305 || tr.Skip != 0 ||
		tr.SourceRows != 305 {
		t.Fatalf("preview ms_items = %+v, want insert/source 305 (person counted apart)", tr)
	}
	// v9 tables: people / links / streams / external subtitles.
	for src, want := range map[string]migrate.TableReport{
		"ms_items(person)": {SourceRows: 1, Insert: 1},
		"ms_item_people":   {SourceRows: 5, Insert: 3, Skip: 2},
		"ms_media_streams": {SourceRows: 4, Insert: 2, Skip: 2},
		"ms_subtitles":     {SourceRows: 4, Insert: 3, Skip: 1},
	} {
		tr := tableRep(t, rep, src)
		if tr.SourceRows != want.SourceRows || tr.Insert != want.Insert ||
			tr.Skip != want.Skip || tr.Merge != 0 || tr.Overwrite != 0 {
			t.Fatalf("preview %s = %+v, want %+v", src, tr, want)
		}
	}
	// v11 tables: sub rules / subtitle records / PT ledger.
	for src, want := range map[string]migrate.TableReport{
		"tesee_sub_rules":     {SourceRows: 2, Insert: 2},
		"mp_subtitle_records": {SourceRows: 3, Insert: 3},
		"pt_downloads":        {SourceRows: 3, Insert: 3},
	} {
		tr := tableRep(t, rep, src)
		if tr.SourceRows != want.SourceRows || tr.Insert != want.Insert ||
			tr.Skip != 0 || tr.Merge != 0 || tr.Overwrite != 0 {
			t.Fatalf("preview %s = %+v, want %+v", src, tr, want)
		}
	}
	if tr := tableRep(t, rep, "settings"); tr.Skip < 4 {
		t.Fatalf("preview settings = %+v, want skips for session/gates/empty", tr)
	}
	if rep.SecretsFailed != 0 || rep.SecretsOK == 0 {
		t.Fatalf("secrets ok=%d failed=%d", rep.SecretsOK, rep.SecretsFailed)
	}
	var n int
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM items").Scan(&n); err != nil || n != 0 {
		t.Fatalf("preview wrote items: n=%d err=%v", n, err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM settings").Scan(&n); err != nil || n != 0 {
		t.Fatalf("preview wrote settings: n=%d err=%v", n, err)
	}
	for _, tbl := range []string{"people", "item_people", "media_streams", "item_subtitles",
		"sub_rules", "subtitle_completion_records", "pt_download_ledger"} {
		if err := st.Pool().QueryRow(ctx,
			"SELECT count(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("preview wrote %s: n=%d err=%v", tbl, n, err)
		}
	}
	// Skipped tables accounted for.
	skipped := map[string]bool{}
	for _, s := range rep.SkippedTables {
		skipped[s.Table] = true
	}
	if skipped["tesee_sub_rules"] || skipped["mp_subtitle_records"] ||
		skipped["pt_downloads"] {
		t.Fatalf("v11 tables must be mapped, not skipped: %+v", rep.SkippedTables)
	}
	if !skipped["sessions"] || !skipped["foo_custom"] {
		t.Fatalf("skipped tables = %+v", rep.SkippedTables)
	}

	// Execute without confirmation must refuse.
	if _, err := im.Execute(ctx, opts, false); err == nil {
		t.Fatal("execute without confirm must fail")
	}

	rep, err = im.Execute(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if tr := tableRep(t, rep, "ms_items"); tr.Insert != 305 {
		t.Fatalf("execute ms_items = %+v", tr)
	}

	// Secrets re-encrypted under the new key and readable.
	if v, err := settings.Get(ctx, "p115_cookie", ""); err != nil || v != "UID=fake; CID=fake" {
		t.Fatalf("p115_cookie = %q, %v", v, err)
	}
	var raw string
	var secret bool
	if err := st.Pool().QueryRow(ctx,
		"SELECT value, secret FROM settings WHERE key='p115_cookie'").Scan(&raw, &secret); err != nil {
		t.Fatal(err)
	}
	if !secret || !strings.HasPrefix(raw, "enc:v1:") || strings.Contains(raw, "UID=fake") {
		t.Fatalf("secret at rest = %q secret=%v", raw, secret)
	}
	// Gates and session material not imported.
	for _, key := range []string{"cloud_write_enabled", "tg_poll_enabled",
		"session_secret", "web_password_hash"} {
		if v, _ := settings.Get(ctx, key, ""); v != "" {
			t.Fatalf("%s must not be imported, got %q", key, v)
		}
	}
	if v, _ := settings.Get(ctx, "tg_admin_id", ""); v != "424242,777" {
		t.Fatalf("tg_admin_id = %q", v)
	}
	if v, _ := settings.Get(ctx, "wal_only_setting", ""); v != "from-wal" {
		t.Fatalf("wal_only_setting = %q", v)
	}
	// PT cookie remapped to the new site id.
	var siteID int64
	if err := st.Pool().QueryRow(ctx,
		"SELECT id FROM pt_sites WHERE name='PT站A'").Scan(&siteID); err != nil {
		t.Fatal(err)
	}
	cookieKey := "pt_site_cookie_" + strconv.FormatInt(siteID, 10)
	if v, _ := settings.Get(ctx, cookieKey, ""); v != "pt-cookie-fake" {
		t.Fatalf("%s = %q", cookieKey, v)
	}

	// Items: parent/series wiring, roots, strm flag.
	var parentName, seriesName string
	var isStrm bool
	err = st.Pool().QueryRow(ctx, `
SELECT p.name, s.name, e.is_strm FROM items e
JOIN items p ON p.id=e.parent_id JOIN items s ON s.id=e.series_id
WHERE e.name='第 1 集'`).Scan(&parentName, &seriesName, &isStrm)
	if err != nil || parentName != "第 1 季" || seriesName != "示例剧" || !isStrm {
		t.Fatalf("episode wiring = %q %q strm=%v err=%v", parentName, seriesName, isStrm, err)
	}
	// Episode 2 lives under the second root （光鸭）.
	var rootPath string
	if err := st.Pool().QueryRow(ctx, `
SELECT r.path FROM items e JOIN library_roots r ON r.id=e.root_id
WHERE e.name='第 2 集'`).Scan(&rootPath); err != nil || rootPath != "/media/光鸭/剧集" {
		t.Fatalf("ep2 root = %q err=%v", rootPath, err)
	}
	// Play state + records (ghost placeholder user, deleted skipped).
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM play_states").Scan(&n); err != nil || n != 1 {
		t.Fatalf("play_states = %d err=%v", n, err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM play_records").Scan(&n); err != nil || n != 2 {
		t.Fatalf("play_records = %d err=%v", n, err)
	}
	// v9 rows landed: person, links, probed streams, subtitles.
	var personName, poster string
	var tmdbID int64
	if err := st.Pool().QueryRow(ctx,
		"SELECT name, poster_path, tmdb_id FROM people").Scan(
		&personName, &poster, &tmdbID); err != nil ||
		personName != "某演员" || poster != "/actor.jpg" || tmdbID != 3003 {
		t.Fatalf("people = %q %q %d err=%v", personName, poster, tmdbID, err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM item_people").Scan(&n); err != nil || n != 3 {
		t.Fatalf("item_people = %d err=%v", n, err)
	}
	var container, streamSource string
	var sizeBytes int64
	if err := st.Pool().QueryRow(ctx, `
SELECT m.container, m.source, m.size_bytes FROM media_streams m
JOIN items i ON i.id=m.item_id WHERE i.name LIKE '示例电影%'`).Scan(
		&container, &streamSource, &sizeBytes); err != nil ||
		container != "mkv" || streamSource != "ffprobe" || sizeBytes != 987654321 {
		t.Fatalf("media_streams = %q %q %d err=%v", container, streamSource, sizeBytes, err)
	}
	if err := st.Pool().QueryRow(ctx,
		"SELECT count(*) FROM media_streams WHERE source='probe_failed'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("probe_failed rows = %d err=%v", n, err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM item_subtitles").Scan(&n); err != nil || n != 3 {
		t.Fatalf("item_subtitles = %d err=%v", n, err)
	}
	// people_fetched_at marker imported (no TMDB credits re-fetch).
	if err := st.Pool().QueryRow(ctx,
		"SELECT count(*) FROM items WHERE people_fetched_at IS NOT NULL").Scan(&n); err != nil || n != 2 {
		t.Fatalf("people_fetched_at rows = %d err=%v", n, err)
	}
	// v11 rows landed with parent references resolved where mappable.
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM sub_rules").Scan(&n); err != nil || n != 2 {
		t.Fatalf("sub_rules = %d err=%v", n, err)
	}
	var ruleName, includeWords, pans string
	var maxPoints, epMax int
	var freeOnly, autoTransfer bool
	if err := st.Pool().QueryRow(ctx, `
SELECT name, include_words, pans, max_points, ep_max, free_only, auto_transfer
FROM sub_rules WHERE source_id=2`).Scan(&ruleName, &includeWords, &pans,
		&maxPoints, &epMax, &freeOnly, &autoTransfer); err != nil ||
		ruleName != "剧集规则" || includeWords != "国语" || pans != "guangya,115" ||
		maxPoints != 8 || epMax != 24 || !freeOnly || autoTransfer {
		t.Fatalf("sub_rule 2 = %q %q %q %d %d free=%v transfer=%v err=%v",
			ruleName, includeWords, pans, maxPoints, epMax, freeOnly,
			autoTransfer, err)
	}
	if err := st.Pool().QueryRow(ctx,
		"SELECT count(*) FROM subtitle_completion_records").Scan(&n); err != nil || n != 3 {
		t.Fatalf("subtitle_completion_records = %d err=%v", n, err)
	}
	var subStatus string
	var season *int
	if err := st.Pool().QueryRow(ctx, `
SELECT r.status, r.season FROM subtitle_completion_records r
JOIN items i ON i.id=r.item_id WHERE r.source_item_id='5'`).Scan(
		&subStatus, &season); err != nil || subStatus != "ok" || season != nil {
		t.Fatalf("subtitle record movie = %q season=%v err=%v",
			subStatus, season, err)
	}
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM subtitle_completion_records
WHERE source_item_id='external-emby-42' AND item_id IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("external subtitle record preserved = %d err=%v", n, err)
	}
	if err := st.Pool().QueryRow(ctx,
		"SELECT count(*) FROM pt_download_ledger").Scan(&n); err != nil || n != 3 {
		t.Fatalf("pt_download_ledger = %d err=%v", n, err)
	}
	var episodes string
	var free bool
	var seeders int
	if err := st.Pool().QueryRow(ctx, `
SELECT l.episodes::text, l.free, l.seeders FROM pt_download_ledger l
JOIN pt_subs s ON s.id=l.sub_id JOIN pt_sites site ON site.id=l.site_id
WHERE l.torrent_id='101'`).Scan(&episodes, &free, &seeders); err != nil ||
		episodes != "[1, 2]" || !free || seeders != 88 {
		t.Fatalf("pt ledger 101 = %q free=%v seeders=%d err=%v",
			episodes, free, seeders, err)
	}
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM pt_download_ledger
WHERE torrent_id='103' AND sub_id IS NULL AND site_id IS NULL
  AND source_sub_id=999 AND source_site_id=999`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("orphan pt ledger row preserved = %d err=%v", n, err)
	}
	// Ledgers.
	var status string
	var points int
	if err := st.Pool().QueryRow(ctx,
		"SELECT status, points FROM unlock_ledger WHERE resource_key='slug-def'").
		Scan(&status, &points); err != nil || status != "failed" || points != 5 {
		t.Fatalf("unlock ledger = %q %d err=%v", status, points, err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM transfer_records").Scan(&n); err != nil || n != 1 {
		t.Fatalf("transfer_records = %d", n)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM archive_records").Scan(&n); err != nil || n != 1 {
		t.Fatalf("archive_records = %d", n)
	}
	// Check-in folded: two attempts, success sticky.
	var attempts int
	var success bool
	if err := st.Pool().QueryRow(ctx,
		"SELECT attempts, success FROM checkin_records WHERE source='re0'").
		Scan(&attempts, &success); err != nil || attempts != 2 || !success {
		t.Fatalf("checkin = attempts %d success %v err=%v", attempts, success, err)
	}
	// Expired url cache skipped, valid kept.
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM direct_url_cache").Scan(&n); err != nil || n != 1 {
		t.Fatalf("direct_url_cache = %d", n)
	}

	// Re-run: fully idempotent — no inserts, no overwrites.
	rep2, err := im.Execute(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Totals.Insert != 0 || rep2.Totals.Overwrite != 0 {
		t.Fatalf("rerun totals = %+v, want insert/overwrite 0; tables=%+v",
			rep2.Totals, rep2.Tables)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM items").Scan(&n); err != nil || n != 305 {
		t.Fatalf("items after rerun = %d err=%v", n, err)
	}
	// Preview after execute agrees.
	rep3, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep3.Totals.Insert != 0 {
		t.Fatalf("preview-after totals = %+v", rep3.Totals)
	}

	// Drifted target rows classify as overwrite (batch tables
	// included) in preview and execute alike, then converge.
	for _, q := range []string{
		"UPDATE item_people SET sort_order=99 WHERE role='主角'",
		"UPDATE media_streams SET container='mp4' WHERE container='mkv'",
		"UPDATE item_subtitles SET language='zho' WHERE codec='srt' AND language='chi'",
		"UPDATE people SET name='改名演员'",
	} {
		if _, err := st.Pool().Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	rep4, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"ms_items(person)", "ms_item_people",
		"ms_media_streams", "ms_subtitles"} {
		if tr := tableRep(t, rep4, src); tr.Overwrite < 1 || tr.Insert != 0 {
			t.Fatalf("drift preview %s = %+v, want overwrite>=1 insert 0", src, tr)
		}
	}
	if _, err := im.Execute(ctx, opts, true); err != nil {
		t.Fatal(err)
	}
	rep5, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep5.Totals.Insert != 0 || rep5.Totals.Overwrite != 0 {
		t.Fatalf("post-drift-fix totals = %+v tables=%+v", rep5.Totals, rep5.Tables)
	}
}

func TestMissingSecretKeyRollsBack(t *testing.T) {
	im, st, _ := openImporter(t)
	ctx := context.Background()
	// Copy fixture without secret.key beside it.
	dir := t.TempDir()
	for _, name := range []string{"source.db", "source.db-wal"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opts := migrate.Options{SourcePath: filepath.Join(dir, "source.db")}
	rep, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.SecretsFailed == 0 {
		t.Fatal("preview should report undecryptable secrets")
	}
	if _, err := im.Execute(ctx, opts, true); err == nil {
		t.Fatal("execute with missing secrets must fail by default")
	}
	var n int
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM items").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rollback failed: items=%d err=%v", n, err)
	}
	opts.AllowMissingSecrets = true
	if _, err := im.Execute(ctx, opts, true); err != nil {
		t.Fatalf("allow-missing execute: %v", err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM items").Scan(&n); err != nil || n != 305 {
		t.Fatalf("items = %d err=%v", n, err)
	}
}

func TestMergeWithPreexistingLibrary(t *testing.T) {
	im, st, _ := openImporter(t)
	ctx := context.Background()
	// Simulate parallel running: Tesea already scanned the movie lib.
	var libID, rootID int64
	if err := st.Pool().QueryRow(ctx,
		"INSERT INTO libraries(name,type) VALUES('电影','movies') RETURNING id").
		Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool().QueryRow(ctx,
		"INSERT INTO library_roots(library_id,path) VALUES($1,'/media/电影') RETURNING id",
		libID).Scan(&rootID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx, `
INSERT INTO items(library_id,root_id,type,name,path)
VALUES($1,$2,'movie','旧名字','/media/电影/示例电影.mkv')`, libID, rootID); err != nil {
		t.Fatal(err)
	}
	rep, err := im.Execute(ctx, migrate.Options{SourcePath: fixtureDB}, true)
	if err != nil {
		t.Fatal(err)
	}
	if tr := tableRep(t, rep, "ms_items"); tr.Overwrite != 1 || tr.Insert != 304 {
		t.Fatalf("ms_items = %+v, want overwrite 1 insert 304", tr)
	}
	var name string
	var count int
	if err := st.Pool().QueryRow(ctx,
		"SELECT name FROM items WHERE path='/media/电影/示例电影.mkv'").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "示例电影（WAL改名）" {
		t.Fatalf("merged item name = %q", name)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM libraries").Scan(&count); err != nil || count != 2 {
		t.Fatalf("libraries = %d err=%v", count, err)
	}
}
