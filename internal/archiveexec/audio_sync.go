package archiveexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Incremental audio STRM sync (2026-12-22 用户: 不要全数
// 重扫，增量扫描就行）. The old shape re-listed the whole
// watch tree every run: a 12k-dir music tree took 1h14m at
// generated=0 and, on a 5-minute interval, ran almost
// continuously against 115.
//
// Now a per-directory manifest (link_sync_dirs, schema v39)
// records each directory's listing fingerprint. A run:
//   - always lists the watch root (new top-level packs are
//     picked up immediately);
//   - descends only into new or changed directories
//     (fingerprint differs, or the entry's modified stamp
//     moved); unchanged subtrees are pruned;
//   - re-verifies a rotating slice of the oldest-checked
//     directories, so deep changes that never bubble up to
//     a parent listing are still found within one rotation
//     cycle;
//   - stops after a bounded directory budget and persists
//     the frontier as a checkpoint, so no single run is a
//     full-tree scan. The first baseline is seeded from the
//     local STRM tree (assumed unchanged, verified gradually
//     by the rotation) instead of one giant listing pass.
//
// Cloud files are never moved; STRMs point at current paths.

const (
	// linkSyncDirBudget caps directory listings per run.
	linkSyncDirBudget = 400
	// linkSyncRotation is how many oldest-checked manifest
	// directories each run re-verifies.
	linkSyncRotation = 250
	// seedFingerprint marks manifest rows seeded from the
	// local STRM tree and not yet verified against the cloud.
	seedFingerprint = "seed"
	// linkSyncRotationFresh bounds the rotation safety net:
	// while every manifest directory was re-verified within
	// this window and the watch root listing is unchanged, a
	// run skips the rotation slice entirely (B3, 2026-12-25).
	// Before this, every 15-minute run re-listed 250 rotation
	// directories (~2min, dirs_listed=251, changed=0) even
	// when nothing had moved for days. New top-level packs
	// still land within one interval (the root is listed
	// every run and any change runs the full slice); a deep
	// change whose ancestors' modified stamps do not bubble
	// up is caught by the rotation cycle that starts once
	// the oldest verification ages past this window.
	linkSyncRotationFresh = 24 * time.Hour
)

type audioSyncCheckpoint struct {
	Queue     []audioSyncDir `json:"queue"`
	Scanned   int            `json:"scanned"`
	Generated int            `json:"generated"`
	Existing  int            `json:"existing"`
	Skipped   int            `json:"skipped"`
}

type audioSyncDir struct {
	ID      string `json:"id"`
	Logical string `json:"logical"`
}

func (s *taskSource) audioCheckpointKey() string {
	return "audio_sync_checkpoint_" + strconv.FormatInt(s.task.ID, 10)
}

func (s *taskSource) loadAudioCheckpoint(ctx context.Context) *audioSyncCheckpoint {
	if s.cfg.settings == nil {
		return nil
	}
	raw, err := s.cfg.settings.Get(ctx, s.audioCheckpointKey(), "")
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var cp audioSyncCheckpoint
	if json.Unmarshal([]byte(raw), &cp) != nil || len(cp.Queue) == 0 {
		return nil
	}
	return &cp
}

func (s *taskSource) saveAudioCheckpoint(ctx context.Context, cp *audioSyncCheckpoint) {
	if s.cfg.settings == nil {
		return
	}
	// Checkpoint writes must survive a cancelled run context.
	bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if cp == nil || len(cp.Queue) == 0 {
		_ = s.cfg.settings.Set(bg, s.audioCheckpointKey(), "")
		return
	}
	raw, err := json.Marshal(cp)
	if err == nil {
		_ = s.cfg.settings.Set(bg, s.audioCheckpointKey(), string(raw))
	}
}

// --- directory manifest (link_sync_dirs) ---

type manifestRow struct {
	dirID       string
	fingerprint string
	modified    int64
	checkedAt   time.Time
}

type dirManifest struct {
	rows  map[string]*manifestRow // logical -> row
	dirty map[string]bool
	gone  []string // logical prefixes deleted this run
}

func (s *taskSource) loadManifest(ctx context.Context) *dirManifest {
	m := &dirManifest{rows: map[string]*manifestRow{}, dirty: map[string]bool{}}
	if s.cfg.pool == nil {
		return m
	}
	rows, err := s.cfg.pool.Query(ctx, `
		SELECT logical,dir_id,fingerprint,modified,checked_at
		FROM link_sync_dirs WHERE task_id=$1`, s.task.ID)
	if err != nil {
		s.cfg.log().Warn("link-sync manifest load failed; treating as empty", "err", err)
		return m
	}
	defer rows.Close()
	for rows.Next() {
		var logical string
		r := &manifestRow{}
		if rows.Scan(&logical, &r.dirID, &r.fingerprint, &r.modified, &r.checkedAt) == nil {
			m.rows[logical] = r
		}
	}
	return m
}

func (s *taskSource) saveManifest(ctx context.Context, m *dirManifest) {
	if s.cfg.pool == nil || (len(m.dirty) == 0 && len(m.gone) == 0) {
		return
	}
	bg, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, prefix := range m.gone {
		_, _ = s.cfg.pool.Exec(bg, `
			DELETE FROM link_sync_dirs
			WHERE task_id=$1 AND (logical=$2 OR starts_with(logical, $2 || '/'))`,
			s.task.ID, prefix)
	}
	m.gone = nil
	// Batch upsert via unnest: a slice can dirty ~400 rows.
	logicals := make([]string, 0, len(m.dirty))
	for logical := range m.dirty {
		if _, ok := m.rows[logical]; ok {
			logicals = append(logicals, logical)
		}
	}
	if len(logicals) == 0 {
		m.dirty = map[string]bool{}
		return
	}
	dirIDs := make([]string, len(logicals))
	fps := make([]string, len(logicals))
	mods := make([]int64, len(logicals))
	checked := make([]time.Time, len(logicals))
	for i, logical := range logicals {
		r := m.rows[logical]
		dirIDs[i], fps[i], mods[i], checked[i] = r.dirID, r.fingerprint, r.modified, r.checkedAt
	}
	_, err := s.cfg.pool.Exec(bg, `
		INSERT INTO link_sync_dirs (task_id,logical,dir_id,fingerprint,modified,checked_at)
		SELECT $1, unnest($2::text[]), unnest($3::text[]), unnest($4::text[]),
		       unnest($5::bigint[]), unnest($6::timestamptz[])
		ON CONFLICT (task_id,logical) DO UPDATE SET
			dir_id=EXCLUDED.dir_id, fingerprint=EXCLUDED.fingerprint,
			modified=EXCLUDED.modified, checked_at=EXCLUDED.checked_at`,
		s.task.ID, logicals, dirIDs, fps, mods, checked)
	if err != nil {
		s.cfg.log().Warn("link-sync manifest save failed", "err", err)
		return
	}
	m.dirty = map[string]bool{}
}

// seedManifestFromLocalTree records every local STRM directory
// as assumed-unchanged so the first incremental run does not
// need a full cloud listing to build the baseline. Rows are
// verified gradually by the rotation; a seeded directory that
// turns out changed is processed then (missing STRMs are
// generated, nothing is lost, just deferred).
func (s *taskSource) seedManifestFromLocalTree(m *dirManifest, watchLogical string) int {
	root := strings.TrimRight(s.task.StrmRoot, "/")
	if root == "" {
		return 0
	}
	now := time.Now()
	seeded := 0
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil || rel == "." {
			return nil
		}
		logical := watchLogical + "/" + filepath.ToSlash(rel)
		if _, ok := m.rows[logical]; ok {
			return nil
		}
		// Stagger checked_at over the past day by path hash so
		// the rotation verifies the seed evenly, oldest first.
		h := fnv.New32a()
		_, _ = h.Write([]byte(logical))
		stagger := time.Duration(h.Sum32()%(24*60)) * time.Minute
		m.rows[logical] = &manifestRow{
			fingerprint: seedFingerprint,
			checkedAt:   now.Add(-stagger),
		}
		m.dirty[logical] = true
		seeded++
		return nil
	})
	return seeded
}

