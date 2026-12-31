package archiveexec

// Archive orphan reconciliation (B-group round 2): the operator
// surface over archive_orphans (intent rows left inflight by a
// crash, open rows from post-move failures). Repair is
// idempotent — verify where the file actually is, finish the
// rename/STRM/record, resolve — and can be clicked repeatedly.
// Cleanup deletes only local files (orphan STRM, duplicate local
// source/fallback copy) after explicit operator confirmation.
// Cloud files are NEVER deleted here: a cloud orphan whose file
// cannot be found stays open for manual inspection in the drive.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

type orphanService struct {
	st       *store.Store
	settings *store.Settings
	pg       *archive.PGStore
	// Test overrides: prebuilt config (mock drives).
	cfgOverride *config
}

func newOrphanService(st *store.Store, settings *store.Settings) *orphanService {
	return &orphanService{st: st, settings: settings,
		pg: &archive.PGStore{Pool: st.Pool()}}
}

func (s *orphanService) cfg(ctx context.Context) *config {
	if s.cfgOverride != nil {
		return s.cfgOverride
	}
	cfg := loadConfig(ctx, s.settings)
	cfg.pool = s.st.Pool()
	return cfg
}

func (s *orphanService) writeEnabled(ctx context.Context) bool {
	v, _ := s.settings.Get(ctx, "cloud_write_enabled", "0")
	return boolx.Parse(v, false)
}

// RegisterOrphanAdmin mounts the orphan list/repair endpoints
// behind requireAdmin (called from web.Register).
func RegisterOrphanAdmin(mux *http.ServeMux,
	requireAdmin func(http.Handler) http.Handler,
	st *store.Store, settings *store.Settings) {
	s := newOrphanService(st, settings)
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
	}
	reg("GET /api/archive/orphans", s.list)
	reg("POST /api/archive/orphans/{id}/repair", s.action("repair"))
	reg("POST /api/archive/orphans/{id}/cleanup", s.action("cleanup"))
	reg("POST /api/archive/orphans/{id}/dismiss", s.action("dismiss"))
	// B1 naming/recognize preview + B3 failure inbox (ops.go),
	// same admin surface and wiring.
	registerOpsAdmin(reg, s)
}

type orphanRow struct {
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	Drive      string    `json:"drive"`
	TaskID     int64     `json:"task_id,omitempty"`
	SourcePath string    `json:"source_path"`
	TargetPath string    `json:"target_path"`
	StrmPath   string    `json:"strm_path,omitempty"`
	Status     string    `json:"status"`
	Detail     string    `json:"detail,omitempty"`
	Attempts   int       `json:"attempts"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (s *orphanService) list(w http.ResponseWriter, r *http.Request) {
	orphans, err := s.pg.ListOrphans(r.Context(), 200)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	out := make([]orphanRow, 0, len(orphans))
	for _, o := range orphans {
		out = append(out, orphanRow{
			ID: o.ID, Kind: o.Kind, Drive: o.Drive, TaskID: o.TaskID,
			SourcePath: o.SourcePath, TargetPath: o.TargetPath,
			StrmPath: o.StrmPath, Status: o.Status, Detail: o.Detail,
			Attempts: o.Attempts, CreatedAt: o.CreatedAt,
			UpdatedAt: o.UpdatedAt,
		})
	}
	httpx.WriteJSON(w, 200, out)
}

func (s *orphanService) action(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		var body struct {
			Note string `json:"note"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		actor := ""
		if u := auth.UserFromContext(r.Context()); u != nil {
			actor = u.Username
		}
		note, err := s.act(r.Context(), id, kind, actor, body.Note)
		if errors.Is(err, archive.ErrOrphanResolved) {
			httpx.WriteJSON(w, 409, map[string]string{"error": "该孤儿已处理"})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 422, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "message": note})
	}
}

