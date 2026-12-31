package archiveexec

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// recognizeFakeTMDB keys details by namespace ("tv/101") so id
// collisions across tv/movie — the hint mis-scrape root cause —
// are representable. Search returns byTitle[title], or
// byTitle["*"] when set (parsed-title shape independent).
type recognizeFakeTMDB struct {
	byTitle     map[string][]mediaserver.TMDBCandidate
	byKey       map[string]mediaserver.TMDBCandidate
	detailCalls []string
	searchErr   error
}

func (f *recognizeFakeTMDB) SearchCandidates(_ context.Context, mediaType, title string, _ int) ([]mediaserver.TMDBCandidate, error) {
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	src := f.byTitle[title]
	if star, ok := f.byTitle["*"]; ok {
		src = star
	}
	var out []mediaserver.TMDBCandidate
	for _, c := range src {
		if c.MediaType == mediaType {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *recognizeFakeTMDB) CandidateDetails(_ context.Context, mediaType string, id int64) (*mediaserver.TMDBCandidate, error) {
	key := mediaType + "/" + strconv.FormatInt(id, 10)
	f.detailCalls = append(f.detailCalls, key)
	if c, ok := f.byKey[key]; ok {
		return &c, nil
	}
	return nil, errNotFound
}

var errNotFound = errors.New("not found")

func expectMatch(t *testing.T, out Outcome, id int64) {
	t.Helper()
	if out.Recognition.Match == nil || out.Recognition.Match.ID != id {
		t.Fatalf("match = %+v, want id %d (parsed=%+v note=%s conf=%.2f)",
			out.Recognition.Match, id, out.Parsed, out.Recognition.Note, out.Confidence)
	}
}

func expectUnmatched(t *testing.T, out Outcome, noteSub string) {
	t.Helper()
	if out.Recognition.Match != nil {
		t.Fatalf("match = %+v, want unmatched (parsed=%+v note=%s)",
			out.Recognition.Match, out.Parsed, out.Recognition.Note)
	}
	if noteSub != "" && !strings.Contains(out.Recognition.Note, noteSub) {
		t.Fatalf("note = %q, want substring %q", out.Recognition.Note, noteSub)
	}
}

// A {tmdb-id} hint without type resolves in exactly one
// namespace, decided by IsEpisode — never tv-first, since the
// same id exists as an unrelated entry in the other namespace.
func TestHintNamespaceByEpisode(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/555":    {ID: 555, Title: "完全无关的剧", Year: 2023, MediaType: "tv"},
		"movie/555": {ID: 555, Title: "示例电影", Year: 2023, MediaType: "movie"},
		"tv/556":    {ID: 556, Title: "示例剧", Year: 2024, MediaType: "tv"},
		"movie/556": {ID: 556, Title: "完全无关的电影", Year: 2024, MediaType: "movie"},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/示例电影 (2023) {tmdb-555}.mkv")
	expectMatch(t, out, 555)
	if out.Recognition.Match.MediaType != "movie" || out.Confidence != 1.0 {
		t.Fatalf("movie hint = %+v conf=%v", out.Recognition.Match, out.Confidence)
	}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S01E05 {tmdb-556}.mkv")
	expectMatch(t, out, 556)
	if out.Recognition.Match.MediaType != "tv" || out.Confidence != 1.0 {
		t.Fatalf("tv hint = %+v conf=%v", out.Recognition.Match, out.Confidence)
	}
	// Season pack (season marker, no episode) is tv structure.
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S02 {tmdb-556}.mkv")
	expectMatch(t, out, 556)
	if out.Recognition.Match.MediaType != "tv" {
		t.Fatalf("season-pack hint = %+v", out.Recognition.Match)
	}
}

// Identity invariant (0.10.63): a hint whose candidate
// disagrees on year (or type) must not direct-match, but title
// disagreement with a compatible year never vetoes the
// explicit identity.
func TestHintValidationRejectsMismatch(t *testing.T) {
	ctx := context.Background()

	// Title mismatch + exact year -> hint direct-matches
	// (translated/alias release titles carry hints).
	fake := &recognizeFakeTMDB{
		byKey: map[string]mediaserver.TMDBCandidate{
			"movie/999": {ID: 999, Title: "毫不相干", Year: 2023, MediaType: "movie"},
		},
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"示例电影": {{ID: 202, Title: "示例电影", Year: 2023, MediaType: "movie"}},
		},
	}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/示例电影 (2023) {tmdb-999}.mkv")
	expectMatch(t, out, 999)
	if out.Confidence != 1.0 {
		t.Fatalf("hint direct conf = %v note=%s", out.Confidence, out.Recognition.Note)
	}

	// Yearless path + unrelated title -> no direct match
	// (title floor still guards the no-year case).
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例电影 {tmdb-999}.mkv")
	if out.Recognition.Match != nil && out.Recognition.Match.ID == 999 {
		t.Fatalf("yearless unrelated hint direct-matched: %+v", out.Recognition.Match)
	}

	// Year mismatch (remake namesake) -> search picks by year.
	fake = &recognizeFakeTMDB{
		byKey: map[string]mediaserver.TMDBCandidate{
			"movie/1": {ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie"},
		},
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"重拍片": {
				{ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie", Popularity: 99},
				{ID: 2, Title: "重拍片", Year: 2024, MediaType: "movie", Popularity: 1},
			},
		},
	}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/重拍片 (2024) {tmdb-1}.mkv")
	expectMatch(t, out, 2)

	// Explicit type= restricts the namespace: no tv fallback
	// when the movie entry does not exist.
	fake = &recognizeFakeTMDB{
		byKey: map[string]mediaserver.TMDBCandidate{
			"tv/777": {ID: 777, Title: "示例剧", Year: 2024, MediaType: "tv"},
		},
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"示例剧": {{ID: 101, Title: "示例剧", Year: 2024, MediaType: "tv"}},
		},
	}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S01E05 {[tmdbid=777;type=movie]}.mkv")
	expectMatch(t, out, 101)
	if len(fake.detailCalls) != 1 || fake.detailCalls[0] != "movie/777" {
		t.Fatalf("detailCalls = %v, want only [movie/777]", fake.detailCalls)
	}
}

// Normal hint hits must not regress: TV season year, English
// original title, bilingual CJK+English release title.
func TestHintNormalHits(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/888":       {ID: 888, Title: "遮天", Year: 2023, MediaType: "tv"},
		"movie/157336": {ID: 157336, Title: "星际穿越", OriginalTitle: "Interstellar", Year: 2014, MediaType: "movie"},
	}}
	// 遮天 season year: 2026 episode of a 2023 series.
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/遮天 2026 S01E194 {tmdb-888}.mkv")
	expectMatch(t, out, 888)
	if out.Confidence != 1.0 {
		t.Fatalf("遮天 hint conf = %v note=%s", out.Confidence, out.Recognition.Note)
	}
	// Bilingual tail validates against the CJK title.
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/遮天 Shrounding The Heavens S01E194 {tmdb-888}.mkv")
	expectMatch(t, out, 888)
	// English original title.
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/Interstellar (2014) {tmdb-157336}.mkv")
	expectMatch(t, out, 157336)
}

