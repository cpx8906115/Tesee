package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Engine executes local (mount-mode) archiving: plan → move → STRM.
// The zero value is disabled: ArchiveLocal then only rehearses and
// returns the plan with StatusDryRun, touching nothing. Callers that
// must preserve the source (qB seeding) stage a hardlink/copy first
// and pass the staged path, or use CloudFirst which never moves the
// source at all.
type Engine struct {
	Enabled bool
	Planner Planner
	Strm    StrmWriter // nil = FileStrmWriter
	// Orphans, when set, records an intent row before the move
	// and an open orphan on post-move failures (see orphan.go).
	// Drive/TaskID label the rows.
	Orphans OrphanSink
	Drive   string
	TaskID  int64
}

func (e Engine) strmWriter() StrmWriter {
	if e.Strm != nil {
		return e.Strm
	}
	return FileStrmWriter{}
}

// ArchiveLocal archives one source file per task/recognition.
// Existing targets are never overwritten (StatusSkippedConflict).
// It does not write history; the caller records the Result.
func (e Engine) ArchiveLocal(ctx context.Context, task Task, source string, rec Recognition) Result {
	return e.ArchiveLocalPlan(ctx, task, source,
		e.Planner.PlanTarget(task, filepath.Base(source), rec))
}

// ArchiveLocalPlan is ArchiveLocal with a caller-computed plan
// (audio tasks preserve the watch-relative path, no TMDB match).
func (e Engine) ArchiveLocalPlan(ctx context.Context, task Task, source string, plan Plan) Result {
	res := Result{Status: plan.Status, SourcePath: source, Plan: plan,
		TargetPath: plan.TargetPath, StrmPath: plan.StrmPath, Error: plan.Error}
	if plan.Status != StatusPlanned {
		return res
	}
	// Resolve and re-check containment so a symlinked root or a
	// crafted relpath cannot escape the target/strm roots.
	target, err := containedJoin(task.TargetRoot, plan.Relpath)
	if err != nil {
		res.Status, res.Error = StatusFailed, "目标路径越界（不在 target_root 内）"
		return res
	}
	res.TargetPath = target
	var strmTarget string
	if task.StrmRoot != "" {
		strmTarget, err = containedJoin(task.StrmRoot, StrmRelpath(plan.Relpath))
		if err != nil {
			res.Status, res.Error = StatusFailed, "STRM 路径越界（不在 strm_root 内）"
			return res
		}
		res.StrmPath = strmTarget
	}
	if !e.Enabled || task.DryRun {
		res.Status = StatusDryRun
		res.Error = ""
		return res
	}
	if info, err := os.Stat(target); err == nil {
		srcInfo, serr := os.Stat(source)
		if serr == nil && !info.IsDir() && info.Size() == srcInfo.Size() {
			// Same name+size already archived: just ensure
			// the STRM exists and report success so the
			// post-archive scan ingests it.
			if strmTarget != "" {
				if err := e.strmWriter().WriteStrm(ctx, strmTarget, StrmContent(target)); err != nil {
					res.Status, res.Error = StatusFailed, "补写 STRM 失败："+err.Error()
					return res
				}
			}
			res.Status = StatusSuccess
			res.AlreadyInCloud = true
			res.Detail = "目标已有同名同大小文件（未核实内容一致），源文件留置未删：" + source
			return res
		}
		res.Status = StatusSkippedConflict
		res.Error = "目标文件已存在且大小不同，跳过不覆盖，待人工核查后重试"
		return res
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		res.Status, res.Error = StatusFailed, err.Error()
		return res
	}
	orphan := Orphan{Drive: e.Drive, TaskID: e.TaskID,
		SourcePath: source, TargetPath: target, StrmPath: strmTarget}
	if info, err := os.Stat(source); err == nil {
		orphan.Size = info.Size()
	}
	if e.Orphans != nil {
		// Intent before the move; failing to record it aborts
		// the move (an unrecorded move that then fails STRM/DB
		// would be invisible to every later poll).
		if err := e.Orphans.BeginIntent(ctx, orphan); err != nil {
			res.Status = StatusFailed
			res.Error = "归档意图台账写入失败，未移动源文件：" + err.Error()
			return res
		}
	}
	if err := moveFile(source, target); err != nil {
		res.Status, res.Error = StatusFailed, err.Error()
		if e.Orphans != nil {
			if errors.Is(err, errSourceNotRemoved) {
				// Copy landed, source remains: both exist.
				orphan.Kind = OrphanSourceNotRemoved
				orphan.Detail = err.Error()
				MarkOpenOrReport(ctx, e.Orphans, orphan, &res)
			} else if _, statErr := os.Stat(target); statErr != nil {
				// Nothing landed; the source is still in the
				// watch dir for the throttled retry.
				CloseIntentOrReport(ctx, e.Orphans, source, target, strmTarget, &res)
			} else {
				orphan.Kind = OrphanMoveUncertain
				orphan.Detail = err.Error()
				MarkOpenOrReport(ctx, e.Orphans, orphan, &res)
			}
		}
		return res
	}
	if strmTarget != "" {
		if err := e.strmWriter().WriteStrm(ctx, strmTarget, StrmContent(target)); err != nil {
			res.Status, res.Error = StatusFailed, err.Error()
			if e.Orphans != nil {
				// File moved, STRM missing: source is gone from
				// the watch dir, so only the orphan ledger can
				// surface this for repair.
				orphan.Kind = OrphanMovedStrmMissing
				orphan.Detail = err.Error()
				MarkOpenOrReport(ctx, e.Orphans, orphan, &res)
			}
			return res
		}
	}
	if task.DeleteEmptyDir {
		watch := task.WatchDir
		if watch == "" {
			watch = filepath.Dir(source)
		}
		deleteEmptyDirsUpTo(filepath.Dir(source), watch)
	}
	res.Status = StatusSuccess
	res.Error = ""
	return res
}

