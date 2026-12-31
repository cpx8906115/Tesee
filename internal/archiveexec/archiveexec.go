// Package archiveexec is the archive executor wiring: it turns
// archive_tasks rows (schema v10, imported from Tesee tasks) into
// the WatchSources the poll monitor drives and the per-file
// CloudFirst archiver the qB monitor drives. The orchestration
// invariants (stability gate, idempotency ledgers, failure
// throttle, retry caps, write gates) live in internal/archive;
// this package supplies recognition (mediaserver filename parsing
// + rate-limited TMDB search, confidence threshold), cloud listing
// / move / rename via internal/drives, STRM write-out, and the
// 115 rapid-upload uploader/verifier for qB downloads.
//
// Modes per task, mirroring Tesee:
//   - watch_dir under a 115 mount prefix (/CloudNAS/115open,
//     /media/115open) and archive_api_enabled on + 115 logged
//     in: 115 API mode. The
//     API root has no 115open folder: /CloudNAS/115open is the
//     root (sylink at root level), /media/115open is 媒体/.
//   - watch_dir under a 光鸭 mount prefix (/CloudNAS/光鸭云盘,
//     /media/光鸭云盘) and archive_api_enabled on + 光鸭 logged
//     in: 光鸭 API mode
//     (/media/光鸭云盘 = API media/, /CloudNAS/光鸭云盘 = root;
//     transfers land in 来自：分享 at the root).
//   - anything else: local filesystem mode (move + STRM).
//
// Prefix/base mappings come from the same settings Tesee used
// (media_p115_mount_prefix, media_p115_api_bases,
// media_guangya_mount_prefix, media_guangya_api_bases), so an
// imported settings table keeps its meaning. Logical paths in
// plans, STRM contents and stability state keys are the task's
// mount-form paths, exactly as Tesee wrote them, so existing
// STRMs and playback mappings keep resolving.
//
// Successful archives emit a post-archive event (postarchive.go):
// a debounced scan of the owning library plus the rich TG notice,
// merged per title/season, never blocking the archiver.
//
// Safety: executors are constructed per run from live settings;
// the scheduler jobs stay gated on cloud_write_enabled (qB also
// qb_archive_enabled), tasks land disabled from the importer, and
// a task's dry_run produces plans with zero cloud/local writes.
// Conflicts never overwrite. Cloud archive order is Tesee's:
// ensure target dir -> conflict check -> write STRM -> move ->
// rename -> list-verify landing; any failure removes the STRM
// just written and leaves the source in the watch dir for the
// monitor's throttled retry.
package archiveexec

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/internal/ai"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Drive kinds for a task's execution mode.
const (
	DriveP115    = "p115"
	DriveGuangya = "guangya"
	DriveLocal   = "local"
)

// Task is one archive_tasks row.
type Task struct {
	ID             int64
	Name           string
	Drive          string
	WatchDir       string
	TargetRoot     string
	StrmRoot       string
	CategoryRules  []archive.CategoryRule
	Enabled        bool
	UseAI          bool
	DryRun         bool
	DeleteEmptyDir bool
	IntervalMin    int
	// Fixed mapping (schema v29): pin this watch dir to one
	// TMDB work; 0 = normal recognition.
	FixedTMDBID    int64
	FixedMediaType string
	FixedSeason    int
	SkipExisting   bool
	// NamingTemplates (schema v55 archive_tasks.naming_templates
	// JSONB; zero = default naming). loadTasks fills it;
	// planner() honours it via TemplateNamer.
	NamingTemplates archive.NamingTemplates
}

// archiveTask converts to the planner's task shape.
func (t Task) archiveTask() archive.Task {
	return archive.Task{
		WatchDir: t.WatchDir, TargetRoot: t.TargetRoot,
		StrmRoot: t.StrmRoot, DryRun: t.DryRun,
		DeleteEmptyDir: t.DeleteEmptyDir,
	}
}

