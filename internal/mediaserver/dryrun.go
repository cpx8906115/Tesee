package mediaserver

// Single-library trial scan (dry-run): enumerate a library's roots
// exactly like the real scanner (same skip rules) and report what
// a real scan would see — seen / new / changed / unchanged against
// file_index, and how many items would enter missing accounting
// (and how many of those a real scan would delete, i.e. already
// at missing_rounds>=1 and still absent). It writes NOTHING: no
// scan_runs row, no file_index/items/snapshot updates, no missing
// increments, no deletions, no scraping, no cache warming. This
// file deliberately does not touch the scan core (scanner.go);
// it only reuses its file-classification helpers and root lock,
// so a trial cannot race a real scan of the same root.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
)

// DryRunRoot is one root's trial-scan report.
type DryRunRoot struct {
	RootID  int64  `json:"root_id"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
	// Error is set when the root could not be enumerated at all
	// (missing/unmounted); counts are then meaningless zeros.
	Error string `json:"error,omitempty"`
	// Seen counts media files enumerated for this library type (same rules as a
	// real scan). Truncated means Limit stopped enumeration
	// early; missing estimates are then omitted (WouldMissing
	// stays 0 and Note says why) because a partial enumeration
	// cannot tell "deleted" from "not reached yet".
	Seen       int  `json:"seen"`
	Truncated  bool `json:"truncated,omitempty"`
	WalkErrors int  `json:"walk_errors"`
	// Against file_index: New = not indexed (a real scan would
	// ingest), Changed = indexed but size/mtime differ,
	// Unchanged = indexed and identical.
	New       int `json:"new"`
	Changed   int `json:"changed"`
	Unchanged int `json:"unchanged"`
	// Items is the root's current item count. WouldMissing counts
	// items under this root whose path was not enumerated (a
	// complete real scan would increment their missing_rounds);
	// WouldDelete is the subset already at missing_rounds>=1,
	// which that scan would delete. Parents protected by a seen
	// child are excluded, mirroring applyMissing. Both are
	// estimates only — nothing was written.
	Items         int      `json:"items"`
	WouldMissing  int      `json:"would_missing"`
	WouldDelete   int      `json:"would_delete"`
	SampleMissing []string `json:"sample_missing,omitempty"`
	Note          string   `json:"note,omitempty"`
	ElapsedMS     int64    `json:"elapsed_ms"`
}

// DryRunScanLibrary trial-scans every root of a library
// (disabled roots are reported as skipped, not enumerated).
// limit > 0 caps enumerated files per root （小范围试扫）.
func (s *Service) DryRunScanLibrary(ctx context.Context, libraryID int64, limit int) ([]DryRunRoot, error) {
	lib, err := s.GetLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := []DryRunRoot{}
	for _, root := range lib.Roots {
		out = append(out, s.dryRunRoot(ctx, lib, root, limit))
	}
	return out, nil
}

func (s *Service) dryRunRoot(ctx context.Context, lib *Library, root Root, limit int) DryRunRoot {
	start := time.Now()
	rep := DryRunRoot{RootID: root.ID, Path: root.Path, Enabled: root.Enabled}
	defer func() { rep.ElapsedMS = time.Since(start).Milliseconds() }()
	if !root.Enabled {
		rep.Note = "根已禁用，未枚举"
		return rep
	}
	// Same per-root lock as a real scan: a trial never enumerates
	// concurrently with a real pass over the same root.
	release, err := s.acquireRootLock(ctx, root.ID, false)
	if err != nil {
		rep.Error = "该根正在真实扫描中，试扫未运行"
		return rep
	}
	defer release()

	info, err := os.Stat(root.Path)
	if err != nil {
		rep.Error = fmt.Sprintf("根不可访问：%v", err)
		return rep
	}
	if !info.IsDir() {
		rep.Error = "根不是目录"
		return rep
	}

	var files []fileEntry
	walkErr := filepath.WalkDir(root.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			rep.WalkErrors++
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != root.Path && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		if !libraryCollectsFile(lib.Type, name) {
			return nil
		}
		if !isAudioFile(name) && isSampleOrTrailer(name) {
			return nil
		}
		fi, err := entryInfo(path, d)
		if err != nil {
			rep.WalkErrors++
			return nil
		}
		files = append(files, fileEntry{
			path: path, size: fi.Size(),
			mtimeNs: fi.ModTime().UnixNano(), isStrm: isStrmFile(name),
		})
		if limit > 0 && len(files) >= limit {
			rep.Truncated = true
			return filepath.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		rep.Error = fmt.Sprintf("枚举失败：%v", walkErr)
		return rep
	}
	rep.Seen = len(files)

	// file_index comparison (read-only).
	index := map[string]fileEntry{}
	rows, err := s.pool.Query(ctx,
		`SELECT path,size,mtime_ns FROM file_index WHERE root_id=$1`, root.ID)
	if err != nil {
		rep.Error = fmt.Sprintf("读取 file_index 失败：%v", err)
		return rep
	}
	for rows.Next() {
		var e fileEntry
		if err := rows.Scan(&e.path, &e.size, &e.mtimeNs); err == nil {
			index[e.path] = e
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		rep.Error = fmt.Sprintf("读取 file_index 失败：%v", err)
		return rep
	}
	seenPaths := make([]string, 0, len(files))
	for _, f := range files {
		seenPaths = append(seenPaths, f.path)
		seenPaths = append(seenPaths, extraLeafPaths(lib.Type, f.path)...)
		old, ok := index[f.path]
		switch {
		case !ok:
			rep.New++
		case old.size == f.size && old.mtimeNs == f.mtimeNs:
			rep.Unchanged++
		default:
			rep.Changed++
		}
	}

	_ = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM items WHERE root_id=$1`, root.ID).Scan(&rep.Items)
	if rep.Truncated {
		rep.Note = fmt.Sprintf("已达试扫上限 %d 个文件，枚举不完整，未估算 missing", limit)
		return rep
	}
	if rep.WalkErrors > 0 {
		rep.Note = fmt.Sprintf("%d 个枚举错误，真实扫描将跳过 missing 核算，未估算", rep.WalkErrors)
		return rep
	}
	if s.missingDeletePaused(ctx) {
		// Estimates below stay hypothetical: a real scan right
		// now would freeze missing accounting entirely.
		rep.Note = "缺失删除已暂停：真实扫描本轮不会计数/删除，以下为假设估算"
	}
	if rep.Seen == 0 && rep.Items > 0 {
		rep.Note = "枚举到 0 个文件但库中仍有条目（疑似挂载异常），真实扫描将跳过 missing 核算"
		return rep
	}
	if seenPaths == nil {
		seenPaths = []string{}
	}
	rootPath := strings.TrimSuffix(root.Path, "/")
	if rootPath == "" {
		rootPath = "/"
	}
	prefix := rootPath + "/"
	if rootPath == "/" {
		prefix = "/"
	}
	// Same predicate as applyMissing's increment, as a SELECT.
	mrows, err := s.pool.Query(ctx, `
SELECT path, missing_rounds, missing_since FROM items i
WHERE i.root_id=$1
  AND (i.path = $3 OR starts_with(i.path, $4))
  AND NOT EXISTS (SELECT 1 FROM unnest($2::text[]) sp
    WHERE sp=i.path)
  AND NOT EXISTS (SELECT 1 FROM items c
    WHERE c.root_id=$1 AND EXISTS (SELECT 1 FROM unnest($2::text[]) sp
      WHERE sp=c.path)
      AND (c.parent_id=i.id OR c.series_id=i.id))
ORDER BY path`, root.ID, seenPaths, rootPath, prefix)
	if err != nil {
		rep.Error = fmt.Sprintf("估算 missing 失败：%v", err)
		return rep
	}
	defer s.logRowsClose("dry-run missing", mrows)
	settle := s.missingSettle(ctx)
	for mrows.Next() {
		var path string
		var rounds int
		var since *time.Time
		if err := mrows.Scan(&path, &rounds, &since); err != nil {
			s.log.Warn("dry-run missing scan failed", "err", err)
			continue
		}
		rep.WouldMissing++
		// Mirror applyMissing's settle gate: only streaks aged
		// past the settle delay would actually delete.
		if rounds >= 1 && (settle <= 0 || (since != nil && time.Since(*since) >= settle)) {
			rep.WouldDelete++
		}
		if len(rep.SampleMissing) < 10 {
			rep.SampleMissing = append(rep.SampleMissing, path)
		}
	}
	if err := mrows.Err(); err != nil {
		rep.Error = fmt.Sprintf("估算 missing 失败：%v", err)
	}
	return rep
}

// RegisterDryRunAdmin mounts POST /api/libraries/{id}/scan/dry-run
// behind the admin wrapper. Body (optional): {"limit": 1000}. The response is
// the per-root report; nothing is written by a trial scan.
func (s *Service) RegisterDryRunAdmin(mux *http.ServeMux,
	auth func(http.Handler) http.Handler) {
	mux.Handle("POST /api/libraries/{id}/scan/dry-run",
		auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Limit int `json:"limit"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
			if body.Limit < 0 {
				body.Limit = 0
			}
			reports, err := s.DryRunScanLibrary(r.Context(),
				pathID(r, "id"), body.Limit)
			if errors.Is(err, ErrNotFound) {
				httpx.WriteJSON(w, 404, map[string]string{"error": "library not found"})
				return
			}
			if err != nil {
				httpx.WriteJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			httpx.WriteJSON(w, 200, map[string]any{
				"dry_run": true, "roots": reports,
			})
		})))
}
