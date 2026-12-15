package migrate_test

import (
	"context"
	"testing"

	"github.com/cpx8906115/Tesee/internal/migrate"
)

// TestOnlyExtraImportIdempotentAndScoped covers the --only-extra
// backfill: only the three v11 tables are imported, preview writes
// nothing, re-runs merge by source_id, drifted rows classify as
// overwrite in preview and execute alike, and live data outside the
// three tables is never touched. Parents are not imported in this
// mode, so FK references stay NULL with the raw source ids kept —
// a later full import re-resolves them (covered by
// TestPreviewExecuteIdempotent's full-flow assertions).
func TestOnlyExtraImportIdempotentAndScoped(t *testing.T) {
	im, st, _ := openImporter(t)
	ctx := context.Background()
	opts := migrate.Options{SourcePath: fixtureDB, OnlyExtra: true}

	// Both only-* modes together are rejected, not silently merged.
	if _, err := im.Preview(ctx, migrate.Options{
		SourcePath: fixtureDB, OnlyExtra: true, OnlyPeopleMedia: true,
	}); err == nil {
		t.Fatal("only-extra + only-people-media must fail")
	}

	// Preview: exactly the three extra tables, all inserts, no writes.
	rep, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Tables) != 3 {
		t.Fatalf("only-extra preview tables = %+v, want 3", rep.Tables)
	}
	for src, want := range map[string]int{
		"tesee_sub_rules": 2, "mp_subtitle_records": 3, "pt_downloads": 3,
	} {
		tr := tableRep(t, rep, src)
		if tr.SourceRows != want || tr.Insert != want ||
			tr.Merge != 0 || tr.Overwrite != 0 || tr.Skip != 0 {
			t.Fatalf("preview %s = %+v, want %d inserts", src, tr, want)
		}
	}
	var n int
	for _, tbl := range []string{"sub_rules", "subtitle_completion_records",
		"pt_download_ledger", "items", "settings", "subscriptions"} {
		if err := st.Pool().QueryRow(ctx,
			"SELECT count(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("preview wrote %s: n=%d err=%v", tbl, n, err)
		}
	}

	// Execute: rows land, unresolvable parents keep raw source ids.
	rep, err = im.Execute(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Insert != 8 || rep.Totals.SourceRows != 8 {
		t.Fatalf("execute totals = %+v, want 8 inserts", rep.Totals)
	}
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM pt_download_ledger
WHERE torrent_id='101' AND sub_id IS NULL AND site_id IS NULL
  AND source_sub_id=1 AND source_site_id=1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("only-extra pt ledger raw refs = %d err=%v", n, err)
	}
	if err := st.Pool().QueryRow(ctx, `
SELECT count(*) FROM subtitle_completion_records
WHERE source_item_id='5' AND item_id IS NULL AND season IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("only-extra subtitle record = %d err=%v", n, err)
	}
	// Nothing outside the three tables was imported.
	for _, tbl := range []string{"items", "settings", "subscriptions",
		"pt_sites", "pt_subs"} {
		if err := st.Pool().QueryRow(ctx,
			"SELECT count(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("only-extra imported %s: n=%d err=%v", tbl, n, err)
		}
	}

	// Sentinel live data outside the three tables must survive a
	// re-run untouched, and the re-run itself is a pure merge.
	if _, err := st.Pool().Exec(ctx,
		"INSERT INTO settings(key,value) VALUES('sentinel','keep-me')"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx,
		"INSERT INTO subscriptions(title,tmdb_id) VALUES('现网订阅',4242)"); err != nil {
		t.Fatal(err)
	}
	rep, err = im.Execute(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Insert != 0 || rep.Totals.Overwrite != 0 ||
		rep.Totals.Merge != 8 {
		t.Fatalf("rerun totals = %+v, want 8 merges", rep.Totals)
	}
	var sentinel, subTitle string
	if err := st.Pool().QueryRow(ctx,
		"SELECT value FROM settings WHERE key='sentinel'").Scan(&sentinel); err != nil ||
		sentinel != "keep-me" {
		t.Fatalf("sentinel setting = %q err=%v", sentinel, err)
	}
	if err := st.Pool().QueryRow(ctx,
		"SELECT title FROM subscriptions WHERE tmdb_id=4242").Scan(&subTitle); err != nil ||
		subTitle != "现网订阅" {
		t.Fatalf("sentinel subscription = %q err=%v", subTitle, err)
	}

	// Drifted extra rows classify as overwrite in preview, are
	// restored by execute, and then merge cleanly again.
	for _, q := range []string{
		"UPDATE sub_rules SET name='改名规则' WHERE source_id=2",
		"UPDATE pt_download_ledger SET status='failed' WHERE torrent_id='101'",
		"UPDATE subtitle_completion_records SET status='failed' WHERE source_item_id='5'",
	} {
		if _, err := st.Pool().Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	rep, err = im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"tesee_sub_rules", "mp_subtitle_records",
		"pt_downloads"} {
		if tr := tableRep(t, rep, src); tr.Overwrite != 1 || tr.Insert != 0 {
			t.Fatalf("drift preview %s = %+v, want overwrite 1", src, tr)
		}
	}
	if _, err := im.Execute(ctx, opts, true); err != nil {
		t.Fatal(err)
	}
	rep, err = im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Insert != 0 || rep.Totals.Overwrite != 0 ||
		rep.Totals.Merge != 8 {
		t.Fatalf("post-drift-fix totals = %+v tables=%+v", rep.Totals, rep.Tables)
	}
}
