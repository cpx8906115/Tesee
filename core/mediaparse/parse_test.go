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

func TestParseNameAnimeAnitomyPatterns(t *testing.T) {
	cases := []struct {
		in             string
		title          string
		season, ep, to int
		seasonSet      bool
	}{
		{"[LoliHouse] 肌肉魔法使-MASHLE- / Mashle - 02 [WebRip 1080p HEVC-10bit AAC].mkv", "肌肉魔法使-MASHLE- / Mashle", 1, 2, 0, false},
		{"[TaigaSubs]_Toradora!_(2008)_-_01v2_-_Tiger_and_Dragon_[1280x720_H.264_FLAC].mkv", "Toradora!", 1, 1, 0, false},
		{"【幻樱字幕组】【异世界舅舅 Isekai Ojisan】【01】【1080p】.mp4", "异世界舅舅 Isekai Ojisan", 1, 1, 0, false},
		{"Kuma Kuma Kuma Bear S02 - 02 [Baha][WEB-DL 1080p].mkv", "Kuma Kuma Kuma Bear", 2, 2, 0, true},
		{"無職轉生～到了異世界就拿出真本事 第二季 - 01 [1080P][Baha].mkv", "無職轉生～到了異世界就拿出真本事", 2, 1, 0, true},
		{"进击的巨人 第03話 [1080p].mkv", "进击的巨人", 1, 3, 0, false},
		{"某番剧 [第01-12话][720P][MP4].mp4", "某番剧", 1, 1, 12, false},
		{"某番剧 [01-12合集][WebRip 1080p].mkv", "某番剧", 1, 1, 12, false},
		{"某番剧 - 01-12 [1080p].mkv", "某番剧", 1, 1, 12, false},
		{"某番剧 #08 [1080p].mkv", "某番剧", 1, 8, 0, false},
		{"某番剧 2nd Season - 03 [1080p].mkv", "某番剧", 2, 3, 0, true},
		{"某番剧 Season II - 03 [1080p].mkv", "某番剧", 2, 3, 0, true},
		{"某番剧 SP01 [1080p].mkv", "某番剧", 0, 1, 0, true},
		{"某番剧 OVA02 [1080p].mkv", "某番剧", 0, 2, 0, true},
		{"某番剧 NCOP01 [1080p].mkv", "某番剧", 0, 1, 0, true},
		{"某番剧 第十二季 第1080集 [1080p].mkv", "某番剧", 12, 1080, 0, true},
	}
	for _, c := range cases {
		p := ParseName(c.in)
		if p.Title != c.title || !p.IsEpisode || p.Season != c.season || p.Episode != c.ep || p.EpisodeTo != c.to || p.SeasonSet != c.seasonSet {
			t.Errorf("ParseName(%q) = %+v, want title=%q s=%d(set=%v) e=%d to=%d", c.in, p, c.title, c.season, c.seasonSet, c.ep, c.to)
		}
	}
}

func TestParseNameAnimeGuards(t *testing.T) {
	for _, in := range []string{
		"[Group] The Matrix (1999) [1080p BluRay].mkv",
		"Movie Title - 2 (2019) [1080p].mkv",
		"Movie Title [2024][1080p].mkv",
		"Evangelion 1.11 [1080p].mkv",
		"某番剧 - 12.5 [1080p].mkv",
		"某番剧 - 1080p.mkv",
	} {
		if p := ParseName(in); p.IsEpisode {
			t.Errorf("ParseName(%q) = %+v, want not episode", in, p)
		}
	}
	if p := ParseName("[Group] The Matrix (1999) [1080p].mkv"); p.Title != "The Matrix" || p.Year != 1999 {
		t.Errorf("release group title = %+v", p)
	}
	for in, want := range map[string]int{"第二季": 2, "第十二季": 12, "2nd Season": 2, "Season II": 2} {
		if got := SeasonDirNo(in); got != want {
			t.Errorf("SeasonDirNo(%q)=%d want %d", in, got, want)
		}
	}
}

func TestParseNamePackTotalNotEpisode(t *testing.T) {
	for _, in := range []string{"某番剧 全12集 [1080p].mkv", "某番剧 更新至12集 [1080p].mkv", "某番剧 Season - 03 [1080p].mkv"} {
		p := ParseName(in)
		if in == "某番剧 Season - 03 [1080p].mkv" {
			if p.Season != 1 || p.Episode != 3 {
				t.Errorf("ParseName(%q)=%+v want s1e3", in, p)
			}
			continue
		}
		if p.IsEpisode {
			t.Errorf("ParseName(%q)=%+v want pack total, not episode", in, p)
		}
	}
}

