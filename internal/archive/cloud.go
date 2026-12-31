package archive

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RemoteFile is a cloud-side file as reported by a Verifier listing.
type RemoteFile struct {
	Name string
	Size int64
}

// Uploader rapid-uploads/uploads a local source to a cloud logical
// target path (creating parent directories as needed). Implementations
// wrap the concrete cloud client (115 秒传 etc.) in a later batch.
type Uploader interface {
	Upload(ctx context.Context, sourcePath, targetPath string, size int64) error
}

// Verifier looks up what currently sits at a cloud logical target
// path: found=false means nothing there. It backs both the
// pre-upload conflict check and the post-upload landing verification
// (list the target directory, match name+size).
type Verifier interface {
	Lookup(ctx context.Context, targetPath string) (RemoteFile, bool, error)
}

// FallbackResult describes a retained local copy.
type FallbackResult struct {
	Path string
	// Existed: the copy was already there (previous fallback round),
	// so it counts as retained rather than a conflict failure.
	Existed bool
}

// LocalFallback retains a local archive copy when cloud upload fails,
// and deletes that recorded copy after a later successful retry. It
// must never move/delete the qB source.
type LocalFallback interface {
	ArchiveLocal(ctx context.Context, task Task, plan Plan, sourcePath string) (FallbackResult, error)
	DeleteLocal(ctx context.Context, path string) error
}

// FileLocalFallback is the filesystem LocalFallback: hardlink when
// possible, else copy, source untouched. An existing same-size copy
// is reported Existed; a different-size file is an error (never
// overwritten).
type FileLocalFallback struct {
	Strm StrmWriter // nil = FileStrmWriter; writes the STRM too
}

func (f FileLocalFallback) ArchiveLocal(ctx context.Context, task Task, plan Plan, sourcePath string) (FallbackResult, error) {
	target, err := containedJoin(task.TargetRoot, plan.Relpath)
	if err != nil {
		return FallbackResult{}, fmt.Errorf("目标路径越界（不在 target_root 内）")
	}
	srcInfo, err := os.Stat(sourcePath)
	if err != nil {
		return FallbackResult{}, err
	}
	existed := false
	if info, err := os.Stat(target); err == nil {
		if info.Size() != srcInfo.Size() {
			return FallbackResult{}, fmt.Errorf("本地回退目标已存在且大小不同，跳过不覆盖")
		}
		existed = true
	} else {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return FallbackResult{}, err
		}
		if err := os.Link(sourcePath, target); err != nil {
			if err := copyFile(sourcePath, target); err != nil {
				return FallbackResult{}, err
			}
		}
	}
	if task.StrmRoot != "" {
		strmTarget, err := containedJoin(task.StrmRoot, StrmRelpath(plan.Relpath))
		if err != nil {
			return FallbackResult{}, fmt.Errorf("STRM 路径越界（不在 strm_root 内）")
		}
		w := f.Strm
		if w == nil {
			w = FileStrmWriter{}
		}
		if err := w.WriteStrm(ctx, strmTarget, StrmContent(plan.TargetPath)); err != nil {
			return FallbackResult{}, err
		}
	}
	return FallbackResult{Path: target, Existed: existed}, nil
}

func (FileLocalFallback) DeleteLocal(_ context.Context, path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// RetryRecord is the persisted state of a failed cloud-first attempt:
// when it last failed, how many attempts, and which local fallback
// copy (if any) it retained — only a recorded fallback copy may be
// deleted after a successful retry, never an arbitrary file at the
// target path.
type RetryRecord struct {
	Key          string
	Attempts     int
	LastFailedAt time.Time
	FallbackPath string
	LastError    string
}

// RetryStore persists RetryRecords (download-archive log in Python).
type RetryStore interface {
	GetRetry(ctx context.Context, key string) (RetryRecord, bool, error)
	PutRetry(ctx context.Context, rec RetryRecord) error
	ClearRetry(ctx context.Context, key string) error
}

// DefaultRetryInterval throttles cloud-failure retries (1h, as in
// Python) so a monitor loop doesn't re-recognize/re-upload every pass.
const DefaultRetryInterval = time.Hour

// DefaultVerifyAttempts is the post-upload landing check count.
const DefaultVerifyAttempts = 3

// CloudFirst orchestrates "先上云再归档" for one completed download
// file. Zero value = disabled = dry-run: Archive returns the plan
// and calls none of the injected dependencies.
type CloudFirst struct {
	Enabled  bool
	Planner  Planner
	Uploader Uploader
	Verifier Verifier
	Strm     StrmWriter    // nil = FileStrmWriter
	Fallback LocalFallback // nil = no local retention on failure
	Retries  RetryStore    // nil = no throttle/record (not recommended)

	// Orphans, when set, records open orphans for the
	// post-upload intermediate states the retry ledger alone
	// cannot surface (STRM write failed after verified upload;
	// recorded fallback copy could not be deleted). Drive labels
	// the rows. Upload itself stays idempotent via the verifier,
	// so no intent row is needed before it.
	Orphans OrphanSink
	Drive   string
	// TaskID stamps orphan rows + Result.TaskID (v55 provenance).
	TaskID int64

	RetryInterval  time.Duration // 0 = DefaultRetryInterval
	VerifyAttempts int           // 0 = DefaultVerifyAttempts
	VerifyDelay    time.Duration // between landing checks; 0 = 1s
	Now            func() time.Time
	Sleep          func(ctx context.Context, d time.Duration) error
}

// CloudRequest is one file to cloud-archive. Size 0 = stat the source.
type CloudRequest struct {
	Task        Task
	SourcePath  string
	Size        int64
	Recognition Recognition
	// Force bypasses the retry throttle (manual retry).
	Force bool
}

func (c CloudFirst) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c CloudFirst) retryInterval() time.Duration {
	if c.RetryInterval > 0 {
		return c.RetryInterval
	}
	return DefaultRetryInterval
}