// Translated release title with an explicit hint: "Perfect
// World (2021) {tmdb-124003}" is 《完美世界》 — cross-script
// similarity is ~0, and rejecting the hint let search archive
// it as the 2000 British namesake (tmdb-7120) into 欧美剧
// (2026-12-26). Exact year + script mismatch direct-matches;
// a year mismatch still rejects.
func TestHintTranslatedTitle(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/124003": {ID: 124003, Title: "完美世界", OriginalTitle: "完美世界",
			Year: 2021, MediaType: "tv", GenreIDs: []int{16},
			OriginCountry: []string{"CN"}},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Perfect World (2021) {tmdb-124003}/Season 1/Perfect World.2021.S01E94.2160p.mkv")
	expectMatch(t, out, 124003)
	if out.Confidence != 1.0 {
		t.Fatalf("translated hint conf = %v note=%s", out.Confidence, out.Recognition.Note)
	}
	// Same path, wrong year: no direct match.
	out = NewRecognizer(fake, 0).Recognize(ctx,
		"/x/Perfect World (2019) {tmdb-124003}/Season 1/Perfect World.2019.S01E94.mkv")
	expectUnmatched(t, out, "未直达")
}

// LocalLookup direct hits are year/type validated: a same-title
// remake in the library must not capture the new file, while
// the TV season-year case still direct-matches.
func TestLocalLookupYearValidation(t *testing.T) {
	ctx := context.Background()

	fake := &recognizeFakeTMDB{
		byKey: map[string]mediaserver.TMDBCandidate{
			"movie/1": {ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie"},
		},
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"重拍片": {
				{ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie", Popularity: 99},
				{ID: 2, Title: "重拍片", Year: 2024, MediaType: "movie", Popularity: 1},
			},
		},
	}
	r := NewRecognizer(fake, 0)
	r.LocalLookup = func(_ context.Context, title string, episode bool, _ int) (int64, string, bool) {
		if title == "重拍片" && !episode {
			return 1, "movie", true
		}
		return 0, "", false
	}
	out := r.Recognize(ctx, "/x/重拍片 (2024).mkv")
	expectMatch(t, out, 2)
	if !strings.Contains(out.Recognition.Note, "本地同名") {
		t.Fatalf("note = %q, want local rejection recorded", out.Recognition.Note)
	}

	// 遮天 season year local direct hit (no regression).
	fake = &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/888": {ID: 888, Title: "遮天", Year: 2023, MediaType: "tv"},
	}}
	r = NewRecognizer(fake, 0)
	r.LocalLookup = func(_ context.Context, title string, episode bool, _ int) (int64, string, bool) {
		if title == "遮天" && episode {
			return 888, "tv", true
		}
		return 0, "", false
	}
	out = r.Recognize(ctx, "/x/遮天 2026 S01E194.mkv")
	expectMatch(t, out, 888)
	if out.Confidence != 1.0 {
		t.Fatalf("遮天 local conf = %v note=%s", out.Confidence, out.Recognition.Note)
	}

	// Same-year local movie direct hit (no regression).
	fake = &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"movie/202": {ID: 202, Title: "示例电影", Year: 2023, MediaType: "movie"},
	}}
	r = NewRecognizer(fake, 0)
	r.LocalLookup = func(_ context.Context, title string, episode bool, _ int) (int64, string, bool) {
		return 202, "movie", true
	}
	out = r.Recognize(ctx, "/x/示例电影 (2023).mkv")
	expectMatch(t, out, 202)
	if out.Confidence != 1.0 {
		t.Fatalf("local movie conf = %v", out.Confidence)
	}
}