// containedJoin joins rel (POSIX) under root and verifies the result
// stays inside root after cleaning AND symlink resolution: a
// symlinked subdir inside the target root previously let a move
// land outside the root despite the lexical check. The root
// itself may be a symlink (mount alias) — it is resolved first
// and containment is judged against the resolved root. A
// not-yet-existing tail is checked via its nearest existing
// ancestor.
func containedJoin(root, rel string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(absRoot, filepath.FromSlash(rel))
	if joined != absRoot && !strings.HasPrefix(joined, absRoot+string(filepath.Separator)) {
		return "", os.ErrInvalid
	}
	resolvedRoot := resolveExisting(absRoot)
	resolved := resolveExisting(joined)
	if resolved != resolvedRoot &&
		!strings.HasPrefix(resolved, resolvedRoot+string(filepath.Separator)) {
		return "", os.ErrInvalid
	}
	return joined, nil
}

// resolveExisting resolves symlinks in the longest existing
// prefix of path and re-appends the non-existing tail.
func resolveExisting(path string) string {
	cur := path
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

// errSourceNotRemoved marks the copy-landed/source-remains
// intermediate state (both copies exist).
var errSourceNotRemoved = errors.New("source not removed after copy")

// moveFile moves source to target without ever overwriting an
// existing target: hardlink+unlink first (link fails if the
// target appeared since the caller's conflict check — a plain
// Rename would silently replace it), copy+delete across devices.
func moveFile(source, target string) error {
	if err := os.Link(source, target); err == nil {
		if err := os.Remove(source); err != nil {
			return fmt.Errorf("%w: %v", errSourceNotRemoved, err)
		}
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return err
	}
	if err := copyFile(source, target); err != nil {
		return err
	}
	if err := os.Remove(source); err != nil {
		return fmt.Errorf("%w: %v", errSourceNotRemoved, err)
	}
	return nil
}

// copyFile copies preserving mtime; target must not exist. The
// copy lands in a temp file in the target directory and is
// linked into place, so a crash mid-copy never leaves a
// truncated file at the target (which the next round read as a
// permanent size conflict).
func copyFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".archive-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after link+remove below
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	_ = os.Chtimes(tmpName, info.ModTime(), info.ModTime())
	if err := os.Link(tmpName, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return err
		}
		// Filesystem without hardlinks: rename after a final
		// existence check (best effort, same as before).
		if _, serr := os.Stat(target); serr == nil {
			return os.ErrExist
		}
		return os.Rename(tmpName, target)
	}
	return nil
}

// deleteEmptyDirsUpTo removes empty dirs from start upward, stopping
// at (and never removing) root, and never escaping it.
func deleteEmptyDirsUpTo(start, root string) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	cur, err := filepath.Abs(start)
	if err != nil {
		return
	}
	for cur != absRoot && strings.HasPrefix(cur, absRoot+string(filepath.Separator)) {
		if err := os.Remove(cur); err != nil { // only succeeds if empty
			return
		}
		cur = filepath.Dir(cur)
	}
}
