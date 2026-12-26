package mediaserver

import "testing"

// Search identity comes from the path, not the stored name/year:
// a wrong scrape already in it.Name must not steer the next
// search back to the same wrong match.
func TestScrapeIdentityPathFirst(t *testing.T) {
	cases := []struct {
		name       string
		it         *Item
		wantSearch string
		wantYear   int
		wantSeason int
		wantPath   string
		wantPathYr int
	}{
		{
			name: "movie file beats wrong stored name",
			it: &Item{Name: "完全不同的片", Year: 2008,
				Path: "/media/movies/第一滴血3 (1988).mkv"},
			wantSearch: "第一滴血3", wantYear: 1988, wantSeason: -1,
			wantPath: "第一滴血3", wantPathYr: 1988,
		},
		{
			name: "season pack dir",
			it: &Item{Name: "Season 2", Year: 0,
				Path: "/media/国漫/诛仙/诛仙.2024.S02"},
			wantSearch: "诛仙", wantYear: 2024, wantSeason: 2,
			wantPath: "诛仙", wantPathYr: 2024,
		},
		{
			name: "bare season dir under hinted show dir",
			it: &Item{Name: "Season 0", Year: 0,
				Path: "/media/剧集/太空堡垒卡拉狄加 (2003) {tmdb-71365}/Season 0"},
			wantSearch: "太空堡垒卡拉狄加", wantYear: 2003, wantSeason: 0,
			wantPath: "太空堡垒卡拉狄加", wantPathYr: 2003,
		},
		{
			// Category parent must not override a real stored
			// name, and yields no trustworthy path title.
			name: "category parent not trusted",
			it: &Item{Name: "某部剧", Year: 2021,
				Path: "/media/国漫/Season 5"},
			wantSearch: "某部剧", wantYear: 2021, wantSeason: 5,
			wantPath: "", wantPathYr: 0,
		},
		{
			name: "parenthetical qualifier stripped",
			it: &Item{Name: "凡人修仙传（真人版）", Year: 2025,
				Path: "/media/电视剧/凡人修仙传（真人版） (2025)"},
			wantSearch: "凡人修仙传", wantYear: 2025, wantSeason: -1,
			wantPath: "凡人修仙传", wantPathYr: 2025,
		},
		{
			// Path title without a path year must not borrow
			// the stored (possibly wrong-scraped) year.
			name: "path title no year ignores stored year",
			it: &Item{Name: "错刮名", Year: 2008,
				Path: "/media/movies/第一滴血3.mkv"},
			wantSearch: "第一滴血3", wantYear: 0, wantSeason: -1,
			wantPath: "第一滴血3", wantPathYr: 0,
		},
		{
			name: "folder year repeats title",
			it: &Item{Name: "错刮名", Year: 1999,
				Path: "/media/movies/示例电影 (2020)/示例电影.mkv"},
			wantSearch: "示例电影", wantYear: 2020, wantSeason: -1,
			wantPath: "示例电影", wantPathYr: 2020,
		},
	}
	for _, c := range cases {
		id := scrapeIdentityOf(c.it)
		if id.searchName != c.wantSearch || id.searchYear != c.wantYear ||
			id.season != c.wantSeason || id.pathTitle != c.wantPath ||
			id.pathYear != c.wantPathYr {
			t.Errorf("%s: identity = %+v, want search=%q year=%d season=%d path=%q pathYear=%d",
				c.name, id, c.wantSearch, c.wantYear, c.wantSeason,
				c.wantPath, c.wantPathYr)
		}
	}
}

