package tools

// 115 rapid upload （秒传） task execution, ported from Tesee
// app/rapid.py run_rapid_task:
//
//   - A task is a source directory + target cid/path. Execution
//     recursively scans the source (hidden files/dirs skipped, dir
//     symlinks not followed), hashes each file (SHA1 + preid via
//     drives.HashFile) and rapid-inits it into the mirrored remote
//     directory (subdirectories created level by level, existing
//     ones reused; same name+size already present = skipped_exists).
//   - dry_run only probes the rapid hit (RapidOnly: status-7
//     challenge handled, no OSS traffic, no remote mkdir):
//     dry_hit / dry_miss / dry_exists.
//   - Non-dry with upload_fallback=false stops at need_upload on a
//     rapid miss; with fallback=true it OSS-uploads (uploaded).
//   - Incremental: rapid_states rows with unchanged size+mtime_ns
//     and a success status are skipped without a history row;
//     failed/need_upload files are retried on the next run/retry.
//   - One file failing never aborts the run; the run row carries
//     counters + message, every processed file a history row.
//   - Same-task re-entry is refused (409) while a run is executing
//     in this process; a stale DB 'running' row (process restart)
//     is marked failed and the retry proceeds.
//
// Source files are never deleted by this backend (delete_source
// exists in the schema for Tesee parity/import, execution ignores
// it — deletion stays an explicit operator action elsewhere).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/httpx"
)