func (c CloudFirst) verifyAttempts() int {
	if c.VerifyAttempts > 0 {
		return c.VerifyAttempts
	}
	return DefaultVerifyAttempts
}

func (c CloudFirst) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c CloudFirst) strmWriter() StrmWriter {
	if c.Strm != nil {
		return c.Strm
	}
	return FileStrmWriter{}
}

// Archive runs the cloud-first flow:
//
//	plan → (dry-run stops here, zero writes)
//	     → throttle check (recent failure → StatusThrottled, zero writes)
//	     → lookup target: same name+size → already uploaded;
//	                      same name, diff size → skipped_conflict
//	     → upload → verify landing (name+size, up to VerifyAttempts)
//	     → write STRM (content = cloud logical target path)
//	     → delete recorded local fallback copy, clear retry record
//
// Any upload/verify/STRM failure retains a local fallback copy (when
// configured), records the failure for throttled retry, and returns
// StatusFailed. The source file is never moved or deleted.
func (c CloudFirst) Archive(ctx context.Context, req CloudRequest) Result {
	plan := c.Planner.PlanTarget(req.Task, filepath.Base(req.SourcePath), req.Recognition)
	res := Result{Status: plan.Status, SourcePath: req.SourcePath, TaskID: c.TaskID, Plan: plan,
		TargetPath: plan.TargetPath, StrmPath: plan.StrmPath, Error: plan.Error, Cloud: true}
	if plan.Status != StatusPlanned {
		return res
	}
	if !c.Enabled || req.Task.DryRun {
		res.Status = StatusDryRun
		res.Error = ""
		return res
	}
	size := req.Size
	if size == 0 {
		info, err := os.Stat(req.SourcePath)
		if err != nil {
			res.Status, res.Error = StatusFailed, err.Error()
			return res
		}
		size = info.Size()
	}
	key := req.SourcePath + "|" + plan.TargetPath
	var prev *RetryRecord
	if c.Retries != nil {
		if rec, found, err := c.Retries.GetRetry(ctx, key); err == nil && found {
			r := rec
			prev = &r
			if !req.Force && c.now().Sub(rec.LastFailedAt) < c.retryInterval() {
				res.Status = StatusThrottled
				res.FallbackPath = rec.FallbackPath
				res.Error = fmt.Sprintf("上云失败待重试（%s 内不重试）：%s",
					c.retryInterval(), rec.LastError)
				return res
			}
		}
	}
	if err := c.uploadAndVerify(ctx, req, plan, size, &res); err != nil {
		return c.failWithFallback(ctx, req, plan, key, prev, err, res)
	}
	// Cloud copy verified: only now write the STRM.
	if plan.StrmPath != "" {
		if err := c.strmWriter().WriteStrm(ctx, plan.StrmPath, StrmContent(plan.TargetPath)); err != nil {
			if c.Orphans != nil {
				// Cloud copy landed, STRM missing. The retry
				// ledger re-runs idempotently, but if its cap
				// exhausts, only this row surfaces the file.
				MarkOpenOrReport(ctx, c.Orphans, Orphan{
					Kind: OrphanMovedStrmMissing, Drive: c.Drive, TaskID: c.TaskID,
					SourcePath: req.SourcePath, TargetPath: plan.TargetPath,
					StrmPath: plan.StrmPath, Size: size, Detail: err.Error(),
				}, &res)
			}
			return c.failWithFallback(ctx, req, plan, key, prev,
				fmt.Errorf("写 STRM 失败: %w", err), res)
		}
	}
	// STRM in place: any earlier moved_strm_missing orphan for
	// this target is resolved by this idempotent re-run.
	if c.Orphans != nil {
		CloseIntentOrReport(ctx, c.Orphans, "", plan.TargetPath, plan.StrmPath, &res)
	}
	// Delete the fallback copy a previous failed round retained —
	// only the recorded one, never whatever sits at the target path.
	if prev != nil && prev.FallbackPath != "" && c.Fallback != nil {
		if err := c.Fallback.DeleteLocal(ctx, prev.FallbackPath); err != nil &&
			c.Orphans != nil {
			// Archive is complete; the duplicate local copy is
			// now unrecorded unless the orphan ledger keeps it
			// (retry record is cleared below). Manual cleanup
			// only — never auto-delete beyond this attempt.
			MarkOpenOrReport(ctx, c.Orphans, Orphan{
				Kind: OrphanFallbackNotRemoved, Drive: c.Drive, TaskID: c.TaskID,
				SourcePath: prev.FallbackPath, TargetPath: plan.TargetPath,
				StrmPath: plan.StrmPath, Size: size, Detail: err.Error(),
			}, &res)
		}
	}
	if c.Retries != nil {
		_ = c.Retries.ClearRetry(ctx, key)
	}
	res.Status = StatusSuccess
	res.Error = ""
	return res
}