// Hard year veto in search scoring, with the TV season-year
// exception and ±1 tolerance preserved.
func TestSearchYearVeto(t *testing.T) {
	ctx := context.Background()

	// Exact-title movie years off: vetoed (was 0.80, over the
	// 0.6 threshold, before).
	fake := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"重拍片": {{ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie", Popularity: 99}},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/重拍片 (2024).mkv")
	expectUnmatched(t, out, "年份不合")

	// First-season pack years off: vetoed (no season-year
	// exception for S01 non-episode).
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"示例剧": {{ID: 101, Title: "示例剧", Year: 2023, MediaType: "tv"}},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S01 2026.mkv")
	expectUnmatched(t, out, "年份不合")

	// Episode predating the series: vetoed.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"示例剧": {{ID: 101, Title: "示例剧", Year: 2024, MediaType: "tv"}},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 2020 S01E01.mkv")
	expectUnmatched(t, out, "年份不合")

	// 遮天 season year: episode wins over the movie namesake.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"遮天": {
			{ID: 888, Title: "遮天", Year: 2023, MediaType: "tv", Popularity: 1},
			{ID: 999, Title: "遮天剧场版", Year: 2023, MediaType: "movie", Popularity: 99},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/遮天 2026 S01E194.mkv")
	expectMatch(t, out, 888)

	// S02 season pack with season year: allowed.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"示例剧": {{ID: 101, Title: "示例剧", Year: 2023, MediaType: "tv"}},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S02 2026.mkv")
	expectMatch(t, out, 101)

	// Season pack vs same-title movie from the season year:
	// the movie namesake is type-vetoed, the series wins.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"示例剧": {
			{ID: 101, Title: "示例剧", Year: 2023, MediaType: "tv", Popularity: 1},
			{ID: 202, Title: "示例剧", Year: 2026, MediaType: "movie", Popularity: 99},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S02 2026.mkv")
	expectMatch(t, out, 101)

	// Movie year off by one (festival vs release): allowed.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"示例电影": {{ID: 202, Title: "示例电影", Year: 2023, MediaType: "movie"}},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/示例电影 (2024).mkv")
	expectMatch(t, out, 202)
}

// Near-tied distinct candidates are ambiguous and stay
// unmatched; popularity never decides. Clear evidence (year,
// type, exact-vs-containment) still decides.
func TestPickBestAmbiguity(t *testing.T) {
	ctx := context.Background()

	// Same title/year, tv vs movie, no episode marker.
	fake := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"同名片": {
			{ID: 1, Title: "同名片", Year: 2024, MediaType: "movie", Popularity: 99},
			{ID: 2, Title: "同名片", Year: 2024, MediaType: "tv", Popularity: 1},
		},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/同名片 (2024).mkv")
	expectUnmatched(t, out, "歧义")

	// Same title/year, two movies: popularity must not pick.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"同名片": {
			{ID: 1, Title: "同名片", Year: 2024, MediaType: "movie", Popularity: 99},
			{ID: 2, Title: "同名片", Year: 2024, MediaType: "movie", Popularity: 1},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/同名片 (2024).mkv")
	expectUnmatched(t, out, "歧义")

	// Year evidence decides between remakes.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"重拍片": {
			{ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie", Popularity: 99},
			{ID: 2, Title: "重拍片", Year: 2024, MediaType: "movie", Popularity: 1},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/重拍片 (2024).mkv")
	expectMatch(t, out, 2)

	// Episode marker decides tv vs movie namesake.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"同名剧": {
			{ID: 1, Title: "同名剧", Year: 2024, MediaType: "movie", Popularity: 99},
			{ID: 2, Title: "同名剧", Year: 2024, MediaType: "tv", Popularity: 1},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/同名剧 2024 S01E01.mkv")
	expectMatch(t, out, 2)

	// Exact title beats sequel-containment candidate clearly.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"三体": {
			{ID: 1, Title: "三体", Year: 2023, MediaType: "tv", Popularity: 1},
			{ID: 2, Title: "三体：地球往事", Year: 2023, MediaType: "tv", Popularity: 99},
		},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/三体 2023 S01E01.mkv")
	expectMatch(t, out, 1)
}

// Containment scaling at search level: a short title whose
// only candidate is a long sequel/subtitle title no longer
// clears the threshold on containment alone; bilingual and
// English-original normal hits still match.
func TestContainmentAndNormalSearchHits(t *testing.T) {
	ctx := context.Background()

	fake := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"三体": {{ID: 2, Title: "三体：地球往事", Year: 2023, MediaType: "tv", Popularity: 99}},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/三体 S01E01.mkv")
	expectUnmatched(t, out, "未达置信阈值")

	star := map[string][]mediaserver.TMDBCandidate{
		"*": {{ID: 157336, Title: "星际穿越", OriginalTitle: "Interstellar", Year: 2014, MediaType: "movie"}},
	}
	out = NewRecognizer(&recognizeFakeTMDB{byTitle: star}, 0).
		Recognize(ctx, "/x/星际穿越 Interstellar (2014).mkv")
	expectMatch(t, out, 157336)

	out = NewRecognizer(&recognizeFakeTMDB{byTitle: star}, 0).
		Recognize(ctx, "/x/Interstellar (2014).mkv")
	expectMatch(t, out, 157336)

	// Chinese exact title, normal hit.
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"繁花": {{ID: 7, Title: "繁花", Year: 2023, MediaType: "tv"}},
	}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/繁花 2023 S01E01.mkv")
	expectMatch(t, out, 7)
}