func TestParseNameAnimeAnitomyMore(t *testing.T) {
	cases := []struct {
		in             string
		title          string
		season, ep, to int
		seasonSet      bool
	}{
		{"某番剧 第一话 [1080p].mkv", "某番剧", 1, 1, 0, false},
		{"某番剧 第十二集 [1080p].mkv", "某番剧", 1, 12, 0, false},
		{"某番剧 第2クール - 01 [1080p].mkv", "某番剧", 2, 1, 0, true},
		{"某番剧 2nd Cour - 01 [1080p].mkv", "某番剧", 2, 1, 0, true},
		{"某番剧 第2シーズン - 01.mkv", "某番剧", 2, 1, 0, true},
		{"某番剧 Part 2 - 01 [1080p].mkv", "某番剧", 2, 1, 0, true},
		{"某番剧 II - 01 [1080p].mkv", "某番剧", 2, 1, 0, true},
		{"某番剧 Ⅱ - 01 [1080p].mkv", "某番剧", 2, 1, 0, true},
		{"[LoliHouse] 某番剧 01 [WebRip 1080p].mkv", "某番剧", 1, 1, 0, false},
		{"【字幕组】某番剧 02【1080p】.mkv", "某番剧", 1, 2, 0, false},
		{"某番剧 OVA [1080p].mkv", "某番剧", 0, 1, 0, true},
		{"某番剧 SP [1080p].mkv", "某番剧", 0, 1, 0, true},
	}
	for _, c := range cases {
		p := ParseName(c.in)
		if p.Title != c.title || !p.IsEpisode || p.Season != c.season || p.Episode != c.ep || p.EpisodeTo != c.to || p.SeasonSet != c.seasonSet {
			t.Errorf("ParseName(%q) = %+v, want title=%q s=%d(set=%v) e=%d to=%d", c.in, p, c.title, c.season, c.seasonSet, c.ep, c.to)
		}
	}
	// Sequel forms without an episode marker stay movies, and a
	// bare trailing number without a release group is title text.
	for _, in := range []string{
		"Movie Part 2 (2024) [1080p].mkv",
		"Rocky II (1979) [1080p].mkv",
		"Apollo 13 [1080p].mkv",
		"某番剧 全十二集 [1080p].mkv",
	} {
		if p := ParseName(in); p.IsEpisode || p.SeasonSet {
			t.Errorf("ParseName(%q) = %+v, want not episode/season", in, p)
		}
	}
	for in, want := range map[string]int{"2nd Cour": 2, "第2クール": 2, "Part 2": 2, "第2シーズン": 2} {
		if got := SeasonDirNo(in); got != want {
			t.Errorf("SeasonDirNo(%q)=%d want %d", in, got, want)
		}
	}
}

func TestAudioFileAndNameParsing(t *testing.T) {
	for _, name := range []string{
		"a.mp3", "a.FLAC", "a.m4a", "a.m4b", "a.aac", "a.ogg",
		"a.opus", "a.wav", "a.ape", "a.wma",
	} {
		if !IsAudioFile(name) {
			t.Errorf("IsAudioFile(%q) = false", name)
		}
	}
	for _, name := range []string{"a.mkv", "a.strm", "a.jpg", "a.srt"} {
		if IsAudioFile(name) {
			t.Errorf("IsAudioFile(%q) = true", name)
		}
	}
	cases := []struct {
		in    string
		track int
		title string
	}{
		{"01. 晴天.flac", 1, "晴天"},
		{"01-晴天.mp3", 1, "晴天"},
		{"01_晴天.mp3", 1, "晴天"},
		{"01 晴天.mp3", 1, "晴天"},
		{"[03] 晴天.mp3", 3, "晴天"},
		{"第01章.m4b", 1, "第01章"},
		{"第1集 序章.mp3", 1, "序章"},
		{"第十二回.mp3", 12, "第十二回"},
		{"第100章 大结局.m4b", 100, "大结局"},
		{"晴天.mp3", 0, "晴天"},
		{"2024. 新年歌.mp3", 0, "2024. 新年歌"},
	}
	for _, c := range cases {
		track, title := ParseAudioName(c.in)
		if track != c.track || title != c.title {
			t.Errorf("ParseAudioName(%q) = %d/%q, want %d/%q",
				c.in, track, title, c.track, c.title)
		}
	}
	if got := ContainerOf("/cloud/歌.flac"); got != "flac" {
		t.Errorf("ContainerOf flac = %q", got)
	}
	if got := ContainerOf("https://x/y.m4b?token=1"); got != "m4b" {
		t.Errorf("ContainerOf m4b = %q", got)
	}
}
