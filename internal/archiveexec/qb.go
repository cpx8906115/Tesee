package archiveexec

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/store"
)

// QBArchiver returns the per-file archiver for one qb-archive
// run: choose the archive task (qb_archive_task_id, else watch
// prefix match, else first enabled — Tesee _choose_archive_task),
// recognize, then:
//   - 115 task: CloudFirst — rapid-upload to the cloud target,
//     verify landing (name+size), only then write the STRM; no
//     local archive copy, qB source untouched (keeps seeding).
//     Upload/verify failure retains a local fallback copy and
//     records the 1h-throttled retry (archive.CloudFirst +
//     PGStore retry ledger); a later success deletes the
//     recorded fallback.
//   - other tasks: local archive of a staged hardlink/copy, so
//     the qB source is never moved either.
func QBArchiver(ctx context.Context, st *store.Store, settings *store.Settings) func(
	ctx context.Context, t archive.Torrent, file string) (archive.Result, error) {
	cfg := loadConfig(ctx, settings)
	cfg.hook = currentHook()
	cfg.pool = st.Pool()
	cfg.loadLibraryRoots(ctx)
	pg := &archive.PGStore{Pool: st.Pool()}
	var once sync.Once
	var tasks []Task
	var loadErr error
	return func(ctx context.Context, t archive.Torrent, file string) (archive.Result, error) {
		once.Do(func() {
			tasks, loadErr = loadTasks(ctx, st.Pool(), false)
		})
		if loadErr != nil {
			return archive.Result{Status: archive.StatusFailed,
				SourcePath: file, Error: loadErr.Error()}, nil
		}
		return archiveQBFile(ctx, cfg, pg, tasks, t, file), nil
	}
}

func chooseTask(tasks []Task, cfg *config, contentPath, file string) *Task {
	// Disabled tasks never archive: disabling every task must
	// actually stop qB archiving (previously the fallback picked
	// tasks[0] even when disabled). Only 115 tasks are eligible
	// at all: qB 先上云再归档 means a 光鸭/local task chosen by
	// prefix/fallback must not silently local-archive instead.
	// No enabled 115 task => nil => explicit failure upstream.
	enabled := tasks[:0:0]
	for _, t := range tasks {
		if !t.Enabled {
			continue
		}
		if kind, _ := cfg.mode(t); kind != DriveP115 {
			continue
		}
		enabled = append(enabled, t)
	}
	tasks = enabled
	if cfg.qbTaskID > 0 {
		for i := range tasks {
			if tasks[i].ID == cfg.qbTaskID {
				// Explicit qb_archive_task_id must name a 115
				// task: qB 先上云再归档 rapid-uploads to 115.
				// A 光鸭/local task here silently broke the
				// cloud-first rule, so refuse and fall through
				// to prefix/enabled selection with a warning.
				if kind, _ := cfg.mode(tasks[i]); kind != DriveP115 {
					cfg.log().Warn("qb_archive_task_id points at a non-115 task; ignoring it",
						"task", tasks[i].label(), "kind", kind)
					break
				}
				return &tasks[i]
			}
		}
	}
	for i := range tasks {
		watch := strings.TrimSpace(tasks[i].WatchDir)
		if watch == "" {
			continue
		}
		// Boundary match: watch /downloads/movie must not claim
		// /downloads/movie2/... files for the wrong task.
		under := func(p string) bool {
			w := strings.TrimRight(watch, "/")
			return p == w || strings.HasPrefix(p, w+"/")
		}
		if under(file) ||
			(contentPath != "" && under(contentPath)) ||
			(cfg.qbDownload != "" && watch == cfg.qbDownload) {
			return &tasks[i]
		}
	}
	if len(tasks) > 0 {
		return &tasks[0]
	}
	return nil
}

