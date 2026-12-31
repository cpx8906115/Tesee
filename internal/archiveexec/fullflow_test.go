package archiveexec

// Isolated full-flow tests (A组第2项, 2026-12-20): the whole
// two-stage chain driven through the real PollMonitor loop with
// fakes only — no upstream, no real account, no points spent.
//
//	转存落点（115 最近接收 / 光鸭 来自：分享，文件预置 = 转存已落地）
//	  -> poll 稳定性登记（第一轮只登记，不动文件）
//	  -> staging：识别+重命名+移入 sylink（status=staged，无 STRM/扫描/通知）
//	  -> 45s fast trigger（只断言 delay，不真等；手动模拟定时器触发）
//	  -> sylink 归档：移入 媒体/media + 写 STRM
//	  -> PostArchive：防抖合并 -> 扫描所属库一次 + 一条合并通知
//	  -> 幂等重跑无动作；sylink 旧垃圾清理进回收站（mock Delete 计数）
//	另串联解锁门控（纯判定）与签到引擎（fake source），均不打上游。
//
// 与生产 wiring 的对应关系（cmd/tesea）：PollMonitor{States: PGStore,
// Record: pg.RecordArchive, Enabled: writeEnabled}、
// SetArchiveTrigger 的 45s 定时器防抖、PostArchive{Scanner: mediaSvc,
// Notifier: bot}。本文件用内存 StateStore / 记录切片 / mockScanner /
// mockNotifier 替换 PG 与 TG，逻辑路径与生产一致。
//
// 已有单点测试（不在此重复，只串联）：
//   - 转存上游：core/drives TestP115TransferShareRecent /
//     TestGuangyaTransferShare（httptest fake 上游）。
//   - staging 单步：TestStagingThenArchive；sylink 清理：TestCleanupSylink。
//   - PostArchive 合并/去重/门控：postarchive_test.go 各 Test。
//   - 解锁账本/并发/价格复核：internal/unlock 各 Test。
//   - 签到重试/简报/风控停试：internal/checkin 各 Test。
//   - recycle-clean job 门控：cmd/tesea TestArchiveJobs*。
//
// 未覆盖（无注入缝，需 PG/真实客户端，见汇报）：
//   - seedStability 直写 PG（cfg.pool 为 nil 时 no-op）：主流程里
//     sylink 源在同一轮 staging 后列举、已登记稳定性，seed 是
//     任务顺序相反时的保险；无 seed+顺序相反的兜底收敛由
//     TestFullFlowFallbackWithoutSeedOrTrigger 覆盖。
//   - CleanRecycleBins 本体：具体 115/光鸭客户端类型断言、无 fake 缝，
//     且需 store/settings；只覆盖 sylink 清理的 Delete（进回收站）一侧。
//   - 真实 45s 定时器与 scheduler Trigger：cmd wiring，只断言 delay=45s。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// fullflowStates is the in-memory archive.StateStore (production:
// archive.PGStore over file_states).
type fullflowStates struct {
	mu sync.Mutex
	m  map[string]archive.FileState
}

func newFullflowStates() *fullflowStates {
	return &fullflowStates{m: map[string]archive.FileState{}}
}

func (s *fullflowStates) GetState(_ context.Context, path string) (archive.FileState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.m[path]
	return st, ok, nil
}

func (s *fullflowStates) PutState(_ context.Context, st archive.FileState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[st.Path] = st
	return nil
}

func (s *fullflowStates) GetStates(_ context.Context, paths []string) (map[string]archive.FileState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]archive.FileState{}
	for _, p := range paths {
		if st, ok := s.m[p]; ok {
			out[p] = st
		}
	}
	return out, nil
}

// fullflowEnv wires one drive's two tasks + monitor + post-archive
// coordinator the way cmd does, with fakes.
type fullflowEnv struct {
	mock     *mockDrive
	states   *fullflowStates
	mon      *archive.PollMonitor
	post     *PostArchive
	scanner  *mockScanner
	notifier *mockNotifier
	strmRoot string

	mu       sync.Mutex
	records  []archive.RecordEvent
	triggers []time.Duration
}

