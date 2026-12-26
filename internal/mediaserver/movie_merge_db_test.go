package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// DB-backed dual-root movie presentation tests: same identity
// (tmdb_id, movie) on 115 + 光鸭 folds to one canonical shelf
// card everywhere (list/search/Counts), while detail and
// PlaybackInfo MediaSources keep every copy as a version.
// Skip without TESEA_TEST_DATABASE_URL (make test-pg).

type movieShellOpts struct {
	name, identityKey, poster, overview, locked string
	year                                        int
	tmdbID                                      int64
	path, source                                string
	isStrm                                      bool
	fileSize, probedSize                        int64
}

func insertMovieShell(t *testing.T, f *fixture, libID, rootID int64, o movieShellOpts) int64 {
	t.Helper()
	ctx := context.Background()
	var id int64
	err := f.store.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
  identity_key,poster_path,overview,locked_fields,path,source_path,
  is_strm,file_size,runtime_ticks)
VALUES($1,$2,'movie',$3,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11,$12,$13,60000000000)
RETURNING id`, libID, rootID, o.name, o.year, o.tmdbID, o.identityKey,
		o.poster, o.overview, o.locked, o.path, o.source, o.isStrm,
		o.fileSize).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	if o.probedSize > 0 {
		if _, err := f.store.Pool().Exec(ctx, `