func archiveQBFile(ctx context.Context, cfg *config, retries archive.RetryStore,
	tasks []Task, t archive.Torrent, file string) archive.Result {
	start := time.Now()
	res := archive.Result{Status: archive.StatusFailed, SourcePath: file}
	task := chooseTask(tasks, cfg, t.ContentPath, file)
	if task == nil {
		res.Error = "未找到可用的 115 归档任务（qB 先上云再归档）：未做本地归档，请先创建/启用 115 归档任务后重试"
		return res
	}
	out := cfg.recognizerFor().RecognizeTask(ctx, file, task.UseAI)
	if plan := task.planner().PlanTarget(task.archiveTask(), filepath.Base(file), out.Recognition); plan.Status == archive.StatusPlanned && !task.DryRun && !cfg.planCoveredByRoot(plan) {
		return archive.Result{Status: archive.StatusFailed, SourcePath: file, Plan: plan,
			TargetPath: plan.TargetPath, StrmPath: plan.StrmPath,
			Error: "归档落点不在任何媒体库根目录内（检查 category_rules 与库根对齐），未上云：" + plan.StrmPath}
	}
	kind, prefix := cfg.mode(*task)
	if kind == DriveP115 {
		drv, err := cfg.driveFor(kind)
		if err != nil {
			// Still plan first so dry-run/unmatched report
			// correctly without a login.
			plan := task.planner().PlanTarget(task.archiveTask(),
				filepath.Base(file), out.Recognition)
			res.Plan, res.TargetPath, res.StrmPath = plan, plan.TargetPath, plan.StrmPath
			if plan.Status != archive.StatusPlanned {
				res.Status, res.Error = plan.Status, plan.Error
				return res
			}
			if task.DryRun {
				res.Status = archive.StatusDryRun
				return res
			}
			res.Error = err.Error()
			return res
		}
		cloud := &cloudTarget{cfg: cfg, kind: kind, prefix: prefix, drv: drv}
		cf := archive.CloudFirst{
			Enabled:  true,
			Planner:  task.planner(),
			Uploader: cloud,
			Verifier: cloud,
			Retries:  retries,
			Drive:    kind,
		}
		// Local fallback only when target_root is a real local
		// directory. Cloud-logical roots (/CloudNAS/115open/媒体)
		// do not exist in the container, so the fallback copy
		// always failed and masked the real upload error; the
		// qB source stays seeding and the retry ledger + TG
		// failure record carry the alert instead.
		if info, err := os.Stat(task.TargetRoot); err == nil && info.IsDir() {
			cf.Fallback = archive.FileLocalFallback{}
		}
		if sink, ok := retries.(archive.OrphanSink); ok {
			cf.Orphans = sink
		}
		res = cf.Archive(ctx, archive.CloudRequest{
			Task: task.archiveTask(), SourcePath: file,
			Recognition: out.Recognition,
		})
	} else {
		// Unreachable while chooseTask only returns 115 tasks;
		// fail explicitly rather than local-archiving if that
		// invariant ever breaks.
		res.Error = "归档任务不是 115 任务，未做本地归档（qB 先上云再归档）"
		return res
	}
	if res.Status == archive.StatusSuccess {
		var size int64
		if info, err := os.Stat(file); err == nil {
			size = info.Size()
		}
		// Non-blocking follow-up (see postarchive.go).
		cfg.emit(ctx, eventFor(*task, kind, out, res, file, size,
			time.Since(start)))
	}
	return res
}

// archiveQBLocal archives a staged copy (hardlink when possible)
// so the qB source stays in place seeding.
func archiveQBLocal(ctx context.Context, cfg *config, task Task,
	file string, out Outcome) archive.Result {
	plan := task.planner().PlanTarget(task.archiveTask(),
		filepath.Base(file), out.Recognition)
	res := archive.Result{Status: plan.Status, SourcePath: file,
		Plan: plan, TargetPath: plan.TargetPath, StrmPath: plan.StrmPath,
		Error: plan.Error}
	if plan.Status != archive.StatusPlanned {
		return res
	}
	if task.DryRun {
		res.Status, res.Error = archive.StatusDryRun, ""
		return res
	}
	staged, err := stageFile(file)
	if err != nil {
		res.Status, res.Error = archive.StatusFailed, "暂存下载文件失败："+err.Error()
		return res
	}
	engine := archive.Engine{Enabled: true, Planner: task.planner(),
		Orphans: cfg.orphanSink(), Drive: DriveLocal, TaskID: task.ID}
	got := engine.ArchiveLocal(ctx, task.archiveTask(), staged, out.Recognition)
	got.SourcePath = file
	// Remove the staged copy in every outcome: on a move it is
	// already gone (no-op), but the same-name+size success path
	// leaves it behind in .tesee-staging forever.
	_ = os.Remove(staged)
	return got
}

