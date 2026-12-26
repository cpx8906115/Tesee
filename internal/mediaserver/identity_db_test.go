package mediaserver_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// DB-backed identity-invariant tests (0.10.63): canonical
// presentation （遮天 195 vs 2), locked-shell ranking, metadata
// merge, ingest shell reuse by hint/local identity, audit +
// auto-merge execution. Skip without TESEA_TEST_DATABASE_URL
// (make test-pg).

func insertIdentityShell(t *testing.T, f *fixture, libID, rootID int64,
	name string, year int, tmdbID int64, identityKey, poster, backdrop,
	overview, locked string, episodes int, path string) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	err := f.store.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
  identity_key,poster_path,backdrop_path,overview,locked_fields,path)
VALUES($1,$2,'series',$3,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11)
RETURNING id`, libID, rootID, name, year, tmdbID, identityKey,
		poster, backdrop, overview, locked, path).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	if episodes > 0 {
		if _, err := f.store.Pool().Exec(ctx, `
INSERT INTO items(library_id,root_id,series_id,type,name,sort_name,
  season_no,episode_no,path)
SELECT $1,$2,$3,'episode','E'||g,'E'||g,1,g,$4||'/E'||g||'.mkv'
FROM generate_series(1,$5) g`, libID, rootID, id, path, episodes); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestIdentityCanonicalZhetian(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	libID := f.series.LibraryID
	rootA, err := f.svc.AddRoot(ctx, libID, "/identity-root-a")
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := f.svc.AddRoot(ctx, libID, "/identity-root-b")
	if err != nil {
		t.Fatal(err)
	}
	big := insertIdentityShell(t, f, libID, rootA.ID, "遮天", 2023, 888,
		"tmdb:tv:888", "/zhetian.jpg", "/zhetian-bg.jpg", "叶凡。", "[]",
		195, "/a/遮天")
	small := insertIdentityShell(t, f, libID, rootB.ID, "遮天", 2023, 888,
		"tmdb:tv:888", "/suit.jpg", "/suit-man-bg.jpg", "", "[]",
		2, "/b/遮天")

	// List (hero/shelf/Emby口径）: only the canonical shell.
	items, _, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: libID, Types: []string{mediaserver.ItemSeries}, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.ID == small {
			t.Fatalf("2-ep shell surfaced in list: %+v", items)
		}
	}
	found := false
	for _, it := range items {
		if it.ID == big {
			found = true
			if it.EpisodeCount != 195 {
				t.Errorf("canonical episode count = %d, want 195 (union)", it.EpisodeCount)
			}
		}
	}
	if !found {
		t.Fatalf("canonical shell missing from list: %+v", items)
	}
	// Detail: opening the small shell presents the canonical.
	detail, err := f.svc.GetItem(ctx, small, 0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != big || detail.BackdropPath != "/zhetian-bg.jpg" {
		t.Errorf("detail = id %d backdrop %q, want canonical %d",
			detail.ID, detail.BackdropPath, big)
	}
	// Cross-library hero dedupe: same identity in another
	// library folds to the canonical winner card.
	otherLib, err := f.svc.CreateLibrary(ctx, "欧美剧", mediaserver.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	rootC, err := f.svc.AddRoot(ctx, otherLib.ID, "/identity-root-c")
	if err != nil {
		t.Fatal(err)
	}
	cross := insertIdentityShell(t, f, otherLib.ID, rootC.ID, "遮天", 2023, 888,
		"tmdb:tv:888", "/suit.jpg", "/suit-man-bg.jpg", "", "[]",
		2, "/c/遮天")
	cards := f.svc.DedupeIdentityCards(ctx, []mediaserver.Item{
		{ID: cross, Type: mediaserver.ItemSeries, TmdbID: 888, Name: "遮天"},
		{ID: big, Type: mediaserver.ItemSeries, TmdbID: 888, Name: "遮天"},
	})
	if len(cards) != 1 || cards[0].ID != big {
		t.Errorf("hero dedupe = %+v, want one canonical card %d", cards, big)
	}
}

func TestIdentityLockedShellWinsAndMetadataMerge(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	libID := f.series.LibraryID
	rootA, _ := f.svc.AddRoot(ctx, libID, "/identity-lock-a")
	rootB, _ := f.svc.AddRoot(ctx, libID, "/identity-lock-b")
	// Locked 2-ep shell (manual scrape) outranks 100-ep shell.
	locked := insertIdentityShell(t, f, libID, rootA.ID, "新聊斋", 2025, 48774,
		"tmdb:tv:48774", "/liaozhai.jpg", "", "",
		`["name","poster_path","year"]`, 2, "/a/新聊斋")
	big := insertIdentityShell(t, f, libID, rootB.ID, "新聊斋", 2025, 48774,
		"tmdb:tv:48774", "/wrong.jpg", "/bg.jpg", "聊斋故事。",
		`["overview"]`, 100, "/b/新聊斋")

	items, _, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: libID, Types: []string{mediaserver.ItemSeries}, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.ID == big {
			t.Fatalf("unlocked big shell surfaced over locked shell")
		}
	}
	// Metadata merge: canonical (locked) filled from donor
	// (overview/backdrop + overview lock unions in), donor
	// aligned to canonical poster (its poster was unlocked).
	n, err := f.svc.MergeIdentityGroup(ctx, libID, mediaserver.ItemSeries,
		"tmdb:tv:48774", 48774)
	if err != nil || n != 2 {
		t.Fatalf("merge n=%d err=%v", n, err)
	}
	var overview, poster, backdrop, lockedJSON string
	err = f.store.Pool().QueryRow(ctx, `