type rapidTask struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	SourceDir       string     `json:"source_dir"`
	TargetCID       string     `json:"target_cid"`
	TargetPath      string     `json:"target_path"`
	Enabled         bool       `json:"enabled"`
	DryRun          bool       `json:"dry_run"`
	DeleteSource    bool       `json:"delete_source"`
	UploadFallback  bool       `json:"upload_fallback"`
	IntervalMinutes int        `json:"interval_minutes"`
	LastRunAt       *time.Time `json:"last_run_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	Running         bool       `json:"running"`
	LatestRun       *rapidRun  `json:"latest_run,omitempty"`
}

type rapidRun struct {
	ID         int64      `json:"id"`
	TaskID     int64      `json:"task_id"`
	Status     string     `json:"status"` // running / completed / failed
	Total      int        `json:"total"`
	RapidOK    int        `json:"rapid_ok"`
	Uploaded   int        `json:"uploaded"`
	Skipped    int        `json:"skipped"`
	NeedUpload int        `json:"need_upload"`
	Failed     int        `json:"failed"`
	Message    string     `json:"message,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type rapidHistoryRow struct {
	ID         int64     `json:"id"`
	RunID      *int64    `json:"run_id,omitempty"`
	TaskID     *int64    `json:"task_id,omitempty"`
	FileName   string    `json:"file_name"`
	RelPath    string    `json:"rel_path"`
	Size       int64     `json:"size"`
	SHA1       string    `json:"sha1,omitempty"`
	PreID      string    `json:"preid,omitempty"`
	Status     string    `json:"status"`
	TargetPath string    `json:"target_path,omitempty"`
	Pickcode   string    `json:"pickcode,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

const rapidTaskCols = `id,name,source_dir,target_cid,target_path,enabled,
dry_run,delete_source,upload_fallback,interval_minutes,last_run_at,
created_at,updated_at`

func scanRapidTask(row interface{ Scan(...any) error }) (rapidTask, error) {
	var t rapidTask
	err := row.Scan(&t.ID, &t.Name, &t.SourceDir, &t.TargetCID, &t.TargetPath,
		&t.Enabled, &t.DryRun, &t.DeleteSource, &t.UploadFallback,
		&t.IntervalMinutes, &t.LastRunAt, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

const rapidRunCols = `id,task_id,status,total,rapid_ok,uploaded,skipped,
need_upload,failed,message,started_at,finished_at`

func scanRapidRun(row interface{ Scan(...any) error }) (rapidRun, error) {
	var r rapidRun
	err := row.Scan(&r.ID, &r.TaskID, &r.Status, &r.Total, &r.RapidOK,
		&r.Uploaded, &r.Skipped, &r.NeedUpload, &r.Failed, &r.Message,
		&r.StartedAt, &r.FinishedAt)
	return r, err
}

func (s *Service) getRapidTask(ctx context.Context, id int64) (rapidTask, error) {
	t, err := scanRapidTask(s.st.Pool().QueryRow(ctx,
		`SELECT `+rapidTaskCols+` FROM rapid_tasks WHERE id=$1`, id))
	if err != nil {
		return t, err
	}
	run, err := scanRapidRun(s.st.Pool().QueryRow(ctx,
		`SELECT `+rapidRunCols+` FROM rapid_runs WHERE task_id=$1
		 ORDER BY id DESC LIMIT 1`, id))
	if err == nil {
		t.LatestRun = &run
	}
	s.rapidMu.Lock()
	t.Running = s.rapidRunning[id]
	s.rapidMu.Unlock()
	return t, nil
}

func (s *Service) rapidListTasks(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.Pool().Query(r.Context(),
		`SELECT `+rapidTaskCols+` FROM rapid_tasks ORDER BY id`)
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	defer logRowsClose("rapidListTasks", rows)
	out := []rapidTask{}
	for rows.Next() {
		t, err := scanRapidTask(rows)
		if err != nil {
			writeErr(w, 500, "internal")
			return
		}
		out = append(out, t)
	}
	// Attach latest run + running flag per task (task count is small).
	for i := range out {
		if full, err := s.getRapidTask(r.Context(), out[i].ID); err == nil {
			out[i].LatestRun, out[i].Running = full.LatestRun, full.Running
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"cloud_write": s.WriteEnabled(r.Context()),
		"tasks":       out,
	})
}

type rapidTaskInput struct {
	Name            string `json:"name"`
	SourceDir       string `json:"source_dir"`
	TargetCID       string `json:"target_cid"`
	TargetPath      string `json:"target_path"`
	Enabled         *bool  `json:"enabled"`
	DryRun          *bool  `json:"dry_run"`
	UploadFallback  *bool  `json:"upload_fallback"`
	IntervalMinutes *int   `json:"interval_minutes"`
	RunImmediately  bool   `json:"run_immediately"`
}

// rapidCreateTask submits a task definition. Creating is a local
// DB write (not gated); run_immediately additionally starts a run
// and therefore requires the write gate — checked before creating
// so a refused request leaves nothing behind. Defaults mirror
// Tesee's new-task form: disabled, dry-run, no OSS fallback.
func (s *Service) rapidCreateTask(w http.ResponseWriter, r *http.Request) {
	var body rapidTaskInput
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	body.SourceDir = strings.TrimSpace(body.SourceDir)
	if body.Name == "" {
		writeErr(w, 400, "任务名称不能为空")
		return
	}
	if body.SourceDir == "" {
		writeErr(w, 400, "源目录不能为空")
		return
	}
	if body.RunImmediately && !s.requireWrite(w, r) {
		return
	}
	targetCID := strings.TrimSpace(body.TargetCID)
	if targetCID == "" {
		targetCID = "0"
	}
	targetPath := strings.TrimSpace(body.TargetPath)
	if targetPath == "" {
		targetPath = "/"
	}
	enabled, dryRun, fallback, interval := false, true, false, 0
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	if body.DryRun != nil {
		dryRun = *body.DryRun
	}
	if body.UploadFallback != nil {
		fallback = *body.UploadFallback
	}
	if body.IntervalMinutes != nil {
		interval = *body.IntervalMinutes
		if interval < 0 || interval > 10080 {
			writeErr(w, 400, "定时间隔须为 0–10080 分钟之间的整数（0=不定时）")
			return
		}
	}
	var id int64
	err := s.st.Pool().QueryRow(r.Context(), `
