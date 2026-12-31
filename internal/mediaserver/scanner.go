package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/core/playback"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ScanOptions controls one scan pass.
type ScanOptions struct {
	// Scrape runs TMDB for new/changed/unscraped movie/series items
	// when a TMDB key is configured. Failures never fail the scan.
	Scrape bool
	// Wait queues behind a scan already running on the same root
	// instead of failing fast (post-archive local scans: the new
	// STRM must be ingested even if the daily scan is mid-pass,
	// because that pass may have enumerated before the STRM landed).
	Wait bool
	// RootIDs, when non-empty, restricts the scan to those
	// roots of the library (D3 post-archive: only the root
	// the archive landed in — the other drive's root is not
	// re-enumerated). Each scanned root is still scanned
	// whole, so missing/deletion accounting for that root
	// keeps its full-root completeness; unscanned roots are
	// untouched (no missing marks from a partial view).
	RootIDs []int64
}

// ScanLibrary scans every enabled root of a library. Roots are
// isolated: one root failing (unmounted, permission) never stops the
// others and never triggers missing/deletion accounting for itself
// (the lesson from Tesee's 国产剧 root stall, 2026-12-14).
// CleanupStaleScanRuns marks runs left "running" by a previous
// process (restart mid-scan) as failed; called once at startup.
// Teseo already had this; Tesea rows stayed "running" forever.
func (s *Service) CleanupStaleScanRuns(ctx context.Context) {
	s.execLog(ctx, `UPDATE scan_runs SET status='failed',
		error='扫描被重启中断', finished_at=now() WHERE status='running'`)
}

// recordFailedScanRun writes a library-level failed scan_runs
// row (root_id NULL) for an async scan that produced no
// per-root row: no enabled roots, every root busy-skipped, or
// a failure before the first root row existed. Without it the
// 202 response was the last trace of the scan — GET
// /api/scan-runs showed nothing. Best-effort: if the library
// was deleted meanwhile the FK rejects the row and execLog
// keeps the failure in the log instead.
func (s *Service) recordFailedScanRun(ctx context.Context, libraryID int64, message string) {
	s.execLog(ctx, `
INSERT INTO scan_runs(library_id,status,error,finished_at)
VALUES($1,'failed',$2,now())`, libraryID, message)
}

func (s *Service) ScanLibrary(ctx context.Context, libraryID int64, opts ScanOptions) ([]ScanRun, error) {
	lib, err := s.GetLibrary(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	var runs []ScanRun
	enabled, failed := 0, 0
	var firstErr error
	for _, root := range lib.Roots {
		if !root.Enabled {
			continue
		}
		if len(opts.RootIDs) > 0 && !slices.Contains(opts.RootIDs, root.ID) {
			continue
		}
		enabled++
		run, err := s.scanRoot(ctx, lib, root, opts)
		if errors.Is(err, ErrRootScanning) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			enabled-- // busy/cancelled root skipped, not failed
			err = nil
		}
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			s.log.Warn("scan root failed", "library", lib.Name,
				"root", root.Path, "err", err)
		}
		if run != nil {
			runs = append(runs, *run)
		}
	}
	s.invalidateLibStats()
	if enabled > 0 && failed == enabled {
		// Every root failed: reporting success hid a dead mount
		// behind a green scan job.
		return runs, fmt.Errorf("媒体库「%s」全部 %d 个根目录扫描失败：%w",
			lib.Name, enabled, firstErr)
	}
	return runs, nil
}

type fileEntry struct {
	path    string
	size    int64
	mtimeNs int64
	isStrm  bool
}

func (s *Service) scanRoot(ctx context.Context, lib *Library, root Root, opts ScanOptions) (*ScanRun, error) {
	release, err := s.acquireRootLock(ctx, root.ID, opts.Wait)
	if err != nil {
		return nil, fmt.Errorf("root %s is already scanning: %w", root.Path, err)
	}
	defer release()
	var run ScanRun
	err = s.pool.QueryRow(ctx,
		`INSERT INTO scan_runs(library_id,root_id) VALUES($1,$2)
		 RETURNING id,library_id,COALESCE(root_id,0),status,started_at`,
		lib.ID, root.ID).Scan(&run.ID, &run.LibraryID, &run.RootID,
		&run.Status, &run.StartedAt)
	if err != nil {
		return nil, err
	}
	enumFP := ""
	enumComplete := false
	finish := func(status string, scanErr error) (*ScanRun, error) {
		run.Status = status
		if scanErr != nil {
			run.Error = scanErr.Error()
		}
		now := time.Now()
		run.FinishedAt = &now
		s.execLog(context.Background(), `
UPDATE scan_runs SET status=$2,seen=$3,added=$4,updated=$5,unchanged=$6,
  removed=$7,missing=$8,scraped=$9,error=$10,finished_at=now()
WHERE id=$1`, run.ID, run.Status, run.Seen, run.Added, run.Updated,
			run.Unchanged, run.Removed, run.Missing, run.Scraped, run.Error)
		if status == "done" || (status == "partial" && enumComplete) {
			snap, _ := json.Marshal(map[string]any{
				"run_id": run.ID, "seen": run.Seen,
				"enum_sha256": enumFP,
				"scanned_at":  now.Format(time.RFC3339),
			})
			s.execLog(context.Background(),
				`UPDATE library_roots SET snapshot=$2,last_scan_at=now() WHERE id=$1`,
				root.ID, snap)
		}
		return &run, scanErr
	}

	info, err := os.Stat(root.Path)
	if err != nil {
		return finish("failed", fmt.Errorf("媒体根目录不可访问（%s）：%w", root.Path, err))
	}
	if !info.IsDir() {
		return finish("failed", fmt.Errorf("媒体根目录不是文件夹：%s", root.Path))
	}

	// Enumerate (see enumerateRoot). Any walk error poisons the
	// missing accounting for this pass (we cannot tell "deleted"
	// from "unreadable"), so we still ingest what we saw but skip
	// deletion. Ingest errors do NOT poison it: the failed file
	// was enumerated (hence protected), and one permanently
	// failing ingest must not block missing convergence.
	files, subFiles, walkErrs, firstWalkErr, walkErr := enumerateRootAll(root.Path, lib.Type)
	if walkErr != nil {
		return finish("failed", walkErr)
	}
	run.Seen = len(files)
	enumFP = enumFingerprint(files)
	enumComplete = walkErrs == 0

	// Land the enumeration in a temp table and batch-compare
	// against file_index in SQL (see scanSeenTable): only
	// new/changed files come back to Go, instead of loading the
	// root's whole file_index (tens of thousands of rows) into a
	// map every pass. The same temp table then drives the seen
	// reset and missing accounting as EXISTS joins, replacing
	// the repeated path = ANY($2) binds of a 26k-50k element
	// array (huge parameter, poor plans) those queries used.
	seen, changed, err := s.openScanSeen(ctx, lib, root.ID, run.ID, files)
	if err != nil {
		return finish("failed", err)
	}
	defer seen.close()
	run.Unchanged = run.Seen - len(changed)

	ing := s.ingestChanged(ctx, lib, root, run.ID, changed)
	run.Added, run.Updated = ing.added, ing.updated
	ingestErrs, firstIngestErr := ing.errs, ing.firstErr
	scrapeIDs, warmSources := ing.scrapeIDs, ing.warmSources
	// A failed seen-reset must skip missing judgement: rows
	// that reappeared would otherwise keep their missing
	// streak and converge to deletion (audit P3 纵深).
	resetErr := s.resetSeenMissing(ctx, root.ID, seen, run.Seen)

	missing, removed, note, missingPartial := 0, 0, "", false
	if resetErr != nil {
		note = "已见条目缺失状态重置失败，为防误删本轮未做缺失/删除判定：" + resetErr.Error()
		missingPartial = true
	} else {
		missing, removed, note, missingPartial = s.applyMissingFor(ctx, lib.Type, root, files, seen, run.Seen, walkErrs)
	}
	if walkErrs > 0 && firstWalkErr != "" && note != "" {
		note += "（首个错误：" + firstWalkErr + "）"
	}
	run.Missing, run.Removed = missing, removed
	var notes []string
	if ingestErrs > 0 {
		notes = append(notes, fmt.Sprintf("%d 个文件入库失败，已跳过（首个：%s）", ingestErrs, firstIngestErr))
	}
	if note != "" {
		notes = append(notes, note)
	}
	run.Error = strings.Join(notes, "; ")

	if opts.Scrape {
		if len(scrapeIDs) > 0 {
			run.Scraped = s.scrapeMany(ctx, scrapeIDs)
		}
		// Retry a bounded backlog of existing unscraped items:
		// scrapeIDs only covers newly created rows, so an item
		// whose first scrape failed (or predates scraping)
		// stayed tmdb_id=0 forever no matter how often scanned.
		run.Scraped += s.scrapeBacklog(ctx, root.ID, 50)
	}
	// Preheat the Guangya/115 persistent path caches in the
	// background (new/changed STRMs first, then the root's
	// existing STRMs newest-first so a cold/expired cache
	// backfills gradually under the per-run caps). Enumeration
	// itself is local-only — the scanner never lists cloud
	// directories — so warming is the only scan-triggered cloud
	// traffic, and it is async, batch-priority and
	// failure-isolated: it cannot delay or fail this scan.
	s.scheduleScanWarm(ctx, root.ID, warmSources)
	// Sidecar subtitle reconciliation + runtime stock repair
	// (subtitles_sync.go); both best-effort.
	subOK := s.syncSidecarSubtitles(ctx, root, subFiles, walkErrs == 0 && !missingPartial)
	s.backfillRuntimes(ctx, root.ID)
	if opts.Scrape {
		// 时长回填： a small TMDB batch per scraping scan
		// (season-episode runtimes for runtime=0 stock the
		// local propagation above could not fill). Single-
		// flight + setting-gated; skips instantly when the
		// background loop is already running one.
		if _, _, err := s.TryBackfillRuntimes(ctx, 5); err != nil &&
			!errors.Is(err, ErrTMDBNotConfigured) {
			s.log.Warn("runtime backfill after scan", "err", err)
		}
	}
	// Partial failure must not report done: unreadable paths,
	// failed ingests, a failed seen-reset or a failed missing
	// judgement mean this pass did not fully converge.
	// Protective skips (guard pause, operator pause, held
	// interval) are designed behaviour with an operator note,
	// not failures, and stay done.
	if walkErrs > 0 || ingestErrs > 0 || missingPartial || !subOK {
		return finish("partial", nil)
	}
	return finish("done", nil)
}