func (s *orphanService) act(ctx context.Context, id int64,
	kind, actor, note string) (string, error) {
	o, ok, err := s.pg.GetOrphan(ctx, id)
	if err != nil {
		return "", err
	}
	if !ok || (o.Status != archive.OrphanStatusOpen &&
		o.Status != archive.OrphanStatusInflight) {
		return "", archive.ErrOrphanResolved
	}
	switch kind {
	case "dismiss":
		_, err := s.pg.ResolveOrphan(ctx, id,
			archive.OrphanStatusDismissed, actor, "archive_orphan_dismiss", note)
		return "已关闭该孤儿记录（未删除任何文件）", err
	case "cleanup":
		return s.cleanup(ctx, o, actor, note)
	default: // repair
		if !s.writeEnabled(ctx) && s.cfgOverride == nil {
			return "", fmt.Errorf("云盘写路径未开启（cloud_write_enabled=0），修复未执行")
		}
		msg, err := s.repair(ctx, o, actor)
		if err != nil {
			_ = s.pg.TouchOrphan(ctx, id, err.Error())
		}
		return msg, err
	}
}

// repair verifies the file's actual location and finishes the
// archive (rename/STRM/record) idempotently.
func (s *orphanService) repair(ctx context.Context,
	o archive.Orphan, actor string) (string, error) {
	if o.Drive == DriveLocal || o.Drive == "" {
		return s.repairLocal(ctx, o, actor)
	}
	return s.repairCloud(ctx, o, actor)
}

