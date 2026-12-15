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
		"金关": 0, "Season": 0, "Extras": 0,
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
