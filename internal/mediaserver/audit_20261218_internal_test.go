package mediaserver

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 2026-12-18 audit: pure helpers.
func TestAuditContainerAndSidecarLanguage(t *testing.T) {
	if got := containerFromSource("/cloud/movie.MKV"); got != "mkv" {
		t.Fatalf("container mkv = %q", got)
	}
	if got := containerFromSource("https://cdn.example.com/watch?id=1"); got != "" {
		t.Fatalf("unknown container = %q, want empty (not mkv)", got)
	}
	if got := containerFromSource("https://cdn.example.com/a.mp4?token=x"); got != "mp4" {
		t.Fatalf("container mp4 = %q", got)
	}
	if got := normalizeContainer("matroska"); got != "mkv" {
		t.Fatalf("matroska = %q", got)
	}
	if got := normalizeContainer("mov,mp4,m4a"); got != "mov" {
		t.Fatalf("ffprobe list = %q", got)
	}
	if got := normalizeContainer("weird"); got != "" {
		t.Fatalf("weird container = %q", got)
	}
	lang := map[string]string{
		"/m/movie.zh.srt":     "chi",
		"/m/movie.zh-CN.srt":  "chi",
		"/m/movie.cht.ass":    "cht",
		"/m/movie.en.srt":     "eng",
		"/m/movie.srt":        "",
		"/m/movie.forced.srt": "",
	}
	for path, want := range lang {
		if got := sidecarLanguage(path, "movie"); got != want {
			t.Errorf("sidecarLanguage(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestAuditEmbySortParsing(t *testing.T) {
	mk := func(q string) *http.Request {
		r, _ := http.NewRequest("GET", "/Items?"+q, nil)
		return r
	}
	cases := map[string]string{
		"SortBy=SortName,DateCreated":               "name",
		"SortBy=SortName&SortOrder=Descending":      "name_desc",
		"SortBy=DateCreated&SortOrder=Ascending":    "added_asc",
		"SortBy=ProductionYear":                     "year_desc",
		"SortBy=ProductionYear&SortOrder=Ascending": "year_asc",
		"SortBy=Random":                             "random",
		"SortBy=PlayCount":                          "playcount_desc",
		"SortBy=DateLastContentAdded":               "latest_desc",
		"SortBy=DatePlayed&SortOrder=Ascending":     "played_asc",
		"":                                          "added_desc",
	}
	for q, want := range cases {
		if got := embySort(mk(q)); got != want {
			t.Errorf("embySort(%q) = %q, want %q", q, got, want)
		}
	}
}

// missingDeletePaused must fail closed when settings are
// unavailable (audit P3 纵深).
func TestMissingDeletePausedFailClosed(t *testing.T) {
	s := &Service{}
	if !s.missingDeletePaused(context.Background()) {
		t.Fatal("nil settings must read as paused (fail closed)")
	}
}

// Ingest guards: a season row may not become series_id/parent
// (season-shell stuck prevention), and series<->season type
// never flips on conflict.
func TestUpsertSeasonShellGuards(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	pool := f.st.Pool()
	var seasonID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,season_no,path)
VALUES($1,$2,'season','第 3 季','第 3 季',3,$3) RETURNING id`,
		f.libID, f.root.ID, filepath.Join(f.dir, "pack", "Season 3")).Scan(&seasonID); err != nil {
		t.Fatal(err)
	}
	// Episode pointing series_id at the season shell: stored NULL.
	epID, _, err := f.svc.upsertItem(ctx, upsert{
		libraryID: f.libID, rootID: f.root.ID, parentID: seasonID,
		seriesID: seasonID, typ: ItemEpisode, name: "E1",
		seasonNo: 3, episodeNo: 1,
		path: filepath.Join(f.dir, "pack", "S03E01.mkv"), runID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var seriesID, parentID *int64
	if err := pool.QueryRow(ctx,
		`SELECT series_id, parent_id FROM items WHERE id=$1`, epID).
		Scan(&seriesID, &parentID); err != nil {
		t.Fatal(err)
	}
	if seriesID != nil {
		t.Fatalf("episode series_id = %d, want NULL (season shell)", *seriesID)
	}
	if parentID == nil || *parentID != seasonID {
		t.Fatalf("episode parent_id = %v, want season %d", parentID, seasonID)
	}
	// Season parented under a season: stored NULL.
	snID, _, err := f.svc.upsertItem(ctx, upsert{
		libraryID: f.libID, rootID: f.root.ID, parentID: seasonID,
		seriesID: seasonID, typ: ItemSeason, name: "第 3 季",
		seasonNo: 3, path: filepath.Join(f.dir, "pack", "Season 3", "inner"),
		runID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT series_id, parent_id FROM items WHERE id=$1`, snID).
		Scan(&seriesID, &parentID); err != nil {
		t.Fatal(err)
	}
	if seriesID != nil || parentID != nil {
		t.Fatalf("season links = %v/%v, want NULL/NULL", seriesID, parentID)
	}
	// Type flip: upserting a series at the season's path keeps
	// the row a season.
	if _, _, err := f.svc.upsertItem(ctx, upsert{
		libraryID: f.libID, rootID: f.root.ID, typ: ItemSeries,
		name: "某剧", path: filepath.Join(f.dir, "pack", "Season 3"), runID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var typ string
	if err := pool.QueryRow(ctx,
		`SELECT type FROM items WHERE id=$1`, seasonID).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != ItemSeason {
		t.Fatalf("type flipped to %q, want season", typ)
	}
}

// Doomed DELETE seen exclusion: a rounds>=2 item enumerated in
// this pass is never deleted (audit P3 纵深).
func TestMissingDoomedSeenExclusion(t *testing.T) {
	f := newMissingFixture(t)
	keep := f.write(t, "保留片 (2024).mkv")
	f.scan(t)
	ctx := context.Background()
	if _, err := f.st.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=2, missing_since=NULL WHERE path=$1`,
		keep); err != nil {
		t.Fatal(err)
	}
	seen, _, err := f.svc.openScanSeen(ctx, &Library{ID: f.libID},
		f.root.ID, 990002, []fileEntry{{path: keep}})
	if err != nil {
		t.Fatal(err)
	}
	defer seen.close()
	_, removed, _, _ := f.svc.applyMissing(ctx, f.root,
		[]fileEntry{{path: keep}}, seen, 1, 0)
	if removed != 0 {
		t.Fatalf("removed=%d, want 0 (seen item is not doomed)", removed)
	}
	if _, ok := f.itemState(t, keep); !ok {
		t.Fatal("seen item was deleted")
	}
}

// Scan sidecar sync: index sidecars, then remove the row when
// the file is confirmed gone; runtime backfill fills zeros.
func TestScanSidecarSyncAndRuntimeBackfill(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	movie := f.write(t, "字幕片 (2024).mkv")
	sub := filepath.Join(f.dir, "字幕片 (2024).zh.srt")
	if err := os.WriteFile(sub, []byte("1\n00:00:01,000 --> 00:00:02,000\n你好\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.scan(t)
	var lang, codec string
	if err := f.st.Pool().QueryRow(ctx, `
SELECT language, codec FROM item_subtitles WHERE path=$1`, sub).
		Scan(&lang, &codec); err != nil {
		t.Fatalf("sidecar not indexed: %v", err)
	}
	if lang != "chi" || codec != "srt" {
		t.Fatalf("sidecar row lang=%q codec=%q, want chi/srt", lang, codec)
	}
	// A zombie row under the root (file never existed) is
	// cleaned by the next scan; a row outside the root is not.
	var movieID int64
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT id FROM items WHERE path=$1`, movie).Scan(&movieID); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(f.dir, "字幕片 (2024).en.srt"), // zombie under root
		"/CloudNAS/115open/字幕片.en.srt",            // outside root: keep
	} {
		if _, err := f.st.Pool().Exec(ctx, `
INSERT INTO item_subtitles(item_id,path,language,codec,index_no)
VALUES($1,$2,'en','srt',9)`, movieID, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	f.scan(t)
	var n int
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT COUNT(*) FROM item_subtitles WHERE item_id=$1`, movieID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("subtitle rows = %d, want 1 (only outside-root kept)", n)
	}
	var kept string
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT path FROM item_subtitles WHERE item_id=$1`, movieID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(kept, "/CloudNAS/") {
		t.Fatalf("kept subtitle = %q, want outside-root row", kept)
	}

	// Runtime backfill: series runtime fills runtime=0 episode
	// on scan.
	var seriesID, epID int64
	pool := f.st.Pool()
	if err := pool.QueryRow(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,path,runtime_ticks)
VALUES($1,$2,'series','回填剧','回填剧',$3,27000000000) RETURNING id`,
		f.libID, f.root.ID, filepath.Join(f.dir, "回填剧")).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
INSERT INTO items(library_id,root_id,series_id,type,name,sort_name,season_no,episode_no,path)
VALUES($1,$2,$3,'episode','E1','E1',1,1,$4) RETURNING id`,
		f.libID, f.root.ID, seriesID,
		filepath.Join(f.dir, "回填剧", "S01E01.mkv")).Scan(&epID); err != nil {
		t.Fatal(err)
	}
	f.svc.backfillRuntimes(ctx, f.root.ID)
	var runtime int64
	if err := pool.QueryRow(ctx,
		`SELECT runtime_ticks FROM items WHERE id=$1`, epID).Scan(&runtime); err != nil {
		t.Fatal(err)
	}
	if runtime != 27000000000 {
		t.Fatalf("episode runtime = %d, want series runtime", runtime)
	}
}