SELECT overview,poster_path,backdrop_path,locked_fields::text
FROM items WHERE id=$1`, locked).Scan(&overview, &poster, &backdrop, &lockedJSON)
	if err != nil {
		t.Fatal(err)
	}
	if overview != "聊斋故事。" || backdrop != "/bg.jpg" || poster != "/liaozhai.jpg" {
		t.Errorf("canonical after merge overview=%q poster=%q backdrop=%q",
			overview, poster, backdrop)
	}
	if lockedJSON == "" || !containsAll(lockedJSON, "overview", "poster_path") {
		t.Errorf("locked fields after merge = %s", lockedJSON)
	}
	err = f.store.Pool().QueryRow(ctx,
		`SELECT poster_path FROM items WHERE id=$1`, big).Scan(&poster)
	if err != nil || poster != "/liaozhai.jpg" {
		t.Errorf("donor poster after merge = %q err=%v, want aligned", poster, err)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Ingest identity reuse: the same hinted work landing on a
// second root (translated vs Chinese folder) reuses one
// shell; a TMDB-less work reuses by local title+year key.
func TestIdentityIngestShellReuse(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	lib, err := f.svc.CreateLibrary(ctx, "国漫", mediaserver.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rootA := filepath.Join(dir, "a")
	rootB := filepath.Join(dir, "b")
	write := func(path string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(rootA, "Perfect World (2021) {tmdb-124003}",
		"Season 1", "Perfect World 2021 S01E01.mkv"))
	write(filepath.Join(rootB, "完美世界 (2021) {tmdb-124003}",
		"Season 1", "完美世界 S01E02.mkv"))
	write(filepath.Join(rootA, "黑盒子 (2024)", "Season 1", "黑盒子 S01E01.mkv"))
	write(filepath.Join(rootB, "黑盒子 (2024)", "Season 1", "黑盒子 S01E02.mkv"))
	if _, err := f.svc.AddRoot(ctx, lib.ID, rootA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AddRoot(ctx, lib.ID, rootB); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ScanLibrary(ctx, lib.ID, mediaserver.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		what string
		sql  string
	}{
		{"完美世界 hint shells", `SELECT count(*) FROM items
			WHERE library_id=$1 AND type='series' AND identity_key='tmdb:tv:124003'`},
		{"黑盒子 local shells", `SELECT count(*) FROM items
			WHERE library_id=$1 AND type='series' AND identity_key LIKE 'local:series:%'`},
	} {
		var n int
		if err := f.store.Pool().QueryRow(ctx, q.sql, lib.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("%s = %d, want 1 reused shell", q.what, n)
		}
	}
	// Episodes of both roots hang under the one shell each.
	var eps int
	if err := f.store.Pool().QueryRow(ctx, `