INSERT INTO rapid_tasks(name,source_dir,target_cid,target_path,enabled,
  dry_run,upload_fallback,interval_minutes)
VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
		body.Name, body.SourceDir, targetCID, targetPath,
		enabled, dryRun, fallback, interval).Scan(&id)
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	task, err := s.getRapidTask(r.Context(), id)
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	if body.RunImmediately {
		run, status, msg := s.startRapidRun(r.Context(), task)
		if status != 0 {
			httpx.WriteJSON(w, status, map[string]any{
				"error": msg, "task": task})
			return
		}
		task, _ = s.getRapidTask(r.Context(), id)
		httpx.WriteJSON(w, 202, map[string]any{"task": task, "run": run})
		return
	}
	httpx.WriteJSON(w, 201, map[string]any{"task": task})
}

func (s *Service) rapidGetTask(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	task, err := s.getRapidTask(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, 404, "秒传任务不存在")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"cloud_write": s.WriteEnabled(r.Context()),
		"task":        task,
	})
}

func (s *Service) rapidListRuns(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if _, err := s.getRapidTask(r.Context(), id); errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, 404, "秒传任务不存在")
		return
	}
	rows, err := s.st.Pool().Query(r.Context(),
		`SELECT `+rapidRunCols+` FROM rapid_runs WHERE task_id=$1
		 ORDER BY id DESC LIMIT $2`, id, limitParam(r, 20, 200))
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	defer logRowsClose("rapidListRuns", rows)
	out := []rapidRun{}
	for rows.Next() {
		run, err := scanRapidRun(rows)
		if err != nil {
			writeErr(w, 500, "internal")
			return
		}
		out = append(out, run)
	}
	httpx.WriteJSON(w, 200, out)
}

// rapidListHistory serves both /tasks/{id}/history and the global
// /history (task_id filter optional there).
func (s *Service) rapidListHistory(w http.ResponseWriter, r *http.Request) {
	var taskID int64
	if v := r.PathValue("id"); v != "" {
		taskID, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("task_id"); v != "" {
		taskID, _ = strconv.ParseInt(v, 10, 64)
	}
	status := r.URL.Query().Get("status")
	rows, err := s.st.Pool().Query(r.Context(), `
SELECT id,run_id,task_id,file_name,rel_path,size,sha1,preid,status,
       target_path,pickcode,duration_ms,error,created_at
FROM rapid_history
WHERE ($1 = 0 OR task_id = $1) AND ($2 = '' OR status = $2)
ORDER BY id DESC LIMIT $3`, taskID, status, limitParam(r, 100, 500))
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	defer logRowsClose("rapidListHistory", rows)
	out := []rapidHistoryRow{}
	for rows.Next() {
		var h rapidHistoryRow
		if err := rows.Scan(&h.ID, &h.RunID, &h.TaskID, &h.FileName,
			&h.RelPath, &h.Size, &h.SHA1, &h.PreID, &h.Status,
			&h.TargetPath, &h.Pickcode, &h.DurationMs, &h.Error,
			&h.CreatedAt); err != nil {
			writeErr(w, 500, "internal")
			return
		}
		out = append(out, h)
	}
	httpx.WriteJSON(w, 200, out)
}

// rapidRunTask starts a run now (202 + run row; poll GET task).
// Optional body overrides dry_run / upload_fallback for this and
// future runs (persisted, so retry keeps the operator's choice).
func (s *Service) rapidRunTask(w http.ResponseWriter, r *http.Request) {
	s.rapidRunOrRetry(w, r, false)
}

// rapidRetryTask re-runs a task whose latest run failed or
// finished with failed/need_upload files. Incremental states make
// already-landed files skip; only the remainder is retried.
func (s *Service) rapidRetryTask(w http.ResponseWriter, r *http.Request) {
	s.rapidRunOrRetry(w, r, true)
}

func (s *Service) rapidRunOrRetry(w http.ResponseWriter, r *http.Request, retry bool) {
	if !s.requireWrite(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		DryRun         *bool `json:"dry_run"`
		UploadFallback *bool `json:"upload_fallback"`
	}
	if !httpx.DecodeJSONOptional(w, r, &body) {
		return
	}
	ctx := r.Context()
	task, err := s.getRapidTask(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, 404, "秒传任务不存在")
		return
	}
	if err != nil {
		writeErr(w, 500, "internal")
		return
	}
	if retry {
		latest := task.LatestRun
		retryable := latest != nil &&
			(latest.Status == "failed" ||
				(latest.Status == "completed" &&
					(latest.Failed > 0 || latest.NeedUpload > 0)))
		if !retryable && !task.Running {
			writeErr(w, 409, "该任务没有可重试的失败/待上传结果（直接运行请用 /run）")
			return
		}
	}
	if body.DryRun != nil || body.UploadFallback != nil {
		if body.DryRun != nil {
			task.DryRun = *body.DryRun
		}
		if body.UploadFallback != nil {
			task.UploadFallback = *body.UploadFallback
		}
		if _, err := s.st.Pool().Exec(ctx, `
UPDATE rapid_tasks SET dry_run=$2, upload_fallback=$3, updated_at=now()
WHERE id=$1`, id, task.DryRun, task.UploadFallback); err != nil {
			writeErr(w, 500, "internal")
			return
		}
	}
	run, status, msg := s.startRapidRun(ctx, task)
	if status != 0 {
		writeErr(w, status, msg)
		return
	}
	task, _ = s.getRapidTask(ctx, id)
	httpx.WriteJSON(w, 202, map[string]any{"task": task, "run": run})
}

