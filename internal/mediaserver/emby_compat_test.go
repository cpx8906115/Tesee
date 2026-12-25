package mediaserver_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"testing"
)

// 2026-12-25 Emby compat round: /Genres /MusicGenres /Years
// /Studios /Artists aggregation, Similar, user Configuration,
// facet-Id filter round-trip, unauthenticated 401 (not 404).

type compatSeed struct {
	target, similarTop, similarSecond int64
	album                             int64
}

func insertCompatItem(t *testing.T, f *fixture, parentID int64,
	typ, name string, year int, genres string, rating float64) int64 {
	t.Helper()
	ctx := context.Background()
	var rootID int64
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT root_id FROM items WHERE id=$1`, f.movie.ID).Scan(&rootID); err != nil {
		t.Fatal(err)
	}
	var id int64
	err := f.store.Pool().QueryRow(ctx, `
INSERT INTO items (library_id, root_id, parent_id, type, name, year,
  genres, community_rating, path)
VALUES ($1,$2,NULLIF($3,0),$4,$5,$6,$7::jsonb,$8,$9) RETURNING id`,
		f.libID, rootID, parentID, typ, name, year, genres, rating,
		"/compat/"+typ+"/"+name).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func seedCompat(t *testing.T, f *fixture) compatSeed {
	t.Helper()
	// Fixture already has: 第一滴血3 (movie 1988 [动作]),
	// 远程片 (movie 2024, no genres), 金关 (series 2026 [剧情]).
	s := compatSeed{}
	s.target = insertCompatItem(t, f, 0, "movie", "目标片", 2020,
		`["动作","科幻"]`, 8)
	s.similarTop = insertCompatItem(t, f, 0, "movie", "双流派片", 2021,
		`["动作","科幻"]`, 7)
	s.similarSecond = insertCompatItem(t, f, 0, "movie", "单流派片", 2020,
		`["动作"]`, 9)
	missing := insertCompatItem(t, f, 0, "movie", "已失联片", 2019,
		`["恐怖"]`, 9)
	if _, err := f.store.Pool().Exec(context.Background(),
		`UPDATE items SET missing_rounds=1 WHERE id=$1`, missing); err != nil {
		t.Fatal(err)
	}
	s.album = insertCompatItem(t, f, 0, "album", "叶惠美", 2003,
		`["流行"]`, 0)
	insertCompatItem(t, f, s.album, "audio", "周杰伦 - 晴天", 2003, `[]`, 0)
	insertCompatItem(t, f, s.album, "audio", "周杰伦 - 稻香", 2008, `[]`, 0)
	insertCompatItem(t, f, s.album, "audio", "群星 - 合唱", 2003, `[]`, 0)
	album2 := insertCompatItem(t, f, 0, "album", "第二张专辑", 2004, `[]`, 0)
	insertCompatItem(t, f, album2, "audio", "林俊杰 - 江南", 2004, `[]`, 0)
	return s
}

func facetByName(items []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, it := range items {
		out[fmt.Sprint(it["Name"])] = it
	}
	return out
}

func TestEmbyCompatGenresYearsStudios(t *testing.T) {
	f := newFixture(t)
	seedCompat(t, f)

	// Genres: real aggregation, Id == Name, missing/music excluded.
	dto := auditDTO(t, f, "/Genres")
	items := auditItems(t, f, "/Genres")
	byName := facetByName(items)
	if dto["TotalRecordCount"] != float64(len(items)) {
		t.Fatalf("Genres total = %v, items %d", dto["TotalRecordCount"], len(items))
	}
	for name, want := range map[string]float64{"动作": 4, "科幻": 2, "剧情": 1} {
		g, ok := byName[name]
		if !ok || g["ChildCount"] != want || g["Id"] != name || g["Type"] != "Genre" {
			t.Fatalf("genre %s = %v, want ChildCount %v Id=Name Type=Genre", name, g, want)
		}
	}
	if _, ok := byName["恐怖"]; ok {
		t.Fatal("missing item's genre 恐怖 leaked into /Genres")
	}
	if _, ok := byName["流行"]; ok {
		t.Fatal("music genre 流行 leaked into film/TV /Genres")
	}
	// /emby dual mount answers identically.
	if got := auditDTO(t, f, "/emby/Genres"); got["TotalRecordCount"] != dto["TotalRecordCount"] {
		t.Fatalf("/emby/Genres total = %v, want %v", got["TotalRecordCount"], dto["TotalRecordCount"])
	}
	// ParentId scopes to the movie library (series 剧情 drops out).
	scoped := facetByName(auditItems(t, f,
		fmt.Sprintf("/Genres?ParentId=lib-%d", f.libID)))
	if _, ok := scoped["剧情"]; ok {
		t.Fatal("ParentId-scoped /Genres still contains series genre 剧情")
	}
	if _, ok := scoped["动作"]; !ok {
		t.Fatal("ParentId-scoped /Genres lost 动作")
	}
	// SearchTerm + paging keep the real total.
	found := auditItems(t, f, "/Genres?SearchTerm="+url.QueryEscape("科"))
	if len(found) != 1 || found[0]["Name"] != "科幻" {
		t.Fatalf("Genres SearchTerm=科 = %v", found)
	}
	page := auditDTO(t, f, "/Genres?Limit=1&StartIndex=1")
	if page["TotalRecordCount"] != dto["TotalRecordCount"] ||
		len(page["Items"].([]any)) != 1 || page["StartIndex"] != float64(1) {
		t.Fatalf("Genres paging = %v", page)
	}
	emptyPage := auditDTO(t, f, "/Genres?Limit=0")
	if len(emptyPage["Items"].([]any)) != 0 ||
		emptyPage["TotalRecordCount"] != dto["TotalRecordCount"] {
		t.Fatalf("Genres Limit=0 = %v", emptyPage)
	}

	// Years: newest first, real counts, Id is the year string.
	years := auditItems(t, f, "/Years")
	if len(years) == 0 || years[0]["Name"] != "2026" || years[0]["Type"] != "Year" {
		t.Fatalf("Years = %v, want 2026 first", years)
	}
	y2020 := facetByName(years)["2020"]
	if y2020 == nil || y2020["ChildCount"] != float64(2) || y2020["Id"] != "2020" {
		t.Fatalf("year 2020 = %v, want ChildCount 2", y2020)
	}
	asc := auditItems(t, f, "/Years?SortOrder=Ascending")
	if asc[0]["Name"] != "1988" {
		t.Fatalf("Years ascending first = %v, want 1988", asc[0])
	}

	// Studios: no studio data stored -> honest empty shape.
	studios := auditDTO(t, f, "/Studios")
	if studios["TotalRecordCount"] != float64(0) ||
		len(studios["Items"].([]any)) != 0 {
		t.Fatalf("Studios = %v, want empty", studios)
	}
	// A studio filter matches nothing, never the whole library.
	filtered := auditDTO(t, f, "/Items?StudioIds=whatever&IncludeItemTypes=Movie")
	if filtered["TotalRecordCount"] != float64(0) {
		t.Fatalf("StudioIds filter total = %v, want 0", filtered["TotalRecordCount"])
	}
}

func TestEmbyCompatMusicGenresArtistsAndFilterRoundTrip(t *testing.T) {
	f := newFixture(t)
	s := seedCompat(t, f)

	mg := facetByName(auditItems(t, f, "/MusicGenres"))
	if g := mg["流行"]; g == nil || g["Type"] != "MusicGenre" ||
		g["ChildCount"] != float64(1) {
		t.Fatalf("MusicGenres 流行 = %v", g)
	}
	if _, ok := mg["动作"]; ok {
		t.Fatal("film genre 动作 leaked into /MusicGenres")
	}

	artists := facetByName(auditItems(t, f, "/Artists"))
	zhou := artists["周杰伦"]
	if zhou == nil || zhou["Type"] != "MusicArtist" || zhou["Id"] != "周杰伦" ||
		zhou["AlbumCount"] != float64(1) || zhou["SongCount"] != float64(2) {
		t.Fatalf("artist 周杰伦 = %v", zhou)
	}
	if artists["林俊杰"] == nil {
		t.Fatal("artist 林俊杰 missing")
	}
	if _, ok := artists["群星"]; ok {
		t.Fatal("compilation pseudo-artist 群星 leaked into /Artists")
	}

	// Facet Ids round-trip into /Items filters.
	byGenre := auditDTO(t, f, "/Items?IncludeItemTypes=Movie&GenreIds="+
		url.QueryEscape("科幻"))
	if byGenre["TotalRecordCount"] != float64(2) {
		t.Fatalf("GenreIds=科幻 total = %v, want 2", byGenre["TotalRecordCount"])
	}
	byYear := auditDTO(t, f, "/Items?IncludeItemTypes=Movie&YearIds=2020")
	if byYear["TotalRecordCount"] != float64(2) {
		t.Fatalf("YearIds=2020 total = %v, want 2", byYear["TotalRecordCount"])
	}
	albums := auditItems(t, f, "/Items?IncludeItemTypes=MusicAlbum&ArtistIds="+
		url.QueryEscape("周杰伦"))
	if len(albums) != 1 || albums[0]["Id"] != fmt.Sprint(s.album) {
		t.Fatalf("ArtistIds albums = %v, want album %d", albums, s.album)
	}
	tracks := auditDTO(t, f, "/Items?IncludeItemTypes=Audio&ArtistIds="+
		url.QueryEscape("周杰伦"))
	if tracks["TotalRecordCount"] != float64(2) {
		t.Fatalf("ArtistIds tracks total = %v, want 2", tracks["TotalRecordCount"])
	}
}

func TestEmbyCompatSimilarAndConfiguration(t *testing.T) {
	f := newFixture(t)
	s := seedCompat(t, f)

	// Similar: genre overlap ranks 双流派片 first, 单流派片
	// second; the target itself never appears; Limit applies.
	items := auditItems(t, f, fmt.Sprintf("/Items/%d/Similar?Limit=7", s.target))
	if len(items) < 2 || items[0]["Id"] != fmt.Sprint(s.similarTop) ||
		items[1]["Id"] != fmt.Sprint(s.similarSecond) {
		t.Fatalf("Similar order = %v, want [%d %d ...]",
			items, s.similarTop, s.similarSecond)
	}
	for _, it := range items {
		if it["Id"] == fmt.Sprint(s.target) {
			t.Fatal("Similar contains the target itself")
		}
		if it["Type"] != "Movie" {
			t.Fatalf("Similar DTO type = %v, want Movie", it["Type"])
		}
	}
	one := auditItems(t, f, fmt.Sprintf("/Items/%d/Similar?Limit=1", s.target))
	if len(one) != 1 || one[0]["Id"] != fmt.Sprint(s.similarTop) {
		t.Fatalf("Similar Limit=1 = %v", one)
	}
	// User-scoped form answers the same ranking.
	userItems := auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items/%d/Similar?Limit=7", f.userID, s.target))
	if len(userItems) == 0 || userItems[0]["Id"] != fmt.Sprint(s.similarTop) {
		t.Fatalf("user Similar = %v", userItems)
	}
	if code, _, _ := f.get(t, "/Items/999999999/Similar"); code != 404 {
		t.Fatalf("Similar unknown id = %d, want 404", code)
	}

	// Configuration: standalone object, identical to the one
	// embedded in the user DTO.
	cfg := auditDTO(t, f, fmt.Sprintf("/Users/%d/Configuration", f.userID))
	for _, key := range []string{
		"PlayDefaultAudioTrack", "SubtitleLanguagePreference",
		"DisplayMissingEpisodes", "GroupedFolders", "SubtitleMode",
		"OrderedViews", "HidePlayedInLatest",
		"RememberSubtitleSelections", "EnableNextEpisodeAutoPlay",
	} {
		if _, ok := cfg[key]; !ok {
			t.Fatalf("Configuration missing %s: %v", key, cfg)
		}
	}
	user := auditDTO(t, f, fmt.Sprintf("/Users/%d", f.userID))
	if !reflect.DeepEqual(cfg, user["Configuration"]) {
		t.Fatalf("Configuration drifted from userDTO:\n%v\n%v",
			cfg, user["Configuration"])
	}
}

func TestEmbyCompatUnauthenticated401(t *testing.T) {
	f := newFixture(t)
	s := seedCompat(t, f)
	paths := []string{
		"/Genres", "/emby/Genres", "/MusicGenres", "/Years",
		"/Studios", "/Artists",
		fmt.Sprintf("/Items/%d/Similar", s.target),
		fmt.Sprintf("/emby/Items/%d/Similar", s.target),
		fmt.Sprintf("/Users/%d/Items/%d/Similar", f.userID, s.target),
		fmt.Sprintf("/Users/%d/Configuration", f.userID),
		fmt.Sprintf("/emby/Users/%d/Configuration", f.userID),
	}
	for _, path := range paths {
		resp, err := http.Get(f.admin.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("GET %s unauthenticated = %d, want 401 (not 404)",
				path, resp.StatusCode)
		}
	}
}