func TestScoreCandidateVeto(t *testing.T) {
	movie := mediaserver.TMDBCandidate{ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie"}
	if got := scoreCandidate(movie, mediaserver.Parsed{Title: "重拍片", Year: 2024}); got != 0 {
		t.Fatalf("vetoed movie score = %v, want 0", got)
	}
	tv := mediaserver.TMDBCandidate{ID: 888, Title: "遮天", Year: 2023, MediaType: "tv"}
	got := scoreCandidate(tv, mediaserver.Parsed{
		Title: "遮天", Year: 2026, Season: 1, Episode: 194, IsEpisode: true})
	if got < 0.79 || got > 0.81 {
		t.Fatalf("遮天 season-year score = %v, want ~0.80", got)
	}
}

// Fixed-mapping tasks (garbled TOKEN-subscription dir + numeric
// filenames): the pinned work wins, episode from the bare
// number, season from the "-S01" parent; no search/AI involved.
func TestRecognizeFixed(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/297924": {ID: 297924, Title: "大夏守墓人", Year: 2026, MediaType: "tv",
			GenreIDs: []int{16}, OriginCountry: []string{"CN"}},
	}}
	r := NewRecognizer(fake, 0)
	out := r.RecognizeFixed(ctx, "/CloudNAS/光鸭云盘/来自：TOKEN订阅/亣夓箈碓亽-S01/24.mp4",
		297924, "tv", 1)
	expectMatch(t, out, 297924)
	if out.Recognition.Season == nil || *out.Recognition.Season != 1 ||
		out.Recognition.Episode == nil || *out.Recognition.Episode != 24 {
		t.Fatalf("season/episode = %v/%v, want 1/24", out.Recognition.Season, out.Recognition.Episode)
	}
	// SxxExx filename also parses under a fixed mapping.
	out = r.RecognizeFixed(ctx, "/x/乱码-S02/whatever.S02E03.mkv", 297924, "tv", 1)
	expectMatch(t, out, 297924)
	if *out.Recognition.Episode != 3 {
		t.Fatalf("episode = %d, want 3", *out.Recognition.Episode)
	}
	// No parseable episode: unmatched, never guessed as E01.
	out = r.RecognizeFixed(ctx, "/x/乱码-S01/预告.mp4", 297924, "tv", 1)
	expectUnmatched(t, out, "无法解析集号")
	// Unknown pinned id: unmatched with retry note.
	out = r.RecognizeFixed(ctx, "/x/乱码-S01/24.mp4", 999999, "tv", 1)
	expectUnmatched(t, out, "详情获取失败")
}