// enumerateRoot walks one root collecting media files. Hidden
// dirs/files and samples/trailers are skipped. Per-path errors
// are counted (first kept for the operator note); only a walk
// failure that prevents enumeration entirely returns walkErr.
// enumerateRoot enumerates with the mixed-library predicate
// (video + audio + STRM); scan paths pass the real library
// type via enumerateRootAll/enumerateRootPaths.
func enumerateRoot(rootPath string) (files []fileEntry, walkErrs int, firstErr string, walkErr error) {
	files, _, walkErrs, firstErr, walkErr = enumerateRootMode(rootPath, LibraryMixed, true)
	return files, walkErrs, firstErr, walkErr
}

// enumerateRootAll is enumerateRoot plus the sidecar subtitle
// files seen in the same walk (for syncSidecarSubtitles).
func enumerateRootAll(rootPath, libType string) (files []fileEntry, subFiles []string, walkErrs int, firstErr string, walkErr error) {
	return enumerateRootMode(rootPath, libType, true)
}

// enumerateRootPaths is the path-only re-enumeration used by the
// missing integrity gate (missing_guard.go): same media-file
// predicate as enumerateRoot, but no per-file stat, so verifying
// a tens-of-thousands STRM root stays a directory traversal.
func enumerateRootPaths(rootPath, libType string) (paths []string, walkErrs int, walkErr error) {
	files, _, walkErrs, _, walkErr := enumerateRootMode(rootPath, libType, false)
	for _, f := range files {
		paths = append(paths, f.path)
	}
	return paths, walkErrs, walkErr
}

func enumerateRootMode(rootPath, libType string, withInfo bool) (files []fileEntry, subFiles []string, walkErrs int, firstErr string, walkErr error) {
	walkErr = filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			walkErrs++
			if firstErr == "" {
				firstErr = path + "：" + err.Error()
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != rootPath && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		if isSubtitleFile(name) {
			if withInfo {
				subFiles = append(subFiles, path)
			}
			return nil
		}
		if !libraryCollectsFile(libType, name) {
			return nil
		}
		// Sample/trailer skipping is a video-release rule;
		// an audio track legitimately named "Sample" stays.
		if !isAudioFile(name) && isSampleOrTrailer(name) {
			return nil
		}
		if !withInfo {
			files = append(files, fileEntry{path: path, isStrm: isStrmFile(name)})
			return nil
		}
		fi, err := entryInfo(path, d)
		if err != nil {
			walkErrs++
			if firstErr == "" {
				firstErr = path + "：" + err.Error()
			}
			return nil
		}
		files = append(files, fileEntry{
			path: path, size: fi.Size(),
			mtimeNs: fi.ModTime().UnixNano(), isStrm: isStrmFile(name),
		})
		return nil
	})
	return files, subFiles, walkErrs, firstErr, walkErr
}

var (
	reSampleToken   = regexp.MustCompile(`(?i)(?:^|[._\- ])sample(?:[._\- ]|$)`)
	reYearOrQuality = regexp.MustCompile(`(?i)(?:19|20)\d{2}|2160p|1080p|720p|480p|4k|bluray|web[._\- ]?dl|webrip|hdtv|remux|x26[45]|h\.?26[45]`)
)

// isSampleOrTrailer reports whether a filename is a release
// sample/trailer extra rather than the work itself. The old
// substring rule (Contains "sample") swallowed real titles:
// "Sample (2019) {tmdb-620799}" never entered the library.
// A sample token only counts when it trails a year/quality
// marker (Movie.2020.1080p.sample) or stands alone (sample.mkv);
// a leading/title-position Sample with a year after it is a title.
func isSampleOrTrailer(name string) bool {
	lower := strings.ToLower(name)
	if strings.Contains(lower, "-trailer") ||
		strings.Contains(lower, ".trailer.") ||
		strings.Contains(lower, "_trailer") {
		return true
	}
	loc := reSampleToken.FindStringIndex(lower)
	if loc == nil {
		return false
	}
	stem := strings.TrimSuffix(lower, filepath.Ext(lower))
	if stem == "sample" {
		return true
	}
	return reYearOrQuality.MatchString(lower[:loc[0]])
}

// entryInfo stats a directory entry following symlinks: DirEntry
// .Info reports the link itself, so a STRM symlink whose target
// content changed (same link) looked unchanged forever. A
// dangling link keeps its link info; planIngest handles it.
func entryInfo(path string, d fs.DirEntry) (fs.FileInfo, error) {
	if d.Type()&fs.ModeSymlink != 0 {
		if fi, err := os.Stat(path); err == nil {
			return fi, nil
		}
	}
	return d.Info()
}

type ingestResult struct {
	added, updated, errs int
	firstErr             string
	scrapeIDs            []int64
	warmSources          []string
}

// ingestChanged plans every changed file (parents resolved via the
// per-pass cache), then batch-upserts the leaf items in chunks
// (upsertItemsBatch) and the file_index rows pipelined. A failed
// chunk falls back to per-row upserts so one bad row keeps the
// old per-file error isolation/counting.
func (s *Service) ingestChanged(ctx context.Context, lib *Library,
	root Root, runID int64, changed []fileEntry) ingestResult {
	var res ingestResult
	parents := map[string]parentEntry{}
	type pending struct {
		f    fileEntry
		plan ingestPlan
	}
	var pend []pending
	for _, f := range changed {
		plan, err := s.planIngest(ctx, lib, root, f, runID, parents)
		if err != nil {
			s.log.Warn("ingest failed", "path", f.path, "err", err)
			res.errs++
			if res.firstErr == "" {
				res.firstErr = f.path + "：" + err.Error()
			}
			continue
		}
		pend = append(pend, pending{f, plan})
	}
	var leaves []upsert
	var leafOwner []int
	for i, p := range pend {
		leaves = append(leaves, p.plan.leaf)
		leafOwner = append(leafOwner, i)
		for _, extra := range p.plan.extraLeaves {
			leaves = append(leaves, extra)
			leafOwner = append(leafOwner, i)
		}
	}
	batchResults := s.upsertItemsBatch(ctx, leaves)
	results := make([]batchUpsertResult, len(pend))
	for j, owner := range leafOwner {
		if batchResults[j].err != nil && results[owner].err == nil {
			results[owner] = batchResults[j]
		} else if results[owner].id == 0 {
			results[owner] = batchResults[j]
		} else if batchResults[j].created {
			results[owner].created = true
		}
	}
	var indexRows []fileIndexRow
	for i, p := range pend {
		r := results[i]
		if r.err != nil {
			s.log.Warn("ingest failed", "path", p.f.path, "err", r.err)
			res.errs++
			if res.firstErr == "" {
				res.firstErr = p.f.path + "：" + r.err.Error()
			}
			continue
		}
		if p.f.isStrm && p.plan.source != "" {
			res.warmSources = append(res.warmSources, p.plan.source)
		}
		if r.created {
			res.added++
		} else {
			res.updated++
		}
		indexRows = append(indexRows,
			fileIndexRow{p.f.path, p.f.size, p.f.mtimeNs, r.id})
		if r.created && p.plan.leaf.typ == ItemAudio && p.plan.leaf.parentID > 0 {
			// New track/chapter landed: touch the album/book
			// so Latest/DateLastModified reflect it.
			s.execLog(ctx, `UPDATE items SET updated_at=now()
				WHERE id=$1`, p.plan.leaf.parentID)
		}
		if r.created && p.plan.leaf.typ == ItemEpisode && p.plan.leaf.seriesID > 0 {
			// New episode landed: touch series+season so
			// Latest/DateLastModified reflect it (the series
			// row itself may be years old).
			s.execLog(ctx, `UPDATE items SET updated_at=now()
				WHERE id IN ($1,$2)`, p.plan.leaf.seriesID, p.plan.leaf.parentID)
		}
		if p.plan.scrapeSeriesID > 0 {
			res.scrapeIDs = append(res.scrapeIDs, p.plan.scrapeSeriesID)
		} else if p.plan.scrapeLeaf && r.created {
			res.scrapeIDs = append(res.scrapeIDs, r.id)
		}
	}
	s.upsertFileIndex(ctx, root.ID, runID, indexRows)
	return res
}