// Same-name candidates within the ambiguity margin must not be
// settled by result order; a year-matching best clearly ahead
// of a wrong-year runner-up still applies, and duplicate rows
// of the same id are not ambiguity.
func TestPickSearchMatchAmbiguity(t *testing.T) {
	id := scrapeIdentity{searchName: "射雕英雄传", searchYear: 0, season: -1}
	sameName := []tmdbSearchResult{
		{ID: 1, Name: "射雕英雄传", FirstAirDate: "1983-02-21"},
		{ID: 2, Name: "射雕英雄传", FirstAirDate: "2017-01-09"},
	}
	if _, _, _, _, amb := pickSearchMatch("tv", id, sameName); !amb {
		t.Error("same-name tv candidates without year should be ambiguous")
	}
	// Year known: best matches, runner-up is the wrong-year
	// remake — clear margin, order must not matter.
	id.searchYear = 2017
	best, _, bestConf, runnerUpConf, amb := pickSearchMatch("tv", id, sameName)
	if amb || best != 1 || bestConf <= runnerUpConf {
		t.Errorf("year-decided pick best=%d conf=%v runner=%v amb=%v",
			best, bestConf, runnerUpConf, amb)
	}
	// Movie exact title with a >1 year clash is below threshold
	// on its own, so it cannot make the year match ambiguous.
	movieID := scrapeIdentity{searchName: "第一滴血3", searchYear: 1988, season: -1}
	movies := []tmdbSearchResult{
		{ID: 10, Title: "第一滴血3", ReleaseDate: "2008-01-01"},
		{ID: 11, Title: "第一滴血3", ReleaseDate: "1988-05-25"},
	}
	best, _, _, _, amb = pickSearchMatch("movie", movieID, movies)
	if amb || best != 1 {
		t.Errorf("movie year pick best=%d amb=%v, want 1,false", best, amb)
	}
	// Duplicate rows of one id: not ambiguity.
	dup := []tmdbSearchResult{
		{ID: 11, Title: "第一滴血3", ReleaseDate: "1988-05-25"},
		{ID: 11, Title: "第一滴血3", ReleaseDate: "1988-05-25"},
	}
	if _, _, _, _, amb := pickSearchMatch("movie", movieID, dup); amb {
		t.Error("same-id duplicates must not be ambiguous")
	}
	// No results / all below threshold: no best to apply.
	if best, _, _, _, amb := pickSearchMatch("movie", movieID, nil); best != -1 || amb {
		t.Errorf("empty results best=%d amb=%v", best, amb)
	}
	weak := []tmdbSearchResult{{ID: 12, Title: "金关大冒险传奇", ReleaseDate: "1988-01-01"}}
	weakID := scrapeIdentity{searchName: "金关", searchYear: 1988, season: -1}
	if _, _, conf, _, _ := pickSearchMatch("movie", weakID, weak); conf >= scrapeApplyThreshold {
		t.Errorf("weak substring conf=%v, want below threshold", conf)
	}
}

// Identity invariant (0.10.63): an explicit {tmdb-…} hint is
// refused only by a >1 year clash; title similarity —
// translated, alias, or plain unrelated — never vetoes it.
func TestHintYearMismatch(t *testing.T) {
	movie := scrapeIdentity{pathTitle: "第一滴血3", pathYear: 1988, season: -1}
	if !hintYearMismatch("movie", movie,
		&TMDBMeta{Title: "完全不同的片", OriginalName: "Something Else", Year: 2008}) {
		t.Error("year clash should mismatch")
	}
	if hintYearMismatch("movie", movie,
		&TMDBMeta{Title: "第一滴血3", OriginalName: "Rambo III", Year: 1988}) {
		t.Error("matching hint must pass")
	}
	// Translated folder title, exact year: direct （完美世界
	// "Perfect World {tmdb-124003}" regression).
	perfect := scrapeIdentity{pathTitle: "Perfect World", pathYear: 2021, season: 1, seasonSet: true}
	if hintYearMismatch("tv", perfect,
		&TMDBMeta{Title: "完美世界", OriginalName: "完美世界", Year: 2021}) {
		t.Error("translated title + exact year must pass")
	}
	// Same-script alias, exact year: also direct （新聊斋
	// "Liao Zhai {tmdb-48774}").
	liaozhai := scrapeIdentity{pathTitle: "Liao Zhai", pathYear: 2025, season: -1}
	if hintYearMismatch("tv", liaozhai,
		&TMDBMeta{Title: "新聊斋", OriginalName: "新聊斋", Year: 2025}) {
		t.Error("alias title + exact year must pass")
	}
	// Unrelated title but year within ±1: title never vetoes.
	if hintYearMismatch("movie", movie,
		&TMDBMeta{Title: "毫不相干", Year: 1989}) {
		t.Error("title similarity must not veto an explicit hint")
	}
	// No path year: nothing to judge, never block.
	noYear := scrapeIdentity{pathTitle: "第一滴血3", season: -1}
	if hintYearMismatch("movie", noYear,
		&TMDBMeta{Title: "完全不同的片", Year: 2008}) {
		t.Error("missing path year must not block")
	}
	// TV season-pack path: year is the season's, exempt.
	seasonPack := scrapeIdentity{pathTitle: "Sousou no Frieren", pathYear: 2026,
		season: 2, seasonSet: true}
	if hintYearMismatch("tv", seasonPack,
		&TMDBMeta{Title: "葬送的芙莉莲", OriginalName: "葬送のフリーレン", Year: 2023}) {
		t.Error("tv season year must not block")
	}
	// TV show dir without a season marker: year is first-air,
	// so a clash blocks even with a matching title.
	showDir := scrapeIdentity{pathTitle: "某部剧", pathYear: 2024, season: -1}
	if !hintYearMismatch("tv", showDir,
		&TMDBMeta{Title: "某部剧", Year: 2010}) {
		t.Error("tv show-dir year clash should mismatch")
	}
}