// Year-only episode filenames ("2026.S01E03.第3集.1080p…", the
// 攻壳机动队 transfer) carry the title in the parent folder:
// searching TMDB for "2026" ties between same-named works.
func TestYearOnlyEpisodeTitleFromParent(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"攻壳机动队": {{ID: 424242, Title: "攻壳机动队", Year: 2026, MediaType: "tv"}},
		"2026":  {{ID: 1, Title: "2026", Year: 2026, MediaType: "tv"}},
	}}
	out := NewRecognizer(fake, 0).Recognize(ctx,
		"/CloudNAS/光鸭云盘/来自：分享/攻壳机动队/2026.S01E03.第3集.1080p.WEB-DL.SDR.H.264.23.976fps.DDP 2.0.mkv")
	expectMatch(t, out, 424242)
	if out.Parsed.Title != "攻壳机动队" || out.Parsed.Year != 2026 {
		t.Fatalf("parsed = %+v, want title 攻壳机动队 year 2026", out.Parsed)
	}
	if out.Recognition.Season == nil || *out.Recognition.Season != 1 ||
		out.Recognition.Episode == nil || *out.Recognition.Episode != 3 {
		t.Fatalf("season/episode = %v/%v, want 1/3",
			out.Recognition.Season, out.Recognition.Episode)
	}
	// A staging/category parent must not become the title.
	out = NewRecognizer(fake, 0).Recognize(ctx,
		"/CloudNAS/光鸭云盘/来自：分享/2026.S01E03.第3集.1080p.mkv")
	if out.Parsed.Title == "来自：分享" {
		t.Fatalf("generic parent became title: %+v", out.Parsed)
	}
	// Numeric movie titles are real titles, no parent fallback.
	fake.byTitle["1917"] = []mediaserver.TMDBCandidate{
		{ID: 530915, Title: "1917", Year: 2019, MediaType: "movie"}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/电影/1917 (2019).mkv")
	expectMatch(t, out, 530915)
}

