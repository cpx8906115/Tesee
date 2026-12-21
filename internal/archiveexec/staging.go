package archiveexec

// Two-stage transfer flow (2026-12-20, the owner's flow):
//
//	转存落点（115 最近接收 / 光鸭 来自：分享）
//	  -> staging task: recognize + rename + move into sylink
//	  -> 30-60s later a fast archive-poll is triggered
//	  -> sylink archive task: move into 媒体/media + STRM + scan/notice
//	  -> sylink leftovers cleaned (empty dirs, old junk, stale
//	     processed videos) into the recycle bin
//	  -> recycle bins emptied every 12h (recycle-clean job)
//
// A task is a staging task when it watches a transfer landing dir
// （最近接收 / 来自：分享） and targets a sylink dir. Staging writes
// no STRM, emits no scan/notice, and records status "staged" so
// archive-success notifications only fire on the real archive.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/store"
)

// stagingDelay is how long after a staging move the archive poll
// is triggered (用户: 30s-1min).
const stagingDelay = 45 * time.Second

var (
	archiveTriggerMu sync.Mutex
	archiveTrigger   func(delay time.Duration)
)

// SetArchiveTrigger installs the fast-poll trigger (cmd wiring:
// schedule a scheduler Trigger of archive-poll after delay,
// debounced). Nil disables the fast path; the 5-minute poll
// remains the fallback.
func SetArchiveTrigger(fn func(delay time.Duration)) {
	archiveTriggerMu.Lock()
	archiveTrigger = fn
	archiveTriggerMu.Unlock()
}

func triggerArchiveSoon() {
	archiveTriggerMu.Lock()
	fn := archiveTrigger
	archiveTriggerMu.Unlock()
	if fn != nil {
		fn(stagingDelay)
	}
}

// isStagingTask reports whether this task is the landing->sylink
// stage of the two-stage flow.
func isStagingTask(t Task) bool {
	watch := path.Base(strings.TrimRight(t.WatchDir, "/"))
	target := path.Base(strings.TrimRight(t.TargetRoot, "/"))
	return target == "sylink" && (watch == "最近接收" || watch == "来自：分享")
}

// isSylinkTask reports whether this task archives out of sylink.
func isSylinkTask(t Task) bool {
	return path.Base(strings.TrimRight(t.WatchDir, "/")) == "sylink"
}

// seedStability pre-registers the staged file's sylink path in the
// stability ledger with its post-move size/mtime, so the fast
// follow-up poll sees an unchanged file and archives it at once
// instead of spending one poll just registering it. Best-effort.
func (s *taskSource) seedStability(ctx context.Context, targetPath string, size int64, mtime time.Time) {
	if s.cfg.pool == nil {
		return
	}
	pg := &archive.PGStore{Pool: s.cfg.pool}
	if err := pg.PutState(ctx, archive.FileState{
		Path: targetPath, Size: size, Mtime: mtime,
	}); err != nil {
		s.cfg.log().Warn("staging: seed stability failed",
			"path", targetPath, "err", err)
	}
}

// sylink cleanup ages: junk (non-video, non-subtitle) older than a
// day, and processed-but-stuck videos (unmatched/conflict cap
// reached, already-in-library skips) older than a week, move to
// the recycle bin. Fresh or still-retrying files are never touched.
const (
	sylinkJunkAge  = 24 * time.Hour
	sylinkStaleAge = 7 * 24 * time.Hour
)

