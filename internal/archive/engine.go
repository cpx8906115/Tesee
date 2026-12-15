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
	plan := e.Planner.PlanTarget(task, filepath.Base(source), rec)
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
	if _, err := os.Stat(target); err == nil {
		res.Status = StatusSkippedConflict
		res.Error = "目标文件已存在，跳过不覆盖"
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
				_ = e.Orphans.MarkOpen(ctx, orphan)
			} else if _, statErr := os.Stat(target); statErr != nil {
				// Nothing landed; the source is still in the
				// watch dir for the throttled retry.
				_ = e.Orphans.CloseIntent(ctx, source, target, strmTarget)
			} else {
				orphan.Kind = OrphanMoveUncertain
				orphan.Detail = err.Error()
				_ = e.Orphans.MarkOpen(ctx, orphan)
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
				_ = e.Orphans.MarkOpen(ctx, orphan)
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
// stays inside root after cleaning.
func containedJoin(root, rel string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(absRoot, filepath.FromSlash(rel))
	if joined != absRoot && !strings.HasPrefix(joined, absRoot+string(filepath.Separator)) {
		return "", os.ErrInvalid
	}
	return joined, nil
}

// errSourceNotRemoved marks the copy-landed/source-remains
// intermediate state (both copies exist).
var errSourceNotRemoved = errors.New("source not removed after copy")

// moveFile renames, falling back to copy+delete across devices.
func moveFile(source, target string) error {
	if err := os.Rename(source, target); err == nil {
		return nil
	}
	if err := copyFile(source, target); err != nil {
		return err
	}
	if err := os.Remove(source); err != nil {
		return fmt.Errorf("%w: %v", errSourceNotRemoved, err)
	}
	return nil
}

// copyFile copies preserving mtime; target must not exist.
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
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(target)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(target)
		return err
	}
	_ = os.Chtimes(target, info.ModTime(), info.ModTime())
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