// 2026-12-30 明日乐园聚影包：01.mkv..08.mkv 裸数字集号包被当
// 电影名搜索整包误配。连续编号 >=3 不搜索；父目录年份参与否决；
// 时长/大小矛盾否决；单个数字电影名不误伤。
func TestBareNumberPackGuard(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"02": {{ID: 918713, Title: "02", Year: 2006, MediaType: "movie"}},
		},
		byKey: map[string]mediaserver.TMDBCandidate{
			"movie/918713": {ID: 918713, Title: "02", Year: 2006, MediaType: "movie", RuntimeMin: 4},
		},
	}
	r := NewRecognizer(fake, 0)
	sibs := []string{"01.mkv", "02.mkv", "03.mkv", "04.mkv", "05.mkv", "06.mkv", "07.mkv", "08.mkv"}
	out := r.RecognizeTaskContext(ctx,
		"/CloudNAS/光鸭云盘/来自：分享/乱码園 (2026)/02.mkv", true,
		RecognizeContext{FileSize: 982574645, Siblings: sibs})
	expectUnmatched(t, out, "裸数字文件名")
	if out.Parsed.Year != 2026 {
		t.Fatalf("parsed year = %d, want parent year 2026", out.Parsed.Year)
	}
	// No siblings: parent year (2026) vs candidate 2006 vetoes.
	out = r.RecognizeTaskContext(ctx,
		"/CloudNAS/光鸭云盘/来自：分享/乱码園 (2026)/02.mkv", false,
		RecognizeContext{FileSize: 982574645})
	expectUnmatched(t, out, "年份不合")
	// No parent year either: duration/size veto (982MB vs 4min).
	out = r.RecognizeTaskContext(ctx, "/x/02.mkv", false,
		RecognizeContext{FileSize: 982574645})
	expectUnmatched(t, out, "时长与文件大小矛盾")
	// Single numeric movie title with sane size still matches.
	fake.byTitle["1917"] = []mediaserver.TMDBCandidate{
		{ID: 530915, Title: "1917", Year: 2019, MediaType: "movie"}}
	out = r.RecognizeTaskContext(ctx, "/x/电影/1917 (2019).mkv", false,
		RecognizeContext{FileSize: 2 << 30, Siblings: []string{"1917 (2019).mkv"}})
	expectMatch(t, out, 530915)
}

