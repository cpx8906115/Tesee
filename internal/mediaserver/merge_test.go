package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// Duplicate-shell merge (merge.go): the same show on two roots
// of one library presents as one series — canonical shell in
// lists, union seasons/episodes deduped by (season, episode),
// badge counts over the distinct union, played/favorite state
// group-aware. Storage rows are untouched.
type mergeShells struct {
	libID      int64
	a, b       int64 // series shells; a is canonical (more eps)
	aSeason1   int64
	bSeason1   int64
	bSeason2   int64
	epA        map[int]int64 // season1 ep -> id on shell a
	epB3, epB4 int64
	epADup2    int64 // smaller duplicate copy of a's E2
}

func insertMergeItem(t *testing.T, f *fixture, libID, rootID, parentID, seriesID int64,
	typ, name string, tmdbID int64, seasonNo, episodeNo int, path string, size int64) int64 {
	t.Helper()
	var id int64
	// Stamp identity_key like the scanner upsert does: since
	// 0.10.64 the key is the only query-time identity, so a
	// direct-insert shell must materialize it (season/episode
	// leaves carry '').
	err := f.store.Pool().QueryRow(context.Background(), `
INSERT INTO items(library_id,root_id,parent_id,series_id,type,name,sort_name,
	tmdb_id,season_no,episode_no,path,file_size,poster_path,identity_key)
VALUES($1,$2,NULLIF($3,0),NULLIF($4,0),$5,$6,$6,$7,$8,$9,$10,$11,'/poster.jpg',
	CASE WHEN $5::text IN ('series','movie') AND $7::bigint>0
	  THEN 'tmdb:' || CASE WHEN $5::text='series' THEN 'tv' ELSE 'movie' END || ':' || $7::bigint
	  ELSE '' END)
RETURNING id`, libID, rootID, parentID, seriesID, typ, name, tmdbID,
		seasonNo, episodeNo, path, size).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// buildMergeShells creates 牧神记 on two roots: shell a holds
// S1E1-E5 (plus a smaller duplicate E2), shell b holds S1E3,
// S1E4 and S2E1. Union = 6 episodes over 2 seasons.
func buildMergeShells(t *testing.T, f *fixture) *mergeShells {
	t.Helper()
	ctx := context.Background()
	libID := f.series.LibraryID
	rootA, err := f.svc.AddRoot(ctx, libID, "/merge-root-a")
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := f.svc.AddRoot(ctx, libID, "/merge-root-b")
	if err != nil {
		t.Fatal(err)
	}
	m := &mergeShells{libID: libID, epA: map[int]int64{}}
	const tmdb = 236534
	m.a = insertMergeItem(t, f, libID, rootA.ID, 0, 0, "series", "牧神记", tmdb, 0, 0, "/a/牧神记", 0)
	m.b = insertMergeItem(t, f, libID, rootB.ID, 0, 0, "series", "牧神记", tmdb, 0, 0, "/b/牧神记", 0)
	m.aSeason1 = insertMergeItem(t, f, libID, rootA.ID, m.a, m.a, "season", "第 1 季", tmdb, 1, 0, "/a/牧神记/S1", 0)
	m.bSeason1 = insertMergeItem(t, f, libID, rootB.ID, m.b, m.b, "season", "第 1 季", tmdb, 1, 0, "/b/牧神记/S1", 0)
	m.bSeason2 = insertMergeItem(t, f, libID, rootB.ID, m.b, m.b, "season", "第 2 季", tmdb, 2, 0, "/b/牧神记/S2", 0)
	for ep := 1; ep <= 5; ep++ {
		m.epA[ep] = insertMergeItem(t, f, libID, rootA.ID, m.aSeason1, m.a,
			"episode", fmt.Sprintf("牧神记 E%d", ep), tmdb, 1, ep,
			fmt.Sprintf("/a/牧神记/S1E%d.mkv", ep), 100)
	}
	m.epADup2 = insertMergeItem(t, f, libID, rootA.ID, m.aSeason1, m.a,
		"episode", "牧神记 E2 小文件", tmdb, 1, 2, "/a/牧神记/S1E2-small.mkv", 50)
	m.epB3 = insertMergeItem(t, f, libID, rootB.ID, m.bSeason1, m.b,
		"episode", "牧神记 E3", tmdb, 1, 3, "/b/牧神记/S1E3.mkv", 10)
	m.epB4 = insertMergeItem(t, f, libID, rootB.ID, m.bSeason1, m.b,
		"episode", "牧神记 E4", tmdb, 1, 4, "/b/牧神记/S1E4.mkv", 10)
	insertMergeItem(t, f, libID, rootB.ID, m.bSeason2, m.b,
		"episode", "牧神记 S2E1", tmdb, 2, 1, "/b/牧神记/S2E1.mkv", 10)
	return m
}

type mergeDTO struct {
	Id                 string
	ParentId           string
	SeriesId           string
	SeasonId           string
	IndexNumber        int
	ParentIndexNumber  int
	ChildCount         int
	RecursiveItemCount int
	EpisodeCount       int
	UnplayedItemCount  int
	UserData           struct {
		UnplayedItemCount int
		IsFavorite        bool
		Played            bool
	}
}

func getMergePage(t *testing.T, f *fixture, path string) (struct {
	Items            []mergeDTO
	TotalRecordCount int
	StartIndex       int
}, []byte) {
	t.Helper()
	code, body, _ := f.get(t, path)
	if code != 200 {
		t.Fatalf("GET %s = %d %s", path, code, body)
	}
	var page struct {
		Items            []mergeDTO
		TotalRecordCount int
		StartIndex       int
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode %s: %v (%s)", path, err, body)
	}
	return page, body
}

func TestMergedSeriesPresentation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := buildMergeShells(t, f)

	// Played/favorite/resume state lives on the non-canonical
	// shell's copies and must surface on the merged series.
	if err := f.svc.SetPlayed(ctx, f.userID, m.epA[1], true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetPlayed(ctx, f.userID, m.epA[2], true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetPlayed(ctx, f.userID, m.epB3, true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetFavorite(ctx, f.userID, m.b, true); err != nil {
		t.Fatal(err)
	}
	epB4, err := f.svc.GetItem(ctx, m.epB4, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.UpdateProgress(ctx, f.userID, epB4, 12345, "progress", "test"); err != nil {
		t.Fatal(err)
	}

	// Search / poster wall: one canonical series, union counts.
	zero := int64(0)
	items, total, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: m.libID, ParentID: &zero, Search: "牧神记",
		Types: []string{mediaserver.ItemSeries}, UserID: f.userID, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != m.a {
		t.Fatalf("search merged = total %d items %+v, want canonical %d only", total, items, m.a)
	}
	if items[0].EpisodeCount != 6 || items[0].ChildCount != 2 {
		t.Fatalf("badge counts ep=%d seasons=%d, want 6/2", items[0].EpisodeCount, items[0].ChildCount)
	}
	if items[0].UnplayedCount != 3 {
		t.Fatalf("unplayed=%d, want 3 (E1/E2/E3 played across shells)", items[0].UnplayedCount)
	}
	if !items[0].Favorite {
		t.Fatal("favorite on sibling shell not reflected on canonical")
	}

	// Detail of the small shell reports the union too.
	small, err := f.svc.GetItem(ctx, m.b, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if small.EpisodeCount != 6 || small.ChildCount != 2 || small.UnplayedCount != 3 {
		t.Fatalf("small shell detail ep=%d seasons=%d unplayed=%d, want 6/2/3",
			small.EpisodeCount, small.ChildCount, small.UnplayedCount)
	}

	// Emby seasons from the small shell: union, deduped, with
	// canonical ParentId/SeriesId and per-season union counts.
	page, _ := getMergePage(t, f, fmt.Sprintf("/Shows/%d/Seasons", m.b))
	if page.TotalRecordCount != 2 || len(page.Items) != 2 {
		t.Fatalf("seasons = %+v, want 2", page)
	}
	if page.Items[0].Id != strconv.FormatInt(m.aSeason1, 10) ||
		page.Items[0].EpisodeCount != 5 || page.Items[0].UnplayedItemCount != 5 {
		t.Fatalf("season1 = %+v, want canonical season 5 eps, badge=total 5", page.Items[0])
	}
	if page.Items[1].Id != strconv.FormatInt(m.bSeason2, 10) ||
		page.Items[1].EpisodeCount != 1 {
		t.Fatalf("season2 = %+v, want 1 ep", page.Items[1])
	}
	for _, s := range page.Items {
		if s.SeriesId != strconv.FormatInt(m.a, 10) ||
			s.ParentId != strconv.FormatInt(m.a, 10) {
			t.Fatalf("season ids not canonicalized: %+v", s)
		}
	}

	// Emby episodes from the small shell: full union in order,
	// one copy each; played/in-progress copies win dedupe.
	page, _ = getMergePage(t, f, fmt.Sprintf("/Shows/%d/Episodes", m.b))
	if page.TotalRecordCount != 6 || len(page.Items) != 6 {
		t.Fatalf("episodes = %+v, want 6", page)
	}
	// SetPlayed cascades across copies, so E3's copies are all
	// played and dedupe falls to file size (epA copy wins).
	wantIDs := []int64{m.epA[1], m.epA[2], m.epA[3], m.epB4, m.epA[5]}
	for i, want := range wantIDs {
		got := page.Items[i]
		if got.Id != strconv.FormatInt(want, 10) ||
			got.IndexNumber != i+1 || got.ParentIndexNumber != 1 {
			t.Fatalf("episode %d = %+v, want id %d S1E%d", i, got, want, i+1)
		}
		if got.SeriesId != strconv.FormatInt(m.a, 10) ||
			got.SeasonId != strconv.FormatInt(m.aSeason1, 10) {
			t.Fatalf("episode %d ids not canonicalized: %+v", i, got)
		}
	}
	if page.Items[5].ParentIndexNumber != 2 || page.Items[5].IndexNumber != 1 {
		t.Fatalf("S2E1 = %+v", page.Items[5])
	}
	// Season filter + pagination over the merged set.
	page, _ = getMergePage(t, f, fmt.Sprintf("/Shows/%d/Episodes?Season=1&Limit=2&StartIndex=4", m.a))
	if page.TotalRecordCount != 5 || len(page.Items) != 1 || page.Items[0].IndexNumber != 5 {
		t.Fatalf("episodes page = %+v, want total 5 last E5", page)
	}
	// Episodes via the small shell's season id resolve to union.
	page, _ = getMergePage(t, f, fmt.Sprintf("/Shows/%d/Episodes?SeasonId=%d", m.b, m.bSeason1))
	if page.TotalRecordCount != 5 || len(page.Items) != 5 {
		t.Fatalf("episodes by small SeasonId = %+v, want 5", page)
	}
	// Children listing by parent (web detail) merges too.
	children, ctotal, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &m.b, UserID: f.userID, Limit: 60, Sort: "episode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ctotal != 2 || len(children) != 2 {
		t.Fatalf("web children of small shell = %d/%+v, want 2 seasons", ctotal, children)
	}
	seasonChildren, stotal, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &m.bSeason1, UserID: f.userID, Limit: 60, Sort: "episode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if stotal != 5 || len(seasonChildren) != 5 {
		t.Fatalf("web episodes of small season = %d, want 5", stotal)
	}

	// Favorites list shows the canonical shell once.
	favs, ftotal, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		Favorite: true, UserID: f.userID, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, it := range favs {
		if it.TmdbID == 236534 {
			found++
			if it.ID != m.a {
				t.Fatalf("favorite shell = %d, want canonical %d", it.ID, m.a)
			}
		}
	}
	if found != 1 || ftotal < 1 {
		t.Fatalf("favorites merged found=%d total=%d", found, ftotal)
	}

	// Resume (continue watching) keeps the in-progress copy once.
	page, _ = getMergePage(t, f, fmt.Sprintf("/Users/%d/Items/Resume", f.userID))
	resumeHits := 0
	for _, it := range page.Items {
		if it.IndexNumber == 4 && it.ParentIndexNumber == 1 {
			resumeHits++
			if it.Id != strconv.FormatInt(m.epB4, 10) {
				t.Fatalf("resume copy = %s, want in-progress %d", it.Id, m.epB4)
			}
		}
	}
	if resumeHits != 1 {
		t.Fatalf("resume hits=%d page=%+v", resumeHits, page)
	}

	// NextUp: E1-E3 played across shells, next is the
	// in-progress E4 copy, addressed to the canonical series.
	page, _ = getMergePage(t, f, fmt.Sprintf("/Shows/NextUp?SeriesId=%d", m.b))
	if page.TotalRecordCount != 1 || len(page.Items) != 1 ||
		page.Items[0].Id != strconv.FormatInt(m.epB4, 10) ||
		page.Items[0].SeriesId != strconv.FormatInt(m.a, 10) {
		t.Fatalf("nextup = %+v, want E4 copy %d of canonical %d", page, m.epB4, m.a)
	}

	// Latest and recursive library listing show the group once.
	code, body, _ := f.get(t, fmt.Sprintf("/Users/%d/Items/Latest?ParentId=lib-%d&Limit=50", f.userID, m.libID))
	if code != 200 {
		t.Fatalf("latest = %d %s", code, body)
	}
	var latest []mergeDTO
	if err := json.Unmarshal(body, &latest); err != nil {
		t.Fatal(err)
	}
	latestHits := 0
	for _, it := range latest {
		if it.Id == strconv.FormatInt(m.a, 10) || it.Id == strconv.FormatInt(m.b, 10) {
			latestHits++
			if it.Id != strconv.FormatInt(m.a, 10) || it.RecursiveItemCount != 6 {
				t.Fatalf("latest merged = %+v, want canonical with 6 eps", it)
			}
		}
	}
	if latestHits != 1 {
		t.Fatalf("latest hits=%d, want 1", latestHits)
	}
	page, _ = getMergePage(t, f, fmt.Sprintf(
		"/Users/%d/Items?ParentId=lib-%d&Recursive=true&IncludeItemTypes=Series&SearchTerm=%%E7%%89%%A7%%E7%%A5%%9E%%E8%%AE%%B0",
		f.userID, m.libID))
	if page.TotalRecordCount != 1 || len(page.Items) != 1 ||
		page.Items[0].RecursiveItemCount != 6 ||
		page.Items[0].UserData.UnplayedItemCount != 6 {
		t.Fatalf("recursive series search = %+v, want 1 merged 6 eps, badge=total 6", page)
	}

	// Library/stats counts use merged presentation.
	libs, err := f.svc.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, lib := range libs {
		if lib.ID == m.libID && lib.ItemCount != 2 {
			t.Fatalf("library item_count=%d, want 2 （金关+牧神记）", lib.ItemCount)
		}
	}
	stats, err := f.svc.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats[mediaserver.ItemSeries] != 2 || stats[mediaserver.ItemEpisode] != 8 {
		t.Fatalf("stats = %v, want series=2 episode=8", stats)
	}

	// Same TMDB in another library is a different presentation
	// group; tmdb-less shells never merge.
	otherRoot, err := f.svc.AddRoot(ctx, f.libID, "/merge-root-other")
	if err != nil {
		t.Fatal(err)
	}
	other := insertMergeItem(t, f, f.libID, otherRoot.ID, 0, 0, "series", "牧神记", 236534, 0, 0, "/other/牧神记", 0)
	otherSeason := insertMergeItem(t, f, f.libID, otherRoot.ID, other, other, "season", "第 1 季", 236534, 1, 0, "/other/牧神记/S1", 0)
	insertMergeItem(t, f, f.libID, otherRoot.ID, otherSeason, other, "episode", "牧神记 E1", 236534, 1, 1, "/other/牧神记/S1E1.mkv", 10)
	items, total, err = f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &zero, Search: "牧神记",
		Types: []string{mediaserver.ItemSeries}, UserID: f.userID, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("cross-library search = %d, want 2 groups", total)
	}
	rootA2, _ := f.svc.AddRoot(ctx, m.libID, "/merge-root-a")
	shell1 := insertMergeItem(t, f, m.libID, rootA2.ID, 0, 0, "series", "无刮削剧", 0, 0, 0, "/a/无刮削剧1", 0)
	s1 := insertMergeItem(t, f, m.libID, rootA2.ID, shell1, shell1, "season", "第 1 季", 0, 1, 0, "/a/无刮削剧1/S1", 0)
	insertMergeItem(t, f, m.libID, rootA2.ID, s1, shell1, "episode", "E1", 0, 1, 1, "/a/无刮削剧1/S1E1.mkv", 10)
	rootB2, _ := f.svc.AddRoot(ctx, m.libID, "/merge-root-b")
	shell2 := insertMergeItem(t, f, m.libID, rootB2.ID, 0, 0, "series", "无刮削剧", 0, 0, 0, "/b/无刮削剧2", 0)
	s2 := insertMergeItem(t, f, m.libID, rootB2.ID, shell2, shell2, "season", "第 1 季", 0, 1, 0, "/b/无刮削剧2/S1", 0)
	insertMergeItem(t, f, m.libID, rootB2.ID, s2, shell2, "episode", "E1", 0, 1, 1, "/b/无刮削剧2/S1E1.mkv", 10)
	items, total, err = f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: m.libID, ParentID: &zero, Search: "无刮削剧",
		Types: []string{mediaserver.ItemSeries}, UserID: f.userID, Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("tmdb-less shells merged: total=%d, want 2", total)
	}
}

// Orphan season row (猎魔人 S3, 2026-12-17): the season pack
// folder was imported as a season row (season_no=0, later
// missing), and the real Season 3 row nested under it with
// parent_id/series_id pointing at that old row, while its
// episodes carry series_id of the canonical shell. The badge
// counted all 32 episodes but the season list showed only
// S1/S2/S4 (24集). The orphan season must present in the
// season list and in ChildCount, with canonical ids.
func TestOrphanSeasonPresentation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	libID := f.series.LibraryID
	root, err := f.svc.AddRoot(ctx, libID, "/orphan-root")
	if err != nil {
		t.Fatal(err)
	}
	const tmdb = 71912
	shell := insertMergeItem(t, f, libID, root.ID, 0, 0, "series", "猎魔人", tmdb, 0, 0, "/w/S01pack", 0)
	s1 := insertMergeItem(t, f, libID, root.ID, shell, shell, "season", "第 1 季", tmdb, 1, 0, "/w/S01pack/Season 1", 0)
	for ep := 1; ep <= 2; ep++ {
		insertMergeItem(t, f, libID, root.ID, s1, shell, "episode",
			fmt.Sprintf("S1E%d", ep), tmdb, 1, ep,
			fmt.Sprintf("/w/S01pack/S01E%d.mkv", ep), 100)
	}
	// Old imported pack-folder season row, now missing.
	old := insertMergeItem(t, f, libID, root.ID, shell, shell, "season", "第 3 季", tmdb, 0, 0, "/w/S03pack", 0)
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=1 WHERE id=$1`, old); err != nil {
		t.Fatal(err)
	}
	orphan := insertMergeItem(t, f, libID, root.ID, old, old, "season", "第 3 季", tmdb, 3, 0, "/w/S03pack/Season 3", 0)
	for ep := 1; ep <= 3; ep++ {
		insertMergeItem(t, f, libID, root.ID, orphan, shell, "episode",
			fmt.Sprintf("S3E%d", ep), tmdb, 3, ep,
			fmt.Sprintf("/w/S03pack/S03E%d.mkv", ep), 100)
	}

	detail, err := f.svc.GetItem(ctx, shell, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.EpisodeCount != 5 || detail.ChildCount != 2 {
		t.Fatalf("detail ep=%d seasons=%d, want 5/2 (orphan S3 counted)",
			detail.EpisodeCount, detail.ChildCount)
	}
	children, total, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &shell, UserID: f.userID, Limit: 60, Sort: "episode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(children) != 2 ||
		children[0].SeasonNo != 1 || children[1].SeasonNo != 3 ||
		children[1].ID != orphan || children[1].EpisodeCount != 3 {
		t.Fatalf("children = total %d %+v, want S1+S3(orphan,3eps)", total, children)
	}
	if children[1].ParentID != shell || children[1].SeriesID != shell {
		t.Fatalf("orphan season ids not canonicalized: %+v", children[1])
	}
	page, _ := getMergePage(t, f, fmt.Sprintf("/Shows/%d/Seasons", shell))
	if page.TotalRecordCount != 2 || len(page.Items) != 2 ||
		page.Items[1].IndexNumber != 3 || page.Items[1].EpisodeCount != 3 {
		t.Fatalf("emby seasons = %+v, want S1+S3", page)
	}
	eps, etotal, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &orphan, UserID: f.userID, Limit: 60, Sort: "episode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if etotal != 3 || len(eps) != 3 {
		t.Fatalf("orphan season episodes = %d/%+v, want 3", etotal, eps)
	}
	// Clients that address episodes by SeasonId must resolve
	// the orphan season's bogus series_id (old pack row) to
	// the real shell, not return an empty list.
	page, _ = getMergePage(t, f, fmt.Sprintf(
		"/Shows/%d/Episodes?SeasonId=%d", shell, orphan))
	if page.TotalRecordCount != 3 || len(page.Items) != 3 {
		t.Fatalf("emby episodes by orphan SeasonId = %+v, want 3", page)
	}
}
