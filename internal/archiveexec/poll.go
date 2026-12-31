package archiveexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/archive"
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
		// Audio mirrors run as 链接同步 (RunLinkSync), never
		// through archive recognition; skip here to avoid
		// double-running the same tree.
		if isAudioTask(task) {
			continue
		}
		if strings.TrimSpace(task.WatchDir) == "" ||
			strings.TrimSpace(task.TargetRoot) == "" {
			cfg.log().Warn("archive task skipped: watch_dir/target_root empty",
				"task", task.label())
			continue
		}
		kind, prefix := cfg.mode(task)
		src := &taskSource{cfg: cfg, task: task, kind: kind, prefix: prefix,
			entries: map[string]drives.Entry{}, dirIndex: map[string]string{}}
		ws := archive.WatchSource{
			Name:    src.name(),
			TaskID:  task.ID,
			List:    src.list,
			Archive: src.archiveOne,
		}
		if isAudioTask(task) {
			ws.Accept = archive.IsAudio
			ws.MaxPerRun = 200000
			ws.SkipStability = true
			ws.NoRecord = true
		}
		sources = append(sources, ws)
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

// subtitleOnly guards the typed-nil settings in unit tests.
func (s *taskSource) subtitleOnly(ctx context.Context) bool {
	return s.cfg.settings != nil && archive.SubtitleOnlyEnabled(ctx, s.cfg.settings)
}

// skipWarn throttles the visible warning for a silently-skipped
// source (manual-verification pause / auth backoff / missing
// watch dir): first occurrence and then hourly per task+reason,
// so a stuck source is visible in the log without spamming
// every 5-minute cycle. These used to be Debug-only, which made
// a paused source indistinguishable from an idle success.
var (
	skipWarnMu   sync.Mutex
	skipWarnLast = map[string]time.Time{}
)

func (s *taskSource) skipWarn(reason string, args ...any) {
	key := fmt.Sprintf("%d/%s", s.task.ID, reason)
	now := time.Now()
	skipWarnMu.Lock()
	last, ok := skipWarnLast[key]
	if ok && now.Sub(last) < time.Hour {
		skipWarnMu.Unlock()
		s.cfg.log().Debug("archive poll skipped: "+reason, args...)
		return
	}
	skipWarnLast[key] = now
	skipWarnMu.Unlock()
	s.cfg.log().Warn("archive poll skipped: "+reason, args...)
}

func (s *taskSource) name() string {
	display := map[string]string{
		DriveP115: "115", DriveGuangya: "光鸭", DriveLocal: "本地",
	}[s.kind]
	return display + "·" + s.task.label()
}

