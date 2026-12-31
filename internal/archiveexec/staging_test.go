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

// Sylink cleanup: junk stuck past its first-seen age + empty
// dirs go, fresh files stay. Age is real first-seen, never
// mtime (A4): the junk's mtime is old but only its seeded
// first-seen (48h ago) makes it eligible.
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
	_ = openOrphanService(t, cfg) // wires cfg.pool to test PG
	pg := &archive.PGStore{Pool: cfg.pool}
	if err := pg.PutState(ctx, archive.FileState{
		Path: "/CloudNAS/115open/sylink/readme.txt", Size: 10,
		FirstSeenAt: time.Now().Add(-48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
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

// Landing-dir leftover cleanup with Modified=0 （光鸭 listing):
// age falls back to the stability state's first-seen time, so a
// processed conflict residual older than a week is removed while
// a fresh processed file and an unprocessed file stay.
func TestCleanupLandingNoModified(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	oldID := mock.addPath("来自：分享/遮天/遮天.S01E107.mkv", false, 1000)
	freshID := mock.addPath("来自：分享/新剧/新剧.S01E01.mkv", false, 1000)
	pendingID := mock.addPath("来自：分享/待归档/待归档.S01E01.mkv", false, 1000)
	junkID := mock.addPath("来自：分享/readme.txt", false, 10)
	for _, id := range []string{oldID, freshID, pendingID, junkID} {
		mock.nodes[id].entry.Modified = 0
	}
	cfg := testConfig(map[string]cloudDrive{DriveGuangya: mock}, showTMDB())
	_ = openOrphanService(t, cfg) // wires cfg.pool to test PG
	pg := &archive.PGStore{Pool: cfg.pool}
	now := time.Now()
	seed := func(p string, processed bool, firstSeen time.Time) {
		if err := pg.PutState(ctx, archive.FileState{
			Path: p, Size: 1000, Processed: processed,
			FirstSeenAt: firstSeen}); err != nil {
			t.Fatal(err)
		}
	}
	seed("/CloudNAS/光鸭云盘/来自：分享/遮天/遮天.S01E107.mkv", true, now.Add(-8*24*time.Hour))
	seed("/CloudNAS/光鸭云盘/来自：分享/新剧/新剧.S01E01.mkv", true, now.Add(-time.Hour))
	seed("/CloudNAS/光鸭云盘/来自：分享/待归档/待归档.S01E01.mkv", false, now.Add(-30*24*time.Hour))

	task := Task{ID: 6, Name: "光鸭来自分享→sylink",
		WatchDir:   "/CloudNAS/光鸭云盘/来自：分享",
		TargetRoot: "/CloudNAS/光鸭云盘/sylink", Enabled: true}
	if !isLandingTask(task) {
		t.Fatal("landing task not detected")
	}
	src := buildSources(cfg, []Task{task})[0]
	if _, err := src.List(ctx); err != nil {
		t.Fatal(err)
	}
	if mock.hasPath("来自：分享/遮天/遮天.S01E107.mkv") {
		t.Fatal("stale processed residual not cleaned")
	}
	if !mock.hasPath("来自：分享/新剧/新剧.S01E01.mkv") {
		t.Fatal("fresh processed file deleted")
	}
	if !mock.hasPath("来自：分享/待归档/待归档.S01E01.mkv") {
		t.Fatal("unprocessed file deleted")
	}
	// Junk had no state: first list only registers its
	// first-seen marker; backdate it and list again.
	if !mock.hasPath("来自：分享/readme.txt") {
		t.Fatal("junk deleted before aging")
	}
	if err := pg.PutState(ctx, archive.FileState{
		Path: "/CloudNAS/光鸭云盘/来自：分享/readme.txt", Size: 10,
		FirstSeenAt: now.Add(-48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.List(ctx); err != nil {
		t.Fatal(err)
	}
	if mock.hasPath("来自：分享/readme.txt") {
		t.Fatal("aged junk not cleaned")
	}
}