// resetSeenMissing clears missing streaks for seen items and
// their parents without rewriting every row: only rows actually
// marked missing get reset (tens of thousands of dead tuples per
// pass otherwise). last_seen_run does not gate this (imported
// items carry 0 and must still converge — see applyMissing).
func (s *Service) resetSeenMissing(ctx context.Context, rootID int64,
	seen *scanSeenTable, seenCount int) error {
	if seenCount == 0 {
		return nil
	}
	if _, err := seen.conn.Exec(ctx, `
UPDATE items i SET missing_rounds=0, missing_since=NULL
WHERE i.root_id=$1 AND i.missing_rounds > 0
  AND EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=i.path)`,
		rootID); err != nil {
		s.log.Warn("seen missing reset failed", "root", rootID, "err", err)
		return err
	}
	if _, err := seen.conn.Exec(ctx, `
UPDATE items p SET missing_rounds=0, missing_since=NULL
WHERE p.missing_rounds > 0 AND p.id IN (
  SELECT c.parent_id FROM items c
    JOIN `+seen.name+` t ON t.path=c.path
    WHERE c.root_id=$1 AND c.parent_id IS NOT NULL
  UNION
  SELECT c.series_id FROM items c
    JOIN `+seen.name+` t ON t.path=c.path
    WHERE c.root_id=$1 AND c.series_id IS NOT NULL)`, rootID); err != nil {
		s.log.Warn("seen parent missing reset failed", "root", rootID, "err", err)
		return err
	}
	return nil
}

// applyMissing runs the two-round missing accounting for one root
// pass and returns (incremented, removed, operator note).
//
// Rules (Tesee parity, hardened for the imported stock):
//   - An item whose file is absent from a complete enumeration
//     increments missing_rounds; at >= 2 it is deleted (parents
//     included once no seen child protects them; FK cascade takes
//     play states etc.). A file that reappears resets to 0 via the
//     seen accounting above, so deletion needs two consecutive
//     complete passes without it.
//   - Enumeration errors poison the pass: nothing increments or is
//     deleted ("unreadable" must not read as "deleted").
//   - An enumeration that saw zero files while the root still has
//     items is treated as a bad mount (empty mountpoint), not as
//     "everything was deleted": accounting is skipped and the note
//     says so. Legitimately emptying a root therefore needs the
//     library/root removed by hand; a root with any surviving file
//     converges normally.
//   - last_seen_run does not gate incrementing. Imported Tesee rows
//     carry last_seen_run=0 (the importer never stamps it) and an
//     unchanged file never re-ingests, so gating on it left the
//     imported missing stock (59 rows at cutover, missing_rounds
//     already 1) permanently unconverged. Two complete enumerations
//     of the root are the evidence, seen-before or not.
//   - Integrity gate (missing_guard.go): the enumeration's
//     SHA-256 fingerprint must be reproduced by an independent
//     path-only re-enumeration before any increment/delete
//     (media_missing_integrity_gate, default on); mismatch is
//     ingest-only, mirroring strm-gen's .sha256-gated sync
//     deletion (unverified tree: generate, never delete).
//   - Guards (missing_guard.go): counting rounds for one streak
//     must be spaced by media_missing_min_interval_minutes
//     (default 60) via missing_since, and an enumeration that
//     collapses vs the root baseline (or missing candidates
//     outnumbering seen files) pauses accounting until a spaced
//     re-enumeration confirms the new size.
//   - Settle delay (missing_guard.go): deletion also requires
//     the streak to age media_missing_settle_hours (default 24)
//     since first marking; rounds may advance meanwhile, and a
//     file reappearing inside the window resets the streak.
//     Legacy NULL missing_since streaks are stamped at their
//     next counting round and settle from there.
//   - Only items whose path lies under this root participate.
//     Rows pointing elsewhere (mount-alias leftovers, virtual
//     items with empty path) are never deleted by this root's scan;
//     they are counted in the note so the operator can see them.
//     The same guard applies to the DELETE, so an imported row
//     already at missing_rounds >= 2 outside the root survives,
//     while one under the root converges on the first clean pass.
//
// applyMissing's partial result marks an actual failure
// (DB error in the judgement itself) for the scan-run status;
// protective skips (guard/pause/integrity/empty-mount) are
// designed behaviour and report partial=false with a note.
func (s *Service) applyMissing(ctx context.Context, root Root,
	files []fileEntry, seen *scanSeenTable, seenCount, enumErrs int) (missing, removed int, note string, partial bool) {
	return s.applyMissingFor(ctx, LibraryMixed, root, files, seen, seenCount, enumErrs)
}

// applyMissingFor is applyMissing with the library type the
// enumeration used, so the integrity gate re-enumerates with
// the same file predicate (a music root's stray .mkv must not
// trip the gate, nor an audio file vanish from the recount).
func (s *Service) applyMissingFor(ctx context.Context, libType string, root Root,
	files []fileEntry, seen *scanSeenTable, seenCount, enumErrs int) (missing, removed int, note string, partial bool) {
	// Parent with a live child must never stay missing: it hides
	// the whole subtree in lists and the cascade guard blocks
	// its deletion forever (deadlock: 3 S0 seasons at rounds=2
	// with live children). Resetting is safe regardless of
	// enumeration state — a live child proves the parent exists.
	s.execLog(ctx, `
UPDATE items i SET missing_rounds=0, missing_since=NULL
WHERE i.missing_rounds>0
  AND EXISTS (SELECT 1 FROM items c
    WHERE (c.parent_id=i.id OR c.series_id=i.id)
      AND c.id<>i.id AND c.missing_rounds=0)`)
	if enumErrs > 0 {
		return 0, 0, fmt.Sprintf(
			"%d 个路径读取失败，为防误删本轮未做缺失/删除判定", enumErrs), false
	}
	rootPath := strings.TrimSuffix(root.Path, "/")
	if rootPath == "" {
		rootPath = "/"
	}
	prefix := rootPath + "/"
	if rootPath == "/" {
		prefix = "/"
	}
	if seenCount == 0 {
		var existing int
		err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM items WHERE root_id=$1`,
			root.ID).Scan(&existing)
		if err != nil {
			// Cannot tell "root legitimately empty" from "bad
			// mount": skip missing accounting rather than
			// increment/delete the whole root on a DB error.
			s.log.Warn("scan existing-items query failed; "+
				"missing accounting skipped",
				"root", root.Path, "err", err)
			return 0, 0, "存量条目查询失败，为防误删本轮未做缺失/删除判定", true
		}
		if existing > 0 {
			s.log.Warn("scan saw zero files but root has items; "+
				"missing accounting skipped (bad mount?)",
				"root", root.Path, "items", existing)
			return 0, 0, fmt.Sprintf(
				"该根目录扫到 0 个文件，但库里仍有 %d 条（疑似挂载异常），"+
					"为防误删本轮未做缺失/删除判定", existing), false
		}
	}
	// Operator pause: freeze missing accounting (no increment,
	// no delete) while a mass-missing cohort is investigated.
	// Count the absent candidates read-only for the note.
	if s.missingDeletePaused(ctx) {
		var candidates int
		_ = seen.conn.QueryRow(ctx, `
SELECT count(*) FROM items i
WHERE i.root_id=$1
  AND (i.path = $2 OR starts_with(i.path, $3))
  AND NOT EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=i.path)
  AND NOT EXISTS (SELECT 1 FROM items c
    JOIN `+seen.name+` t ON t.path=c.path
    WHERE c.root_id=$1 AND (c.parent_id=i.id OR c.series_id=i.id))`,
			root.ID, rootPath, prefix).Scan(&candidates)
		s.log.Warn("missing accounting paused by operator",
			"root", root.Path, "candidates", candidates)
		return 0, 0, fmt.Sprintf(
			"缺失删除已暂停：%d 条缺失候选本轮未计数/未删除（排查后在设置中关闭暂停恢复）",
			candidates), false
	}
	// Integrity gate (strm-gen style): missing accounting runs
	// only on an enumeration whose SHA-256 fingerprint an
	// independent re-enumeration reproduces exactly. A mismatch
	// (mount flapping, concurrent STRM writes, silently partial
	// listing) means ingest-only this pass — nothing increments
	// or deletes; the next stable pass converges normally.
	if s.missingIntegrityGateEnabled(ctx) {
		if ok, gateNote := s.verifyEnumIntegrityFor(ctx, libType, root, files); !ok {
			return 0, 0, gateNote, false
		}
	}
	// Drop/surge guard: a collapsed enumeration pauses accounting
	// (alert + note) until a spaced re-enumeration confirms it.
	if pause, guardNote := s.checkMissingGuard(ctx, root, seen,
		seenCount, rootPath, prefix); pause {
		return 0, 0, guardNote, false
	} else if guardNote != "" {
		note = guardNote
	}
	interval := s.missingMinInterval(ctx)
	settle := s.missingSettle(ctx)
	// Deletion needs the streak aged past BOTH the counting
	// interval and the settle delay.
	deleteAge := interval
	if settle > deleteAge {
		deleteAge = settle
	}

	// Seen-set membership is an EXISTS probe into the temp
	// enumeration table (PK on path) on its dedicated connection.
	// Interval gate: a streak younger than the minimum interval
	// does not advance this pass (missing_since NULL = legacy
	// streak of unknown age, advances and is stamped now, so
	// the settle delay runs from this pass).
	// Streaks held by the interval gate, counted BEFORE the
	// increment: counting after it would include rows this pass
	// just marked round 1 (missing_since=now) and the note would
	// claim they were "not counted" when they were.
	var held int
	_ = seen.conn.QueryRow(ctx, `
SELECT count(*) FROM items i
WHERE i.root_id=$1 AND i.missing_rounds >= 1
  AND i.missing_since IS NOT NULL
  AND i.missing_since > now() - $4::interval
  AND (i.path = $2 OR starts_with(i.path, $3))
  AND NOT EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=i.path)`,
		root.ID, rootPath, prefix, interval.String()).Scan(&held)

	tag, err := seen.conn.Exec(ctx, `