func (s *taskSource) list(ctx context.Context) ([]archive.FileObs, error) {
	// 115 911 manual-verification pause: do not keep hitting
	// a captcha-gated account every cycle. One recheck
	// attempt is allowed after ManualRecheckInterval; a
	// success clears the pause (RecordSuccess below), a
	// repeated 911 re-pauses and re-alerts at most per 6h.
	if s.kind == DriveP115 && drives.ManualVerificationPaused(s.kind) {
		snap := drives.LoginHealthSnapshot(s.kind)
		s.skipWarn("115 manual verification pause",
			"task", s.task.label(),
			"since", snap.ManualSince.Format("2006-01-02 15:04:05"),
			"recheck_at", snap.ManualRecheckAt.Format("2006-01-02 15:04:05"))
		// Explicit failure, never a silent success (A6): the
		// job records failed until the operator verifies or
		// the hourly recheck succeeds. No cloud call is made.
		err := fmt.Errorf("115 需要人工安全验证，归档轮询暂停（任务 %s，复检 %s）",
			s.task.label(), snap.ManualRecheckAt.Format("01-02 15:04"))
		s.cfg.observeLoginError(ctx, s.kind, err)
		return nil, err
	}
	if s.kind == DriveP115 || s.kind == DriveGuangya {
		// Auth-failure backoff (core/drives/health.go): a
		// drive whose login just failed auth is not re-listed
		// every poll cycle — that was one job_runs failure +
		// global-log WARN per cycle (45 in a day for an
		// expired 115 login). Skip quietly until NextProbe;
		// then one list runs and re-judges (a re-login via QR
		// or a successful manual test resets the tracker and
		// polling resumes at once). Checked before taskDue so
		// a skipped cycle does not consume the task interval.
		if !drives.ShouldProbeLogin(s.kind) {
			snap := drives.LoginHealthSnapshot(s.kind)
			s.skipWarn("drive login in auth backoff",
				"drive", s.kind, "task", s.task.label(),
				"consecutive_failures", snap.Consecutive,
				"expired", snap.Expired,
				"next_probe", snap.NextProbe.Format("2006-01-02 15:04:05"))
			// Explicit failure + TG alert (deduped 6h), never
			// a silent success (A6). Still no cloud call until
			// NextProbe, so 风控/backoff behaviour is unchanged;
			// only the job outcome stops lying.
			label := map[string]string{DriveP115: "115", DriveGuangya: "光鸭"}[s.kind]
			err := fmt.Errorf("%s 登录已失效，请重新登录（任务 %s，连续失败 %d 次，下次复检 %s）：%s",
				label, s.task.label(), snap.Consecutive,
				snap.NextProbe.Format("01-02 15:04"), snap.LastError)
			s.cfg.observeLoginError(ctx, s.kind, err)
			return nil, err
		}
	}
	// An unfinished audio sync (checkpoint present) resumes
	// on the next poll regardless of the daily interval.
	if !(isAudioTask(s.task) && s.loadAudioCheckpoint(ctx) != nil) &&
		!taskDue(s.task, time.Now()) {
		return nil, nil
	}
	if s.kind == DriveLocal {
		discover := archive.DiscoverLocal
		if isAudioTask(s.task) {
			discover = archive.DiscoverLocalAudio
		}
		if s.subtitleOnly(ctx) {
			discover = archive.DiscoverLocalSubtitles
		}
		obs, err := discover(s.task.WatchDir)
		if err != nil {
			return nil, err
		}
		if obs == nil {
			if _, statErr := os.Stat(s.task.WatchDir); statErr != nil {
				s.skipWarn("local watch dir missing",
					"task", s.task.label(), "watch", s.task.WatchDir)
			}
		}
		s.cfg.log().Info("archive poll listed",
			"task", s.task.label(), "drive", s.kind,
			"watch", s.task.WatchDir, "candidates", len(obs))
		return obs, nil
	}
	obs, err := s.listCloud(ctx)
	if err != nil {
		// Transient cloud network/throttle failures are routine:
		// clients already retry internally, and one failed list
		// must not fail the whole job (ERROR in the log page).
		// Degrade to a quiet skip; only a sustained streak
		// (>=3 consecutive, ~15m) escalates, then at most hourly.
		if isTransientListError(err) {
			if n, escalate := noteTransientListFailure(s.kind, s.task.ID, time.Now()); !escalate {
				s.cfg.log().Warn("archive poll: transient list failure, skipping source this round",
					"drive", s.kind, "task", s.task.label(), "streak", n, "err", err)
				return nil, nil
			} else {
				s.cfg.log().Warn("archive poll: transient list failures sustained, escalating",
					"drive", s.kind, "task", s.task.label(), "streak", n, "err", err)
			}
		}
		// Record auth failures in the shared login-health
		// tracker so the panel stops showing 已登录 and the
		// backoff above gates the next cycles. Non-auth
		// errors say nothing about the login and are not
		// recorded.
		if isLoginExpiredError(err) {
			drives.RecordAuthFailure(s.kind, err)
		}
		// Login expiry （请重新登录/登录超时） alerts over TG,
		// deduped per source (login_alert.go); other errors
		// are ignored there.
		s.cfg.observeLoginError(ctx, s.kind, err)
		return nil, err
	}
	clearTransientListFailure(s.kind, s.task.ID)
	drives.RecordSuccess(s.kind)
	s.cfg.observeLoginOK(s.kind)
	return obs, nil
}

