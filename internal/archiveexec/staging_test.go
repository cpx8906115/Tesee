package archiveexec

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/archive"
)

// Two-stage flow: 最近接收 -> (recognize+rename) sylink -> archive.
func TestStagingThenArchive(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	fileID := mock.addPath("最近接收/示例剧 S01E01 1080p.mkv", false, 1000)
	strmRoot := t.TempDir()
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())

	var triggered []time.Duration
	SetArchiveTrigger(func(d time.Duration) { triggered = append(triggered, d) })
	defer SetArchiveTrigger(nil)

	stage := Task{ID: 5, Name: "115最近接收→sylink",
		WatchDir:   "/CloudNAS/115open/最近接收",
		TargetRoot: "/CloudNAS/115open/sylink",
		Enabled:    true, DeleteEmptyDir: true}
	if !isStagingTask(stage) {
		t.Fatal("staging task not detected")
	}
	src := buildSources(cfg, []Task{stage})[0]
	obs, err := src.List(ctx)
	if err != nil || len(obs) != 1 {
		t.Fatalf("list obs=%v err=%v", obs, err)
	}
	res, err := src.Archive(ctx, obs[0])
	if err != nil || res.Status != archive.StatusStaged {
		t.Fatalf("stage = %+v err=%v", res, err)
	}
	if res.StrmPath != "" {
		t.Fatalf("staging wrote STRM path %q", res.StrmPath)
	}
	wantStaged := "sylink/国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E01.mkv"
	if got := mock.pathOf(fileID); got != wantStaged {
		t.Fatalf("staged path = %q, want %q", got, wantStaged)
	}
	if len(triggered) != 1 || triggered[0] < 30*time.Second || triggered[0] > time.Minute {
		t.Fatalf("fast trigger = %v, want one 30-60s", triggered)
	}

	// Second stage archives out of sylink with STRM.
	arch := Task{ID: 1, Name: "115open", WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", StrmRoot: strmRoot,
		Enabled: true, DeleteEmptyDir: true}
	src2 := buildSources(cfg, []Task{arch})[0]
	obs, err = src2.List(ctx)
	if err != nil || len(obs) != 1 {
		t.Fatalf("sylink list obs=%v err=%v", obs, err)
	}
	res, err = src2.Archive(ctx, obs[0])
	if err != nil || res.Status != archive.StatusSuccess {
		t.Fatalf("archive = %+v err=%v", res, err)
	}
	if _, err := os.Stat(res.StrmPath); err != nil {
		t.Fatalf("strm missing: %v", err)
	}
	if mock.hasPath(wantStaged) {
		t.Fatal("file still in sylink after archive")
	}
}

// Sylink cleanup: old junk + empty dirs go, fresh files stay.
func TestCleanupSylink(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	old := time.Now().Add(-48 * time.Hour).Unix()
	junkID := mock.addPath("sylink/readme.txt", false, 10)
	mock.nodes[junkID].entry.Modified = old
	freshID := mock.addPath("sylink/示例剧 S01E01.mkv", false, 1000)
	mock.nodes[freshID].entry.Modified = time.Now().Unix()
	mock.addPath("sylink/空目录", true, 0)

	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	task := Task{ID: 1, WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", Enabled: true}
	src := buildSources(cfg, []Task{task})[0]
	obs, err := src.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 1 || obs[0].Path != "/CloudNAS/115open/sylink/示例剧 S01E01.mkv" {
		t.Fatalf("obs = %v", obs)
	}
	if mock.hasPath("sylink/readme.txt") || mock.hasPath("sylink/空目录") {
		t.Fatal("junk/empty dir not cleaned")
	}
	if !mock.hasPath("sylink/示例剧 S01E01.mkv") {
		t.Fatal("fresh video deleted")
	}
}