func newFullflowEnv(t *testing.T, drive string, tasks []Task) *fullflowEnv {
	t.Helper()
	env := &fullflowEnv{
		mock:     newMockDrive(),
		states:   newFullflowStates(),
		strmRoot: t.TempDir(),
	}
	env.scanner = &mockScanner{libs: []mediaserver.Library{{
		ID: 1, Name: "审计库", Type: mediaserver.LibraryTVShows,
		Roots: []mediaserver.Root{{ID: 1, LibraryID: 1,
			Path: env.strmRoot, Enabled: true}},
	}}}
	env.notifier = &mockNotifier{}
	// Debounce long: Flush drives the batch deterministically.
	env.post = &PostArchive{Scanner: env.scanner,
		Notifier: env.notifier, Debounce: time.Hour}
	t.Cleanup(env.post.Close)

	cfg := testConfig(map[string]cloudDrive{drive: env.mock}, showTMDB())
	cfg.hook = env.post.Enqueue
	for i := range tasks {
		if tasks[i].StrmRoot == "" && !isStagingTask(tasks[i]) {
			tasks[i].StrmRoot = env.strmRoot
		}
	}
	env.mon = &archive.PollMonitor{
		Sources: buildSources(cfg, tasks),
		States:  env.states,
	}
	env.mon.Enabled = func(context.Context) bool { return true }
	env.mon.Record = func(_ context.Context, ev archive.RecordEvent) error {
		env.mu.Lock()
		env.records = append(env.records, ev)
		env.mu.Unlock()
		return nil
	}
	SetArchiveTrigger(func(d time.Duration) {
		env.mu.Lock()
		env.triggers = append(env.triggers, d)
		env.mu.Unlock()
	})
	t.Cleanup(func() { SetArchiveTrigger(nil) })
	return env
}

func (e *fullflowEnv) run(t *testing.T) archive.PollSummary {
	t.Helper()
	sum, err := e.mon.Run(context.Background())
	if err != nil {
		t.Fatalf("poll run: %v (summary %+v)", err, sum)
	}
	return sum
}

func (e *fullflowEnv) recordStatuses() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.records))
	for _, r := range e.records {
		out = append(out, r.Status)
	}
	return out
}

func (e *fullflowEnv) triggerDelays() []time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]time.Duration(nil), e.triggers...)
}