SELECT count(DISTINCT series_id) FROM items
WHERE library_id=$1 AND type='episode'`, lib.ID).Scan(&eps); err != nil {
		t.Fatal(err)
	}
	if eps != 2 {
		t.Errorf("distinct episode series_ids = %d, want 2 （完美世界+黑盒子）", eps)
	}
}

// Audit over DB + auto-merge execution; manual groups listed
// only.
func TestIdentityAuditAndMergeDB(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	libID := f.series.LibraryID
	rootA, _ := f.svc.AddRoot(ctx, libID, "/identity-audit-a")
	rootB, _ := f.svc.AddRoot(ctx, libID, "/identity-audit-b")
	insertIdentityShell(t, f, libID, rootA.ID, "遮天", 2023, 888,
		"tmdb:tv:888", "/z.jpg", "", "", "[]", 195, "/a/遮天")
	insertIdentityShell(t, f, libID, rootB.ID, "遮天", 2023, 888,
		"tmdb:tv:888", "/suit.jpg", "", "简介。", "[]", 2, "/b/遮天")
	insertIdentityShell(t, f, libID, rootA.ID, "新聊斋", 2025, 48774,
		"tmdb:tv:48774", "/l.jpg", "", "", "[]", 40, "/a/新聊斋")
	insertIdentityShell(t, f, libID, rootB.ID, "新聊斋", 2025, 999999,
		"tmdb:tv:999999", "/l.jpg", "", "", "[]", 2, "/b/新聊斋")

	audit, err := f.svc.AuditIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var zhetian *mediaserver.IdentityAuditGroup
	for i := range audit.SameTmdbMultiShell {
		if audit.SameTmdbMultiShell[i].Name == "遮天" {
			zhetian = &audit.SameTmdbMultiShell[i]
		}
	}
	if zhetian == nil || zhetian.Action != "auto_merge_metadata" {
		t.Fatalf("遮天 audit group = %+v", zhetian)
	}
	foundTiny, foundDiff := false, false
	for _, g := range audit.TinyShells {
		if g.Name == "新聊斋" {
			foundTiny = true
		}
	}
	for _, g := range audit.SameNameDiffTmdb {
		if g.Name == "新聊斋" && g.Action == "manual" {
			foundDiff = true
		}
	}
	if !foundTiny || !foundDiff {
		t.Errorf("新聊斋 tiny=%v diff-tmdb=%v audit=%+v", foundTiny, foundDiff, audit)
	}
	groups, shells, err := f.svc.MergeAllIdentityGroups(ctx, audit)
	if err != nil || groups < 1 || shells < 2 {
		t.Fatalf("merge all groups=%d shells=%d err=%v", groups, shells, err)
	}
	// Canonical 遮天 gained the donor overview; manual 新聊斋
	// shells keep their own identities.
	var overview string
	err = f.store.Pool().QueryRow(ctx, `
SELECT overview FROM items WHERE id=$1`, zhetian.CanonicalID).Scan(&overview)
	if err != nil || overview != "简介。" {
		t.Errorf("canonical overview = %q err=%v", overview, err)
	}
	var n int
	if err := f.store.Pool().QueryRow(ctx, `
SELECT count(DISTINCT tmdb_id) FROM items
WHERE library_id=$1 AND type='series' AND name='新聊斋'`, libID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("manual group identities changed: distinct tmdb = %d", n)
	}
}