const (
	maxWatchEntries = 50000
	maxWatchDirs    = 10000
	// Audio libraries run to tens of thousands of tracks;
	// scanned (not retained) entries get a far higher cap.
	maxAudioScanned = 600000
	maxAudioDirs    = 100000
)

// listCloud recursively lists the watch directory (115 sylink /
// 光鸭 来自：分享 or wherever the task points). Any directory
// failure aborts the listing: a partial list must never mark
// files processed or trigger moves on incomplete evidence. A
// missing watch dir is an empty list (no transfer has landed
// yet), matching Tesee.
func (s *taskSource) listCloud(ctx context.Context) ([]archive.FileObs, error) {
	if isAudioTask(s.task) {
		return s.syncAudio(ctx)
	}
	drv, err := s.cfg.driveFor(s.kind)
	if err != nil {
		return nil, err
	}
	watchAPI := s.cfg.apiPath(s.kind, s.prefix, s.task.WatchDir)
	rootID, err := drv.ResolveDirPath(ctx, watchAPI)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if drives.KindOf(err) == drives.KindNotFound {
			s.skipWarn("watch dir not present",
				"task", s.task.label(), "watch", s.task.WatchDir,
				"api_path", watchAPI)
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
	scanned := 0
	audioTask := isAudioTask(s.task)
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		dirs++
		dirCap, entryCap := maxWatchDirs, maxWatchEntries
		if audioTask {
			dirCap, entryCap = maxAudioDirs, maxAudioScanned
		}
		if dirs > dirCap || scanned > entryCap {
			return nil, fmt.Errorf("watch 目录过大（>%d 条目），中止本轮", entryCap)
		}
		listed, err := drv.ListDir(ctx, item.id)
		if err != nil {
			if ctx.Err() != nil {
				// Shutdown/deploy interrupt, not a listing failure.
				return nil, ctx.Err()
			}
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
			scanned++
			if audioTask && !archive.IsAudio(e.Name) {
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
	if isSylinkTask(s.task) || isLandingTask(s.task) {
		// 清理 sylink/落地目录旧文件 (empty dirs / old junk /
		// stale processed videos) before this round archives.
		if s.cleanupSylink(ctx, drv, entries, dirIndex, watchLogical, time.Now()) > 0 {
			obs = obs[:0]
			for logical, e := range entries {
				o := archive.FileObs{Path: logical, Size: e.Size}
				if e.Modified > 0 {
					o.Mtime = time.Unix(e.Modified, 0).UTC()
				}
				obs = append(obs, o)
			}
		}
	}
	sort.Slice(obs, func(i, j int) bool { return obs[i].Path < obs[j].Path })
	s.mu.Lock()
	s.entries, s.dirIndex = entries, dirIndex
	s.mu.Unlock()
	// Per-source listing counts every round: "poll success but
	// nothing archived" must be diagnosable from the log alone
	// (dirs/files seen vs candidates handed to the monitor).
	s.cfg.log().Info("archive poll listed",
		"task", s.task.label(), "drive", s.kind,
		"watch", s.task.WatchDir,
		"dirs", dirs, "files", scanned, "candidates", len(obs))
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
	if s.kind != DriveLocal {
		// A login can also die mid-archive (list succeeded,
		// move/rename then hit 请重新登录）; Result.Error is
		// flattened text, classified in login_alert.go.
		if res.Status == archive.StatusSuccess {
			s.cfg.observeLoginOK(s.kind)
		} else if res.Error != "" {
			s.cfg.observeLoginError(ctx, s.kind, errors.New(res.Error))
		}
	}
	if res.Status == archive.StatusSuccess && !archive.IsAudio(obs.Path) {
		// Non-blocking follow-up: debounced library scan + TG
		// rich notice (see postarchive.go). AlreadyInCloud
		// successes scan but do not re-notify.
		s.cfg.emit(ctx, eventFor(s.task, s.kind, out, res, obs.Path,
			obs.Size, time.Since(start)))
	}
	return res, nil
}

// isAudioTask reports whether a task archives music/audiobooks:
// its STRM root is a music/audiobooks directory, or the watch /
// target path names one （音乐/music/有声书/audiobook). Audio
// files archive straight to STRM preserving the watch-relative
// directory structure — no TMDB recognition.
func isAudioTask(task Task) bool {
	for _, p := range []string{task.StrmRoot, task.WatchDir, task.TargetRoot} {
		lower := strings.ToLower(p)
		base := path.Base(strings.TrimRight(lower, "/"))
		if base == "music" || base == "audiobooks" || base == "audiobook" ||
			strings.Contains(p, "音乐") || strings.Contains(p, "有声书") {
			return true
		}
	}
	return false
}

// audioPlan builds the direct-to-STRM plan for one audio file:
// target keeps the watch-relative path under TargetRoot, STRM
// mirrors it under StrmRoot.
func (s *taskSource) audioPlan(obsPath string) archive.Plan {
	plan := archive.Plan{Status: archive.StatusFailed}
	watch := "/" + strings.Trim(s.task.WatchDir, "/")
	rel := strings.TrimPrefix(obsPath, watch+"/")
	if rel == obsPath || rel == "" || strings.Contains(rel, "..") {
		plan.Error = "音频文件不在监控目录内：" + obsPath
		return plan
	}
	targetRoot := strings.TrimRight(s.task.TargetRoot, "/")
	if targetRoot == "" {
		plan.Error = "任务未配置 target_root"
		return plan
	}
	plan.Relpath = rel
	// STRM-only sync: the cloud file stays where it is, the
	// STRM points at its current logical path. TargetRoot is
	// not used for audio (no bulk cloud move / 风控）.
	_ = targetRoot
	plan.TargetPath = obsPath
	if strmRoot := strings.TrimRight(s.task.StrmRoot, "/"); strmRoot != "" {
		plan.StrmPath = strmRoot + "/" + archive.StrmRelpath(rel)
	}
	plan.Status = archive.StatusPlanned
	return plan
}

// recognize routes fixed-mapping tasks (schema v29) to the
// pinned work; everything else keeps normal recognition.
func (s *taskSource) recognize(ctx context.Context, obs archive.FileObs) Outcome {
	p := obs.Path
	if s.task.FixedTMDBID > 0 {
		return s.cfg.recognizerFor().RecognizeFixed(ctx, p,
			s.task.FixedTMDBID, s.task.FixedMediaType, s.task.FixedSeason)
	}
	// Siblings from this round's listing: bare-number episode
	// packs (01.mkv..08.mkv) must not search as movie titles.
	dir := path.Dir(p)
	var siblings []string
	s.mu.Lock()
	for logical := range s.entries {
		if path.Dir(logical) == dir {
			siblings = append(siblings, path.Base(logical))
		}
	}
	s.mu.Unlock()
	return s.cfg.recognizerFor().RecognizeTaskContext(ctx, p, s.task.UseAI,
		RecognizeContext{FileSize: obs.Size, Siblings: siblings})
}

// alreadyInLibrary reports whether this recognition's episode
// (or movie) is already in items, or its STRM already exists —
// the skip_existing gate for fixed-mapping追更 sources whose
// back-catalogue overlaps the library.
func (s *taskSource) alreadyInLibrary(ctx context.Context, out Outcome, plan archive.Plan) bool {
	if !s.task.SkipExisting || out.Recognition.Match == nil {
		return false
	}
	if plan.StrmPath != "" {
		if _, err := os.Stat(plan.StrmPath); err == nil {
			return true
		}
	}
	if s.cfg.pool == nil {
		return false
	}
	m := out.Recognition.Match
	var exists bool
	var err error
	if m.MediaType == "tv" && out.Recognition.Season != nil && out.Recognition.Episode != nil {
		err = s.cfg.pool.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM items
WHERE tmdb_id=$1 AND type='episode' AND season_no=$2 AND episode_no=$3)`,
			m.ID, *out.Recognition.Season, *out.Recognition.Episode).Scan(&exists)
	} else {
		err = s.cfg.pool.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM items WHERE tmdb_id=$1 AND type IN ('movie','series'))`,
			m.ID).Scan(&exists)
	}
	return err == nil && exists
}

func displayTitle(out Outcome) string {
	if out.Recognition.Match == nil {
		return ""
	}
	t := out.Recognition.Match.Title
	if out.Recognition.Season != nil && out.Recognition.Episode != nil {
		t += fmt.Sprintf(" S%02dE%02d", *out.Recognition.Season, *out.Recognition.Episode)
	}
	return t
}

func (s *taskSource) archiveLocal(ctx context.Context, obs archive.FileObs) (archive.Result, Outcome) {
	if archive.IsAudio(obs.Path) && isAudioTask(s.task) && !s.subtitleOnly(ctx) {
		plan := s.audioPlan(obs.Path)
		if plan.Status == archive.StatusPlanned && !s.task.DryRun && !s.cfg.planCoveredByRoot(plan) {
			return archive.Result{Status: archive.StatusFailed, SourcePath: obs.Path, Plan: plan,
				TargetPath: plan.TargetPath, StrmPath: plan.StrmPath,
				Error: "归档落点不在任何媒体库根目录内（检查 category_rules 与库根对齐），未移动源文件：" + plan.StrmPath}, Outcome{}
		}
		engine := archive.Engine{Enabled: true, Planner: s.task.planner(),
			Orphans: s.cfg.orphanSink(), Drive: DriveLocal, TaskID: s.task.ID}
		return engine.ArchiveLocalPlan(ctx, s.task.archiveTask(), obs.Path, plan), Outcome{}
	}
	out := s.recognize(ctx, obs)
	if s.subtitleOnly(ctx) {
		engine := archive.Engine{Enabled: true, Planner: s.task.planner(),
			Orphans: s.cfg.orphanSink(), Drive: DriveLocal, TaskID: s.task.ID}
		return engine.ArchiveSubtitleLocal(ctx, s.task.archiveTask(), obs.Path, out.Recognition), out
	}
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
	if s.subtitleOnly(ctx) {
		res.Status = archive.StatusSkipped
		res.Error = "仅字幕模式：云盘字幕暂不支持自动归档（本地字幕可归档），未移动源文件"
		res.Detail = res.Error
		return res, Outcome{}
	}
	s.mu.Lock()
	entry, ok := s.entries[obs.Path]
	dirIndex := s.dirIndex
	s.mu.Unlock()
	if !ok {
		res.Error = "源文件已不在 watch 列表（待下轮重新列举）"
		return res, Outcome{}
	}
	staging := isStagingTask(s.task)
	var out Outcome
	var plan archive.Plan
	if archive.IsAudio(obs.Path) && isAudioTask(s.task) {
		plan = s.audioPlan(obs.Path)
	} else {
		out = s.recognize(ctx, obs)
		plan = s.task.planner().PlanTarget(s.task.archiveTask(),
			path.Base(obs.Path), out.Recognition)
	}
	if staging {
		plan.StrmPath = "" // STRM is written by the sylink stage
	}
	res.Plan, res.TargetPath, res.StrmPath = plan, plan.TargetPath, plan.StrmPath
	res.DisplayTitle = displayTitle(out)
	if res.DisplayTitle == "" && archive.IsAudio(obs.Path) {
		res.DisplayTitle = path.Base(obs.Path)
	}
	if plan.Status != archive.StatusPlanned {
		res.Status, res.Error = plan.Status, plan.Error
		return res, out
	}
	if s.alreadyInLibrary(ctx, out, plan) {
		res.Status = archive.StatusSkippedExisting
		res.Detail = "已在媒体库中，跳过不重复归档，源文件留置：" + obs.Path
		return res, out
	}
	if !staging && !s.task.DryRun && !s.cfg.planCoveredByRoot(plan) {
		res.Error = "归档落点不在任何媒体库根目录内（检查 category_rules 与库根对齐），未移动源文件：" + plan.StrmPath
		return res, out
	}
	if s.task.DryRun {
		res.Status = archive.StatusDryRun
		return res, out
	}
	if archive.IsAudio(obs.Path) && isAudioTask(s.task) {
		// STRM-only: write the pointer, never move the cloud file.
		if plan.StrmPath != "" {
			if existing, err := os.ReadFile(plan.StrmPath); err == nil &&
				string(existing) == archive.StrmContent(plan.TargetPath) {
				res.AlreadyInCloud = true
			} else if err := writeStrmIfConfigured(plan); err != nil {
				res.Error = "写 STRM 失败：" + err.Error()
				return res, out
			}
		}
		res.Status = archive.StatusSuccess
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
		if s.task.SkipExisting && !e.IsDir && e.ID != entry.ID {
			res.Status = archive.StatusSkippedExisting
			res.Detail = "目标已有同名文件，跳过不重复归档，源文件留置：" + obs.Path
			return res, out
		}
		if e.ID == entry.ID && !e.IsDir {
			// A previous run moved it and crashed before
			// recording: idempotent success, just ensure STRM.
			if err := writeStrmIfConfigured(plan); err != nil {
				res.Error = "写 STRM 失败：" + err.Error()
				if sink := s.cfg.orphanSink(); sink != nil {
					archive.MarkOpenOrReport(ctx, sink, archive.Orphan{
						Kind:  archive.OrphanMovedStrmMissing,
						Drive: s.kind, TaskID: s.task.ID,
						SourcePath: obs.Path, TargetPath: plan.TargetPath,
						StrmPath: plan.StrmPath, FileID: entry.ID,
						Size: entry.Size, Detail: err.Error(),
					}, &res)
				}
				return res, out
			}
			if sink := s.cfg.orphanSink(); sink != nil {
				archive.CloseIntentOrReport(ctx, sink, obs.Path,
					plan.TargetPath, plan.StrmPath, &res)
			}
			res.Status = archive.StatusSuccess
			if staging {
				res.Status = archive.StatusStaged
				mtime := obs.Mtime
				if e.Modified > 0 {
					mtime = time.Unix(e.Modified, 0).UTC()
				}
				s.seedStability(ctx, plan.TargetPath, entry.Size, mtime)
				triggerArchiveSoon()
			}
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
			if staging || isSylinkTask(s.task) {
				// Two-stage flow: the renamed copy already
				// sits in sylink / the library, so this
				// duplicate source is sylink/landing junk.
				// Delete it (recycle bin, emptied 12-hourly)
				// instead of leaving it to be re-listed.
				if err := drv.Delete(ctx, entry.ID); err != nil {
					res.Detail = "目标已有同名同大小文件，重复源删除失败：" + err.Error()
				} else {
					res.Detail = "目标已有同名同大小文件，重复源已清理：" + obs.Path
				}
				if staging {
					res.Status = archive.StatusStaged
					mtime := obs.Mtime
					if e.Modified > 0 {
						mtime = time.Unix(e.Modified, 0).UTC()
					}
					s.seedStability(ctx, plan.TargetPath, e.Size, mtime)
					triggerArchiveSoon()
				}
				return res, out
			}
			// Source retained explicitly (P3-15): same
			// name+size is not proof of same content, so
			// neither copy is deleted; the record/log
			// must say the source was left in place.
			res.Detail = "目标已有同名同大小文件（未核实内容一致），源文件留置未删：" + obs.Path
			slog.Default().Warn("archive poll: same name+size at target, source retained",
				"source", obs.Path, "target", plan.TargetPath, "size", entry.Size)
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
				archive.CloseIntentOrReport(ctx, sink, obs.Path,
					plan.TargetPath, plan.StrmPath, &res)
			}
			return res, out
		}
	}
	fail := func(kind, format string, args ...any) archive.Result {
		res.Error = fmt.Sprintf(format, args...)
		if sink != nil {
			orphan.Kind = kind
			orphan.Detail = res.Error
			archive.MarkOpenOrReport(ctx, sink, orphan, &res)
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
	landed, landedMtime := s.verifyLanded(ctx, drv, targetDirID, entry.ID, targetName)
	if !landed {
		return fail(archive.OrphanMovedUnverified,
			"移动后未在目标目录核实到文件"), out
	}
	if s.task.DeleteEmptyDir {
		s.pruneEmptyDirs(ctx, drv, obs.Path, dirIndex)
	}
	if staging {
		res.Status = archive.StatusStaged
		res.Detail = "已识别重命名并转移到 sylink，30-60 秒后触发归档"
		if landedMtime.IsZero() {
			landedMtime = obs.Mtime
		}
		s.seedStability(ctx, plan.TargetPath, entry.Size, landedMtime)
		triggerArchiveSoon()
		return res, out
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
	dirID, fileID, name string) (bool, time.Time) {
	delay := s.cfg.verifyDelay
	if delay == 0 {
		delay = 500 * time.Millisecond
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, time.Time{}
			case <-time.After(delay):
			}
		}
		entries, err := drv.ListDir(ctx, dirID)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.ID == fileID && e.Name == name {
				if e.Modified > 0 {
					return true, time.Unix(e.Modified, 0).UTC()
				}
				return true, time.Time{}
			}
		}
	}
	return false, time.Time{}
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

// --- transient list-failure degradation ---------------------------
// A single 光鸭/115 network blip used to fail the whole
// archive-poll job and surface as ERROR (2026-12-23 screenshot:
// two isolated failures hours apart, each an ERROR row). The
// drive clients already retry transport errors internally, so a
// list failure that still escapes is either a longer outage or a
// throttle: skip that source this round, keep other sources
// archiving, and only escalate after a sustained streak.

func isTransientListError(err error) bool {
	// Login expiry / manual verification have their own
	// backoff + alert path; never degrade them as network.
	if isLoginExpiredError(err) || isManualVerificationError(err) {
		return false
	}
	switch drives.KindOf(err) {
	case drives.KindNetwork, drives.KindThrottle, drives.KindUnknown:
		return true
	}
	return false
}

type transientStreak struct {
	n            int
	lastEscalate time.Time
}

var (
	transientMu      sync.Mutex
	transientStreaks = map[string]*transientStreak{}
)

// noteTransientListFailure records one transient failure and
// reports whether it should escalate to a job failure: at the
// 3rd consecutive failure, then at most once per hour while the
// outage continues.
func noteTransientListFailure(kind string, taskID int64, now time.Time) (int, bool) {
	key := fmt.Sprintf("%s/%d", kind, taskID)
	transientMu.Lock()
	defer transientMu.Unlock()
	st := transientStreaks[key]
	if st == nil {
		st = &transientStreak{}
		transientStreaks[key] = st
	}
	st.n++
	if st.n >= 3 && (st.lastEscalate.IsZero() || now.Sub(st.lastEscalate) >= time.Hour) {
		st.lastEscalate = now
		return st.n, true
	}
	return st.n, false
}

func clearTransientListFailure(kind string, taskID int64) {
	transientMu.Lock()
	delete(transientStreaks, fmt.Sprintf("%s/%d", kind, taskID))
	transientMu.Unlock()
}