// startRapidRun claims the task, inserts the run row and executes
// (async unless RunRapidSync). Returns (run, 0, "") or
// (nil, httpStatus, message) when refused.
func (s *Service) startRapidRun(ctx context.Context, task rapidTask) (*rapidRun, int, string) {
	s.rapidMu.Lock()
	if s.rapidRunning[task.ID] {
		s.rapidMu.Unlock()
		return nil, 409, "任务正在运行"
	}
	s.rapidRunning[task.ID] = true
	s.rapidMu.Unlock()
	release := func() {
		s.rapidMu.Lock()
		delete(s.rapidRunning, task.ID)
		s.rapidMu.Unlock()
	}

	// A DB 'running' row not owned by this process is a leftover
	// from a restart: mark it failed so status/retry stay honest.
	if _, err := s.st.Pool().Exec(ctx, `
UPDATE rapid_runs SET status='failed', finished_at=now(),
  message='运行中断（进程重启或异常退出），已标记失败'
WHERE task_id=$1 AND status='running'`, task.ID); err != nil {
		release()
		return nil, 500, "internal"
	}
	var runID int64
	if err := s.st.Pool().QueryRow(ctx, `
INSERT INTO rapid_runs(task_id,status) VALUES($1,'running')
RETURNING id`, task.ID).Scan(&runID); err != nil {
		release()
		return nil, 500, "internal"
	}
	execute := func() {
		defer release()
		runCtx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
		defer cancel()
		s.executeRapidRun(runCtx, task, runID)
	}
	if s.opts.RunRapidSync {
		execute()
	} else {
		go execute()
	}
	run, err := scanRapidRun(s.st.Pool().QueryRow(ctx,
		`SELECT `+rapidRunCols+` FROM rapid_runs WHERE id=$1`, runID))
	if err != nil {
		return &rapidRun{ID: runID, TaskID: task.ID, Status: "running"}, 0, ""
	}
	return &run, 0, ""
}

// logRowsClose closes rows and logs a mid-iteration error.
func logRowsClose(what string, rows pgx.Rows) {
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Default().Warn("rows iteration incomplete", "what", what, "err", err)
	}
}