func (t Task) planner() archive.Planner {
	p := archive.Planner{}
	if len(t.CategoryRules) > 0 {
		p.Categorizer = archive.RuleCategorizer{Rules: t.CategoryRules}
	}
	if !t.NamingTemplates.IsZero() {
		// TemplateNamer itself falls back to DefaultNamer on an
		// invalid set, so a bad stored template can never render
		// a broken cloud path.
		p.Namer = archive.TemplateNamer{Templates: t.NamingTemplates}
	}
	return p
}

func (t Task) label() string {
	if t.Name != "" {
		return t.Name
	}
	return fmt.Sprintf("task-%d", t.ID)
}

// loadTasks reads archive_tasks (enabledOnly for poll sources;
// qB task selection considers disabled tasks too, as Tesee did).
func loadTasks(ctx context.Context, pool *pgxpool.Pool, enabledOnly bool) ([]Task, error) {
	q := `SELECT id, name, drive, watch_dir, target_root, strm_root,
       category_rules, enabled, use_ai, dry_run, delete_empty_dir,
       interval_minutes, fixed_tmdb_id, fixed_media_type,
       fixed_season, skip_existing, naming_templates
FROM archive_tasks`
	if enabledOnly {
		q += ` WHERE enabled`
	}
	q += ` ORDER BY id`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("archiveexec: load archive_tasks: %w", err)
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		var t Task
		var rulesRaw, namingRaw []byte
		if err := rows.Scan(&t.ID, &t.Name, &t.Drive, &t.WatchDir,
			&t.TargetRoot, &t.StrmRoot, &rulesRaw, &t.Enabled,
			&t.UseAI, &t.DryRun, &t.DeleteEmptyDir,
			&t.IntervalMin, &t.FixedTMDBID, &t.FixedMediaType,
			&t.FixedSeason, &t.SkipExisting, &namingRaw); err != nil {
			return nil, err
		}
		t.CategoryRules = parseCategoryRules(rulesRaw)
		t.NamingTemplates = parseNamingTemplates(namingRaw)
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// parseCategoryRules decodes the Tesee category_rules JSON shape
// ([{media_type, genre_id, origin, origin_not, subdir}]); invalid
// or empty means default rules. origin/origin_not accept a string
// or a list, as in Python.
func parseCategoryRules(raw []byte) []archive.CategoryRule {
	var items []struct {
		MediaType string          `json:"media_type"`
		GenreID   int             `json:"genre_id"`
		Origin    json.RawMessage `json:"origin"`
		OriginNot json.RawMessage `json:"origin_not"`
		Subdir    string          `json:"subdir"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var rules []archive.CategoryRule
	for _, it := range items {
		if strings.TrimSpace(it.Subdir) == "" {
			continue
		}
		rules = append(rules, archive.CategoryRule{
			MediaType: it.MediaType, GenreID: it.GenreID,
			Origin:    stringList(it.Origin),
			OriginNot: stringList(it.OriginNot),
			Subdir:    it.Subdir,
		})
	}
	return rules
}

// parseNamingTemplates decodes archive_tasks.naming_templates
// (v55 JSONB object); invalid/empty means default naming. The
// CRUD validates on save, and TemplateNamer falls back on an
// invalid set, so a hand-edited row can never break planning.
func parseNamingTemplates(raw []byte) archive.NamingTemplates {
	var t archive.NamingTemplates
	if len(raw) == 0 || json.Unmarshal(raw, &t) != nil {
		return archive.NamingTemplates{}
	}
	return t.Normalized()
}

func stringList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	var single string
	if json.Unmarshal(raw, &single) == nil && single != "" {
		return []string{single}
	}
	return nil
}

// config is the per-run settings snapshot.
type config struct {
	settings *store.Settings

	archiveAPI   bool // archive_api_enabled (A5 unified switch)
	p115Prefixes []string
	p115Bases    map[string]string
	gyPrefixes   []string
	gyBases      map[string]string

	p115Cookie string
	gyAccess   string
	gyRefresh  string

	tmdb      *mediaserver.TMDBClient
	threshold float64
	// 通用配置/搜索设置 snapshot: similarity off = exact-title
	// only; tmdbPersist + cacheHours back the persistent TMDB
	// search cache (tmdb_search_cache, migration v31).
	similarityOn bool
	tmdbPersist  bool
	cacheHours   int
	qbTaskID     int64
	qbDownload   string

	// pool backs the archive orphan/intent ledger; nil in unit
	// tests that construct config directly (legacy behaviour).
	pool *pgxpool.Pool
	// drive overrides for tests (mock cloud drives by kind).
	drives map[string]cloudDrive
	// recognizer override for tests.
	recognizer *Recognizer
	// hook receives post-archive events (scan + TG notice
	// coordinator); nil disables follow-up. Snapshotted from the
	// process-wide hook at run construction.
	hook   PostArchiveHook
	logger *slog.Logger
	// libraryRoots: enabled library root paths; archive plans
	// whose STRM/target lands outside every root are refused
	// (category_rules drift put 国产剧 under 电视剧/国产剧 while
	// the 光鸭 root is 剧集 — files archived but never ingested).
	// Empty = validation off ONLY when no pool is wired (unit
	// tests). With a pool, a failed/empty root load is
	// fail-closed: plans are refused rather than archived
	// outside every library root.
	libraryRoots []string
	// rootsLoaded/rootsErr record the load outcome so a DB
	// error cannot silently disable plan validation.
	rootsLoaded bool
	rootsErr    bool
	// verifyDelay between landing checks (tests shrink it).
	verifyDelay time.Duration
}

func loadConfig(ctx context.Context, settings *store.Settings) *config {
	get := func(key, def string) string {
		v, _ := settings.Get(ctx, key, def)
		return strings.TrimSpace(v)
	}
	c := &config{settings: settings, threshold: DefaultThreshold}
	c.archiveAPI = boolx.Parse(get("archive_api_enabled", "1"), true)
	c.p115Prefixes = mountPrefixes(get("media_p115_mount_prefix", "/media/115open"),
		"/media/115open", "/CloudNAS/115open")
	c.p115Bases = apiBases(get("media_p115_api_bases", ""), map[string]string{
		"/media/115open": "媒体", "/CloudNAS/115open": "",
	})
	c.gyPrefixes = mountPrefixes(get("media_guangya_mount_prefix", "/media/光鸭云盘"),
		"/media/光鸭云盘", "/CloudNAS/光鸭云盘")
	c.gyBases = apiBases(get("media_guangya_api_bases", ""), map[string]string{
		"/media/光鸭云盘": "media", "/CloudNAS/光鸭云盘": "",
	})
	c.p115Cookie = get("p115_cookie", "")
	c.gyAccess = get("guangya_access_token", "")
	c.gyRefresh = get("guangya_refresh_token", "")
	if c.gyAccess == "" && c.gyRefresh == "" {
		c.gyAccess, c.gyRefresh = parseGuangyaSession(get("guangya_session", ""))
	}
	c.tmdb = mediaserver.TMDBFromSettings(ctx, settings)
	if v := get("archive_confidence_threshold", ""); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f <= 1 {
			c.threshold = f
		}
	}
	c.similarityOn = boolx.Parse(get("search_similarity_enabled", "1"), true)
	c.tmdbPersist = boolx.Parse(get("search_tmdb_persist", "0"), false)
	c.cacheHours = 24
	if n, err := strconv.Atoi(get("search_cache_hours", "")); err == nil && n >= 1 && n <= 720 {
		c.cacheHours = n
	}
	if n, err := strconv.ParseInt(get("qb_archive_task_id", "0"), 10, 64); err == nil {
		c.qbTaskID = n
	}
	c.qbDownload = get("qb_download_dir", "")
	return c
}

func parseGuangyaSession(raw string) (access, refresh string) {
	var s struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &s) != nil {
		// Legacy form: the bare refresh token.
		if raw != "" && !strings.HasPrefix(raw, "{") {
			return "", raw
		}
		return "", ""
	}
	return strings.TrimSpace(s.AccessToken), strings.TrimSpace(s.RefreshToken)
}

// mountPrefixes normalises configured + built-in prefixes
// (longest-match wins at lookup time).
func mountPrefixes(configured string, builtins ...string) []string {
	var out []string
	for _, p := range append([]string{configured}, builtins...) {
		p = normalizePrefix(p)
		if p == "" {
			continue
		}
		seen := false
		for _, q := range out {
			if q == p {
				seen = true
			}
		}
		if !seen {
			out = append(out, p)
		}
	}
	return out
}

func normalizePrefix(p string) string {
	p = "/" + strings.Trim(strings.TrimSpace(p), "/")
	if p == "/" {
		return ""
	}
	return p
}

// apiBases merges the settings JSON object over the defaults.
func apiBases(raw string, defaults map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range defaults {
		out[k] = v
	}
	if raw == "" {
		return out
	}
	var parsed map[string]string
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return out
	}
	for k, v := range parsed {
		if p := normalizePrefix(k); p != "" {
			out[p] = strings.Trim(strings.TrimSpace(v), "/")
		}
	}
	return out
}

// matchPrefix returns the longest prefix containing path, or "".
func matchPrefix(path string, prefixes []string) string {
	path = "/" + strings.Trim(strings.TrimSpace(path), "/")
	best := ""
	for _, p := range prefixes {
		if (path == p || strings.HasPrefix(path, p+"/")) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

// mode classifies a task: cloud API mode when its watch_dir sits
// under the drive's mount prefix, the unified archive_api_enabled
// switch is on, AND that drive has login state (A5: per-drive
// difference is login-state judged, not separate switches — a
// drive without credentials falls back to local mode instead of
// failing every poll against the API). 光鸭 checked first.
func (c *config) mode(t Task) (kind, prefix string) {
	if !c.archiveAPI {
		return DriveLocal, ""
	}
	if c.gyAccess != "" || c.gyRefresh != "" {
		if p := matchPrefix(t.WatchDir, c.gyPrefixes); p != "" {
			return DriveGuangya, p
		}
	}
	if c.p115Cookie != "" {
		if p := matchPrefix(t.WatchDir, c.p115Prefixes); p != "" {
			return DriveP115, p
		}
	}
	return DriveLocal, ""
}

// apiPath maps a logical (mount-form) path to the cloud API path:
// strip the mount prefix, prepend the API base, de-duplicating a
// base segment the relative path already carries (Tesee
// _api_path / guangya target resolution). The prefix is detected
// from the path itself, not assumed to be the watch prefix: a
// task may watch /CloudNAS/光鸭云盘/来自：分享 while its target
// root is the /media/光鸭云盘 form of the same tree.
func (c *config) apiPath(kind, prefix, logical string) string {
	prefixes, bases := c.p115Prefixes, c.p115Bases
	if kind == DriveGuangya {
		prefixes, bases = c.gyPrefixes, c.gyBases
	}
	if detected := matchPrefix(logical, prefixes); detected != "" {
		prefix = detected
	}
	base := bases[prefix]
	rel := cloudRelPath(logical, prefix)
	baseSegs := splitSegs(base)
	relSegs := splitSegs(rel)
	if len(baseSegs) > 0 && len(relSegs) >= len(baseSegs) &&
		strings.Join(relSegs[:len(baseSegs)], "/") == strings.Join(baseSegs, "/") {
		relSegs = relSegs[len(baseSegs):]
	}
	return strings.Join(append(baseSegs, relSegs...), "/")
}

// apiBaseFor returns the API base that applies to a logical path
// (detected from the path's own mount prefix).
func (c *config) apiBaseFor(kind, prefix, logical string) string {
	prefixes, bases := c.p115Prefixes, c.p115Bases
	if kind == DriveGuangya {
		prefixes, bases = c.gyPrefixes, c.gyBases
	}
	if detected := matchPrefix(logical, prefixes); detected != "" {
		prefix = detected
	}
	return bases[prefix]
}

// cloudRelPath strips the mount prefix from a logical path.
func cloudRelPath(logical, prefix string) string {
	path := "/" + strings.Trim(strings.TrimSpace(logical), "/")
	p := normalizePrefix(prefix)
	if p == "" {
		return strings.Trim(path, "/")
	}
	if path == p {
		return ""
	}
	if strings.HasPrefix(path, p+"/") {
		return path[len(p)+1:]
	}
	return strings.Trim(path, "/")
}

func splitSegs(p string) []string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// recognizerFor returns the run's recognizer (shared cache across
// tasks/files of one run: episodes of one series search TMDB once).
func (c *config) recognizerFor() *Recognizer {
	if c.recognizer != nil {
		return c.recognizer
	}
	var searcher tmdbSearcher
	if c.tmdb != nil {
		searcher = c.tmdb
	}
	c.recognizer = NewRecognizer(searcher, c.threshold)
	c.recognizer.ExactOnly = !c.similarityOn
	if c.tmdbPersist && c.pool != nil {
		c.recognizer.Persist = &pgSearchCache{pool: c.pool,
			ttl: time.Duration(c.cacheHours) * time.Hour}
	}
	if c.settings != nil {
		// AI fallback for rule-unmatched files; per-task use_ai
		// gates it at the call sites, ai_* settings configure it.
		c.recognizer.AI = ai.NewIdentifier(c.settings)
	}
	if c.pool != nil {
		pool := c.pool
		c.recognizer.LocalLookup = func(ctx context.Context, title string, episode bool, year int) (int64, string, bool) {
			typ, mediaType := "movie", "movie"
			if episode {
				typ, mediaType = "series", "tv"
			}
			// Same-title distinct works (anime vs live-action
			// 凡人修仙传） must never resolve by lowest id: that
			// captured a whole 206-episode pack into the wrong
			// shell (2026-12-30). Multiple identities need a
			// year that picks exactly one; otherwise ambiguous
			// -> fall through to TMDB search / unmatched.
			rows, err := pool.Query(ctx, `
SELECT DISTINCT tmdb_id, year FROM items
WHERE type=$1 AND name=$2 AND tmdb_id>0`, typ, title)
			if err != nil {
				return 0, "", false
			}
			defer rows.Close()
			byID := map[int64]int{}
			for rows.Next() {
				var id int64
				var y int
				if rows.Scan(&id, &y) == nil && id > 0 {
					if _, dup := byID[id]; !dup || (byID[id] == 0 && y > 0) {
						byID[id] = y
					}
				}
			}
			if len(byID) == 0 {
				return 0, "", false
			}
			if len(byID) == 1 {
				for id := range byID {
					return id, mediaType, true
				}
			}
			if year > 0 {
				var hit int64
				for id, y := range byID {
					if y > 0 && y >= year-1 && y <= year+1 {
						if hit != 0 {
							return 0, "", false // still ambiguous
						}
						hit = id
					}
				}
				if hit > 0 {
					return hit, mediaType, true
				}
			}
			return 0, "", false
		}
	}
	return c.recognizer
}

// pgSearchCache is the persistent TMDB search cache
// (tmdb_search_cache, v31) behind 通用配置「启用 TMDB 信息
// 持久化」. Errors degrade to a cache miss / skipped write —
// recognition must never fail because the cache did.
type pgSearchCache struct {
	pool *pgxpool.Pool
	ttl  time.Duration
}

func (p *pgSearchCache) Get(ctx context.Context, key string) ([]mediaserver.TMDBCandidate, bool) {
	var raw []byte
	err := p.pool.QueryRow(ctx, `
SELECT payload FROM tmdb_search_cache
WHERE cache_key=$1 AND expires_at > now()`, key).Scan(&raw)
	if err != nil {
		return nil, false
	}
	var out []mediaserver.TMDBCandidate
	if json.Unmarshal(raw, &out) != nil {
		return nil, false
	}
	return out, true
}

func (p *pgSearchCache) Put(ctx context.Context, key string, cands []mediaserver.TMDBCandidate) {
	raw, err := json.Marshal(cands)
	if err != nil {
		return
	}
	_, _ = p.pool.Exec(ctx, `
INSERT INTO tmdb_search_cache(cache_key, payload, expires_at, updated_at)
VALUES($1, $2::jsonb, now() + $3::interval, now())
ON CONFLICT(cache_key) DO UPDATE
SET payload=EXCLUDED.payload, expires_at=EXCLUDED.expires_at,
    updated_at=now()`, key, string(raw),
		fmt.Sprintf("%d seconds", int(p.ttl.Seconds())))
}

// PurgeExpiredSearchCache deletes expired persistent-cache rows
// (search-rules-refresh cron job). Returns rows removed.
func PurgeExpiredSearchCache(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx,
		`DELETE FROM tmdb_search_cache WHERE expires_at <= now()`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// orphanSink returns the intent/orphan ledger, or nil when no
// pool is wired (unit tests). Production paths always set pool.
func (c *config) orphanSink() archive.OrphanSink {
	if c.pool == nil {
		return nil
	}
	return &archive.PGStore{Pool: c.pool}
}

// loadLibraryRoots reads enabled roots for plan validation.
// Fail-closed: any load error (or zero enabled roots with a
// pool wired) leaves rootsErr set and planCoveredByRoot refuses
// every landing plan until roots load cleanly.
func (c *config) loadLibraryRoots(ctx context.Context) {
	if c.pool == nil {
		return
	}
	c.rootsLoaded = true
	rows, err := c.pool.Query(ctx,
		`SELECT path FROM library_roots WHERE enabled`)
	if err != nil {
		c.rootsErr = true
		c.log().Warn("archive: load library roots failed, refusing archive plans (fail-closed)", "err", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			c.rootsErr = true
			c.log().Warn("archive: scan library root failed, refusing archive plans (fail-closed)", "err", err)
			return
		}
		if path != "" {
			c.libraryRoots = append(c.libraryRoots, path)
		}
	}
	if err := rows.Err(); err != nil {
		c.rootsErr = true
		c.log().Warn("archive: load library roots failed, refusing archive plans (fail-closed)", "err", err)
		return
	}
	if len(c.libraryRoots) == 0 {
		c.rootsErr = true
		c.log().Warn("archive: no enabled library roots, refusing archive plans (fail-closed)")
	}
}

// planCoveredByRoot reports whether the plan's STRM (preferred)
// or target path sits under an enabled library root, mount
// aliases normalized. No pool wired (unit tests) = covered
// (validation off); a failed/empty root load with a pool =
// NOT covered (fail-closed); no STRM/target = covered
// (nothing lands).
func (c *config) planCoveredByRoot(plan archive.Plan) bool {
	if c.rootsErr {
		return plan.StrmPath == "" && plan.TargetPath == ""
	}
	if len(c.libraryRoots) == 0 {
		return c.pool == nil || !c.rootsLoaded
	}
	for _, candidate := range []string{plan.StrmPath, plan.TargetPath} {
		if candidate == "" {
			continue
		}
		for _, variant := range pathVariants(candidate) {
			for _, root := range c.libraryRoots {
				rootPath := "/" + strings.Trim(root, "/")
				if variant == rootPath || strings.HasPrefix(variant, rootPath+"/") {
					return true
				}
			}
		}
		// First non-empty candidate decides: STRM location is
		// what the scanner sees.
		return false
	}
	return true
}

// validateTaskRules logs category rules whose landing dir is
// outside every library root (startup/save-time surface; the
// per-plan check in the executors is the hard gate).
func (c *config) validateTaskRules(tasks []Task) {
	if c.rootsErr {
		c.log().Warn("archive: library roots unavailable; all archive plans will be refused until fixed")
		return
	}
	if len(c.libraryRoots) == 0 {
		return
	}
	for _, task := range tasks {
		if isStagingTask(task) {
			continue // staging lands in sylink, not a library root
		}
		rules := task.CategoryRules
		if len(rules) == 0 {
			rules = archive.DefaultCategoryRules()
		}
		for _, r := range rules {
			probe := archive.Plan{
				StrmPath:   strings.TrimRight(task.StrmRoot, "/") + "/" + strings.Trim(r.Subdir, "/") + "/probe.strm",
				TargetPath: strings.TrimRight(task.TargetRoot, "/") + "/" + strings.Trim(r.Subdir, "/") + "/probe.mkv",
			}
			if task.StrmRoot == "" {
				probe.StrmPath = ""
			}
			if !c.planCoveredByRoot(probe) {
				c.log().Warn("archive category rule lands outside every library root; plans will be refused until fixed",
					"task", task.label(), "subdir", r.Subdir,
					"strm_root", task.StrmRoot, "target_root", task.TargetRoot)
			}
		}
	}
}