INSERT INTO media_streams(item_id,streams,size_bytes,container)
VALUES($1,'[]'::jsonb,$2,'mkv')`, id, o.probedSize); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// buildDualRootMovie plants 真人快打2 twice in the fixture movie
// library: the 115 copy is the larger probed file (canonical),
// the 光鸭 copy smaller. Returns (canonical, folded).
func buildDualRootMovie(t *testing.T, f *fixture) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	rootA, err := f.svc.AddRoot(ctx, f.libID, "/movie-merge-115")
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := f.svc.AddRoot(ctx, f.libID, "/movie-merge-guangya")
	if err != nil {
		t.Fatal(err)
	}
	big := insertMovieShell(t, f, f.libID, rootA.ID, movieShellOpts{
		name: "真人快打2", year: 2026, tmdbID: 931285,
		identityKey: "tmdb:movie:931285", poster: "/mk2.jpg",
		overview: "格斗。", locked: "[]",
		path:   "/115/真人快打2 (2026)/真人快打2.2160p.mkv.strm",
		source: "/CloudNAS/115open/真人快打2.2160p.mkv", isStrm: true,
		fileSize: 120, probedSize: 20_000_000_000,
	})
	small := insertMovieShell(t, f, f.libID, rootB.ID, movieShellOpts{
		name: "真人快打2", year: 2026, tmdbID: 931285,
		identityKey: "tmdb:movie:931285", poster: "/mk2.jpg",
		overview: "格斗。", locked: "[]",
		path:   "/guangya/真人快打2 (2026)/真人快打2.1080p.mkv.strm",
		source: "/CloudNAS/光鸭云盘/真人快打2.1080p.mkv", isStrm: true,
		fileSize: 999, probedSize: 8_000_000_000,
	})
	return big, small
}

func TestMovieDualShellListSearchCounts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	big, small := buildDualRootMovie(t, f)

	// Library list (8240 shelf / 8320 library口径）: one card,
	// the larger probed copy — the folded copy's longer STRM
	// pointer text (file_size 999) must not outrank real size.
	zero := int64(0)
	items, total, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: f.libID, ParentID: &zero,
		Types: []string{mediaserver.ItemMovie}, Limit: 100, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for _, it := range items {
		seen[it.ID] = true
	}
	if !seen[big] || seen[small] {
		t.Fatalf("list big=%v small=%v items=%+v", seen[big], seen[small], items)
	}
	// Fixture movies （第一滴血3 + 远程片） + one folded 真人快打2.
	if total != 3 || len(items) != 3 {
		t.Fatalf("list total=%d len=%d, want 3/3", total, len(items))
	}

	// No-ParentId list counts by presentation key (distinct
	// form): same folded total, not the raw shell count.
	_, total, err = f.svc.ListItems(ctx, mediaserver.ItemFilter{
		Types: []string{mediaserver.ItemMovie}, Limit: 100, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("distinct-count total=%d, want 3", total)
	}
	if n, err := f.svc.CountItems(ctx, mediaserver.ItemFilter{
		LibraryID: f.libID, Types: []string{mediaserver.ItemMovie},
		UserID: f.userID}); err != nil || n != 3 {
		t.Fatalf("CountItems=%d err=%v, want 3", n, err)
	}

	// Search (ListItems Search + QuickSearch typeahead): one hit.
	items, total, err = f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &zero, Search: "真人快打2",
		Types: []string{mediaserver.ItemMovie, mediaserver.ItemSeries},
		Limit: 100, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != big {
		t.Fatalf("search total=%d items=%+v, want canonical only", total, items)
	}
	hits, err := f.svc.QuickSearch(ctx, "真人快打2", 8, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != big {
		t.Fatalf("quick search hits=%+v, want canonical only", hits)
	}

	// Counts: Stats (Emby /Items/Counts MovieCount) and the
	// library card count use the folded口径.
	stats, err := f.svc.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats[mediaserver.ItemMovie] != 3 {
		t.Errorf("Stats movie=%d, want 3 (dual shell counted once)",
			stats[mediaserver.ItemMovie])
	}
	libs, err := f.svc.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, lib := range libs {
		if lib.ID == f.libID && lib.ItemCount != 3 {
			t.Errorf("library ItemCount=%d, want 3", lib.ItemCount)
		}
	}
	code, body, _ := f.get(t, fmt.Sprintf("/Users/%d/Items/Counts", f.userID))
	if code != 200 {
		t.Fatalf("Counts HTTP %d: %s", code, body)
	}
	var counts struct{ MovieCount int }
	if err := json.Unmarshal(body, &counts); err != nil {
		t.Fatal(err)
	}
	if counts.MovieCount != 3 {
		t.Errorf("Emby MovieCount=%d, want 3", counts.MovieCount)
	}

	// Genre facet ChildCount folds the shells too.
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET genres='["格斗"]'::jsonb WHERE id IN ($1,$2)`,
		big, small); err != nil {
		t.Fatal(err)
	}
	code, body, _ = f.get(t, "/Genres?SearchTerm=格斗")
	if code != 200 {
		t.Fatalf("Genres HTTP %d: %s", code, body)
	}
	var genres struct {
		Items []struct {
			Name       string
			ChildCount int
		}
	}
	if err := json.Unmarshal(body, &genres); err != nil {
		t.Fatal(err)
	}
	if len(genres.Items) != 1 || genres.Items[0].ChildCount != 1 {
		t.Errorf("genre facet=%+v, want 格斗 ChildCount 1", genres.Items)
	}

	// Emby list + SearchTerm: one card.
	for _, path := range []string{
		fmt.Sprintf("/Users/%d/Items?ParentId=lib-%d&IncludeItemTypes=Movie&Recursive=true",
			f.userID, f.libID),
		fmt.Sprintf("/Users/%d/Items?SearchTerm=%s&IncludeItemTypes=Movie&Recursive=true",
			f.userID, "真人快打2"),
	} {
		code, body, _ := f.get(t, path)
		if code != 200 {
			t.Fatalf("GET %s -> %d %s", path, code, body)
		}
		var out struct {
			Items            []struct{ Id string }
			TotalRecordCount int
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, it := range out.Items {
			if it.Id == fmt.Sprint(big) || it.Id == fmt.Sprint(small) {
				n++
				if it.Id != fmt.Sprint(big) {
					t.Errorf("%s surfaced folded shell %s", path, it.Id)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s 真人快打2 cards=%d total=%d, want 1", path, n, out.TotalRecordCount)
		}
	}
}

func TestMovieDualShellDetailVersions(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	big, small := buildDualRootMovie(t, f)

	// GetItem on the folded copy presents the canonical shell.
	detail, err := f.svc.GetItem(ctx, small, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != big {
		t.Fatalf("GetItem(small).ID=%d, want canonical %d", detail.ID, big)
	}

	// 8320 version picker data: both copies.
	vs, err := f.svc.Versions(ctx, detail)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]bool{}
	for _, v := range vs {
		ids[v.ID] = true
	}
	if !ids[big] || !ids[small] || len(vs) != 2 {
		t.Fatalf("Versions=%+v, want both copies", vs)
	}

	// Emby detail (either id) + PlaybackInfo: MediaSources
	// carry both copies, canonical first, each with its own
	// DirectStreamUrl so neither 115 nor 光鸭 is lost.
	for _, path := range []string{
		fmt.Sprintf("/Users/%d/Items/%d", f.userID, small),
		fmt.Sprintf("/Users/%d/Items/%d", f.userID, big),
		fmt.Sprintf("/Items/%d/PlaybackInfo", big),
		fmt.Sprintf("/Items/%d/PlaybackInfo", small),
	} {
		code, body, _ := f.get(t, path)
		if code != 200 {
			t.Fatalf("GET %s -> %d %s", path, code, body)
		}
		var out struct {
			Id           string
			MediaSources []struct {
				Id              string
				Name            string
				Size            int64
				DirectStreamUrl string
			}
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(path, "/Items/") && !strings.Contains(path, "PlaybackInfo") &&
			out.Id != fmt.Sprint(big) {
			t.Errorf("%s detail Id=%s, want canonical %d", path, out.Id, big)
		}
		if len(out.MediaSources) != 2 {
			t.Fatalf("%s MediaSources=%+v, want 2 versions", path, out.MediaSources)
		}
		if out.MediaSources[0].Id != fmt.Sprint(big) ||
			out.MediaSources[1].Id != fmt.Sprint(small) {
			t.Errorf("%s source order=%s,%s want canonical %d first",
				path, out.MediaSources[0].Id, out.MediaSources[1].Id, big)
		}
		for _, src := range out.MediaSources {
			if !strings.Contains(src.DirectStreamUrl, "/Videos/"+src.Id+"/stream") {
				t.Errorf("%s source %s DirectStreamUrl=%q", path, src.Id, src.DirectStreamUrl)
			}
		}
		if out.MediaSources[0].Size != 20_000_000_000 ||
			out.MediaSources[1].Size != 8_000_000_000 {
			t.Errorf("%s source sizes=%d,%d", path,
				out.MediaSources[0].Size, out.MediaSources[1].Size)
		}
	}
}

func TestMovieCanonicalRankingAndState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	rootA, _ := f.svc.AddRoot(ctx, f.libID, "/movie-rank-a")
	rootB, _ := f.svc.AddRoot(ctx, f.libID, "/movie-rank-b")

	// Locked small copy outranks the larger unlocked copy.
	locked := insertMovieShell(t, f, f.libID, rootA.ID, movieShellOpts{
		name: "绝命时钟", year: 2025, tmdbID: 777001,
		identityKey: "tmdb:movie:777001", poster: "/clock.jpg",
		locked: `["poster_path"]`,
		path:   "/a/绝命时钟.1080p.mkv.strm", source: "/CloudNAS/115open/clock.mkv",
		isStrm: true, probedSize: 5_000_000_000,
	})
	bigger := insertMovieShell(t, f, f.libID, rootB.ID, movieShellOpts{
		name: "绝命时钟", year: 2025, tmdbID: 777001,
		identityKey: "tmdb:movie:777001", poster: "/clock2.jpg",
		overview: "时钟。", locked: "[]",
		path: "/b/绝命时钟.2160p.mkv.strm", source: "/CloudNAS/光鸭云盘/clock.mkv",
		isStrm: true, probedSize: 30_000_000_000,
	})
	detail, err := f.svc.GetItem(ctx, bigger, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != locked {
		t.Fatalf("locked ranking: canonical=%d, want locked %d", detail.ID, locked)
	}

	// Unprobed STRMs (size 0 both): completeness, then low id.
	plain := insertMovieShell(t, f, f.libID, rootA.ID, movieShellOpts{
		name: "无探针片", year: 2024, tmdbID: 777002,
		identityKey: "tmdb:movie:777002", locked: "[]",
		path: "/a/plain.strm", source: "/CloudNAS/115open/plain.mkv", isStrm: true,
	})
	full := insertMovieShell(t, f, f.libID, rootB.ID, movieShellOpts{
		name: "无探针片", year: 2024, tmdbID: 777002,
		identityKey: "tmdb:movie:777002", poster: "/plain.jpg",
		overview: "简介。", locked: "[]",
		path: "/b/plain.strm", source: "/CloudNAS/光鸭云盘/plain.mkv", isStrm: true,
	})
	detail, err = f.svc.GetItem(ctx, plain, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != full {
		t.Fatalf("completeness ranking: canonical=%d, want fuller %d", detail.ID, full)
	}

	// Identity-less same-title copies never fold.
	n1 := insertMovieShell(t, f, f.libID, rootA.ID, movieShellOpts{
		name: "无身份片", locked: "[]", path: "/a/noid.mkv", fileSize: 100,
	})
	n2 := insertMovieShell(t, f, f.libID, rootB.ID, movieShellOpts{
		name: "无身份片", locked: "[]", path: "/b/noid.mkv", fileSize: 200,
	})
	zero := int64(0)
	items, _, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		LibraryID: f.libID, ParentID: &zero, Search: "无身份片",
		Types: []string{mediaserver.ItemMovie}, Limit: 100, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("identity-less copies folded: %+v (want %d and %d)", items, n1, n2)
	}

	// Play state earned on the folded copy surfaces on the
	// canonical card: resume position + favorite, and the
	// resume shelf lists the canonical card once.
	if _, err := f.store.Pool().Exec(ctx, `
INSERT INTO play_states(user_id,item_id,position_ticks,played,favorite,play_count,last_played_at)
VALUES($1,$2,30000000000,FALSE,TRUE,2,now())`, f.userID, bigger); err != nil {
		t.Fatal(err)
	}
	items, total, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		Resume: true, Types: []string{mediaserver.ItemMovie},
		Limit: 100, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, it := range items {
		if it.ID == locked || it.ID == bigger {
			found++
			if it.ID != locked || it.PositionTicks != 30000000000 || !it.Favorite {
				t.Errorf("resume card=%+v, want canonical with folded state", it)
			}
		}
	}
	if found != 1 {
		t.Fatalf("resume cards=%d total=%d items=%+v", found, total, items)
	}
	// Favorite filter is group-aware too.
	items, _, err = f.svc.ListItems(ctx, mediaserver.ItemFilter{
		Favorite: true, Types: []string{mediaserver.ItemMovie},
		Limit: 100, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	found = 0
	for _, it := range items {
		if it.ID == locked {
			found++
		}
		if it.ID == bigger {
			t.Errorf("folded shell in favorites: %+v", items)
		}
	}
	if found != 1 {
		t.Fatalf("favorite canonical cards=%d items=%+v", found, items)
	}
}
