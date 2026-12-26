package archiveexec

import (
	"context"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// Identity-invariant regression corpus (0.10.63): the four
// production mis-scrapes that motivated it — 完美世界
// (translated pack + hint vetoed by title similarity), 遮天
// (season-year episodes), 新聊斋 (alias pack + hint), 黑盒子
// (same-title candidates decided by country, or left pending).

func TestCorpusPerfectWorldHintDirect(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/124003": {ID: 124003, Title: "完美世界", OriginalTitle: "完美世界",
			Year: 2021, MediaType: "tv", GenreIDs: []int{16},
			OriginCountry: []string{"CN"}},
		// The 2000 British namesake search used to pick.
		"tv/7120": {ID: 7120, Title: "Perfect World", Year: 2000,
			MediaType: "tv", OriginCountry: []string{"GB"}},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Perfect World (2021) {tmdb-124003}/Season 1/Perfect World.2021.S01E94.2160p.mkv")
	expectMatch(t, out, 124003)
	if out.Confidence != 1.0 {
		t.Fatalf("完美世界 hint conf = %v note=%s", out.Confidence, out.Recognition.Note)
	}
	// Wrong year (file predates the series): hint refused.
	out = NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Perfect World (2019) {tmdb-124003}/Season 1/Perfect World.2019.S01E94.mkv")
	expectUnmatched(t, out, "未直达")
	// No hint, English title, 2021: the 2000 namesake is
	// year-vetoed and the CN work wins on title/year/type.
	fake.byTitle = map[string][]mediaserver.TMDBCandidate{
		"Perfect World": {
			{ID: 7120, Title: "Perfect World", Year: 2000, MediaType: "tv",
				OriginCountry: []string{"GB"}, Popularity: 99},
			{ID: 124003, Title: "完美世界", OriginalTitle: "Perfect World",
				Year: 2021, MediaType: "tv", OriginCountry: []string{"CN"}},
		},
	}
	out = NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Perfect World 2021 S01E94.mkv")
	expectMatch(t, out, 124003)
}

func TestCorpusLiaoZhaiHintDirect(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/48774": {ID: 48774, Title: "新聊斋", OriginalTitle: "新聊斋",
			Year: 2025, MediaType: "tv", OriginCountry: []string{"CN"}},
	}}
	// Alias (pinyin) pack title + hint + exact year: direct,
	// title similarity is not consulted.
	out := NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Liao Zhai (2025) {tmdb-48774}/Season 1/Liao.Zhai.2025.S01E01.mkv")
	expectMatch(t, out, 48774)
	if out.Confidence != 1.0 {
		t.Fatalf("新聊斋 hint conf = %v note=%s", out.Confidence, out.Recognition.Note)
	}
	// Year clash refuses the hint.
	out = NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Liao Zhai (2020) {tmdb-48774}/Season 1/Liao.Zhai.2020.S01E01.mkv")
	expectUnmatched(t, out, "未直达")
}

func TestCorpusZhetianSeasonYearHint(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/888": {ID: 888, Title: "遮天", Year: 2023, MediaType: "tv",
			OriginCountry: []string{"CN"}},
	}}
	// 2026 episode of the 2023 series, alias title: season
	// year + explicit hint direct-matches.
	out := NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Shrouding The Heavens 2026 S01E195 {tmdb-888}.mkv")
	expectMatch(t, out, 888)
}

// 黑盒子： same title/year/type candidates — country decides
// when exactly one is CN/TW/HK under a CJK title; otherwise
// the file stays unmatched （待处理） instead of guessing.
func TestCorpusBlackBoxCountryTiebreak(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"黑盒子": {
			{ID: 1, Title: "黑盒子", Year: 2024, MediaType: "tv",
				OriginCountry: []string{"GB"}, Popularity: 99},
			{ID: 2, Title: "黑盒子", Year: 2024, MediaType: "tv",
				OriginCountry: []string{"CN"}, Popularity: 1},
		},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/黑盒子 2024 S01E01.mkv")
	expectMatch(t, out, 2)

	// Both CN: country cannot decide -> ambiguous, pending.
	fake.byTitle["黑盒子"][0].OriginCountry = []string{"CN"}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/黑盒子 2024 S01E01.mkv")
	expectUnmatched(t, out, "歧义")

	// Triple validation: year leg vetoes the same-title
	// candidate from another year; type leg vetoes the movie.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"黑盒子": {
			{ID: 3, Title: "黑盒子", Year: 2030, MediaType: "tv",
				OriginCountry: []string{"CN"}},
			{ID: 4, Title: "黑盒子", Year: 2024, MediaType: "movie",
				OriginCountry: []string{"CN"}},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/黑盒子 2024 S01E01.mkv")
	expectUnmatched(t, out, "")
}