// execLog runs a best-effort write, logging failures instead of
// swallowing them (rapid run/history/state bookkeeping).
func (s *Service) execLog(ctx context.Context, sql string, args ...any) {
	if _, err := s.st.Pool().Exec(ctx, sql, args...); err != nil {
		stmt := strings.Join(strings.Fields(sql), " ")
		if len(stmt) > 80 {
			stmt = stmt[:80]
		}
		slog.Default().Warn("best-effort db exec failed", "stmt", stmt, "err", err)
	}
}

func (s *Service) finishRapidRun(ctx context.Context, task rapidTask, runID int64,
	status, message string, counters *rapidRun) {
	if counters == nil {
		counters = &rapidRun{}
	}
	s.execLog(ctx, `
UPDATE rapid_runs SET status=$2, message=$3, total=$4, rapid_ok=$5,
  uploaded=$6, skipped=$7, need_upload=$8, failed=$9, finished_at=now()
WHERE id=$1`, runID, status, truncate(message, 1000), counters.Total,
		counters.RapidOK, counters.Uploaded, counters.Skipped,
		counters.NeedUpload, counters.Failed)
	s.execLog(ctx,
		`UPDATE rapid_tasks SET last_run_at=now(), updated_at=now() WHERE id=$1`,
		task.ID)
}

type rapidFile struct {
	path      string
	relPath   string
	name      string
	size      int64
	mtimeNs   int64
	statError string
}

// scanSourceFiles recursively collects non-hidden files under root
// (dir symlinks not followed), sorted by rel_path.
func scanSourceFiles(root string) []rapidFile {
	var out []rapidFile
	stack := []string{root}
	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := os.ReadDir(current)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			path := filepath.Join(current, e.Name())
			if e.IsDir() { // DirEntry.IsDir follows type bits, not symlinks
				stack = append(stack, path)
				continue
			}
			info, err := e.Info()
			if err != nil {
				rel, _ := filepath.Rel(root, path)
				out = append(out, rapidFile{path: path,
					relPath: filepath.ToSlash(rel), name: e.Name(),
					statError: err.Error()})
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			rel, _ := filepath.Rel(root, path)
			out = append(out, rapidFile{path: path,
				relPath: filepath.ToSlash(rel), name: e.Name(),
				size: info.Size(), mtimeNs: info.ModTime().UnixNano()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].relPath < out[j].relPath })
	return out
}

var rapidSuccessStatuses = map[string]bool{
	"rapid_ok": true, "uploaded": true, "skipped_exists": true,
}