func listingFingerprint(listed []drives.Entry) string {
	sorted := make([]drives.Entry, len(listed))
	copy(sorted, listed)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	h := sha256.New()
	for _, e := range sorted {
		fmt.Fprintf(h, "%s\x00%s\x00%v\x00%d\x00%d\n",
			e.ID, e.Name, e.IsDir, e.Size, e.Modified)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// syncAudio runs one incremental slice. Returns nil
// observations: generation happens inline, the monitor has
// nothing left to archive for this source.
func (s *taskSource) syncAudio(ctx context.Context) ([]archive.FileObs, error) {
	drv, err := s.cfg.driveFor(s.kind)
	if err != nil {
		return nil, err
	}
	watchLogical := "/" + strings.Trim(s.task.WatchDir, "/")
	manifest := s.loadManifest(ctx)
	if len(manifest.rows) == 0 && s.cfg.pool != nil {
		if seeded := s.seedManifestFromLocalTree(manifest, watchLogical); seeded > 0 {
			s.cfg.log().Info("link-sync manifest seeded from local STRM tree",
				"task", s.task.label(), "dirs", seeded)
			s.saveManifest(ctx, manifest)
		}
	}

	cp := s.loadAudioCheckpoint(ctx)
	if cp == nil {
		cp = &audioSyncCheckpoint{}
	}
	// Seed the queue: root first (catches new top-level packs),
	// then the rotation slice, then any checkpoint frontier.
	queued := map[string]bool{}
	for _, d := range cp.Queue {
		queued[d.Logical] = true
	}
	seed := []audioSyncDir{}
	watchAPI := s.cfg.apiPath(s.kind, s.prefix, s.task.WatchDir)
	rootID, err := drv.ResolveDirPath(ctx, watchAPI)
	if err != nil {
		if ctx.Err() != nil {
			// Shutdown/deploy interrupt: not a watch failure.
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("定位 watch 目录失败（%s）: %w", s.task.WatchDir, err)
	}
	// Fast skip (B3): no checkpoint frontier, root listing
	// fingerprint unchanged, and the rotation safety net is
	// still fresh -> one listing and done. Any root change
	// (new pack, bubbled modified stamp) falls through to
	// the full incremental slice below, rotation included.
	if len(cp.Queue) == 0 {
		if listed, lerr := drv.ListDir(ctx, rootID); lerr == nil {
			fp := listingFingerprint(listed)
			row := manifest.rows[watchLogical]
			var oldest time.Time
			for _, r := range manifest.rows {
				if r.dirID != "" && (oldest.IsZero() ||
					r.checkedAt.Before(oldest)) {
					oldest = r.checkedAt
				}
			}
			if row != nil && row.fingerprint == fp &&
				!oldest.IsZero() &&
				time.Since(oldest) < linkSyncRotationFresh {
				row.dirID = rootID
				row.checkedAt = time.Now()
				manifest.dirty[watchLogical] = true
				s.saveManifest(ctx, manifest)
				s.cfg.log().Info("link-sync skipped (root unchanged)",
					"task", s.task.label(), "dirs_listed", 1,
					"manifest_dirs", len(manifest.rows),
					"oldest_verified_age",
					time.Since(oldest).Round(time.Minute).String())
				return nil, nil
			}
		}
	}
	if !queued[watchLogical] {
		seed = append(seed, audioSyncDir{ID: rootID, Logical: watchLogical})
		queued[watchLogical] = true
	}
	// Rotation: oldest-checked manifest dirs with a known cloud
	// id. Seed rows without an id become known when their parent
	// is listed (parent fingerprint change or rotation).
	type rotItem struct {
		logical string
		row     *manifestRow
	}
	var rotation []rotItem
	for logical, row := range manifest.rows {
		if row.dirID != "" && !queued[logical] {
			rotation = append(rotation, rotItem{logical, row})
		}
	}
	sort.Slice(rotation, func(i, j int) bool {
		return rotation[i].row.checkedAt.Before(rotation[j].row.checkedAt)
	})
	if len(rotation) > linkSyncRotation {
		rotation = rotation[:linkSyncRotation]
	}
	for _, r := range rotation {
		seed = append(seed, audioSyncDir{ID: r.row.dirID, Logical: r.logical})
		queued[r.logical] = true
	}
	cp.Queue = append(seed, cp.Queue...)

	dirs, pruned, changed := 0, 0, 0
	started := time.Now()
	lastLog := started
	for len(cp.Queue) > 0 {
		if dirs >= linkSyncDirBudget {
			// Slice done: persist frontier + manifest, next
			// scheduled run continues. Not an error.
			s.saveManifest(ctx, manifest)
			s.cfg.log().Info("link-sync incremental slice done",
				"task", s.task.label(), "dirs_listed", dirs,
				"changed", changed, "pruned", pruned,
				"queued_dirs", len(cp.Queue),
				"generated", cp.Generated, "existing", cp.Existing,
				"skipped", cp.Skipped,
				"elapsed", time.Since(started).Round(time.Second).String())
			if !s.task.DryRun && (cp.Generated > 0 || cp.Skipped > 0) {
				s.cfg.emit(ctx, ArchivedEvent{
					Title: "音乐 STRM 同步", MediaType: "movie",
					Category: "音乐", Storage: storageLabel(s.kind),
					StrmPath: strings.TrimRight(s.task.StrmRoot, "/") + "/sync.strm",
					At:       time.Now(),
				})
				cp.Scanned, cp.Generated, cp.Existing, cp.Skipped = 0, 0, 0, 0
			}
			s.saveAudioCheckpoint(ctx, cp)
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			s.saveAudioCheckpoint(ctx, cp)
			s.saveManifest(ctx, manifest)
			return nil, err
		}
		batch := cp.Queue
		if len(batch) > 8 {
			batch = batch[:8]
		}
		cp.Queue = cp.Queue[len(batch):]
		type result struct {
			item   audioSyncDir
			listed []drives.Entry
			err    error
		}
		results := make([]result, len(batch))
		var wg sync.WaitGroup
		for i, item := range batch {
			wg.Add(1)
			go func(i int, item audioSyncDir) {
				defer logx.Recover(nil, "audio-sync-list")
				defer wg.Done()
				listed, err := drv.ListDir(ctx, item.ID)
				results[i] = result{item: item, listed: listed, err: err}
			}(i, item)
		}
		wg.Wait()
		for idx, r := range results {
			if r.err != nil {
				rest := make([]audioSyncDir, 0, len(results)-idx)
				for _, rr := range results[idx:] {
					rest = append(rest, rr.item)
				}
				cp.Queue = append(rest, cp.Queue...)
				s.saveAudioCheckpoint(ctx, cp)
				s.saveManifest(ctx, manifest)
				if ctx.Err() != nil {
					// Shutdown/deploy interrupt: frontier is
					// checkpointed above and resumes next run;
					// report cancellation, not a listing failure
					// (was surfacing as WARNING 误报 every deploy).
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("列举 watch 目录失败（%s）: %w", r.item.Logical, r.err)
			}
			dirs++
			listed := r.listed
			fp := listingFingerprint(listed)
			row := manifest.rows[r.item.Logical]
			unchanged := row != nil && row.fingerprint == fp
			now := time.Now()
			if row == nil {
				row = &manifestRow{}
				manifest.rows[r.item.Logical] = row
			}
			row.dirID = r.item.ID
			row.fingerprint = fp
			row.checkedAt = now
			manifest.dirty[r.item.Logical] = true
			if unchanged {
				pruned++
				continue
			}
			changed++
			sort.Slice(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
			seenChildDirs := map[string]bool{}
			for _, e := range listed {
				if e.Name == "" || strings.HasPrefix(e.Name, ".") {
					continue
				}
				logical := r.item.Logical + "/" + e.Name
				if e.IsDir {
					seenChildDirs[logical] = true
					child := manifest.rows[logical]
					switch {
					case child == nil:
						// New directory: descend.
						manifest.rows[logical] = &manifestRow{
							dirID: e.ID, modified: e.Modified, checkedAt: now}
						manifest.dirty[logical] = true
						if !queued[logical] {
							cp.Queue = append(cp.Queue, audioSyncDir{ID: e.ID, Logical: logical})
							queued[logical] = true
						}
					case child.fingerprint == seedFingerprint:
						// Seeded baseline: assume unchanged,
						// record identity; rotation verifies.
						child.dirID = e.ID
						child.modified = e.Modified
						manifest.dirty[logical] = true
						pruned++
					case child.modified != e.Modified || child.dirID != e.ID:
						child.dirID = e.ID
						child.modified = e.Modified
						manifest.dirty[logical] = true
						if !queued[logical] {
							cp.Queue = append(cp.Queue, audioSyncDir{ID: e.ID, Logical: logical})
							queued[logical] = true
						}
					default:
						// Known and unmoved: prune. Deep
						// changes surface via rotation.
						pruned++
					}
					continue
				}
				cp.Scanned++
				if !archive.IsAudio(e.Name) || s.task.DryRun {
					continue
				}
				plan := s.audioPlan(logical)
				if plan.Status != archive.StatusPlanned || plan.StrmPath == "" {
					continue
				}
				if existing, err := os.ReadFile(plan.StrmPath); err == nil &&
					string(existing) == archive.StrmContent(plan.TargetPath) {
					cp.Existing++
					continue
				}
				if err := writeStrmIfConfigured(plan); err != nil {
					cp.Skipped++
					s.cfg.log().Warn("audio STRM sync skipped file",
						"task", s.task.label(), "strm", plan.StrmPath,
						"skipped", cp.Skipped, "err", err)
					continue
				}
				cp.Generated++
			}
			// Manifest children that vanished from the listing:
			// drop their rows (STRM cleanup stays with the
			// library missing-scan, as before).
			prefix := r.item.Logical + "/"
			for logical := range manifest.rows {
				if strings.HasPrefix(logical, prefix) &&
					!strings.Contains(logical[len(prefix):], "/") &&
					!seenChildDirs[logical] {
					delete(manifest.rows, logical)
					delete(manifest.dirty, logical)
					manifest.gone = append(manifest.gone, logical)
				}
			}
		}
		if dirs%50 < 8 {
			s.saveAudioCheckpoint(ctx, cp)
			s.saveManifest(ctx, manifest)
		}
		if time.Since(lastLog) >= 5*time.Minute {
			lastLog = time.Now()
			s.cfg.log().Info("link-sync incremental progress",
				"task", s.task.label(), "dirs_listed", dirs,
				"changed", changed, "pruned", pruned,
				"queued_dirs", len(cp.Queue), "generated", cp.Generated)
		}
		if cp.Scanned > maxAudioScanned {
			s.saveAudioCheckpoint(ctx, cp)
			s.saveManifest(ctx, manifest)
			return nil, fmt.Errorf("watch 目录过大（>%d 条目），中止本轮", maxAudioScanned)
		}
	}
	s.saveAudioCheckpoint(ctx, nil)
	s.saveManifest(ctx, manifest)
	s.cfg.log().Info("link-sync incremental finished",
		"task", s.task.label(), "dirs_listed", dirs,
		"changed", changed, "pruned", pruned,
		"scanned", cp.Scanned, "generated", cp.Generated,
		"existing", cp.Existing, "skipped", cp.Skipped,
		"manifest_dirs", len(manifest.rows),
		"elapsed", time.Since(started).Round(time.Second).String())
	if !s.task.DryRun && (cp.Generated > 0 || cp.Skipped > 0) {
		s.cfg.emit(ctx, ArchivedEvent{
			Title:     "音乐 STRM 同步",
			MediaType: "movie",
			Category:  "音乐",
			Storage:   storageLabel(s.kind),
			StrmPath:  strings.TrimRight(s.task.StrmRoot, "/") + "/sync.strm",
			At:        time.Now(),
		})
	}
	return nil, nil
}

// LinkSyncTask is one 链接同步 mirror: cloud directory tree ->
// local STRM tree, no recognition/scrape per file. Configured
// via the link_sync_tasks setting (JSON array).
type LinkSyncTask struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Drive    string `json:"drive"`
	WatchDir string `json:"watch_dir"`
	StrmRoot string `json:"strm_root"`
	Enabled  bool   `json:"enabled"`
}

// RunLinkSync runs every enabled link-sync mirror once
// (one incremental slice per task; see syncAudio).
func RunLinkSync(ctx context.Context, st *store.Store, settings *store.Settings) error {
	cfg := loadConfig(ctx, settings)
	cfg.hook = currentHook()
	cfg.pool = st.Pool()
	cfg.loadLibraryRoots(ctx)
	raw, _ := settings.Get(ctx, "link_sync_tasks", "")
	var tasks []LinkSyncTask
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &tasks) != nil {
		return nil
	}
	var firstErr error
	for _, lt := range tasks {
		if !lt.Enabled || lt.WatchDir == "" || lt.StrmRoot == "" {
			continue
		}
		task := Task{
			ID: lt.ID, Name: lt.Name, Drive: lt.Drive,
			WatchDir: lt.WatchDir, TargetRoot: lt.WatchDir,
			StrmRoot: lt.StrmRoot, Enabled: true,
		}
		kind, prefix := cfg.mode(task)
		src := &taskSource{cfg: cfg, task: task, kind: kind, prefix: prefix,
			entries: map[string]drives.Entry{}, dirIndex: map[string]string{}}
		if _, err := src.syncAudio(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				cfg.log().Info("link-sync cancelled (shutdown); resumes next run",
					"task", lt.Name)
			} else {
				cfg.log().Warn("link-sync failed", "task", lt.Name, "err", err)
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
