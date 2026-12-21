package mediaserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Audit 2026-12-16: "Sample (2019)" is a title, not a sample extra.
func TestIsSampleOrTrailer(t *testing.T) {
	keep := []string{
		"Sample (2019) - 1080p.SDR.H.264.strm",
		"The Sample (2020).mkv",
		"Movie.2020.1080p.mkv",
	}
	skip := []string{
		"Movie.2020.1080p.sample.mkv",
		"sample.mkv",
		"Movie-trailer.mkv",
		"Movie.2020.trailer.mp4",
	}
	for _, n := range keep {
		if isSampleOrTrailer(n) {
			t.Errorf("isSampleOrTrailer(%q)=true, want keep", n)
		}
	}
	for _, n := range skip {
		if !isSampleOrTrailer(n) {
			t.Errorf("isSampleOrTrailer(%q)=false, want skip", n)
		}
	}
}

// Dangling symlink STRMs and Season 0 specials must ingest and
// converge instead of failing / folding into Season 1 every scan.
func TestScanDanglingStrmAndSeasonZero(t *testing.T) {
	f := newMissingFixture(t)
	// Series with specials in a Season 0 dir.
	f.write(t, filepath.Join("诡秘之主 (2025)", "Season 0", "诡秘之主.S00E18.strm"))
	f.write(t, filepath.Join("诡秘之主 (2025)", "Season 1", "诡秘之主.S01E01.strm"))
	// Dangling symlink STRM (target does not exist).
	linkDir := filepath.Join(f.dir, "依然的喜事 (2026)", "Season 1")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkDir, "依然的喜事.S01E19.strm")
	if err := os.Symlink("/nonexistent/依然的喜事.S01E19.strm", link); err != nil {
		t.Fatal(err)
	}
	// A title literally named Sample.
	f.write(t, filepath.Join("Sample (2019)", "Sample (2019) - 1080p.strm"))

	run := f.scan(t)
	if run.Error != "" {
		t.Fatalf("scan error note = %q, want clean", run.Error)
	}
	ctx := context.Background()
	var seasonNo int
	var seriesName string
	err := f.st.Pool().QueryRow(ctx, `
SELECT e.season_no, s.name FROM items e JOIN items s ON s.id=e.series_id
WHERE e.type='episode' AND e.episode_no=18`).Scan(&seasonNo, &seriesName)
	if err != nil || seasonNo != 0 || seriesName != "诡秘之主" {
		t.Fatalf("specials: season=%d series=%q err=%v", seasonNo, seriesName, err)
	}
	if _, ok := f.itemState(t, link); !ok {
		t.Fatal("dangling symlink episode not ingested")
	}
	var n int
	_ = f.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM items WHERE name='Sample'`).Scan(&n)
	if n != 1 {
		t.Fatalf("Sample (2019) items=%d, want 1", n)
	}
	// Second scan: everything unchanged, no ingest failures.
	run = f.scan(t)
	if run.Error != "" || run.Added != 0 {
		t.Fatalf("second scan = %+v, want clean no-op", run)
	}
}

// Unknown-episode files in a Season directory ("S11.第未知集")
// are episodes (S11E00), not movies: as movies they scraped by
// the series TMDB hint in the movie namespace and repeated in
// Latest once per season （神秘博士 → 六楼的女人）. A stock row
// already misclassified+scraped as a movie must flip and shed
// the wrong-namespace metadata on re-ingest.
func TestScanUnknownEpisodeInSeasonDir(t *testing.T) {
	f := newMissingFixture(t)
	rel := filepath.Join("神秘博士 (2005) {tmdb-57243}", "Season 11",
		"神秘博士.2005.S11.第未知集.1080p.BluRay.SDR.H.265.25fps.AAC 5.1.strm")
	path := f.write(t, rel)
	ctx := context.Background()
	// Stock misclassified row, scraped as the wrong movie.
	if _, err := f.st.Pool().Exec(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
  overview,poster_path,community_rating,scrape_status,path)
VALUES($1,$2,'movie','六楼的女人','六楼的女人',2011,57243,
  'wrong movie','/wrong.jpg',6.7,'ok',$3)`,
		f.libID, f.root.ID, path); err != nil {
		t.Fatal(err)
	}
	// A second unknown-episode file with no stock row.
	f.write(t, filepath.Join("神秘博士 (2005) {tmdb-57243}", "Season 12",
		"神秘博士.2005.S12.第未知集.1080p.WEBRip.strm"))

	run := f.scan(t)
	if run.Error != "" {
		t.Fatalf("scan error note = %q, want clean", run.Error)
	}
	var typ, name, poster string
	var seasonNo, episodeNo, year int
	var tmdbID int64
	var seriesName string
	err := f.st.Pool().QueryRow(ctx, `
SELECT e.type,e.name,e.season_no,e.episode_no,e.year,e.tmdb_id,
  e.poster_path,s.name
FROM items e JOIN items s ON s.id=e.series_id WHERE e.path=$1`, path).
		Scan(&typ, &name, &seasonNo, &episodeNo, &year, &tmdbID, &poster, &seriesName)
	if err != nil {
		t.Fatal(err)
	}
	if typ != "episode" || name != "S11E00" || seasonNo != 11 || episodeNo != 0 ||
		tmdbID != 0 || poster != "" || seriesName != "神秘博士" {
		t.Fatalf("flipped row = %s %q S%dE%d year=%d tmdb=%d poster=%q series=%q",
			typ, name, seasonNo, episodeNo, year, tmdbID, poster, seriesName)
	}
	var movies, eps int
	_ = f.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM items WHERE type='movie'`).Scan(&movies)
	_ = f.st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM items WHERE type='episode' AND episode_no=0`).Scan(&eps)
	if movies != 0 || eps != 2 {
		t.Fatalf("movies=%d ep0=%d, want 0/2", movies, eps)
	}
}