UPDATE items i SET missing_rounds=missing_rounds+1,
  missing_since=CASE WHEN missing_rounds=0 OR missing_since IS NULL
                     THEN now() ELSE missing_since END
WHERE i.root_id=$1
  AND (i.path = $2 OR starts_with(i.path, $3))
  AND (i.missing_rounds = 0 OR i.missing_since IS NULL
       OR i.missing_since <= now() - $4::interval)
  AND NOT EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=i.path)
  AND NOT EXISTS (SELECT 1 FROM items c
    JOIN `+seen.name+` t ON t.path=c.path
    WHERE c.root_id=$1 AND (c.parent_id=i.id OR c.series_id=i.id))
  -- Identity-reused shell: live children on another root
  -- prove the shell exists even when this root's copy is gone.
  AND NOT EXISTS (SELECT 1 FROM items c
    WHERE (c.parent_id=i.id OR c.series_id=i.id) AND c.id<>i.id
      AND c.missing_rounds=0 AND c.root_id<>i.root_id)`,
		root.ID, rootPath, prefix, interval.String())
	if err != nil {
		s.log.Warn("missing increment failed", "root", root.Path, "err", err)
		return 0, 0, "缺失判定失败：" + err.Error(), true
	}
	missing = int(tag.RowsAffected())

	if held > 0 {
		heldNote := fmt.Sprintf(
			"%d 条既有缺失未满最小间隔（%s），本轮未推进/未删除",
			held, interval)
		if note != "" {
			note += "; " + heldNote
		} else {
			note = heldNote
		}
	}

	// Count the doomed set first: the DELETE command tag only
	// counts directly deleted rows, not FK-cascade victims
	// (season/episode rows under a deleted series). The age
	// gate (max of counting interval and settle delay) applies
	// here: a rounds>=2 row whose streak is younger than that
	// — or of unknown age (missing_since NULL, e.g. protected
	// from the increment above) — must not delete.
	// Cascade guard: deleting a doomed parent FK-cascades its
	// children whatever their own missing_rounds/age state.
	// A parent whose child has not itself converged (>=2 and
	// aged past the same gate) waits for a later pass instead
	// of taking the child with it.
	// Seen exclusion (defence in depth): an item enumerated in
	// this pass is never doomed, whatever its streak says —
	// the seen-reset normally cleared it, but a reset race or
	// a streak stamped after enumeration must not delete a
	// file that is demonstrably present. A parent with a seen
	// child likewise waits (FK cascade would take the child).
	// The predicate probes the seen temp table, so count and
	// delete run on the seen connection that owns it.
	doomed := `root_id=$1 AND missing_rounds >= 2
  AND missing_since IS NOT NULL
  AND missing_since <= now() - $4::interval
  AND (path = $2 OR starts_with(path, $3))
  AND NOT EXISTS (SELECT 1 FROM ` + seen.name + ` t WHERE t.path=items.path)
  AND NOT EXISTS (SELECT 1 FROM items c
    WHERE (c.parent_id=items.id OR c.series_id=items.id)
      AND c.id <> items.id
      AND ((c.missing_rounds=0 AND c.root_id<>items.root_id)
        OR ((c.missing_rounds < 2 OR c.missing_since IS NULL
             OR c.missing_since > now() - $4::interval)
            AND (c.path = $2 OR starts_with(c.path, $3)))))
  AND NOT EXISTS (SELECT 1 FROM items c
    JOIN ` + seen.name + ` t ON t.path=c.path
    WHERE (c.parent_id=items.id OR c.series_id=items.id)
      AND c.id <> items.id)`
	_ = seen.conn.QueryRow(ctx,
		`SELECT count(*) FROM items WHERE `+doomed,
		root.ID, rootPath, prefix, deleteAge.String()).Scan(&removed)
	// Touch parents of doomed episodes first so Latest/
	// DateLastModified move when episodes are removed too.
	s.execLog(ctx, `
UPDATE items p SET updated_at=now() WHERE p.id IN (
  SELECT series_id FROM items WHERE root_id=$1 AND missing_rounds>=2
    AND series_id IS NOT NULL
  UNION SELECT parent_id FROM items WHERE root_id=$1 AND missing_rounds>=2
    AND parent_id IS NOT NULL)`, root.ID)
	if _, err := seen.conn.Exec(ctx,
		`DELETE FROM items WHERE `+doomed,
		root.ID, rootPath, prefix, deleteAge.String()); err != nil {
		s.log.Warn("missing delete failed", "root", root.Path, "err", err)
		return missing, 0, "缺失条目删除失败：" + err.Error(), true
	}
	// Settle-held remainder: rounds converged but the streak
	// (or a child's) has not aged past the settle delay, so
	// deletion waits for a later pass. Counted after the
	// delete so only actual survivors are reported.
	if settle > 0 && settle >= interval {
		var settleHeld int
		_ = seen.conn.QueryRow(ctx, `
SELECT count(*) FROM items i
WHERE i.root_id=$1 AND i.missing_rounds >= 2
  AND (i.path = $2 OR starts_with(i.path, $3))
  AND NOT EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=i.path)
  AND NOT EXISTS (SELECT 1 FROM items c
    JOIN `+seen.name+` t ON t.path=c.path
    WHERE c.root_id=$1 AND (c.parent_id=i.id OR c.series_id=i.id))`,
			root.ID, rootPath, prefix).Scan(&settleHeld)
		if settleHeld > 0 {
			settleNote := fmt.Sprintf(
				"%d 条缺失已达轮次但未满延迟结算/子项未收敛（%s），本轮未删除",
				settleHeld, settle)
			if note != "" {
				note += "; " + settleNote
			} else {
				note = settleNote
			}
		}
	}
	s.recordEnumBaseline(ctx, root.ID, seenCount)
	s.execLogOn(ctx, seen.conn,
		`DELETE FROM file_index fi WHERE fi.root_id=$1
		   AND NOT EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=fi.path)
		   AND NOT EXISTS (SELECT 1 FROM items i
		     WHERE i.root_id=$1 AND i.path=fi.path)`,
		root.ID)

	// Synthetic emby-import:// season shells carry no filesystem
	// path; counting them here made every scan warn about paths
	// "outside the root" that were never files to process.
	var outside int
	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM items
WHERE root_id=$1 AND starts_with(path, '/')
  AND NOT (path = $2 OR starts_with(path, $3))`,
		root.ID, rootPath, prefix).Scan(&outside); err == nil && outside > 0 {
		outsideNote := fmt.Sprintf(
			"%d 条路径不在该根目录下，未处理", outside)
		if note != "" {
			note += "; " + outsideNote
		} else {
			note = outsideNote
		}
	}
	return missing, removed, note, false
}

// scanSeenTable is one scan pass's enumeration landed in a
// session temp table on a dedicated pooled connection. It serves
// three batch comparisons that used to move tens of thousands of
// paths through Go or through array parameters:
//
//  1. changed-file detection: temp LEFT JOIN file_index returns
//     only new/changed files (the whole file_index no longer
//     loads into a Go map each pass);
//  2. seen reset: EXISTS probes instead of path = ANY(big array);
//  3. missing accounting: NOT EXISTS probes, same replacement.
//
// The table is session-scoped (not ON COMMIT DROP) so no
// transaction stays open across the ingest loop — an idle
// transaction would pin the vacuum horizon for the whole scan.
// close() drops the table before returning the connection to the
// pool; if the drop fails the connection is destroyed instead of
// pooled with a stray temp table. The name carries the scan run
// id, so concurrent root scans never collide even if a drop is
// somehow missed.
type scanSeenTable struct {
	conn *pgxpool.Conn
	name string
}

