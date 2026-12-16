package archiveexec

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/store"
)

// PollSources builds the watch sources for one archive-poll run
// from the enabled archive_tasks. A task-load failure becomes a
// single source whose List errors, so the monitor logs it and the
// scheduler applies failure backoff instead of silently idling.
func PollSources(ctx context.Context, st *store.Store, settings *store.Settings) []archive.WatchSource {
	cfg := loadConfig(ctx, settings)
	cfg.hook = currentHook()
	cfg.pool = st.Pool()
	cfg.loadLibraryRoots(ctx)
	tasks, err := loadTasks(ctx, st.Pool(), true)
	if err != nil {
		return []archive.WatchSource{{
			Name: "archive-tasks",
			List: func(context.Context) ([]archive.FileObs, error) {
				return nil, err
			},
			Archive: func(context.Context, archive.FileObs) (archive.Result, error) {
				return archive.Result{}, err
			},
		}}
	}
	cfg.validateTaskRules(tasks)
	return buildSources(cfg, tasks)
}

func buildSources(cfg *config, tasks []Task) []archive.WatchSource {
	sources := make([]archive.WatchSource, 0, len(tasks))
	for _, task := range tasks {
		if strings.TrimSpace(task.WatchDir) == "" ||
			strings.TrimSpace(task.TargetRoot) == "" {
			cfg.log().Warn("archive task skipped: watch_dir/target_root empty",
				"task", task.label())
			continue
		}
		kind, prefix := cfg.mode(task)
		src := &taskSource{cfg: cfg, task: task, kind: kind, prefix: prefix,
			entries: map[string]drives.Entry{}, dirIndex: map[string]string{}}
		sources = append(sources, archive.WatchSource{
			Name:    src.name(),
			List:    src.list,
			Archive: src.archiveOne,
		})
	}
	return sources
}

func (c *config) log() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return slog.Default()
}

// Per-task interval throttle: the job polls every 5 minutes, a
// task with interval_minutes > 5 lists at most that often.
// Sources are rebuilt per run, so the last-list stamps live here.
var (
	taskLastListMu sync.Mutex
	taskLastList   = map[int64]time.Time{}
)

func taskDue(task Task, now time.Time) bool {
	if task.IntervalMin <= 5 {
		return true
	}
	taskLastListMu.Lock()
	defer taskLastListMu.Unlock()
	last, ok := taskLastList[task.ID]
	if ok && now.Sub(last) < time.Duration(task.IntervalMin)*time.Minute {
		return false
	}
	taskLastList[task.ID] = now
	return true
}

type taskSource struct {
	cfg    *config
	task   Task
	kind   string
	prefix string

	mu       sync.Mutex
	entries  map[string]drives.Entry // logical path -> cloud entry
	dirIndex map[string]string       // logical dir -> cloud dir id
}

func (s *taskSource) name() string {
	display := map[string]string{
		DriveP115: "115", DriveGuangya: "光鸭", DriveLocal: "本地",
	}[s.kind]
	return display + "·" + s.task.label()
}

func (s *taskSource) list(ctx context.Context) ([]archive.FileObs, error) {
	if !taskDue(s.task, time.Now()) {
		return nil, nil
	}
	if s.kind == DriveLocal {
		obs, err := archive.DiscoverLocal(s.task.WatchDir)
		if err != nil {
			return nil, err
		}
		if obs == nil {
			if _, statErr := os.Stat(s.task.WatchDir); statErr != nil {
				s.cfg.log().Warn("archive watch dir missing, skipping",
					"task", s.task.label(), "watch", s.task.WatchDir)
			}
		}
		return obs, nil
	}
	return s.listCloud(ctx)
}

const (
	maxWatchEntries = 50000
	maxWatchDirs    = 10000
)

