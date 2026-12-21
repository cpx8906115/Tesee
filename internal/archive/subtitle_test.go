package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIsSubtitleAndLangSuffix(t *testing.T) {
	for _, name := range []string{"a.srt", "a.ASS", "a.ssa", "a.vtt", "a.sup"} {
		if !IsSubtitle(name) {
			t.Errorf("IsSubtitle(%q)=false", name)
		}
	}
	for _, name := range []string{"a.mkv", "a.strm", "a.txt", "a"} {
		if IsSubtitle(name) {
			t.Errorf("IsSubtitle(%q)=true", name)
		}
	}
	cases := map[string]string{
		"Show.S02E03.zh.srt":        ".zh",
		"Show.S02E03.zh.forced.srt": ".zh.forced",
		"Show.S02E03.简体.ass":        ".简体",
		"Show.S02E03.chs&eng.srt":   ".chs.eng",
		"Show.S02E03.1080p.WEB.srt": "",
		"Show.S02E03.srt":           "",
		"Movie.2024.zh.srt":         ".zh",
		"Movie.2024.繁中.forced.ass":  ".繁中.forced",
		"Movie.2024.srt":            "",
	}
	for name, want := range cases {
		if got := subtitleLangSuffix(name); got != want {
			t.Errorf("subtitleLangSuffix(%q)=%q want %q", name, got, want)
		}
	}
}

type fakeSettings map[string]string

func (f fakeSettings) Get(_ context.Context, key, def string) (string, error) {
	if v, ok := f[key]; ok {
		return v, nil
	}
	return def, nil
}

type errSettings struct{}

func (errSettings) Get(context.Context, string, string) (string, error) {
	return "", errors.New("db down")
}

func TestSubtitleOnlyEnabledSetting(t *testing.T) {
	ctx := context.Background()
	if SubtitleOnlyEnabled(ctx, nil) {
		t.Error("nil getter must be off")
	}
	if SubtitleOnlyEnabled(ctx, fakeSettings{}) {
		t.Error("unset must default off")
	}
	if !SubtitleOnlyEnabled(ctx, fakeSettings{KeyArchiveSubtitleOnly: "1"}) {
		t.Error("=1 must be on")
	}
	if SubtitleOnlyEnabled(ctx, fakeSettings{KeyArchiveSubtitleOnly: "0"}) {
		t.Error("=0 must be off")
	}
	if SubtitleOnlyEnabled(ctx, errSettings{}) {
		t.Error("read error must fail closed (off)")
	}
}

func TestCollectSubtitleFiles(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Show.S01E01.mkv"), "video")
	writeFile(t, filepath.Join(root, "Show.S01E01.zh.srt"), "sub")
	writeFile(t, filepath.Join(root, "sub", "Show.S01E02.ass"), "sub")
	writeFile(t, filepath.Join(root, ".hidden", "Show.S01E03.srt"), "sub")
	writeFile(t, filepath.Join(root, "readme.txt"), "x")
	got := CollectSubtitleFiles(root)
	if len(got) != 2 {
		t.Fatalf("CollectSubtitleFiles=%v", got)
	}
	for _, f := range got {
		if !IsSubtitle(f) {
			t.Errorf("collected non-subtitle %q", f)
		}
	}
	if got := CollectSubtitleFiles(filepath.Join(root, "Show.S01E01.mkv")); got != nil {
		t.Errorf("single video file collected: %v", got)
	}
}

// subtitleFixture builds watch/ + strm library with an existing
// series folder, returning task + paths.
func subtitleFixture(t *testing.T) (task Task, watch, strmRoot string) {
	t.Helper()
	base := t.TempDir()
	watch = filepath.Join(base, "watch")
	strmRoot = filepath.Join(base, "strm")
	// Existing series: 电视剧/示例剧 (2024) {tmdb-42}/Season 2/
	writeFile(t, filepath.Join(strmRoot, "电视剧", "示例剧 (2024) {tmdb-42}",
		"Season 2", "示例剧.S02E03.strm"), "/cloud/示例剧.S02E03.mkv")
	task = Task{WatchDir: watch, TargetRoot: filepath.Join(base, "cloud"),
		StrmRoot: strmRoot}
	return task, watch, strmRoot
}