// openScanSeen copies the enumeration into the temp table and
// returns it plus the new/changed subset (path order, matching
// the old WalkDir ingest order). On error the connection is
// already released and no missing accounting may run: the caller
// fails the scan, which is the safe direction (an incomplete
// seen set must never read as "everything deleted").
// extraLeafPaths returns the synthetic #eN item paths a
// multi-episode file generates (S01E01E02 -> path#e2), mirroring
// planIngest's cap. The seen set carries these exact paths so
// missing accounting protects live extra leaves while stale
// ones (file renamed to a single episode) converge instead of
// being prefix-protected forever.
// maxMultiEpisodeLeaves caps one file's episode span (S01E01-E50
// supported; beyond that is a parse error, warned in planIngest).
const maxMultiEpisodeLeaves = 50

func extraLeafPaths(libType, path string) []string {
	if libType == LibraryHomeVideos || libType == LibraryMusic ||
		libType == LibraryAudiobooks || isAudioFile(path) {
		return nil
	}
	parsed := ParseName(filepath.Base(path))
	if !parsed.IsEpisode || parsed.EpisodeTo <= parsed.Episode {
		return nil
	}
	var out []string
	for ep := parsed.Episode + 1; ep <= parsed.EpisodeTo && ep < parsed.Episode+maxMultiEpisodeLeaves; ep++ {
		out = append(out, fmt.Sprintf("%s#e%d", path, ep))
	}
	return out
}

func (s *Service) openScanSeen(ctx context.Context, lib *Library, rootID, runID int64,
	files []fileEntry) (*scanSeenTable, []fileEntry, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	seen := &scanSeenTable{conn: conn, name: fmt.Sprintf("scan_enum_%d", runID)}
	fail := func(err error) (*scanSeenTable, []fileEntry, error) {
		seen.close()
		return nil, nil, err
	}
	if _, err := conn.Exec(ctx, `CREATE TEMP TABLE `+seen.name+` (
  path TEXT PRIMARY KEY, size BIGINT NOT NULL,
  mtime_ns BIGINT NOT NULL, is_strm BOOLEAN NOT NULL)`); err != nil {
		return fail(err)
	}
	if len(files) > 0 {
		_, err = conn.CopyFrom(ctx, pgx.Identifier{seen.name},
			[]string{"path", "size", "mtime_ns", "is_strm"},
			pgx.CopyFromSlice(len(files), func(i int) ([]any, error) {
				f := files[i]
				return []any{f.path, f.size, f.mtimeNs, f.isStrm}, nil
			}))
		if err != nil {
			return fail(err)
		}
	}
	// Planner statistics for the joins against items/file_index;
	// without them a fresh temp table estimates as ~1 row and
	// picks nested loops over the whole root.
	if _, err := conn.Exec(ctx, `ANALYZE `+seen.name); err != nil {
		return fail(err)
	}
	rows, err := conn.Query(ctx, `
SELECT t.path, t.size, t.mtime_ns, t.is_strm
FROM `+seen.name+` t
LEFT JOIN file_index fi ON fi.root_id=$1 AND fi.path=t.path
WHERE fi.path IS NULL OR fi.size <> t.size OR fi.mtime_ns <> t.mtime_ns
ORDER BY t.path`, rootID)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	var changed []fileEntry
	for rows.Next() {
		var f fileEntry
		if err := rows.Scan(&f.path, &f.size, &f.mtimeNs, &f.isStrm); err != nil {
			return fail(err)
		}
		changed = append(changed, f)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	rows.Close()
	// Synthetic #eN seen rows (after changed detection, so they
	// never read as changed files): exact-path protection for
	// live multi-episode extra leaves only.
	var extra []string
	for _, f := range files {
		extra = append(extra, extraLeafPaths(lib.Type, f.path)...)
	}
	if len(extra) > 0 {
		if _, err := conn.Exec(ctx, `INSERT INTO `+seen.name+`(path,size,mtime_ns,is_strm)
SELECT p, 0, 0, false FROM unnest($1::text[]) AS p
ON CONFLICT (path) DO NOTHING`, extra); err != nil {
			return fail(err)
		}
		if _, err := conn.Exec(ctx, `ANALYZE `+seen.name); err != nil {
			return fail(err)
		}
	}
	return seen, changed, nil
}

// close drops the temp table and releases the connection. A
// failed drop destroys the connection rather than pooling it
// with leftover session state.
func (t *scanSeenTable) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := t.conn.Exec(ctx, `DROP TABLE IF EXISTS `+t.name); err != nil {
		_ = t.conn.Conn().Close(ctx)
	}
	t.conn.Release()
}

// upsertFileIndex writes ingested files' file_index rows in
// pipelined batches (one round trip per chunk, was one per file).
// Failures are logged, not fatal: the item rows are already
// ingested, and a missing file_index row only means the file
// re-ingests next pass.
// fileIndexRow is one pending file_index upsert from ingest.
type fileIndexRow struct {
	path    string
	size    int64
	mtimeNs int64
	itemID  int64
}

func (s *Service) upsertFileIndex(ctx context.Context, rootID, runID int64,
	rows []fileIndexRow) {
	const chunk = 500
	for start := 0; start < len(rows); start += chunk {
		end := min(start+chunk, len(rows))
		batch := &pgx.Batch{}
		for _, r := range rows[start:end] {
			batch.Queue(`
INSERT INTO file_index(root_id,path,size,mtime_ns,item_id,seen_run)
VALUES($1,$2,$3,$4,$5,$6)
ON CONFLICT(root_id,path) DO UPDATE SET size=EXCLUDED.size,
  mtime_ns=EXCLUDED.mtime_ns,item_id=EXCLUDED.item_id,seen_run=EXCLUDED.seen_run`,
				rootID, r.path, r.size, r.mtimeNs, r.itemID, runID)
		}
		results := s.pool.SendBatch(ctx, batch)
		for range rows[start:end] {
			if _, err := results.Exec(); err != nil {
				s.log.Warn("file_index upsert", "err", err)
			}
		}
		_ = results.Close()
	}
}

// scheduleScanWarm launches the background Guangya/115
// path-cache warm runs for a scanned root (each drive gated by
// the unified scan_warm_cache_enabled switch, default on;
// per-drive participation follows login state). No-op when playback resolution is disabled
// or both switches are off.
func (s *Service) scheduleScanWarm(ctx context.Context, rootID int64, fresh []string) {
	if s.playback == nil || !s.playback.ScanWarmAnyEnabled(ctx) {
		return
	}
	s.warmWG.Add(1)
	go func() {
		defer logx.Recover(s.log, "scan-warm")
		defer s.warmWG.Done()
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
		defer cancel()
		sources := fresh
		// Existing STRMs of the root, newest first: backfills a
		// cold/expired cache across scans (already-cached paths
		// are skipped inside the warm runs, so steady state is a
		// PG lookup only). Deduped in SQL (duplicate copies share a source_path)
		// and bounded to the newest 20k distinct paths: the
		// resolve caps are 300 (Guangya) / 50 (115) dirs/run, so
		// pulling all ~50k rows per scan only burned memory/CPU (A组).
		rows, err := s.pool.Query(bg, `
SELECT source_path FROM items
WHERE root_id=$1 AND is_strm AND source_path <> ''
GROUP BY source_path
ORDER BY MAX(added_at) DESC, MAX(id) DESC LIMIT 20000`, rootID)
		if err != nil {
			s.log.Warn("scan warm source query failed", "root", rootID, "err", err)
		} else {
			for rows.Next() {
				var src string
				if err := rows.Scan(&src); err != nil {
					s.log.Warn("scan-warm source scan failed", "err", err)
				} else {
					sources = append(sources, src)
				}
			}
			s.logRowsClose("scan-warm sources", rows)
		}
		// Sequential in this goroutine (the resolver also
		// serializes warm runs): one drive's burst never overlaps
		// the other's, and each run's breaker/cap is independent.
		for _, run := range []struct {
			name string
			warm func(context.Context, []string) playback.WarmStats
		}{
			{"scan guangya cache warm", s.playback.WarmGuangya},
			{"scan 115 cache warm", s.playback.Warm115},
		} {
			stats := run.warm(bg, sources)
			if stats.Candidates > 0 {
				// Counts only: warming never fetches signed URLs.
				s.log.Info(run.name, "root", rootID,
					"candidates", stats.Candidates, "dirs", stats.Dirs,
					"cached", stats.Cached, "resolved", stats.Resolved,
					"failed", stats.Failed, "deferred", stats.Deferred,
					"aborted", stats.Aborted, "abort_kind", stats.AbortKind)
			}
		}
	}()
}

// WaitScanWarm blocks until background scan-warm runs finish
// (shutdown/tests). Scans scheduled concurrently with the wait
// are not covered.
func (s *Service) WaitScanWarm() {
	s.warmWG.Wait()
	drives.FlushPathCacheWrites()
}

type parentEntry struct {
	id      int64
	created bool
}

