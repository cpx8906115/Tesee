package mediaparse

import "testing"

func TestParseName(t *testing.T) {
	cases := []struct {
		in      string
		title   string
		year    int
		season  int
		episode int
		tmdb    int64
		ep      bool
	}{
		{"第一滴血3 (1988) {tmdb-1370}.mkv", "第一滴血3", 1988, 0, 0, 1370, false},
		{"The.Matrix.1999.1080p.BluRay.x265.mkv", "The Matrix", 1999, 0, 0, 0, false},
		{"金关 S01E05 2160p.strm", "金关", 0, 1, 5, 0, true},
		{"依然的喜事 第2季 第19集.mkv", "依然的喜事", 0, 2, 19, 0, true},
		{"Show.Name.S02E03.WEB-DL.mkv", "Show Name", 0, 2, 3, 0, true},
		{"1917 (2019).mkv", "1917", 2019, 0, 0, 0, false},
		{"洛杉矶劫案 (2026) {tmdb-12345}", "洛杉矶劫案", 2026, 0, 0, 12345, false},
		{"Some Show E07.mkv", "Some Show", 0, 1, 7, 0, true},
		{"Person.of.Interest.S05.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-PrivateHD", "Person of Interest", 0, 5, 0, 0, false},
		{"Person of Interest S05", "Person of Interest", 0, 5, 0, 0, false},
		{"Some Show Season 3 1080p", "Some Show", 0, 3, 0, 0, false},
		{"紫川[tmdb-153869]", "紫川", 0, 0, 0, 153869, false},
	}
	for _, c := range cases {
		p := ParseName(c.in)
		if p.Title != c.title || p.Year != c.year || p.Season != c.season ||
			p.Episode != c.episode || p.TmdbID != c.tmdb || p.IsEpisode != c.ep {
			t.Errorf("ParseName(%q) = %+v, want title=%q year=%d s=%d e=%d tmdb=%d ep=%v",
				c.in, p, c.title, c.year, c.season, c.episode, c.tmdb, c.ep)
		}
	}
}

func TestSeasonDirNo(t *testing.T) {
	for in, want := range map[string]int{
		"Season 1": 1, "S01": 1, "第2季": 2, "season 12": 12,
		"金关": -1, "Season": -1, "Extras": -1,
	} {
		if got := SeasonDirNo(in); got != want {
			t.Errorf("SeasonDirNo(%q)=%d want %d", in, got, want)
		}
	}
}

func FuzzParseName(f *testing.F) {
	f.Add("金关 S01E05 2160p.strm")
	f.Add("The.Matrix.1999.1080p.mkv")
	f.Add("依然的喜事 第2季 第19集.mkv")
	f.Fuzz(func(t *testing.T, name string) {
		p := ParseName(name) // must never panic
		if p.Season < 0 || p.Episode < 0 || p.Year < 0 {
			t.Fatalf("negative field: %+v for %q", p, name)
		}
		_ = SeasonDirNo(name)
	})
}

func BenchmarkParseName(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = ParseName("依然的喜事 第2季 第19集 2160p WEB-DL.mkv")
	}
}

func TestParseNameBlindSpots(t *testing.T) {
	cases := []struct {
		in             string
		season, ep, to int
	}{
		{"吴邪私家笔记_S01E04.strm", 1, 4, 0},
		{"Show_E15_HDR.mkv", 1, 15, 0},
		{"Show EP37.mkv", 1, 37, 0},
		{"Episode 01.strm", 1, 1, 0},
		{"Show Episode11.mkv", 1, 11, 0},
		{"国漫 S01E1234.mkv", 1, 1234, 0},
		{"Show S01E01E02.mkv", 1, 1, 2},
		{"Show S01E03-E04.mkv", 1, 3, 4},
		{"Show E05-E06.mkv", 1, 5, 6},
		// Quality/year tails are not episode ranges (phantom eps).
		{"Show S01E01-720p.mkv", 1, 1, 0},
		{"Show S01E01-1080p.WEB-DL.mkv", 1, 1, 0},
		{"Show E01-2160p.mkv", 1, 1, 0},
		{"Show S01E01-2024.mkv", 1, 1, 0},
		{"Show S01E01-E12.mkv", 1, 1, 12},
		// 第N集 disagrees with SxxExx: SxxExx wins.
		{"醉梦.2026.S01E01.第12集.2160p.mkv", 1, 1, 0},
		{"依然的喜事 第2季 第19集.mkv", 2, 19, 0},
	}
	for _, c := range cases {
		p := ParseName(c.in)
		if !p.IsEpisode || p.Season != c.season || p.Episode != c.ep || p.EpisodeTo != c.to {
			t.Errorf("ParseName(%q) = %+v, want s=%d e=%d to=%d", c.in, p, c.season, c.ep, c.to)
		}
	}
}

func TestParseSeasonZeroSpecials(t *testing.T) {
	// Explicit S00 is specials, not Season 1 (诡秘之主 S00E18-20
	// were folded into S1 and counted as S1 episodes).
	p := ParseName("诡秘之主.S00E18.strm")
	if !p.IsEpisode || p.Season != 0 || !p.SeasonSet || p.Episode != 18 {
		t.Errorf("S00E18 = %+v, want season 0 set ep 18", p)
	}
	// No season marker still defaults to Season 1.
	p = ParseName("Some Show E07.mkv")
	if p.Season != 1 || p.SeasonSet {
		t.Errorf("E07 = %+v, want season 1 unset", p)
	}
	for in, want := range map[string]int{
		"Season 0": 0, "S00": 0, "第0季": 0,
		"Season 1": 1, "金关": -1, "Extras": -1,
	} {
		if got := SeasonDirNo(in); got != want {
			t.Errorf("SeasonDirNo(%q)=%d want %d", in, got, want)
		}
	}
}