func TestArchiveSubtitleIntoExistingSeriesDir(t *testing.T) {
	task, watch, strmRoot := subtitleFixture(t)
	src := filepath.Join(watch, "Show.S02E03.zh.srt")
	writeFile(t, src, "subtitle-body")
	video := filepath.Join(watch, "Show.S02E03.mkv")
	writeFile(t, video, "video-body")

	eng := Engine{Enabled: true}
	res := eng.ArchiveSubtitleLocal(context.Background(), task, src, tvRec())
	if res.Status != StatusSuccess {
		t.Fatalf("res=%+v", res)
	}
	want := filepath.Join(strmRoot, "电视剧", "示例剧 (2024) {tmdb-42}",
		"Season 2", "示例剧.S02E03.zh.srt")
	if res.TargetPath != want {
		t.Errorf("target=%q want %q", res.TargetPath, want)
	}
	if body, err := os.ReadFile(want); err != nil || string(body) != "subtitle-body" {
		t.Errorf("archived subtitle body=%q err=%v", body, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source subtitle should be moved, stat err=%v", err)
	}
	// Video untouched, no STRM written for the subtitle.
	if body, err := os.ReadFile(video); err != nil || string(body) != "video-body" {
		t.Errorf("video touched: %q %v", body, err)
	}
	if res.StrmPath != "" {
		t.Errorf("subtitle must not get a STRM: %q", res.StrmPath)
	}
}

func TestArchiveSubtitleSkips(t *testing.T) {
	task, watch, _ := subtitleFixture(t)
	eng := Engine{Enabled: true}
	ctx := context.Background()

	// Video source: skipped, untouched.
	video := filepath.Join(watch, "Show.S02E03.mkv")
	writeFile(t, video, "video")
	res := eng.ArchiveSubtitleLocal(ctx, task, video, tvRec())
	if res.Status != StatusSkipped || !strings.Contains(res.Detail, "不动视频") {
		t.Fatalf("video res=%+v", res)
	}
	if _, err := os.Stat(video); err != nil {
		t.Errorf("video moved: %v", err)
	}

	// No TMDB match: skipped with reason, source stays.
	src := filepath.Join(watch, "Unknown.S01E01.zh.srt")
	writeFile(t, src, "sub")
	res = eng.ArchiveSubtitleLocal(ctx, task, src, Recognition{Note: "no hit"})
	if res.Status != StatusSkipped || !strings.Contains(res.Detail, "无匹配剧集") {
		t.Fatalf("unmatched res=%+v", res)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("unmatched subtitle moved: %v", err)
	}

	// Matched title but series folder does not exist yet:
	// skipped, and no directory is created.
	other := Recognition{
		Match:   &Match{ID: 99, Title: "新剧", Year: 2026, MediaType: "tv"},
		Season:  intp(1),
		Episode: intp(1),
	}
	res = eng.ArchiveSubtitleLocal(ctx, task, src, other)
	if res.Status != StatusSkipped || !strings.Contains(res.Detail, "无匹配剧集目录") {
		t.Fatalf("missing series dir res=%+v", res)
	}
	if _, err := os.Stat(filepath.Join(task.StrmRoot, "电视剧",
		"新剧 (2026) {tmdb-99}")); !os.IsNotExist(err) {
		t.Errorf("series dir must not be created, stat err=%v", err)
	}

	// TV subtitle with no season/episode anywhere: skipped,
	// never guessed into S01E01.
	bare := filepath.Join(watch, "Show.zh.srt")
	writeFile(t, bare, "sub")
	rec := tvRec()
	rec.Season, rec.Episode = nil, nil
	res = eng.ArchiveSubtitleLocal(ctx, task, bare, rec)
	if res.Status != StatusSkipped || !strings.Contains(res.Detail, "无法识别季集") {
		t.Fatalf("no season/episode res=%+v", res)
	}
}

func TestArchiveSubtitleSeasonFromFilenameAndNewSeasonDir(t *testing.T) {
	task, watch, strmRoot := subtitleFixture(t)
	// Series exists, Season 3 does not: created inside the
	// existing series folder. Season/episode from the filename.
	src := filepath.Join(watch, "Show.S03E01.简体.ass")
	writeFile(t, src, "sub")
	rec := tvRec()
	rec.Season, rec.Episode = nil, nil
	res := Engine{Enabled: true}.ArchiveSubtitleLocal(context.Background(), task, src, rec)
	if res.Status != StatusSuccess {
		t.Fatalf("res=%+v", res)
	}
	want := filepath.Join(strmRoot, "电视剧", "示例剧 (2024) {tmdb-42}",
		"Season 3", "示例剧.S03E01.简体.ass")
	if res.TargetPath != want {
		t.Errorf("target=%q want %q", res.TargetPath, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Errorf("subtitle not landed: %v", err)
	}
}

func TestArchiveSubtitleMovieDryRunAndConflict(t *testing.T) {
	base := t.TempDir()
	watch := filepath.Join(base, "watch")
	target := filepath.Join(base, "lib") // no StrmRoot: TargetRoot
	writeFile(t, filepath.Join(target, "电影", "示例片 (2025) {tmdb-7}",
		"示例片(2025).mkv"), "video")
	task := Task{WatchDir: watch, TargetRoot: target}
	movie := Recognition{Match: &Match{ID: 7, Title: "示例片", Year: 2025, MediaType: "movie"}}
	src := filepath.Join(watch, "Movie.2025.zh.srt")
	writeFile(t, src, "sub-body")
	ctx := context.Background()

	// Dry-run (engine disabled): planned, zero writes.
	res := Engine{}.ArchiveSubtitleLocal(ctx, task, src, movie)
	if res.Status != StatusDryRun {
		t.Fatalf("dry-run res=%+v", res)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("dry-run moved source: %v", err)
	}

	eng := Engine{Enabled: true}
	res = eng.ArchiveSubtitleLocal(ctx, task, src, movie)
	want := filepath.Join(target, "电影", "示例片 (2025) {tmdb-7}", "示例片(2025).zh.srt")
	if res.Status != StatusSuccess || res.TargetPath != want {
		t.Fatalf("movie res=%+v want target %q", res, want)
	}

	// Same name + same size: idempotent success, source retained.
	writeFile(t, src, "sub-body")
	res = eng.ArchiveSubtitleLocal(ctx, task, src, movie)
	if res.Status != StatusSuccess || !res.AlreadyInCloud {
		t.Fatalf("same-size res=%+v", res)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("same-size source should be retained: %v", err)
	}

	// Same name + different size: conflict, never overwritten.
	writeFile(t, src, "different-longer-body")
	res = eng.ArchiveSubtitleLocal(ctx, task, src, movie)
	if res.Status != StatusSkippedConflict {
		t.Fatalf("conflict res=%+v", res)
	}
	if body, _ := os.ReadFile(want); string(body) != "sub-body" {
		t.Errorf("target overwritten: %q", body)
	}
}

func TestArchiveSubtitlesBatchMixed(t *testing.T) {
	task, watch, _ := subtitleFixture(t)
	sub := filepath.Join(watch, "Show.S02E03.zh.srt")
	video := filepath.Join(watch, "Show.S02E03.mkv")
	unknown := filepath.Join(watch, "Unknown.S01E01.srt")
	writeFile(t, sub, "sub")
	writeFile(t, video, "video")
	writeFile(t, unknown, "sub")

	recognized := []string{}
	results := Engine{Enabled: true}.ArchiveSubtitlesLocal(
		context.Background(), task,
		[]string{video, sub, unknown},
		func(_ context.Context, source string) (Recognition, error) {
			recognized = append(recognized, source)
			if source == unknown {
				return Recognition{}, errors.New("tmdb no hit")
			}
			return tvRec(), nil
		})
	if len(results) != 3 {
		t.Fatalf("results=%v", results)
	}
	if results[0].Status != StatusSkipped ||
		!strings.Contains(results[0].Detail, "不动视频") {
		t.Errorf("video result=%+v", results[0])
	}
	if results[1].Status != StatusSuccess {
		t.Errorf("subtitle result=%+v", results[1])
	}
	if results[2].Status != StatusSkipped ||
		!strings.Contains(results[2].Detail, "无匹配剧集") {
		t.Errorf("unknown result=%+v", results[2])
	}
	for _, r := range recognized {
		if r == video {
			t.Error("recognizer must not be called for video")
		}
	}
	if _, err := os.Stat(video); err != nil {
		t.Errorf("video touched: %v", err)
	}

	// Nil recognizer: subtitles skipped with reason, not guessed.
	results = Engine{Enabled: true}.ArchiveSubtitlesLocal(
		context.Background(), task, []string{unknown}, nil)
	if results[0].Status != StatusSkipped ||
		!strings.Contains(results[0].Detail, "未配置") {
		t.Errorf("nil recognizer result=%+v", results[0])
	}
}

func TestPlanSubtitleRoots(t *testing.T) {
	// StrmRoot wins (sidecar beside the .strm); TargetRoot is the
	// fallback; StrmPath always empty.
	plan := PlanSubtitle(
		Task{TargetRoot: "/cloud", StrmRoot: "/strm"},
		"Show.S02E03.zh.srt", tvRec())
	if plan.Status != StatusPlanned ||
		plan.TargetPath != "/strm/电视剧/示例剧 (2024) {tmdb-42}/Season 2/示例剧.S02E03.zh.srt" ||
		plan.StrmPath != "" {
		t.Errorf("plan=%+v", plan)
	}
	plan = PlanSubtitle(Task{TargetRoot: "/cloud"}, "Show.S02E03.srt", tvRec())
	if !strings.HasPrefix(plan.TargetPath, "/cloud/") ||
		!strings.HasSuffix(plan.TargetPath, "示例剧.S02E03.srt") {
		t.Errorf("plan=%+v", plan)
	}
}