// upsertParent caches series/season upserts within one scan pass:
// episodes of the same series share parents, and re-upserting them
// per episode was ~2 extra round trips per file.
func (s *Service) upsertParent(ctx context.Context, parents map[string]parentEntry, u upsert) (int64, bool, error) {
	if e, ok := parents[u.path]; ok {
		return e.id, false, nil
	}
	id, created, err := s.upsertItem(ctx, u)
	if err == nil {
		parents[u.path] = parentEntry{id: id, created: created}
	}
	return id, created, err
}

// ingestPlan is one changed file ready for leaf batch-upsert:
// parents already resolved (cached per pass), leaf not yet written.
type ingestPlan struct {
	leaf           upsert
	extraLeaves    []upsert // multi-episode file: E02.. rows sharing the file
	source         string   // STRM target (or file path), for cache warming
	scrapeSeriesID int64    // newly created series to scrape
	scrapeLeaf     bool     // scrape leaf if it was created (movies)
}

// planIngest resolves the item chain for one media file without
// writing the leaf, so leaves can batch-upsert (stage-3 B).
func (s *Service) planIngest(ctx context.Context, lib *Library, root Root, f fileEntry, runID int64, parents map[string]parentEntry) (ingestPlan, error) {
	source := f.path
	if f.isStrm {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			// Dangling symlink STRM (link to a /CloudNAS path
			// that no longer exists: 28 files in 国产剧 root):
			// enumeration sees the link, ReadFile fails, and
			// the file re-failed ingest on every scan forever
			// (no file_index row was ever written). Ingest it
			// with its existing source_path preserved (empty
			// for imported rows) so it converges; if the link
			// target reappears, size/mtime change re-ingests.
			if os.IsNotExist(err) {
				if li, lerr := os.Lstat(f.path); lerr == nil &&
					li.Mode()&fs.ModeSymlink != 0 {
					source = ""
					_ = s.pool.QueryRow(ctx, `
SELECT source_path FROM items WHERE root_id=$1 AND path=$2`,
						root.ID, f.path).Scan(&source)
					s.log.Warn("dangling symlink strm; ingesting without source",
						"path", f.path)
					goto parsed
				}
			}
			return ingestPlan{}, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				source = line
				break
			}
		}
	}
parsed:
	parsed := ParseName(filepath.Base(f.path))
	rel, _ := filepath.Rel(root.Path, f.path)
	relDir := filepath.Dir(rel)

	// Audio leaf (music/audiobooks audio+STRM, mixed audio
	// files): directory-grouped under an album/audiobook
	// parent, never scraped, track/chapter in episode_no.
	if isAudioLeaf(lib.Type, f) {
		parentDir, discNo, hasParent := audioGrouping(root, f)
		if hasParent {
			if e, ok := parents[parentDir]; ok {
				leaf := audioLeaf(lib, root, f, runID, source, discNo)
				leaf.parentID = e.id
				return ingestPlan{source: source, leaf: leaf}, nil
			}
		}
		parent, leaf := planAudioIngest(lib, root, f, runID, source)
		if parent != nil {
			parentID, _, err := s.upsertParent(ctx, parents, *parent)
			if err != nil {
				return ingestPlan{}, err
			}
			leaf.parentID = parentID
		}
		return ingestPlan{source: source, leaf: leaf}, nil
	}

	// Unknown-episode files ("Show.2005.S11.第未知集.1080p…",
	// specials/extras whose episode number the release never
	// stated) carry a season marker but no episode marker, so
	// they used to fall through to ItemMovie in a TV library —
	// then scraped as a movie by the series' TMDB hint (Doctor
	// Who tmdb-57243 became the film 六楼的女人， repeated once
	// per season in Latest). A season marker in a TV library, or
	// residence in a Season directory in a TV/mixed library, is
	// episode evidence enough: ingest as episode 0 of that
	// season (the existing SxxE00 specials convention).
	inSeasonDir := SeasonDirNo(filepath.Base(filepath.Dir(f.path))) >= 0
	isEpisode := parsed.IsEpisode ||
		lib.Type == LibraryTVShows && (parsed.Episode > 0 || parsed.SeasonSet || inSeasonDir) ||
		lib.Type == LibraryMixed && inSeasonDir
	if lib.Type == LibraryHomeVideos {
		isEpisode = false
	}

	if isEpisode {
		seasonNo := parsed.Season
		if !parsed.SeasonSet {
			seasonNo = 1
		}
		// Series directory: parent dir, or grandparent when the
		// parent is a season dir. Files directly in the root group
		// under their parsed title.
		seriesDir := filepath.Dir(f.path)
		seasonDir := ""
		if n := SeasonDirNo(filepath.Base(seriesDir)); n >= 0 {
			seasonNo = n
			seasonDir = seriesDir
			seriesDir = filepath.Dir(seriesDir)
		}
		seriesParsed := ParseName(filepath.Base(seriesDir))
		seriesName := seriesParsed.Title
		if seriesDir == root.Path || seriesName == "" {
			seriesName = parsed.Title
			seriesDir = filepath.Join(root.Path, seriesName)
			seriesParsed = parsed
		}
		hint := seriesParsed.TmdbID
		if hint == 0 {
			hint = parsed.TmdbID
		}
		// Identity resolution (0.10.63): an existing shell of
		// the same identity in this library is reused instead
		// of minting a duplicate shell for a second root /
		// renamed folder. The season/episode rows still land
		// under this root's paths; presentation unions them.
		var seriesID int64
		var seriesCreated, seriesNeedsScrape bool
		if e, ok := parents[seriesDir]; ok {
			seriesID = e.id
		} else if reuseID, needsScrape, found := s.resolveExistingSeriesShell(
			ctx, lib.ID, seriesName, seriesParsed.Year, hint); found {
			seriesID, seriesNeedsScrape = reuseID, needsScrape
			parents[seriesDir] = parentEntry{id: reuseID}
			if hint > 0 {
				s.execLog(ctx, `
UPDATE items SET tmdb_hint=CASE WHEN tmdb_hint=0 THEN $2 ELSE tmdb_hint END,
  identity_key=$3, updated_at=now()
WHERE id=$1 AND tmdb_id=0`, reuseID, hint, tmdbIdentityKey(ItemSeries, hint))
			}
			s.log.Info("series shell reused by identity", "item", reuseID,
				"library", lib.ID, "hint", hint, "dir", seriesDir)
		} else {
			var err error
			seriesID, seriesCreated, err = s.upsertParent(ctx, parents, upsert{
				libraryID: lib.ID, rootID: root.ID, typ: ItemSeries,
				name: seriesName, year: seriesParsed.Year, tmdbHint: hint,
				path: seriesDir, runID: runID,
			})
			if err != nil {
				return ingestPlan{}, err
			}
		}
		seasonPath := seasonDir
		if seasonPath == "" {
			seasonPath = filepath.Join(seriesDir, fmt.Sprintf("Season %d", seasonNo))
		}
		// Name seasons in Chinese at creation; a bare
		// "Season N" placeholder leaked into the library
		// whenever the parent series was never (re)scraped.
		seasonName := seasonDisplayName(seasonNo)
		seasonID, _, err := s.upsertParent(ctx, parents, upsert{
			libraryID: lib.ID, rootID: root.ID, parentID: seriesID,
			seriesID: seriesID, typ: ItemSeason,
			name: seasonName, seasonNo: seasonNo,
			path: seasonPath, runID: runID,
		})
		if err != nil {
			return ingestPlan{}, err
		}
		epName := parsed.Title
		if epName == "" || epName == seriesName {
			epName = fmt.Sprintf("S%02dE%02d", seasonNo, parsed.Episode)
		}
		_ = relDir
		plan := ingestPlan{source: source, leaf: upsert{
			libraryID: lib.ID, rootID: root.ID, parentID: seasonID,
			seriesID: seriesID, typ: ItemEpisode, name: epName,
			seasonNo: seasonNo, episodeNo: parsed.Episode,
			path: f.path, source: source, isStrm: f.isStrm,
			fileSize: f.size, runID: runID,
		}}
		if seriesCreated || seriesNeedsScrape {
			plan.scrapeSeriesID = seriesID
		}
		if parsed.EpisodeTo-parsed.Episode+1 > maxMultiEpisodeLeaves {
			s.log.Warn("multi-episode span exceeds cap, truncating",
				"path", f.path, "from", parsed.Episode, "to", parsed.EpisodeTo,
				"cap", maxMultiEpisodeLeaves)
		}
		// Multi-episode file (S01E01E02): one row per covered
		// episode, same path with a #eN suffix so (root,path)
		// stays unique; source_path keeps the real file.
		for ep := parsed.Episode + 1; ep <= parsed.EpisodeTo && ep < parsed.Episode+maxMultiEpisodeLeaves; ep++ {
			extra := plan.leaf
			extra.episodeNo = ep
			extra.name = fmt.Sprintf("S%02dE%02d", seasonNo, ep)
			extra.path = fmt.Sprintf("%s#e%d", f.path, ep)
			plan.extraLeaves = append(plan.extraLeaves, extra)
		}
		return plan, nil
	}

	typ := ItemMovie
	name := parsed.Title
	if lib.Type == LibraryHomeVideos {
		typ = ItemVideo
		name = strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path))
	}
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path))
	}
	// A {tmdb-…} on the parent directory counts for movies too.
	hint := parsed.TmdbID
	if hint == 0 && relDir != "." {
		hint = ParseName(filepath.Base(filepath.Dir(f.path))).TmdbID
	}
	return ingestPlan{
		source: source, scrapeLeaf: typ == ItemMovie,
		leaf: upsert{
			libraryID: lib.ID, rootID: root.ID, typ: typ, name: name,
			year: parsed.Year, tmdbHint: hint, path: f.path,
			source: source, isStrm: f.isStrm, fileSize: f.size, runID: runID,
		},
	}, nil
}