// listCloud recursively lists the watch directory (115 sylink /
// 光鸭 来自：分享 or wherever the task points). Any directory
// failure aborts the listing: a partial list must never mark
// files processed or trigger moves on incomplete evidence. A
// missing watch dir is an empty list (no transfer has landed
// yet), matching Tesee.
func (s *taskSource) listCloud(ctx context.Context) ([]archive.FileObs, error) {
	drv, err := s.cfg.driveFor(s.kind)
	if err != nil {
		return nil, err
	}
	watchAPI := s.cfg.apiPath(s.kind, s.prefix, s.task.WatchDir)
	rootID, err := drv.ResolveDirPath(ctx, watchAPI)
	if err != nil {
		if drives.KindOf(err) == drives.KindNotFound {
			s.cfg.log().Info("archive watch dir not present yet",
				"task", s.task.label(), "watch", s.task.WatchDir)
			return nil, nil
		}
		return nil, fmt.Errorf("定位 watch 目录失败（%s）: %w", s.task.WatchDir, err)
	}
	watchLogical := "/" + strings.Trim(s.task.WatchDir, "/")
	entries := map[string]drives.Entry{}
	dirIndex := map[string]string{watchLogical: rootID}
	type queueItem struct{ id, logical string }
	queue := []queueItem{{rootID, watchLogical}}
	var obs []archive.FileObs
	dirs := 0
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		dirs++
		if dirs > maxWatchDirs || len(entries) > maxWatchEntries {
			return nil, fmt.Errorf("watch 目录过大（>%d 条目），中止本轮", maxWatchEntries)
		}
		listed, err := drv.ListDir(ctx, item.id)
		if err != nil {
			return nil, fmt.Errorf("列举 watch 目录失败（%s）: %w", item.logical, err)
		}
		sort.Slice(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
		for _, e := range listed {
			if e.Name == "" || strings.HasPrefix(e.Name, ".") {
				continue
			}
			logical := item.logical + "/" + e.Name
			if e.IsDir {
				dirIndex[logical] = e.ID
				queue = append(queue, queueItem{e.ID, logical})
				continue
			}
			entries[logical] = e
			o := archive.FileObs{Path: logical, Size: e.Size}
			if e.Modified > 0 {
				o.Mtime = time.Unix(e.Modified, 0).UTC()
			}
			obs = append(obs, o)
		}
	}
	sort.Slice(obs, func(i, j int) bool { return obs[i].Path < obs[j].Path })
	s.mu.Lock()
	s.entries, s.dirIndex = entries, dirIndex
	s.mu.Unlock()
	return obs, nil
}

func (s *taskSource) archiveOne(ctx context.Context, obs archive.FileObs) (archive.Result, error) {
	start := time.Now()
	var res archive.Result
	var out Outcome
	if s.kind == DriveLocal {
		res, out = s.archiveLocal(ctx, obs)
	} else {
		res, out = s.archiveCloud(ctx, obs)
	}
	if res.Status == archive.StatusSuccess {
		// Non-blocking follow-up: debounced library scan + TG
		// rich notice (see postarchive.go). AlreadyInCloud
		// successes scan but do not re-notify.
		s.cfg.emit(ctx, eventFor(s.task, s.kind, out, res, obs.Path,
			obs.Size, time.Since(start)))
	}
	return res, nil
}

func (s *taskSource) archiveLocal(ctx context.Context, obs archive.FileObs) (archive.Result, Outcome) {
	out := s.cfg.recognizerFor().Recognize(ctx, obs.Path)
	if plan := s.task.planner().PlanTarget(s.task.archiveTask(), path.Base(obs.Path), out.Recognition); plan.Status == archive.StatusPlanned && !s.task.DryRun && !s.cfg.planCoveredByRoot(plan) {
		return archive.Result{Status: archive.StatusFailed, SourcePath: obs.Path, Plan: plan,
			TargetPath: plan.TargetPath, StrmPath: plan.StrmPath,
			Error: "归档落点不在任何媒体库根目录内（检查 category_rules 与库根对齐），未移动源文件：" + plan.StrmPath}, out
	}
	engine := archive.Engine{Enabled: true, Planner: s.task.planner(),
		Orphans: s.cfg.orphanSink(), Drive: DriveLocal, TaskID: s.task.ID}
	return engine.ArchiveLocal(ctx, s.task.archiveTask(), obs.Path, out.Recognition), out
}

