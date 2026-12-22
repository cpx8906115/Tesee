package archive

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func intp(v int) *int { return &v }

func tvRec() Recognition {
	return Recognition{
		Match:   &Match{ID: 42, Title: "示例剧", Year: 2024, MediaType: "tv", GenreIDs: []int{18}},
		Season:  intp(2),
		Episode: intp(3),
	}
}

func TestPlanTargetNamingAndCategory(t *testing.T) {
	task := Task{TargetRoot: "/cloud/媒体", StrmRoot: "/strm"}
	plan := PlanTarget(task, "whatever.mkv", tvRec())
	if plan.Status != StatusPlanned {
		t.Fatalf("status=%s err=%s", plan.Status, plan.Error)
	}
	wantRel := "电视剧/示例剧 (2024) {tmdb-42}/Season 2/示例剧.S02E03.mkv"
	if plan.Relpath != wantRel {
		t.Errorf("relpath=%q want %q", plan.Relpath, wantRel)
	}
	if plan.TargetPath != "/cloud/媒体/"+wantRel {
		t.Errorf("target=%q", plan.TargetPath)
	}
	wantStrm := "/strm/电视剧/示例剧 (2024) {tmdb-42}/Season 2/示例剧.S02E03.strm"
	if plan.StrmPath != wantStrm {
		t.Errorf("strm=%q want %q", plan.StrmPath, wantStrm)
	}

	// Animation genre → 动漫; movie naming; year omitted when unknown.
	anime := tvRec()
	anime.Match.GenreIDs = []int{16}
	if got := PlanTarget(task, "a.mp4", anime).Subdir; got != "动漫" {
		t.Errorf("anime subdir=%q", got)
	}
	movie := Recognition{Match: &Match{ID: 7, Title: "A/B: C?", Year: 0, MediaType: "movie"}}
	mp := PlanTarget(task, "m.mkv", movie)
	if mp.Relpath != "电影/A B C {tmdb-7}/A B C.mkv" {
		t.Errorf("movie relpath=%q", mp.Relpath)
	}
	// Unmatched / missing root.
	if p := PlanTarget(task, "x.mkv", Recognition{Note: "no"}); p.Status != StatusUnmatched {
		t.Errorf("unmatched status=%s", p.Status)
	}
	if p := PlanTarget(Task{}, "x.mkv", tvRec()); p.Status != StatusFailed {
		t.Errorf("no-root status=%s", p.Status)
	}
}

func TestTwoPassStability(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStateStore()
	mtime := time.Unix(1000, 0)
	obs := []FileObs{
		{Path: "/watch/sylink/a.mkv", Size: 100, Mtime: mtime},
		{Path: "/watch/sylink/readme.txt", Size: 5, Mtime: mtime},
	}
	// Pass 1: first sight only registers, no candidates.
	cands, err := ScanCandidates(ctx, obs, store)
	if err != nil || len(cands) != 0 {
		t.Fatalf("pass1 cands=%v err=%v", cands, err)
	}
	// Pass 2 unchanged: candidate.
	cands, err = ScanCandidates(ctx, obs, store)
	if err != nil || len(cands) != 1 || cands[0].Path != "/watch/sylink/a.mkv" {
		t.Fatalf("pass2 cands=%v err=%v", cands, err)
	}
	// Processed: no longer candidate while unchanged.
	if err := MarkProcessed(ctx, store, "/watch/sylink/a.mkv"); err != nil {
		t.Fatal(err)
	}
	if cands, _ = ScanCandidates(ctx, obs, store); len(cands) != 0 {
		t.Fatalf("processed cands=%v", cands)
	}
	// Size change resets stability and processed; needs two more passes.
	grown := []FileObs{{Path: "/watch/sylink/a.mkv", Size: 200, Mtime: mtime.Add(time.Minute)}}
	if cands, _ = ScanCandidates(ctx, grown, store); len(cands) != 0 {
		t.Fatalf("grown pass1 cands=%v", cands)
	}
	if cands, _ = ScanCandidates(ctx, grown, store); len(cands) != 1 {
		t.Fatalf("grown pass2 cands=%v", cands)
	}
	// Pure decision table.
	if _, cand := DecideStability(nil, obs[0]); cand {
		t.Error("first sight must not be candidate")
	}
	prev := &FileState{Path: obs[0].Path, Size: 100, Mtime: mtime, StableCount: 0}
	next, cand := DecideStability(prev, obs[0])
	if !cand || next.StableCount != 1 {
		t.Errorf("second sight next=%+v cand=%v", next, cand)
	}
}