// 2026-12-30 凡人修仙传： share-pack folder "[tmdbid=106449]"
// (square brackets, no braces) + parent year 2020 must direct
// to the anime, never be captured by the same-title 2025
// live-action series via local lookup.
func TestSquareBracketHintAndParentYear(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{
		"tv/106449": {ID: 106449, Title: "凡人修仙传", Year: 2020, MediaType: "tv"},
		"tv/243224": {ID: 243224, Title: "凡人修仙传", Year: 2025, MediaType: "tv"},
	}}
	r := NewRecognizer(fake, 0)
	r.LocalLookup = func(_ context.Context, _ string, _ bool, _ int) (int64, string, bool) {
		return 243224, "tv", true // wrong shell would capture
	}
	out := r.Recognize(ctx, "/最近接收/凡人修仙传 (2020) [tmdbid=106449]/Season 01/凡人修仙传 - S01E01 - 风起天南1：七玄门.mp4")
	expectMatch(t, out, 106449)
	if out.Parsed.Year != 2020 {
		t.Fatalf("parent year not propagated: %+v", out.Parsed)
	}
	// Without hint, parent year vetoes the live-action local hit.
	out = r.Recognize(ctx, "/最近接收/凡人修仙传 (2020)/Season 01/凡人修仙传 - S01E01 - 风起天南1.mp4")
	if out.Recognition.Match != nil && out.Recognition.Match.ID == 243224 {
		t.Fatalf("live-action captured anime pack: %+v note=%s", out.Recognition.Match, out.Recognition.Note)
	}
}

// A3: TMDB transient failure => retryable unmatched; a
// deterministic no-result => terminal unmatched. TMDB key
// unconfigured => retryable without consuming the cap.
func TestTransientUnmatchedMarking(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{searchErr: errors.New("tmdb 503")}
	out := NewRecognizer(fake, 0).Recognize(ctx, "/x/示例剧 S01E01.mkv")
	expectUnmatched(t, out, "待重试")
	if !out.Recognition.Transient || out.Recognition.TransientNoCap {
		t.Fatalf("search-error transient=%v nocap=%v, want true,false",
			out.Recognition.Transient, out.Recognition.TransientNoCap)
	}
	fake = &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{}}
	out = NewRecognizer(fake, 0).Recognize(ctx, "/x/查无此剧 S01E01.mkv")
	expectUnmatched(t, out, "无搜索结果")
	if out.Recognition.Transient {
		t.Fatal("deterministic no-result marked transient")
	}
	out = NewRecognizer(nil, 0).Recognize(ctx, "/x/示例剧 S01E01.mkv")
	expectUnmatched(t, out, "未配置")
	if !out.Recognition.Transient || !out.Recognition.TransientNoCap {
		t.Fatalf("no-key transient=%v nocap=%v, want true,true",
			out.Recognition.Transient, out.Recognition.TransientNoCap)
	}
	// Fixed task details failure is transient too.
	fake = &recognizeFakeTMDB{byKey: map[string]mediaserver.TMDBCandidate{}}
	out = NewRecognizer(fake, 0).RecognizeFixed(ctx, "/x/01.mkv", 101, "tv", 1)
	expectUnmatched(t, out, "待重试")
	if !out.Recognition.Transient {
		t.Fatal("fixed details failure not transient")
	}
}

// A5: bare-number guard at >=2 siblings, including 跳号 packs.
func TestBareNumberGuardTwoAndSkipped(t *testing.T) {
	ctx := context.Background()
	fake := &recognizeFakeTMDB{
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"02": {{ID: 918713, Title: "02", Year: 2006, MediaType: "movie"}},
			"05": {{ID: 918714, Title: "05", Year: 2006, MediaType: "movie"}},
		},
	}
	r := NewRecognizer(fake, 0)
	out := r.RecognizeTaskContext(ctx, "/x/包/02.mkv", false,
		RecognizeContext{Siblings: []string{"01.mkv", "02.mkv"}})
	expectUnmatched(t, out, "裸数字文件名")
	out = r.RecognizeTaskContext(ctx, "/x/包/05.mkv", false,
		RecognizeContext{Siblings: []string{"01.mkv", "03.mkv", "05.mkv", "09.mkv"}})
	expectUnmatched(t, out, "裸数字文件名")
}