func (s *orphanService) recordRepaired(ctx context.Context, o archive.Orphan) {
	// Emit the post-archive scan (AlreadyInCloud: scan only,
	// no second notice) so a repaired orphan actually enters
	// the library instead of waiting for the daily scan.
	if hook := currentHook(); hook != nil {
		hook(ctx, ArchivedEvent{
			Title:   path.Base(filepath.ToSlash(o.TargetPath)),
			Storage: storageLabel(o.Drive), Size: o.Size,
			TargetPath: o.TargetPath, StrmPath: o.StrmPath,
			AlreadyInCloud: true,
		})
	}
	_ = s.pg.RecordArchive(ctx, archive.RecordEvent{
		Source: "orphan-repair", Drive: o.Drive,
		SourcePath: o.SourcePath, TaskID: o.TaskID,
		Title:      path.Base(filepath.ToSlash(o.TargetPath)),
		TargetPath: o.TargetPath, StrmPath: o.StrmPath,
		FileCount: 1, TotalSize: o.Size,
		Status: string(archive.StatusSuccess),
		Detail: "孤儿对账修复：" + o.Kind,
	})
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func (s *orphanService) repairLocal(ctx context.Context,
	o archive.Orphan, actor string) (string, error) {
	if o.Kind == archive.OrphanFallbackNotRemoved {
		if !fileExists(o.SourcePath) {
			_, err := s.pg.ResolveOrphan(ctx, o.ID,
				archive.OrphanStatusRepaired, actor,
				"archive_orphan_repair", "本地回退副本已不存在")
			return "本地回退副本已不存在，已关闭", err
		}
		return "", fmt.Errorf("归档已完成，本地回退副本仍在；请用「清理」确认删除本地副本")
	}
	if fileExists(o.TargetPath) {
		if o.StrmPath != "" {
			if err := archive.WriteStrmAtomic(o.StrmPath,
				archive.StrmContent(o.TargetPath)); err != nil {
				return "", fmt.Errorf("补写 STRM 失败：%w", err)
			}
		}
		s.recordRepaired(ctx, o)
		note := "目标文件已在，STRM/记录已补齐"
		if fileExists(o.SourcePath) &&
			o.Kind == archive.OrphanSourceNotRemoved {
			note += "；源副本仍在，可用「清理」确认删除"
			// Keep the duplicate visible: re-mark as
			// source_not_removed open instead of resolving.
			o.Kind = archive.OrphanSourceNotRemoved
			o.Detail = note
			if err := s.pg.MarkOpen(ctx, o); err != nil {
				return "", err
			}
			return note, nil
		}
		_, err := s.pg.ResolveOrphan(ctx, o.ID,
			archive.OrphanStatusRepaired, actor,
			"archive_orphan_repair", note)
		return note, err
	}
	if fileExists(o.SourcePath) {
		// Move never landed; source remains for the normal
		// throttled retry. Remove a dangling STRM (local file,
		// operator-triggered repair) and close the row.
		if o.StrmPath != "" && fileExists(o.StrmPath) {
			_ = os.Remove(o.StrmPath)
		}
		_, err := s.pg.ResolveOrphan(ctx, o.ID,
			archive.OrphanStatusDismissed, actor,
			"archive_orphan_repair", "目标不存在、源文件仍在，移动未发生")
		return "目标不存在、源文件仍在（移动未发生），已关闭孤儿记录，源文件待正常重试", err
	}
	return "", fmt.Errorf("目标与源文件都不存在，去向不明，未做任何删除；请人工核查")
}

func (s *orphanService) repairCloud(ctx context.Context,
	o archive.Orphan, actor string) (string, error) {
	cfg := s.cfg(ctx)
	drv, err := cfg.driveFor(o.Drive)
	if err != nil {
		return "", err
	}
	// Prefix is re-derived from the target path itself.
	targetAPI := cfg.apiPath(o.Drive, "", o.TargetPath)
	targetDirAPI, targetName := path.Split(targetAPI)
	targetDirAPI = strings.Trim(targetDirAPI, "/")

	foundName := ""
	if dirID, err := drv.ResolveDirPath(ctx, targetDirAPI); err == nil {
		entries, err := drv.ListDir(ctx, dirID)
		if err != nil {
			return "", fmt.Errorf("目标目录列举失败：%w", err)
		}
		for _, e := range entries {
			if e.IsDir {
				continue
			}
			if o.FileID != "" && e.ID == o.FileID {
				foundName = e.Name
				break
			}
			if e.Name == targetName {
				if o.FileID == "" {
					foundName = e.Name // qB upload: name+target is the anchor
					break
				}
				return "", fmt.Errorf(
					"目标位置已有同名文件（id 不同），冲突未处理；请人工核查云盘")
			}
		}
		if foundName != "" && foundName != targetName {
			if err := drv.Rename(ctx, o.FileID, targetName); err != nil {
				return "", fmt.Errorf("补重命名失败：%w", err)
			}
		}
	}
	if foundName != "" {
		if o.StrmPath != "" {
			if err := archive.WriteStrmAtomic(o.StrmPath,
				archive.StrmContent(o.TargetPath)); err != nil {
				return "", fmt.Errorf("补写 STRM 失败：%w", err)
			}
		}
		s.recordRepaired(ctx, o)
		_, err := s.pg.ResolveOrphan(ctx, o.ID,
			archive.OrphanStatusRepaired, actor,
			"archive_orphan_repair", "云端目标已核实，STRM/记录已补齐")
		return "云端目标文件已核实，STRM/归档记录已补齐", err
	}
	// Not in target dir: is it still in the source dir?
	if o.FileID != "" && o.SourcePath != "" {
		sourceAPI := cfg.apiPath(o.Drive, "", o.SourcePath)
		sourceDirAPI, _ := path.Split(sourceAPI)
		sourceDirAPI = strings.Trim(sourceDirAPI, "/")
		if dirID, err := drv.ResolveDirPath(ctx, sourceDirAPI); err == nil {
			entries, err := drv.ListDir(ctx, dirID)
			if err == nil {
				for _, e := range entries {
					if e.ID == o.FileID {
						if o.StrmPath != "" && fileExists(o.StrmPath) {
							_ = os.Remove(o.StrmPath)
						}
						_, err := s.pg.ResolveOrphan(ctx, o.ID,
							archive.OrphanStatusDismissed, actor,
							"archive_orphan_repair",
							"文件仍在源目录，移动未发生")
						return "文件仍在源目录（移动未发生），已关闭孤儿记录，待正常重试", err
					}
				}
			}
		}
	}
	return "", fmt.Errorf("目标目录与源目录都未找到该文件，去向不明，未删除任何云端文件；请人工核查云盘")
}

// cleanup is the manual, local-only deletion surface. Cloud
// orphans: only the ledger row is dismissed, never the cloud
// file.
func (s *orphanService) cleanup(ctx context.Context,
	o archive.Orphan, actor, note string) (string, error) {
	removeLocal := func(p, what string) error {
		if p == "" {
			return fmt.Errorf("%s路径为空", what)
		}
		info, err := os.Stat(p)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("%s是目录，拒绝删除", what)
		}
		return os.Remove(p)
	}
	var msg string
	switch o.Kind {
	case archive.OrphanFallbackNotRemoved:
		if err := removeLocal(o.SourcePath, "本地回退副本"); err != nil {
			return "", err
		}
		msg = "已删除本地回退副本"
	case archive.OrphanSourceNotRemoved:
		if !fileExists(o.TargetPath) {
			return "", fmt.Errorf("目标文件不存在，拒绝删除源副本（先修复或人工核查）")
		}
		if err := removeLocal(o.SourcePath, "源副本"); err != nil {
			return "", err
		}
		msg = "已删除源副本（目标文件保留）"
	case archive.OrphanStrmWithoutMove, archive.OrphanMoveUncertain,
		archive.OrphanMovedUnverified, archive.OrphanMovedStrmMissing,
		archive.OrphanInflight:
		if o.Drive != DriveLocal && o.Drive != "" {
			msg = "已关闭孤儿记录（云端文件未删除）"
			break
		}
		if err := removeLocal(o.StrmPath, "STRM"); err != nil {
			return "", err
		}
		msg = "已删除本地 STRM 并关闭孤儿记录"
	default:
		msg = "已关闭孤儿记录（未删除任何文件）"
	}
	if note != "" {
		msg += "：" + note
	}
	_, err := s.pg.ResolveOrphan(ctx, o.ID,
		archive.OrphanStatusDismissed, actor,
		"archive_orphan_cleanup", msg)
	return msg, err
}