type upsert struct {
	libraryID, rootID, parentID, seriesID int64
	typ, name                             string
	year, seasonNo, episodeNo             int
	tmdbHint                              int64
	path, source                          string
	posterPath                            string
	isStrm                                bool
	fileSize, runID                       int64
}

// upsertItem inserts or refreshes one item by (root_id, path).
// Scraped metadata (name/overview/poster/…) is never clobbered by a
// rescan: name only follows the filename while unscraped.
//
// Parent/series guards (season-shell stuck prevention, audit
// P3): series_id may only reference a series row, a season's
// parent may only be a series, no row may parent under a
// season except episodes, an audio leaf's parent may only be
// an album/audiobook (and only audio leaves parent under
// those), and no row parents under a playable leaf. A season
// pack folder imported as a
// season row otherwise became the series_id/parent of real
// seasons/episodes and stuck presentation on the shell.
// Violations store NULL (orphan presentation handles those)
// instead of a wrong-type link. The series<->season type of an
// existing row likewise never flips on conflict: flipping a
// series row to season stranded every episode pointing at it.
func (s *Service) upsertItem(ctx context.Context, u upsert) (int64, bool, error) {
	var id int64
	var created bool
	err := s.pool.QueryRow(ctx, `
INSERT INTO items(library_id,root_id,parent_id,series_id,type,name,sort_name,
  year,tmdb_hint,season_no,episode_no,path,source_path,is_strm,file_size,
  missing_rounds,last_seen_run,poster_path,identity_key)
VALUES($1,$2,
  CASE WHEN $3=0 THEN NULL
    WHEN EXISTS (SELECT 1 FROM items p WHERE p.id=$3 AND (
      p.type IN ('episode','movie','video','audio')
      OR (p.type='season' AND $5<>'episode')
      OR (p.type IN ('album','audiobook') AND $5<>'audio')
      OR ($5='season' AND p.type<>'series')
      OR ($5='audio' AND p.type NOT IN ('album','audiobook'))
      OR ($5 IN ('album','audiobook') AND p.type<>'folder'))) THEN NULL
    ELSE $3 END,
  CASE WHEN $4=0 THEN NULL
    WHEN EXISTS (SELECT 1 FROM items p WHERE p.id=$4 AND p.type<>'series')
      THEN NULL
    ELSE $4 END,
  $5,$6,$6,$7,$8,$9,$10,$11,$12,$13,$14,0,$15,$16,$17)
ON CONFLICT(root_id,path) DO UPDATE SET
  -- 自动归类 (v36): an 'auto'-classified row keeps its
  -- metadata-assigned library; the root library only
  -- applies to root-assigned rows.
  library_id=CASE WHEN items.library_source='auto'
      THEN items.library_id ELSE EXCLUDED.library_id END,
  type=CASE WHEN items.type IN ('series','season','album','audiobook')
      AND EXCLUDED.type IN ('series','season','album','audiobook')
      AND items.type<>EXCLUDED.type
    THEN items.type ELSE EXCLUDED.type END,
  parent_id=EXCLUDED.parent_id, series_id=EXCLUDED.series_id,
  name=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.name
    WHEN items.tmdb_id=0
    OR (items.type='season' AND items.name ~ '^Season [0-9]+$')
    THEN EXCLUDED.name ELSE items.name END,
  sort_name=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.name
    WHEN items.tmdb_id=0
    OR (items.type='season' AND items.name ~ '^Season [0-9]+$')
    THEN EXCLUDED.name ELSE items.sort_name END,
  year=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.year
    WHEN items.year=0 THEN EXCLUDED.year ELSE items.year END,
  -- A movie<->episode reclassification invalidates the scrape:
  -- the metadata was fetched for the wrong TMDB namespace
  -- (series hint read as a movie id). Clear it so the row
  -- presents from its filename/series until rescraped.
  tmdb_id=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN 0 ELSE items.tmdb_id END,
  overview=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.overview END,
  backdrop_path=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.backdrop_path END,
  community_rating=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN 0 ELSE items.community_rating END,
  genres=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '[]'::jsonb ELSE items.genres END,
  match_confidence=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.match_confidence END,
  scrape_status=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.scrape_status END,
  scraped_at=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.scraped_at END,
  people_fetched_at=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.people_fetched_at END,
  tmdb_collection_id=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN 0 ELSE items.tmdb_collection_id END,
  tmdb_collection_name=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.tmdb_collection_name END,
  tmdb_collection_checked_at=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.tmdb_collection_checked_at END,
  -- A manually locked shell's hint is pinned: a {tmdb-…} in
  -- the folder name must not flip a manual scrape back.
  tmdb_hint=CASE WHEN jsonb_array_length(COALESCE(items.locked_fields,'[]'::jsonb))>0
                   AND items.tmdb_hint>0 THEN items.tmdb_hint
                 WHEN EXCLUDED.tmdb_hint>0 THEN EXCLUDED.tmdb_hint
                 ELSE items.tmdb_hint END,
  identity_key=CASE
    WHEN items.type IN ('series','season','album','audiobook')
      AND EXCLUDED.type IN ('series','season','album','audiobook')
      AND items.type<>EXCLUDED.type THEN items.identity_key
    WHEN EXCLUDED.type NOT IN ('series','movie') THEN ''
    WHEN items.tmdb_id>0 AND items.type IN ('series','movie')
      AND NOT (items.type<>EXCLUDED.type
        AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode'))
      THEN 'tmdb:' || CASE WHEN items.type='series' THEN 'tv' ELSE 'movie' END
        || ':' || items.tmdb_id
    WHEN EXCLUDED.identity_key LIKE 'tmdb:%' THEN EXCLUDED.identity_key
    WHEN items.identity_key<>'' THEN items.identity_key
    ELSE EXCLUDED.identity_key END,
  season_no=EXCLUDED.season_no, episode_no=EXCLUDED.episode_no,
  poster_path=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.poster_path
    WHEN items.type IN ('album','audiobook','audio')
      AND EXCLUDED.type IN ('album','audiobook','audio')
    THEN EXCLUDED.poster_path
    WHEN EXCLUDED.poster_path<>'' THEN EXCLUDED.poster_path
    ELSE items.poster_path END,
  source_path=EXCLUDED.source_path, is_strm=EXCLUDED.is_strm,
  file_size=EXCLUDED.file_size, missing_rounds=0, missing_since=NULL,
  last_seen_run=EXCLUDED.last_seen_run, updated_at=now()
RETURNING id, (xmax = 0)`,
		u.libraryID, u.rootID, u.parentID, u.seriesID, u.typ, u.name,
		u.year, u.tmdbHint, u.seasonNo, u.episodeNo, u.path, u.source,
		u.isStrm, u.fileSize, u.runID, u.posterPath,
		identityKeyFor(u.typ, u.name, u.year, u.tmdbHint)).Scan(&id, &created)
	return id, created, err
}

type batchUpsertResult struct {
	id      int64
	created bool
	err     error
}

// upsertItemsBatch upserts leaf items in chunks of 500 as one
// INSERT ... SELECT FROM unnest(...) ON CONFLICT statement per
// chunk (was one round trip per file; a 26k-episode root paid
// 26k queries). Semantics match upsertItem exactly (same column
// rules, xmax=0 created flag). A chunk that fails (one bad row
// poisons the statement) falls back to per-row upsertItem so the
// failure stays isolated to that file. Duplicate paths inside a
// chunk (cannot happen from one enumeration, guarded anyway)
// keep the last plan; earlier duplicates share its result.
func (s *Service) upsertItemsBatch(ctx context.Context, rows []upsert) []batchUpsertResult {
	out := make([]batchUpsertResult, len(rows))
	const chunk = 500
	for start := 0; start < len(rows); start += chunk {
		end := min(start+chunk, len(rows))
		s.upsertChunk(ctx, rows[start:end], out[start:end])
	}
	return out
}