// cleanupSylink removes leftovers from a sylink listing: empty
// subdirectories, old junk files, and stale processed videos.
// Best-effort per entry; returns how many entries were deleted.
// Deleted entries go to the drive recycle bin (emptied 12-hourly).
func (s *taskSource) cleanupSylink(ctx context.Context, drv cloudDrive,
	entries map[string]drives.Entry, dirIndex map[string]string,
	watchLogical string, now time.Time) int {
	if s.task.DryRun {
		return 0
	}
	deleted := 0
	// Video states in one batch (processed = terminally stuck).
	var videoPaths []string
	for p := range entries {
		if archive.IsVideo(p) {
			videoPaths = append(videoPaths, p)
		}
	}
	states := map[string]archive.FileState{}
	if s.cfg.pool != nil && len(videoPaths) > 0 {
		pg := &archive.PGStore{Pool: s.cfg.pool}
		if loaded, err := pg.GetStates(ctx, videoPaths); err == nil {
			states = loaded
		}
	}
	for p, e := range entries {
		if e.Modified <= 0 {
			continue
		}
		age := now.Sub(time.Unix(e.Modified, 0))
		remove := false
		switch {
		case archive.IsVideo(p):
			st, ok := states[p]
			remove = ok && st.Processed && age > sylinkStaleAge
		case archive.IsSubtitle(p):
			// Subtitles ride with their video; leave them.
		default:
			remove = age > sylinkJunkAge
		}
		if !remove {
			continue
		}
		if err := drv.Delete(ctx, e.ID); err != nil {
			s.cfg.log().Warn("sylink cleanup: delete failed",
				"path", p, "err", err)
			continue
		}
		delete(entries, p)
		deleted++
		s.cfg.log().Info("sylink cleanup: removed old file",
			"task", s.task.label(), "path", p)
	}
	// Empty subdirectories, deepest first. A dir is empty when no
	// surviving file lives under it and no surviving subdir does.
	dirs := make([]string, 0, len(dirIndex))
	for d := range dirIndex {
		if d != watchLogical {
			dirs = append(dirs, d)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	alive := map[string]bool{}
	for p := range entries {
		for d := path.Dir(p); strings.HasPrefix(d, watchLogical+"/"); d = path.Dir(d) {
			alive[d] = true
		}
	}
	for _, d := range dirs {
		if alive[d] {
			continue
		}
		// Re-list before deleting: the listing may be stale and a
		// fresh transfer may have landed inside meanwhile.
		listed, err := drv.ListDir(ctx, dirIndex[d])
		if err != nil || len(listed) > 0 {
			continue
		}
		if err := drv.Delete(ctx, dirIndex[d]); err != nil {
			continue
		}
		deleted++
	}
	if deleted > 0 {
		s.cfg.log().Info("sylink cleanup finished",
			"task", s.task.label(), "deleted", deleted)
	}
	return deleted
}

// CleanRecycleBins empties both drives' recycle bins (115 +
// 光鸭）, the 12-hourly recycle-clean job body. A drive that is
// not logged in is skipped; other failures aggregate so the
// scheduler records the run as failed and retries on its
// failure interval instead of waiting another 12h.
func CleanRecycleBins(ctx context.Context, st *store.Store, settings *store.Settings) error {
	cfg := loadConfig(ctx, settings)
	cfg.pool = st.Pool()
	var errs []error
	if cfg.p115Cookie != "" {
		if drives.ManualVerificationPaused(DriveP115) {
			cfg.log().Info("recycle-clean: 115 skipped (manual verification pause)")
		} else {
			drv, err := cfg.driveFor(DriveP115)
			if err != nil {
				errs = append(errs, err)
			} else if p115, ok := drv.(p115Drive); ok {
				before, _ := p115.client.RecycleBinCount(ctx)
				pw, _ := settings.Get(ctx, "p115_recycle_password", "")
				if err := p115.client.CleanRecycleBin(ctx, strings.TrimSpace(pw)); err != nil {
					errs = append(errs, fmt.Errorf("115 清空回收站： %w", err))
					if isLoginExpiredError(err) {
						drives.RecordAuthFailure(DriveP115, err)
					}
				} else {
					after, _ := p115.client.RecycleBinCount(ctx)
					drives.RecordSuccess(DriveP115)
					cfg.log().Info("recycle-clean: 115 emptied",
						"before", before, "after", after)
				}
			}
		}
	}
	if cfg.gyAccess != "" || cfg.gyRefresh != "" {
		drv, err := cfg.driveFor(DriveGuangya)
		if err != nil {
			errs = append(errs, err)
		} else if gy, ok := drv.(guangyaDrive); ok {
			if err := gy.client.ClearRecycleBin(ctx); err != nil {
				errs = append(errs, fmt.Errorf("光鸭清空回收站： %w", err))
				if isLoginExpiredError(err) {
					drives.RecordAuthFailure(DriveGuangya, err)
				}
			} else {
				drives.RecordSuccess(DriveGuangya)
				cfg.log().Info("recycle-clean: 光鸭 emptied (async upstream)")
			}
		}
	}
	return errors.Join(errs...)
}