// uploadAndVerify performs the conflict check, upload and landing
// verification. A size conflict is reported via res.Status =
// StatusSkippedConflict with a nil error (terminal, not a failure to
// retry); the caller distinguishes it below.
func (c CloudFirst) uploadAndVerify(ctx context.Context, req CloudRequest, plan Plan, size int64, res *Result) error {
	if c.Verifier == nil || c.Uploader == nil {
		return fmt.Errorf("cloud uploader/verifier 未配置")
	}
	existing, found, err := c.Verifier.Lookup(ctx, plan.TargetPath)
	if err != nil {
		return fmt.Errorf("上云前核查目标失败: %w", err)
	}
	if found {
		if existing.Size != size {
			res.Status = StatusSkippedConflict
			res.Error = "云端目标文件已存在且大小不同，跳过不覆盖"
			return errConflict
		}
		res.AlreadyInCloud = true
		res.Detail = "云端目标已有同名同大小文件（未核实内容一致），未重复上云，源文件留置：" + req.SourcePath
		return nil
	}
	if err := c.Uploader.Upload(ctx, req.SourcePath, plan.TargetPath, size); err != nil {
		return fmt.Errorf("上云失败: %w", err)
	}
	delay := c.VerifyDelay
	if delay == 0 {
		delay = time.Second
	}
	for attempt := 0; attempt < c.verifyAttempts(); attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, delay); err != nil {
				return err
			}
		}
		landed, found, err := c.Verifier.Lookup(ctx, plan.TargetPath)
		if err == nil && found && landed.Size == size {
			return nil
		}
	}
	return fmt.Errorf("上云后未在云端目标目录核实到文件")
}

var errConflict = fmt.Errorf("skipped_conflict")

// failWithFallback retains a local copy, records the throttled-retry
// state and shapes the failed Result. Conflicts pass through as
// terminal skipped_conflict with no fallback and no retry record.
func (c CloudFirst) failWithFallback(ctx context.Context, req CloudRequest, plan Plan, key string, prev *RetryRecord, cause error, res Result) Result {
	if cause == errConflict {
		return res // Status/Error already set; terminal
	}
	res.Status = StatusFailed
	fallbackNote := ""
	if c.Fallback != nil {
		fb, err := c.Fallback.ArchiveLocal(ctx, req.Task, plan, req.SourcePath)
		if err != nil {
			fallbackNote = fmt.Sprintf("，本地回退亦失败（%v）", err)
			if prev != nil {
				res.FallbackPath = prev.FallbackPath
			}
		} else {
			res.FallbackPath = fb.Path
			fallbackNote = "，已回退本地归档"
			if fb.Existed {
				fallbackNote = "，本地回退副本已在"
			}
		}
	}
	res.Error = fmt.Sprintf("%v%s，待重试上云", cause, fallbackNote)
	if c.Retries != nil {
		attempts := 1
		if prev != nil {
			attempts = prev.Attempts + 1
		}
		_ = c.Retries.PutRetry(ctx, RetryRecord{
			Key:          key,
			Attempts:     attempts,
			LastFailedAt: c.now(),
			FallbackPath: res.FallbackPath,
			LastError:    res.Error,
		})
	}
	return res
}