func (s *Service) upsertChunk(ctx context.Context, rows []upsert, out []batchUpsertResult) {
	// Dedupe by path (last wins) — ON CONFLICT cannot touch the
	// same row twice in one statement.
	last := map[string]int{}
	for i, r := range rows {
		last[r.path] = i
	}
	var uniq []int
	for i, r := range rows {
		if last[r.path] == i {
			uniq = append(uniq, i)
		}
	}
	n := len(uniq)
	libraryIDs := make([]int64, n)
	rootIDs := make([]int64, n)
	parentIDs := make([]int64, n)
	seriesIDs := make([]int64, n)
	types := make([]string, n)
	names := make([]string, n)
	years := make([]int, n)
	hints := make([]int64, n)
	seasonNos := make([]int, n)
	episodeNos := make([]int, n)
	paths := make([]string, n)
	sources := make([]string, n)
	isStrms := make([]bool, n)
	fileSizes := make([]int64, n)
	runIDs := make([]int64, n)
	posterPaths := make([]string, n)
	identityKeys := make([]string, n)
	for j, i := range uniq {
		u := rows[i]
		libraryIDs[j], rootIDs[j] = u.libraryID, u.rootID
		parentIDs[j], seriesIDs[j] = u.parentID, u.seriesID
		types[j], names[j] = u.typ, u.name
		years[j], hints[j] = u.year, u.tmdbHint
		seasonNos[j], episodeNos[j] = u.seasonNo, u.episodeNo
		paths[j], sources[j] = u.path, u.source
		isStrms[j], fileSizes[j], runIDs[j] = u.isStrm, u.fileSize, u.runID
		posterPaths[j] = u.posterPath
		identityKeys[j] = identityKeyFor(u.typ, u.name, u.year, u.tmdbHint)
	}
	qrows, err := s.pool.Query(ctx, `
INSERT INTO items(library_id,root_id,parent_id,series_id,type,name,sort_name,
  year,tmdb_hint,season_no,episode_no,path,source_path,is_strm,file_size,
  missing_rounds,last_seen_run,poster_path,identity_key)
SELECT library_id,root_id,
  CASE WHEN parent_id=0 THEN NULL
    WHEN EXISTS (SELECT 1 FROM items p WHERE p.id=t.parent_id AND (
      p.type IN ('episode','movie','video','audio')
      OR (p.type='season' AND t.type<>'episode')
      OR (p.type IN ('album','audiobook') AND t.type<>'audio')
      OR (t.type='season' AND p.type<>'series')
      OR (t.type='audio' AND p.type NOT IN ('album','audiobook'))
      OR (t.type IN ('album','audiobook') AND p.type<>'folder'))) THEN NULL
    ELSE parent_id END,
  CASE WHEN series_id=0 THEN NULL
    WHEN EXISTS (SELECT 1 FROM items p WHERE p.id=t.series_id AND p.type<>'series')
      THEN NULL
    ELSE series_id END,
  type,name,name,
  year,tmdb_hint,season_no,episode_no,path,source_path,is_strm,file_size,0,run_id,poster_path,identity_key
FROM unnest($1::bigint[],$2::bigint[],$3::bigint[],$4::bigint[],$5::text[],
  $6::text[],$7::int[],$8::bigint[],$9::int[],$10::int[],$11::text[],
  $12::text[],$13::bool[],$14::bigint[],$15::bigint[],$16::text[],$17::text[])
  AS t(library_id,root_id,parent_id,series_id,type,name,year,tmdb_hint,
       season_no,episode_no,path,source_path,is_strm,file_size,run_id,poster_path,
       identity_key)
ON CONFLICT(root_id,path) DO UPDATE SET
  -- 自动归类 (v36): an 'auto'-classified row keeps its
  -- metadata-assigned library; the root library only
  -- applies to root-assigned rows.
  library_id=CASE WHEN items.library_source='auto'
      THEN items.library_id ELSE EXCLUDED.library_id END,
  type=CASE WHEN items.type IN ('series','season','album','audiobook')
      AND EXCLUDED.type IN ('series','season','album','audiobook')
      AND items.type<>EXCLUDED.type
    THEN items.type ELSE EXCLUDED.type END,
  parent_id=EXCLUDED.parent_id, series_id=EXCLUDED.series_id,
  name=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.name
    WHEN items.tmdb_id=0
    OR (items.type='season' AND items.name ~ '^Season [0-9]+$')
    THEN EXCLUDED.name ELSE items.name END,
  sort_name=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.name
    WHEN items.tmdb_id=0
    OR (items.type='season' AND items.name ~ '^Season [0-9]+$')
    THEN EXCLUDED.name ELSE items.sort_name END,
  year=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.year
    WHEN items.year=0 THEN EXCLUDED.year ELSE items.year END,
  -- A movie<->episode reclassification invalidates the scrape:
  -- the metadata was fetched for the wrong TMDB namespace
  -- (series hint read as a movie id). Clear it so the row
  -- presents from its filename/series until rescraped.
  tmdb_id=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN 0 ELSE items.tmdb_id END,
  overview=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.overview END,
  backdrop_path=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.backdrop_path END,
  community_rating=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN 0 ELSE items.community_rating END,
  genres=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '[]'::jsonb ELSE items.genres END,
  match_confidence=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.match_confidence END,
  scrape_status=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.scrape_status END,
  scraped_at=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.scraped_at END,
  people_fetched_at=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.people_fetched_at END,
  tmdb_collection_id=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN 0 ELSE items.tmdb_collection_id END,
  tmdb_collection_name=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN '' ELSE items.tmdb_collection_name END,
  tmdb_collection_checked_at=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN NULL ELSE items.tmdb_collection_checked_at END,
  -- A manually locked shell's hint is pinned: a {tmdb-…} in
  -- the folder name must not flip a manual scrape back.
  tmdb_hint=CASE WHEN jsonb_array_length(COALESCE(items.locked_fields,'[]'::jsonb))>0
                   AND items.tmdb_hint>0 THEN items.tmdb_hint
                 WHEN EXCLUDED.tmdb_hint>0 THEN EXCLUDED.tmdb_hint
                 ELSE items.tmdb_hint END,
  identity_key=CASE
    WHEN items.type IN ('series','season','album','audiobook')
      AND EXCLUDED.type IN ('series','season','album','audiobook')
      AND items.type<>EXCLUDED.type THEN items.identity_key
    WHEN EXCLUDED.type NOT IN ('series','movie') THEN ''
    WHEN items.tmdb_id>0 AND items.type IN ('series','movie')
      AND NOT (items.type<>EXCLUDED.type
        AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode'))
      THEN 'tmdb:' || CASE WHEN items.type='series' THEN 'tv' ELSE 'movie' END
        || ':' || items.tmdb_id
    WHEN EXCLUDED.identity_key LIKE 'tmdb:%' THEN EXCLUDED.identity_key
    WHEN items.identity_key<>'' THEN items.identity_key
    ELSE EXCLUDED.identity_key END,
  season_no=EXCLUDED.season_no, episode_no=EXCLUDED.episode_no,
  poster_path=CASE WHEN items.type<>EXCLUDED.type AND items.type IN ('movie','episode') AND EXCLUDED.type IN ('movie','episode') THEN EXCLUDED.poster_path
    WHEN items.type IN ('album','audiobook','audio')
      AND EXCLUDED.type IN ('album','audiobook','audio')
    THEN EXCLUDED.poster_path
    WHEN EXCLUDED.poster_path<>'' THEN EXCLUDED.poster_path
    ELSE items.poster_path END,
  source_path=EXCLUDED.source_path, is_strm=EXCLUDED.is_strm,
  file_size=EXCLUDED.file_size, missing_rounds=0, missing_since=NULL,
  last_seen_run=EXCLUDED.last_seen_run, updated_at=now()
RETURNING id, path, (xmax = 0)`,
		libraryIDs, rootIDs, parentIDs, seriesIDs, types, names, years,
		hints, seasonNos, episodeNos, paths, sources, isStrms, fileSizes, runIDs,
		posterPaths, identityKeys)
	if err == nil {
		byPath := map[string]batchUpsertResult{}
		for qrows.Next() {
			var id int64
			var path string
			var created bool
			if err = qrows.Scan(&id, &path, &created); err != nil {
				break
			}
			byPath[path] = batchUpsertResult{id: id, created: created}
		}
		if err == nil {
			err = qrows.Err()
		}
		qrows.Close()
		if err == nil && len(byPath) == n {
			for i, r := range rows {
				out[i] = byPath[r.path]
			}
			return
		}
		if err == nil {
			err = fmt.Errorf("batch upsert returned %d of %d rows", len(byPath), n)
		}
	}
	// Fallback: per-row, isolating the bad row(s). The failed
	// statement was atomic, so nothing was half-applied.
	s.log.Warn("batch item upsert failed; per-row fallback",
		"rows", len(rows), "err", err)
	for i, u := range rows {
		id, created, err := s.upsertItem(ctx, u)
		out[i] = batchUpsertResult{id: id, created: created, err: err}
	}
}

// ListScanRuns returns recent scan runs, newest first.
func (s *Service) ListScanRuns(ctx context.Context, limit int) ([]ScanRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
SELECT id,library_id,COALESCE(root_id,0),status,seen,added,updated,
  unchanged,removed,missing,scraped,error,started_at,finished_at
FROM scan_runs ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer s.logRowsClose("scan runs", rows)
	runs := []ScanRun{}
	for rows.Next() {
		var r ScanRun
		if err := rows.Scan(&r.ID, &r.LibraryID, &r.RootID, &r.Status,
			&r.Seen, &r.Added, &r.Updated, &r.Unchanged, &r.Removed,
			&r.Missing, &r.Scraped, &r.Error, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}