// archiveCloud executes one cloud archive: recognize -> plan ->
// (dry-run stops) -> ensure target dir -> conflict check ->
// write STRM -> move -> rename -> verify landing -> prune empty
// source dirs. An intent row (archive_orphans) is written before
// the move; post-move failures flip it to an open orphan for
// reconciliation instead of silently losing the file (the source
// has left the watch dir, so no later poll sees it again).
func (s *taskSource) archiveCloud(ctx context.Context, obs archive.FileObs) (archive.Result, Outcome) {
	res := archive.Result{Status: archive.StatusFailed, SourcePath: obs.Path, Cloud: true}
	s.mu.Lock()
	entry, ok := s.entries[obs.Path]
	dirIndex := s.dirIndex
	s.mu.Unlock()
	if !ok {
		res.Error = "源文件已不在 watch 列表（待下轮重新列举）"
		return res, Outcome{}
	}
	out := s.cfg.recognizerFor().Recognize(ctx, obs.Path)
	plan := s.task.planner().PlanTarget(s.task.archiveTask(),
		path.Base(obs.Path), out.Recognition)
	res.Plan, res.TargetPath, res.StrmPath = plan, plan.TargetPath, plan.StrmPath
	if plan.Status != archive.StatusPlanned {
		res.Status, res.Error = plan.Status, plan.Error
		return res, out
	}
	if !s.task.DryRun && !s.cfg.planCoveredByRoot(plan) {
		res.Error = "归档落点不在任何媒体库根目录内（检查 category_rules 与库根对齐），未移动源文件：" + plan.StrmPath
		return res, out
	}
	if s.task.DryRun {
		res.Status = archive.StatusDryRun
		return res, out
	}
	drv, err := s.cfg.driveFor(s.kind)
	if err != nil {
		res.Error = err.Error()
		return res, out
	}
	targetAPI := s.cfg.apiPath(s.kind, s.prefix, plan.TargetPath)
	targetDirAPI, targetName := path.Split(targetAPI)
	targetDirAPI = strings.Trim(targetDirAPI, "/")

	targetDirID, err := ensureTargetDir(ctx, s.cfg, s.kind, s.cfg.apiBaseFor(s.kind, s.prefix, plan.TargetPath), drv, targetDirAPI)
	if err != nil {
		res.Error = "目标目录定位/创建失败：" + err.Error()
		return res, out
	}
	existing, err := drv.ListDir(ctx, targetDirID)
	if err != nil {
		res.Error = "目标目录列举失败：" + err.Error()
		return res, out
	}
	for _, e := range existing {
		if e.Name != targetName {
			continue
		}
		if e.ID == entry.ID && !e.IsDir {
			// A previous run moved it and crashed before
			// recording: idempotent success, just ensure STRM.
			if err := writeStrmIfConfigured(plan); err != nil {
				res.Error = "写 STRM 失败：" + err.Error()
				if sink := s.cfg.orphanSink(); sink != nil {
					_ = sink.MarkOpen(ctx, archive.Orphan{
						Kind:  archive.OrphanMovedStrmMissing,
						Drive: s.kind, TaskID: s.task.ID,
						SourcePath: obs.Path, TargetPath: plan.TargetPath,
						StrmPath: plan.StrmPath, FileID: entry.ID,
						Size: entry.Size, Detail: err.Error(),
					})
				}
				return res, out
			}
			if sink := s.cfg.orphanSink(); sink != nil {
				_ = sink.CloseIntent(ctx, obs.Path,
					plan.TargetPath, plan.StrmPath)
			}
			res.Status = archive.StatusSuccess
			res.AlreadyInCloud = true
			return res, out
		}
		if !e.IsDir && e.Size == entry.Size {
			// Same name + same size already at target: the
			// file landed earlier (another channel/run) but
			// its STRM/scan may be missing. Complete those
			// instead of permanent conflict-skip.
			if err := writeStrmIfConfigured(plan); err != nil {
				res.Error = "补写 STRM 失败：" + err.Error()
				return res, out
			}
			res.Status = archive.StatusSuccess
			res.AlreadyInCloud = true
			return res, out
		}
		res.Status = archive.StatusSkippedConflict
		res.Error = fmt.Sprintf("目标文件已存在且大小不同（目标 %d ≠ 源 %d），跳过不覆盖，待人工核查后重试", e.Size, entry.Size)
		return res, out
	}

	// Intent before any write: if the ledger write fails, do not
	// move (an unrecorded move that then fails rename/STRM/DB is
	// invisible to every later poll).
	sink := s.cfg.orphanSink()
	orphan := archive.Orphan{Drive: s.kind, TaskID: s.task.ID,
		SourcePath: obs.Path, TargetPath: plan.TargetPath,
		StrmPath: plan.StrmPath, FileID: entry.ID, Size: entry.Size}
	if sink != nil {
		if err := sink.BeginIntent(ctx, orphan); err != nil {
			res.Error = "归档意图台账写入失败，未移动源文件：" + err.Error()
			return res, out
		}
	}
	// STRM first (local small text). On post-move failure the
	// STRM is kept and the orphan row points at it: deleting the
	// STRM would lose the only pointer to a file that may already
	// sit in the target dir. Without a sink (unit tests) the
	// legacy remove-on-failure behaviour is kept.
	strmPreExisted := false
	if plan.StrmPath != "" {
		if _, err := os.Stat(plan.StrmPath); err == nil {
			strmPreExisted = true
		}
		if err := writeStrmIfConfigured(plan); err != nil {
			res.Error = "写 STRM 失败：" + err.Error()
			if sink != nil {
				// Nothing moved yet; source stays for retry.
				_ = sink.CloseIntent(ctx, obs.Path,
					plan.TargetPath, plan.StrmPath)
			}
			return res, out
		}
	}
	fail := func(kind, format string, args ...any) archive.Result {
		res.Error = fmt.Sprintf(format, args...)
		if sink != nil {
			orphan.Kind = kind
			orphan.Detail = res.Error
			_ = sink.MarkOpen(ctx, orphan)
		} else if plan.StrmPath != "" && !strmPreExisted {
			_ = os.Remove(plan.StrmPath)
		}
		return res
	}
	if err := drv.Move(ctx, entry.ID, targetDirID); err != nil {
		// Uncertain: the drive may have moved it before the
		// error (timeout). Reconciliation checks both dirs;
		// never assume either way, never delete cloud files.
		return fail(archive.OrphanMoveUncertain, "云盘移动失败：%v", err), out
	}
	if targetName != path.Base(obs.Path) {
		if err := drv.Rename(ctx, entry.ID, targetName); err != nil {
			return fail(archive.OrphanMovedUnverified,
				"云盘重命名失败：%v", err), out
		}
	}
	if !s.verifyLanded(ctx, drv, targetDirID, entry.ID, targetName) {
		return fail(archive.OrphanMovedUnverified,
			"移动后未在目标目录核实到文件"), out
	}
	if s.task.DeleteEmptyDir {
		s.pruneEmptyDirs(ctx, drv, obs.Path, dirIndex)
	}
	res.Status = archive.StatusSuccess
	return res, out
}