func countStrm(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, ".strm") {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// 115 main flow: 最近接收 -> sylink -> 媒体 + STRM -> scan/notice,
// two episodes merged into one notice and one library scan.
func TestFullFlow115TwoStageArchiveScanNotify(t *testing.T) {
	ctx := context.Background()
	env := newFullflowEnv(t, DriveP115, []Task{
		{ID: 5, Name: "115最近接收→sylink", Enabled: true,
			WatchDir:   "/CloudNAS/115open/最近接收",
			TargetRoot: "/CloudNAS/115open/sylink", DeleteEmptyDir: true},
		{ID: 1, Name: "115open", Enabled: true,
			WatchDir:   "/CloudNAS/115open/sylink",
			TargetRoot: "/CloudNAS/115open/媒体", DeleteEmptyDir: true},
	})
	ep1 := env.mock.addPath("最近接收/示例剧 S01E01 2160p HDR.mkv", false, 1000)
	ep2 := env.mock.addPath("最近接收/示例剧 S01E02 2160p HDR.mkv", false, 1100)

	// Round 1: stability registration only — nothing moves, no
	// trigger, no record, no scan/notice.
	sum := env.run(t)
	if sum.Checked != 2 || sum.Archived != 0 || env.mock.moves != 0 {
		t.Fatalf("round1 = %+v moves=%d, want checked=2 archived=0 moves=0",
			sum, env.mock.moves)
	}
	if len(env.triggerDelays()) != 0 || len(env.recordStatuses()) != 0 {
		t.Fatalf("round1 side effects: triggers=%v records=%v",
			env.triggerDelays(), env.recordStatuses())
	}

	// Round 2: staging — recognize+rename into sylink, staged
	// records, one 45s trigger per file, still no STRM/scan/notice.
	sum = env.run(t)
	if sum.Archived != 2 {
		t.Fatalf("round2 = %+v, want archived(staged)=2", sum)
	}
	staged1 := "sylink/国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E01.mkv"
	staged2 := "sylink/国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E02.mkv"
	if env.mock.pathOf(ep1) != staged1 || env.mock.pathOf(ep2) != staged2 {
		t.Fatalf("staged paths = %q / %q", env.mock.pathOf(ep1), env.mock.pathOf(ep2))
	}
	if got := env.recordStatuses(); strings.Join(got, ",") != "staged,staged" {
		t.Fatalf("records after staging = %v, want [staged staged]", got)
	}
	delays := env.triggerDelays()
	if len(delays) != 2 {
		t.Fatalf("triggers = %v, want 2", delays)
	}
	for _, d := range delays {
		if d != 45*time.Second { // == stagingDelay; pinned so a change is deliberate
			t.Fatalf("trigger delay = %v, want exactly 45s", d)
		}
	}
	if strms := countStrm(t, env.strmRoot); len(strms) != 0 {
		t.Fatalf("staging wrote STRM: %v", strms)
	}
	env.post.Flush(ctx)
	if env.scanner.scanCount() != 0 || env.notifier.count() != 0 {
		t.Fatalf("staging scanned/notified: scans=%d notices=%d",
			env.scanner.scanCount(), env.notifier.count())
	}

	// The sylink source listed after staging in the same round,
	// so both staged files are already stability-registered
	// (seedStability's PG write is the belt-and-braces for the
	// opposite task order). Simulate the 45s timer firing: the
	// fast poll archives at once.
	for _, staged := range []string{staged1, staged2} {
		if _, ok, err := env.states.GetState(ctx,
			"/CloudNAS/115open/"+staged); err != nil || !ok {
			t.Fatalf("staged file not stability-registered: %s ok=%v err=%v",
				staged, ok, err)
		}
	}
	sum = env.run(t)
	if sum.Archived != 2 {
		t.Fatalf("fast round = %+v, want archived=2", sum)
	}
	wantCloud1 := "媒体/电视剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E01.mkv"
	wantCloud2 := "媒体/电视剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E02.mkv"
	if env.mock.pathOf(ep1) != wantCloud1 || env.mock.pathOf(ep2) != wantCloud2 {
		t.Fatalf("archived paths = %q / %q",
			env.mock.pathOf(ep1), env.mock.pathOf(ep2))
	}
	if env.mock.hasPath(staged1) || env.mock.hasPath(staged2) {
		t.Fatal("files still in sylink after archive")
	}
	strms := countStrm(t, env.strmRoot)
	if len(strms) != 2 {
		t.Fatalf("strm files = %v, want 2", strms)
	}
	for _, s := range strms {
		raw, err := os.ReadFile(s)
		if err != nil {
			t.Fatal(err)
		}
		want := "/CloudNAS/115open/" + wantCloud1
		if strings.Contains(s, "E02") {
			want = "/CloudNAS/115open/" + wantCloud2
		}
		if string(raw) != want {
			t.Fatalf("strm %s = %q, want %q", s, raw, want)
		}
	}
	if got := env.recordStatuses(); strings.Join(got, ",") !=
		"staged,staged,success,success" {
		t.Fatalf("records = %v", got)
	}

	// Post-archive: one scan of the owning library, one merged
	// notice for the season (not one per episode).
	env.post.Flush(ctx)
	if env.scanner.scanCount() != 1 {
		t.Fatalf("scans = %d, want 1", env.scanner.scanCount())
	}
	if env.notifier.count() != 1 {
		t.Fatalf("notices = %d, want 1 merged", env.notifier.count())
	}
	notice := env.notifier.notices[0]
	if notice.Title != "示例剧" || notice.SeasonEpisode != "S01E01-E02" ||
		notice.FileCount != 2 || notice.Storage != "115" {
		t.Fatalf("notice = %+v", notice)
	}
	if !strings.Contains(notice.Ingest, "已入库") {
		t.Fatalf("notice ingest = %q, want 已入库…", notice.Ingest)
	}

	// Idempotent re-run: nothing checked/archived/recorded, and a
	// second flush neither rescans nor renotifies.
	moves := env.mock.moves
	sum = env.run(t)
	if sum.Checked != 0 || sum.Archived != 0 || env.mock.moves != moves {
		t.Fatalf("idempotent round = %+v moves %d->%d", sum, moves, env.mock.moves)
	}
	env.post.Flush(ctx)
	if env.scanner.scanCount() != 1 || env.notifier.count() != 1 {
		t.Fatalf("re-flush rescanned/renotified: scans=%d notices=%d",
			env.scanner.scanCount(), env.notifier.count())
	}

	// Sylink cleanup leg (recycle side): empty dir is deleted
	// (into the drive recycle bin in production), a fresh video
	// stays. Junk with an old mtime but no first-seen record
	// also stays (A4: cleanup age is real first-seen, never
	// mtime; aged-junk deletion is covered by TestCleanupSylink).
	junk := env.mock.addPath("sylink/readme.txt", false, 10)
	env.mock.nodes[junk].entry.Modified = time.Now().Add(-48 * time.Hour).Unix()
	env.mock.addPath("sylink/空目录", true, 0)
	fresh := env.mock.addPath("sylink/示例剧 S01E03 2160p.mkv", false, 1200)
	env.mock.nodes[fresh].entry.Modified = time.Now().Unix()
	deletes := env.mock.deletes
	sum = env.run(t)
	if !env.mock.hasPath("sylink/readme.txt") {
		t.Fatal("junk with old mtime but no first-seen deleted (A4)")
	}
	if env.mock.hasPath("sylink/空目录") {
		t.Fatal("empty dir not cleaned from sylink")
	}
	if !env.mock.hasPath("sylink/示例剧 S01E03 2160p.mkv") {
		t.Fatal("fresh video deleted by sylink cleanup")
	}
	if env.mock.deletes <= deletes {
		t.Fatalf("cleanup deletes = %d, want > %d", env.mock.deletes, deletes)
	}
	if sum.Archived != 0 {
		t.Fatalf("cleanup round archived = %+v, want 0 (fresh only registered)", sum)
	}
}

// 光鸭 main flow: 来自：分享 -> sylink -> media + STRM -> scan/notice.
func TestFullFlowGuangyaTwoStageArchiveScanNotify(t *testing.T) {
	ctx := context.Background()
	env := newFullflowEnv(t, DriveGuangya, []Task{
		{ID: 6, Name: "光鸭来自分享→sylink", Enabled: true,
			WatchDir:   "/CloudNAS/光鸭云盘/来自：分享",
			TargetRoot: "/CloudNAS/光鸭云盘/sylink", DeleteEmptyDir: true},
		{ID: 2, Name: "光鸭归档", Enabled: true,
			WatchDir:   "/CloudNAS/光鸭云盘/sylink",
			TargetRoot: "/media/光鸭云盘", DeleteEmptyDir: true},
	})
	env.mock.addPath("media", true, 0) // API base must pre-exist
	movie := env.mock.addPath("来自：分享/示例电影 (2023) 2160p.mkv", false, 500)

	sum := env.run(t) // stability registration
	if sum.Checked != 1 || sum.Archived != 0 || env.mock.moves != 0 {
		t.Fatalf("round1 = %+v moves=%d", sum, env.mock.moves)
	}
	sum = env.run(t) // staging
	if sum.Archived != 1 {
		t.Fatalf("staging round = %+v", sum)
	}
	staged := "sylink/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv"
	if got := env.mock.pathOf(movie); got != staged {
		t.Fatalf("staged path = %q, want %q", got, staged)
	}
	if delays := env.triggerDelays(); len(delays) != 1 || delays[0] != 45*time.Second {
		t.Fatalf("triggers = %v, want [45s]", delays)
	}
	if strms := countStrm(t, env.strmRoot); len(strms) != 0 {
		t.Fatalf("staging wrote STRM: %v", strms)
	}
	env.post.Flush(ctx)
	if env.scanner.scanCount() != 0 || env.notifier.count() != 0 {
		t.Fatal("staging scanned/notified")
	}

	// Fast-triggered round: staged file was stability-registered
	// by the sylink source in the staging round (as in 115 flow).
	if _, ok, err := env.states.GetState(ctx,
		"/CloudNAS/光鸭云盘/"+staged); err != nil || !ok {
		t.Fatalf("staged file not stability-registered: ok=%v err=%v", ok, err)
	}
	sum = env.run(t)
	if sum.Archived != 1 {
		t.Fatalf("archive round = %+v", sum)
	}
	wantCloud := "media/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv"
	if got := env.mock.pathOf(movie); got != wantCloud {
		t.Fatalf("archived path = %q, want %q", got, wantCloud)
	}
	strms := countStrm(t, env.strmRoot)
	if len(strms) != 1 {
		t.Fatalf("strm files = %v, want 1", strms)
	}
	raw, err := os.ReadFile(strms[0])
	if err != nil || string(raw) !=
		"/media/光鸭云盘/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv" {
		t.Fatalf("strm = %q err=%v", raw, err)
	}
	if got := env.recordStatuses(); strings.Join(got, ",") != "staged,success" {
		t.Fatalf("records = %v", got)
	}
	env.post.Flush(ctx)
	if env.scanner.scanCount() != 1 || env.notifier.count() != 1 {
		t.Fatalf("scans=%d notices=%d, want 1/1",
			env.scanner.scanCount(), env.notifier.count())
	}
	if n := env.notifier.notices[0]; n.Title != "示例电影" ||
		n.FileCount != 1 || n.Storage != "光鸭" {
		t.Fatalf("notice = %+v", n)
	}
}

// Fallback convergence, worst case: no fast trigger, no stability
// seed (cfg.pool nil), and the archive task listed BEFORE the
// staging task (so the sylink source cannot register the staged
// file in the staging round). The plain 5-minute poll still
// converges: one extra round to register, then archive.
func TestFullFlowFallbackWithoutSeedOrTrigger(t *testing.T) {
	env := newFullflowEnv(t, DriveP115, []Task{
		{ID: 1, Name: "115open", Enabled: true,
			WatchDir:   "/CloudNAS/115open/sylink",
			TargetRoot: "/CloudNAS/115open/媒体", DeleteEmptyDir: true},
		{ID: 5, Name: "115最近接收→sylink", Enabled: true,
			WatchDir:   "/CloudNAS/115open/最近接收",
			TargetRoot: "/CloudNAS/115open/sylink", DeleteEmptyDir: true},
	})
	SetArchiveTrigger(nil) // trigger lost / not wired
	ep := env.mock.addPath("最近接收/示例剧 S01E01.mkv", false, 1000)

	env.run(t) // register landing file
	sum := env.run(t)
	if sum.Archived != 1 ||
		!strings.HasPrefix(env.mock.pathOf(ep), "sylink/") {
		t.Fatalf("staging = %+v path=%q", sum, env.mock.pathOf(ep))
	}
	// No seed: first sylink sighting only registers stability.
	sum = env.run(t)
	if sum.Archived != 0 || !strings.HasPrefix(env.mock.pathOf(ep), "sylink/") {
		t.Fatalf("unseeded round = %+v path=%q, want register-only",
			sum, env.mock.pathOf(ep))
	}
	if strms := countStrm(t, env.strmRoot); len(strms) != 0 {
		t.Fatalf("STRM before archive: %v", strms)
	}
	// Next regular poll archives + STRM + scan/notice.
	sum = env.run(t)
	if sum.Archived != 1 ||
		!strings.HasPrefix(env.mock.pathOf(ep), "媒体/") {
		t.Fatalf("fallback archive = %+v path=%q", sum, env.mock.pathOf(ep))
	}
	if strms := countStrm(t, env.strmRoot); len(strms) != 1 {
		t.Fatalf("strm files = %v, want 1", strms)
	}
	env.post.Flush(context.Background())
	if env.scanner.scanCount() != 1 || env.notifier.count() != 1 {
		t.Fatalf("scans=%d notices=%d, want 1/1",
			env.scanner.scanCount(), env.notifier.count())
	}
}

// Unlock gates串联 (pure decisions, production-shaped config:
// auto on, daily 2, per-run 1, HDHaven cap 6 in cfg / cap 0
// free-only checked separately below).
// No upstream call exists in this path, so nothing can spend.
func TestFullFlowUnlockGates(t *testing.T) {
	cfg := unlock.GateConfig{
		AutoUnlock: true, DailyMax: 2, PerRunMax: 1,
		HDHavenDirectMaxPoints: 6,
	}
	// Within budget + within cap: allowed end to end.
	if d := unlock.EvaluateGateForPrice(cfg, unlock.Usage{}, false, 6); !d.Allowed {
		t.Fatalf("gate within budget = %+v", d)
	}
	if d := unlock.CheckDirectPoints(6, cfg.DirectMaxPoints(unlock.SourceHDHaven), false); !d.Allowed {
		t.Fatalf("HDHaven price==cap = %+v", d)
	}
	// Above cap: confirmation, never silent spend.
	if d := unlock.CheckDirectPoints(7, cfg.DirectMaxPoints(unlock.SourceHDHaven), false); d.Allowed || !d.NeedsConfirm {
		t.Fatalf("HDHaven price>cap = %+v, want needs-confirm", d)
	}
	// HDHaven cap 0 = free-only: paid needs confirm, free passes.
	freeOnly := cfg
	freeOnly.HDHavenDirectMaxPoints = 0
	if d := unlock.CheckDirectPoints(1, freeOnly.DirectMaxPoints(unlock.SourceHDHaven), false); d.Allowed || !d.NeedsConfirm {
		t.Fatalf("HDHaven paid at cap0 = %+v", d)
	}
	if d := unlock.CheckDirectPoints(0, freeOnly.DirectMaxPoints(unlock.SourceHDHaven), false); !d.Allowed {
		t.Fatalf("HDHaven free at cap0 = %+v", d)
	}
	// Daily budget exhausted: paid blocked, 0-point exempt
	// (2026-12-17: 0分解锁不占每日名额)…
	exhausted := unlock.Usage{Today: 2}
	if d := unlock.EvaluateGateForPrice(cfg, exhausted, false, 3); d.Allowed || d.Paused {
		t.Fatalf("daily exhausted paid = %+v, want blocked not paused", d)
	}
	if d := unlock.EvaluateGateForPrice(cfg, exhausted, false, 0); !d.Allowed {
		t.Fatalf("daily exhausted free = %+v, want allowed", d)
	}
	// C4: free unlocks exempt from per-run too; paid still
	// blocked, manual bypasses per-run only, never daily cap.
	if d := unlock.EvaluateGateForPrice(cfg,
		unlock.Usage{Today: 2, ThisRun: 1}, false, 0); !d.Allowed {
		t.Fatalf("per-run exhausted free = %+v, want allowed (C4)", d)
	}
	if d := unlock.EvaluateGateForPrice(cfg,
		unlock.Usage{Today: 0, ThisRun: 1}, false, 3); d.Allowed {
		t.Fatalf("per-run exhausted paid = %+v, want blocked", d)
	}
	if d := unlock.EvaluateGateForPrice(cfg,
		unlock.Usage{Today: 0, ThisRun: 1}, true, 3); !d.Allowed {
		t.Fatalf("manual bypass per-run = %+v", d)
	}
	if d := unlock.EvaluateGateForPrice(cfg, exhausted, true, 3); d.Allowed {
		t.Fatalf("manual vs daily cap = %+v, want blocked", d)
	}
	// Paused semantics: 0 is paused, never unlimited — even for
	// free/manual unlocks.
	for name, paused := range map[string]unlock.GateConfig{
		"auto off":    {AutoUnlock: false, DailyMax: 2, PerRunMax: 1},
		"daily 0":     {AutoUnlock: true, DailyMax: 0, PerRunMax: 1},
		"per-run 0":   {AutoUnlock: true, DailyMax: 2, PerRunMax: 0},
		"default cfg": unlock.DefaultGateConfig(),
	} {
		if d := unlock.EvaluateGateForPrice(paused, unlock.Usage{}, true, 0); d.Allowed || !d.Paused {
			t.Fatalf("%s = %+v, want paused", name, d)
		}
	}
}

// Check-in串联： write gate closed touches nothing, success is
// idempotent for the day, and a 风控 NoRetry failure is terminal
// (PendingRetry stays false — no re-hit after cooldown expiry).
type fullflowCheckinSource struct {
	name   string
	result checkin.Result
	err    error
	calls  int
}

func (s *fullflowCheckinSource) Name() string { return s.name }
func (s *fullflowCheckinSource) Checkin(context.Context) (checkin.Result, error) {
	s.calls++
	return s.result, s.err
}

func TestFullFlowCheckinGateIdempotentNoRetry(t *testing.T) {
	ctx := context.Background()
	enabled := false
	ok := &fullflowCheckinSource{name: "115",
		result: checkin.Result{Points: 5, Detail: "签到成功"}}
	restricted := &fullflowCheckinSource{name: "hdhaven",
		result: checkin.Result{NoRetry: true,
			Detail: "风控限制，今日不再重试，明日只试一次"},
		err: errors.New("操作行为异常，已暂时限制")}
	engine := checkin.New(checkin.Options{
		Sources: []checkin.Source{ok, restricted},
		Enabled: func(context.Context) bool { return enabled },
	})

	// Gate closed: nothing attempted, no attempt consumed.
	sum, err := engine.RunOnce(ctx, false)
	if err != nil || !sum.Disabled || ok.calls != 0 || restricted.calls != 0 {
		t.Fatalf("disabled run = %+v err=%v calls=%d/%d",
			sum, err, ok.calls, restricted.calls)
	}

	// Gate open: 115 succeeds, hdhaven restriction is terminal.
	enabled = true
	sum, _ = engine.RunOnce(ctx, false) // ErrAllFailed not expected: one succeeded
	if len(sum.Outcomes) != 2 ||
		sum.Outcomes[0].Status != checkin.StatusSuccess ||
		sum.Outcomes[0].Points != 5 ||
		sum.Outcomes[1].Status != checkin.StatusFailed ||
		!sum.Outcomes[1].Terminal() ||
		!sum.Outcomes[1].NextRetryAt.IsZero() {
		t.Fatalf("first run = %+v", sum.Outcomes)
	}
	if pending, err := engine.PendingRetry(ctx); pending || err != nil {
		t.Fatalf("PendingRetry = %v, %v; want false (防续撞)", pending, err)
	}

	// Same-day re-run: success is skipped without re-calling the
	// source; the restricted source is not re-hit by the retry
	// path either (non-force pass inside the retry interval).
	sum, _ = engine.RunOnce(ctx, false)
	if sum.Outcomes[0].Status != checkin.StatusSkippedSuccess {
		t.Fatalf("re-run 115 = %+v, want skipped_success", sum.Outcomes[0])
	}
	if ok.calls != 1 || restricted.calls != 1 {
		t.Fatalf("calls = %d/%d, want 1/1 (idempotent, no re-hit)",
			ok.calls, restricted.calls)
	}
}
