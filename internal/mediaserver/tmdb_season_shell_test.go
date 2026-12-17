package mediaserver

import "testing"

// The 诛仙 shells: imported season packs named bare
// "Season 2"/"Season 3" with no poster must resolve to the
// show title + season number so they can inherit 诛仙's name
// and season poster.
func TestGenericSeasonShellNaming(t *testing.T) {
	for name, want := range map[string]int{"Season 2": 2, "Season 0": 0, "Season 12": 12} {
		if n, ok := genericSeasonNo(name); !ok || n != want {
			t.Errorf("genericSeasonNo(%q) = %d,%v want %d,true", name, n, ok, want)
		}
	}
	for _, name := range []string{"诛仙", "第 2 季", "Season", "Season Two", ""} {
		if _, ok := genericSeasonNo(name); ok {
			t.Errorf("genericSeasonNo(%q) unexpectedly generic", name)
		}
	}
	cases := []struct {
		path       string
		genericNo  int
		wantBase   string
		wantSeason int
	}{
		{"/media/115open/电视剧/国漫/诛仙/诛仙.2024.S02", 2, "诛仙", 2},
		{"/media/115open/电视剧/国漫/诛仙/诛仙.2025.S03", 3, "诛仙", 3},
		{"/media/光鸭云盘/剧集/太空堡垒卡拉狄加 (2003) {tmdb-71365}/Season 0", 0, "太空堡垒卡拉狄加", 0},
		{"/media/国漫/Season 5", 5, "国漫", 5},
	}
	for _, c := range cases {
		base, season := shellBaseTitle(c.path, c.genericNo)
		if base != c.wantBase || season != c.wantSeason {
			t.Errorf("shellBaseTitle(%q,%d) = %q,%d want %q,%d",
				c.path, c.genericNo, base, season, c.wantBase, c.wantSeason)
		}
	}
	if got := seasonDisplayName(2); got != "第 2 季" {
		t.Errorf("seasonDisplayName(2) = %q", got)
	}
	if got := seasonDisplayName(0); got != "特别篇" {
		t.Errorf("seasonDisplayName(0) = %q", got)
	}
}