func writeStrmIfConfigured(plan archive.Plan) error {
	if plan.StrmPath == "" {
		return nil
	}
	return archive.WriteStrmAtomic(plan.StrmPath, archive.StrmContent(plan.TargetPath))
}

// verifyLanded lists the target directory until the moved entry
// shows under its final name (3 attempts, Tesee parity).
func (s *taskSource) verifyLanded(ctx context.Context, drv cloudDrive,
	dirID, fileID, name string) bool {
	delay := s.cfg.verifyDelay
	if delay == 0 {
		delay = 500 * time.Millisecond
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
			}
		}
		entries, err := drv.ListDir(ctx, dirID)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.ID == fileID && e.Name == name {
				return true
			}
		}
	}
	return false
}

// pruneEmptyDirs deletes emptied source directories upward from
// the file's parent to (never including) the watch root.
// Best-effort: any failure stops the climb silently.
func (s *taskSource) pruneEmptyDirs(ctx context.Context, drv cloudDrive,
	sourcePath string, dirIndex map[string]string) {
	watch := "/" + strings.Trim(s.task.WatchDir, "/")
	current := path.Dir(sourcePath)
	for current != watch && strings.HasPrefix(current, watch+"/") {
		dirID, ok := dirIndex[current]
		if !ok {
			return
		}
		entries, err := drv.ListDir(ctx, dirID)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := drv.Delete(ctx, dirID); err != nil {
			return
		}
		current = path.Dir(current)
	}
}