func TestDiscoverAndCollect(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	os.MkdirAll(filepath.Join(root, ".tesee-staging"), 0o755)
	for _, name := range []string{"a.mkv", "sub/b.mp4", "sub/c.txt", ".tesee-staging/d.mkv"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	obs, err := DiscoverLocal(root)
	if err != nil || len(obs) != 2 {
		t.Fatalf("obs=%v err=%v", obs, err)
	}
	if files := CollectVideoFiles(root); len(files) != 2 {
		t.Errorf("collect dir=%v", files)
	}
	if files := CollectVideoFiles(filepath.Join(root, "a.mkv")); len(files) != 1 {
		t.Errorf("collect file=%v", files)
	}
	if files := CollectVideoFiles(filepath.Join(root, "sub/c.txt")); len(files) != 0 {
		t.Errorf("collect non-video=%v", files)
	}
	if obs, err := DiscoverLocal(filepath.Join(root, "missing")); err != nil || obs != nil {
		t.Errorf("missing root obs=%v err=%v", obs, err)
	}
}

func TestStrmAtomicContent(t *testing.T) {
	dir := t.TempDir()
	strm := filepath.Join(dir, "deep", "x.strm")
	content := StrmContent("/cloud/媒体/电影/示例 (2024) {tmdb-1}/示例(2024).mkv")
	if err := WriteStrmAtomic(strm, content); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(strm)
	if err != nil || string(data) != content {
		t.Fatalf("content=%q err=%v", data, err)
	}
	if strings.HasSuffix(string(data), "\n") {
		t.Error("STRM must not have trailing newline")
	}
	// Overwrite atomically; no temp litter left behind.
	if err := WriteStrmAtomic(strm, "/other.mkv"); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Dir(strm))
	if len(entries) != 1 || entries[0].Name() != "x.strm" {
		t.Errorf("litter: %v", entries)
	}
}

func TestEngineDryRunZeroWriteAndLocalArchive(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "watch", "ep.mkv")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("video"), 0o644)
	task := Task{WatchDir: filepath.Join(root, "watch"),
		TargetRoot: filepath.Join(root, "target"), StrmRoot: filepath.Join(root, "strm"),
		DeleteEmptyDir: true}

	// Disabled engine: plan only, nothing created, source untouched.
	res := Engine{}.ArchiveLocal(ctx, task, src, tvRec())
	if res.Status != StatusDryRun || res.Plan.Status != StatusPlanned {
		t.Fatalf("dry res=%+v", res)
	}
	if _, err := os.Stat(task.TargetRoot); !os.IsNotExist(err) {
		t.Error("dry-run created target root")
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("dry-run moved source")
	}

	// Enabled: moves, writes STRM pointing at target, prunes empty dir.
	res = Engine{Enabled: true}.ArchiveLocal(ctx, task, src, tvRec())
	if res.Status != StatusSuccess {
		t.Fatalf("res=%+v", res)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("source not moved")
	}
	data, err := os.ReadFile(res.StrmPath)
	if err != nil || string(data) != res.TargetPath {
		t.Errorf("strm=%q err=%v", data, err)
	}
	// Same name+size already archived: idempotent success
	// (STRM ensured), target untouched.
	src2 := filepath.Join(root, "watch2", "ep.mkv")
	os.MkdirAll(filepath.Dir(src2), 0o755)
	os.WriteFile(src2, []byte("other"), 0o644) // same size as "video"
	res = Engine{Enabled: true}.ArchiveLocal(ctx, task, src2, tvRec())
	if res.Status != StatusSuccess || !res.AlreadyInCloud {
		t.Fatalf("same-size res=%+v", res)
	}
	// Different size: conflict, never overwrites.
	os.WriteFile(src2, []byte("other-longer"), 0o644)
	res = Engine{Enabled: true}.ArchiveLocal(ctx, task, src2, tvRec())
	if res.Status != StatusSkippedConflict {
		t.Fatalf("conflict res=%+v", res)
	}
	if b, _ := os.ReadFile(res.TargetPath); string(b) != "video" {
		t.Errorf("target overwritten: %q", b)
	}
}

func TestStrmRelpathTruncatesLongComponents(t *testing.T) {
	longDir := strings.Repeat("環球演唱會", 30)      // 450 bytes
	longFile := strings.Repeat("ウィンド・メドレー", 20) // >255 bytes
	rel := StrmRelpath(longDir + "/" + longFile + ".flac")
	parts := strings.Split(rel, "/")
	if len(parts) != 2 {
		t.Fatalf("parts=%v", parts)
	}
	for _, p := range parts {
		if len(p) > 240 {
			t.Errorf("component %d bytes > 240: %s", len(p), p)
		}
		if !utf8.ValidString(p) {
			t.Errorf("invalid utf8: %q", p)
		}
	}
	if !strings.HasSuffix(parts[1], ".strm") {
		t.Errorf("ext lost: %s", parts[1])
	}
	// Distinct long names sharing a prefix must not collide.
	other := StrmRelpath(longDir + "/" + longFile + "別版.flac")
	if other == rel {
		t.Errorf("collision: %s", rel)
	}
	// Deterministic: same input, same output (checkpoint resume /
	// existing-file check relies on it).
	if StrmRelpath(longDir+"/"+longFile+".flac") != rel {
		t.Error("not deterministic")
	}
	// Short names untouched.
	if got := StrmRelpath("周杰伦/叶惠美/01 以父之名.flac"); got != "周杰伦/叶惠美/01 以父之名.strm" {
		t.Errorf("short name changed: %s", got)
	}
	// Truncated STRM is actually writable.
	dir := t.TempDir()
	if err := WriteStrmAtomic(filepath.Join(dir, filepath.FromSlash(rel)), "/cloud/x.flac"); err != nil {
		t.Fatalf("write truncated: %v", err)
	}
}