// stageFile hardlinks (or copies) source into a .tesee-staging
// dir beside it; DiscoverLocal skips that dir so staged copies
// never re-enter the poll pipeline.
func stageFile(source string) (string, error) {
	dir := filepath.Join(filepath.Dir(source), ".tesee-staging")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	staged := filepath.Join(dir, filepath.Base(source))
	_ = os.Remove(staged)
	if err := os.Link(source, staged); err == nil {
		return staged, nil
	}
	info, err := os.Stat(source)
	if err != nil {
		return "", err
	}
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	outFile, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(outFile, in); err != nil {
		outFile.Close()
		_ = os.Remove(staged)
		return "", err
	}
	if err := outFile.Close(); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	_ = os.Chtimes(staged, info.ModTime(), info.ModTime())
	return staged, nil
}

// cloudTarget adapts a cloudDrive to CloudFirst's
// Uploader/Verifier over logical (mount-form) target paths.
type cloudTarget struct {
	cfg    *config
	kind   string
	prefix string
	drv    cloudDrive

	mu     sync.Mutex
	dirIDs map[string]string // target dir API path -> id
}

func (c *cloudTarget) targetDir(ctx context.Context, targetPath string,
	create bool) (dirID, name string, err error) {
	api := c.cfg.apiPath(c.kind, c.prefix, targetPath)
	dirAPI, name := path.Split(api)
	dirAPI = strings.Trim(dirAPI, "/")
	c.mu.Lock()
	if c.dirIDs == nil {
		c.dirIDs = map[string]string{}
	}
	cached, ok := c.dirIDs[dirAPI]
	c.mu.Unlock()
	if ok {
		return cached, name, nil
	}
	if create {
		dirID, err = ensureTargetDir(ctx, c.cfg, c.kind, c.cfg.apiBaseFor(c.kind, c.prefix, targetPath), c.drv, dirAPI)
	} else {
		dirID, err = c.drv.ResolveDirPath(ctx, dirAPI)
	}
	if err != nil {
		return "", name, err
	}
	c.mu.Lock()
	c.dirIDs[dirAPI] = dirID
	c.mu.Unlock()
	return dirID, name, nil
}

// Lookup implements archive.Verifier: what sits at the logical
// target path right now (found=false when the dir or file is
// absent — the pre-upload state, not an error).
func (c *cloudTarget) Lookup(ctx context.Context, targetPath string) (archive.RemoteFile, bool, error) {
	dirID, name, err := c.targetDir(ctx, targetPath, false)
	if err != nil {
		if drives.KindOf(err) == drives.KindNotFound {
			return archive.RemoteFile{}, false, nil
		}
		return archive.RemoteFile{}, false, err
	}
	entries, err := c.drv.ListDir(ctx, dirID)
	if err != nil {
		return archive.RemoteFile{}, false, err
	}
	for _, e := range entries {
		if e.Name == name && !e.IsDir {
			return archive.RemoteFile{Name: e.Name, Size: e.Size}, true, nil
		}
	}
	return archive.RemoteFile{}, false, nil
}

// Upload implements archive.Uploader: ensure the cloud target
// directory, then rapid-upload under the planned name.
func (c *cloudTarget) Upload(ctx context.Context, sourcePath, targetPath string, size int64) error {
	dirID, name, err := c.targetDir(ctx, targetPath, true)
	if err != nil {
		return fmt.Errorf("目标目录定位/创建失败: %w", err)
	}
	return c.drv.Upload(ctx, sourcePath, dirID, name, size)
}