// ReconcileOrphans is the automatic orphan reconciliation
// (A7): open/inflight rows older than 30 minutes are repaired
// idempotently (verify target, finish rename/STRM/record) with
// actor "auto-reconcile", bounded batch, oldest first. Kinds
// that need an operator deletion decision
// (source_not_removed / fallback_not_removed) are skipped —
// auto-reconcile never deletes local or cloud files beyond the
// repair path's dangling-STRM removal. Failures TouchOrphan
// (attempts+1, updated_at=now) so a stuck row retries at most
// every 30 minutes, and a login failure is returned as an
// explicit error for the job (A6) after alerting.
func ReconcileOrphans(ctx context.Context, st *store.Store, settings *store.Settings) (int, error) {
	return reconcileOrphans(ctx, newOrphanService(st, settings))
}

func reconcileOrphans(ctx context.Context, s *orphanService) (int, error) {
	if !s.writeEnabled(ctx) {
		return 0, nil
	}
	orphans, err := s.pg.ListOrphans(ctx, 200)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-30 * time.Minute)
	repaired := 0
	var firstErr error
	tried := 0
	for _, o := range orphans {
		if tried >= 20 {
			break
		}
		if o.UpdatedAt.After(cutoff) {
			continue // may still be in flight / recently tried
		}
		if o.Kind == archive.OrphanSourceNotRemoved ||
			o.Kind == archive.OrphanFallbackNotRemoved {
			continue // operator deletion decision
		}
		tried++
		msg, rerr := s.repair(ctx, o, "auto-reconcile")
		if rerr != nil {
			if terr := s.pg.TouchOrphan(ctx, o.ID, rerr.Error()); terr != nil {
				s.cfg(ctx).log().Warn("orphan auto-reconcile: TouchOrphan failed",
					"id", o.ID, "err", terr)
			}
			if isLoginExpiredError(rerr) || isManualVerificationError(rerr) {
				s.cfg(ctx).observeLoginError(ctx, o.Drive, rerr)
				if firstErr == nil {
					firstErr = fmt.Errorf("孤儿自动对账失败（%s 登录态丢失）：%w", o.Drive, rerr)
				}
			} else {
				s.cfg(ctx).log().Warn("orphan auto-reconcile: repair failed, will retry",
					"id", o.ID, "kind", o.Kind, "err", rerr)
			}
			continue
		}
		repaired++
		s.cfg(ctx).log().Info("orphan auto-reconcile: repaired",
			"id", o.ID, "kind", o.Kind, "msg", msg)
	}
	return repaired, firstErr
}