func (s *Service) executeRapidRun(ctx context.Context, task rapidTask, runID int64) {
	counters := &rapidRun{}
	fail := func(msg string) {
		s.finishRapidRun(ctx, task, runID, "failed", msg, counters)
	}
	client, err := s.rapidClient(ctx)
	if err != nil || client == nil {
		msg := "115 未登录（p115_cookie 未配置）"
		if err != nil {
			msg = "115 未登录或客户端初始化失败：" + err.Error()
		}
		fail(msg)
		return
	}
	if st, err := client.CheckLogin(ctx); err != nil || !st.OK {
		msg := "115 登录过期或未登录，请重新登录后重试"
		if err != nil {
			msg = "115 登录检查失败（可能登录过期）：" + err.Error()
		} else if st.Message != "" {
			msg += "：" + st.Message
		}
		fail(msg)
		return
	}
	sourceRoot := strings.TrimSpace(task.SourceDir)
	info, err := os.Stat(sourceRoot)
	if sourceRoot == "" || err != nil || !info.IsDir() {
		fail(fmt.Sprintf("源目录不存在或不是目录：%s", sourceRoot))
		return
	}
	if resolved, err := filepath.EvalSymlinks(sourceRoot); err == nil {
		sourceRoot = resolved
	}
	targetCID := strings.TrimSpace(task.TargetCID)
	if targetCID == "" {
		targetCID = "0"
	}

	// Remote listing cache: cid -> {files by name, dirs by name}.
	type listing struct {
		files map[string]drives.Entry
		dirs  map[string]string
	}
	listings := map[string]*listing{}
	getListing := func(cid string) (*listing, error) {
		if l, ok := listings[cid]; ok {
			return l, nil
		}
		entries, err := client.ListDir(ctx, cid)
		if err != nil {
			return nil, err
		}
		l := &listing{files: map[string]drives.Entry{}, dirs: map[string]string{}}
		for _, e := range entries {
			if e.Name == "" {
				continue
			}
			if e.IsDir {
				l.dirs[e.Name] = e.ID
			} else {
				l.files[e.Name] = e
			}
		}
		listings[cid] = l
		return l, nil
	}
	if _, err := getListing(targetCID); err != nil {
		fail("目标目录清单获取失败：" + err.Error())
		return
	}
	dirCIDs := map[string]string{"": targetCID}
	// ensureRemoteDir mirrors relDir under targetCID. Dry-run never
	// creates: a missing segment returns the nearest existing
	// ancestor + exists=false (same-name check is then skipped).
	ensureRemoteDir := func(relDir string) (string, bool, error) {
		if relDir == "" {
			return targetCID, true, nil
		}
		if cid, ok := dirCIDs[relDir]; ok {
			return cid, true, nil
		}
		current, currentRel := targetCID, ""
		for _, part := range strings.Split(relDir, "/") {
			if part == "" {
				continue
			}
			l, err := getListing(current)
			if err != nil {
				return "", false, err
			}
			if cid, ok := l.dirs[part]; ok {
				current = cid
				if currentRel == "" {
					currentRel = part
				} else {
					currentRel += "/" + part
				}
				dirCIDs[currentRel] = current
				continue
			}
			if task.DryRun {
				return current, false, nil
			}
			newCID, err := client.Mkdir(ctx, current, part)
			if err != nil {
				return "", false, err
			}
			l.dirs[part] = newCID
			listings[newCID] = &listing{
				files: map[string]drives.Entry{}, dirs: map[string]string{}}
			current = newCID
			if currentRel == "" {
				currentRel = part
			} else {
				currentRel += "/" + part
			}
			dirCIDs[currentRel] = current
		}
		return current, true, nil
	}

	files := scanSourceFiles(sourceRoot)
	incrementalSkipped := 0
	counterFor := map[string]*int{
		"rapid_ok": &counters.RapidOK, "dry_hit": &counters.RapidOK,
		"uploaded":       &counters.Uploaded,
		"skipped_exists": &counters.Skipped, "dry_exists": &counters.Skipped,
		"need_upload": &counters.NeedUpload, "dry_miss": &counters.NeedUpload,
		"failed": &counters.Failed,
	}
	record := func(f rapidFile, status, sha1, preid, pickcode, errText string, started time.Time) {
		if p, ok := counterFor[status]; ok {
			*p++
		} else {
			counters.Failed++
		}
		target := strings.TrimSuffix(task.TargetPath, "/")
		if target != "" && target != "/" {
			target += "/" + f.relPath
		} else {
			target = "/" + f.relPath
		}
		s.execLog(ctx, `
INSERT INTO rapid_history(run_id,task_id,file_name,rel_path,size,sha1,
  preid,status,target_path,pickcode,duration_ms,error)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			runID, task.ID, f.name, f.relPath, f.size, sha1, preid, status,
			target, pickcode, time.Since(started).Milliseconds(),
			truncate(errText, 500))
		s.execLog(ctx, `
INSERT INTO rapid_states(task_id,rel_path,size,mtime_ns,sha1,preid,status,updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,now())
ON CONFLICT(task_id,rel_path) DO UPDATE SET size=EXCLUDED.size,
  mtime_ns=EXCLUDED.mtime_ns, sha1=EXCLUDED.sha1, preid=EXCLUDED.preid,
  status=EXCLUDED.status, updated_at=now()`,
			task.ID, f.relPath, f.size, f.mtimeNs, sha1, preid, status)
	}

	for _, f := range files {
		counters.Total++
		started := time.Now()
		// Incremental skip: unchanged + previously landed.
		var stSize, stMtime int64
		var stStatus string
		err := s.st.Pool().QueryRow(ctx, `
SELECT size,mtime_ns,status FROM rapid_states
WHERE task_id=$1 AND rel_path=$2`, task.ID, f.relPath).
			Scan(&stSize, &stMtime, &stStatus)
		if err == nil && rapidSuccessStatuses[stStatus] &&
			stSize == f.size && stMtime == f.mtimeNs && f.statError == "" {
			counters.Skipped++
			incrementalSkipped++
			continue
		}

		sha1, preid := "", ""
		process := func() (status, pickcode, errText string) {
			if f.statError != "" {
				return "failed", "", f.statError
			}
			if f.size == 0 {
				return "failed", "", "空文件"
			}
			hashed, err := drives.HashFile(f.path, nil)
			if err != nil {
				return "failed", "", err.Error()
			}
			sha1, preid = hashed.SHA1, hashed.PreID
			relDir := ""
			if i := strings.LastIndex(f.relPath, "/"); i >= 0 {
				relDir = f.relPath[:i]
			}
			subCID, dirExists, err := ensureRemoteDir(relDir)
			if err != nil {
				return "failed", "", err.Error()
			}
			if dirExists {
				l, err := getListing(subCID)
				if err != nil {
					return "failed", "", err.Error()
				}
				if existing, ok := l.files[f.name]; ok && existing.Size == f.size {
					if task.DryRun {
						return "dry_exists", existing.Pickcode, ""
					}
					return "skipped_exists", existing.Pickcode, ""
				}
			}
			// RapidOnly in dry-run and when OSS fallback is off:
			// hash hit lands (rapid_ok/dry_hit), miss stops at
			// need_upload/dry_miss with zero OSS traffic.
			res, err := client.UploadFile(ctx, f.path, subCID, drives.UploadOptions{
				Filename:  f.name,
				RapidOnly: task.DryRun || !task.UploadFallback,
				Hashed:    &hashed,
			})
			if err != nil {
				return "failed", "", err.Error()
			}
			if res.SHA1 != "" {
				sha1 = res.SHA1
			}
			if res.PreID != "" {
				preid = res.PreID
			}
			switch res.Mode {
			case "rapid":
				if l, err := getListing(subCID); err == nil {
					l.files[f.name] = drives.Entry{Name: f.name,
						Size: f.size, Pickcode: res.Pickcode, SHA1: sha1}
				}
				if task.DryRun {
					return "dry_hit", res.Pickcode, ""
				}
				return "rapid_ok", res.Pickcode, ""
			case "uploaded":
				if l, err := getListing(subCID); err == nil {
					l.files[f.name] = drives.Entry{Name: f.name,
						Size: f.size, Pickcode: res.Pickcode, SHA1: sha1}
				}
				return "uploaded", res.Pickcode, ""
			case "need_upload":
				if task.DryRun {
					return "dry_miss", res.Pickcode, ""
				}
				return "need_upload", res.Pickcode, ""
			default:
				return "failed", "", fmt.Sprintf("upload_file 返回未知 mode：%s", res.Mode)
			}
		}
		status, pickcode, errText := process()
		record(f, status, sha1, preid, pickcode, errText, started)
	}

	prefix := ""
	if task.DryRun {
		prefix = "预演："
	}
	message := fmt.Sprintf(
		"%s共 %d 个文件：秒传 %d，上传 %d，跳过 %d（含增量跳过 %d），待上传 %d，失败 %d",
		prefix, counters.Total, counters.RapidOK, counters.Uploaded,
		counters.Skipped, incrementalSkipped, counters.NeedUpload, counters.Failed)
	if counters.Failed > 0 {
		message += fmt.Sprintf("；有 %d 个文件失败，详见历史记录", counters.Failed)
	}
	s.finishRapidRun(ctx, task, runID, "completed", message, counters)
}
