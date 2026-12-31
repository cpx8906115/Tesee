// Package archive is Tesea's archiving engine, ported in
// behaviour from the Python Tesee archiver / watcher / qB download
// pipeline:
//
//   - candidate discovery with a two-pass stability gate (a file is
//     only a candidate once size+mtime are unchanged across two
//     scans; the watch directory for cloud transfers is the root-level
//     "sylink" folder, see DefaultWatchSubdir);
//   - naming / category-directory rules behind interfaces, with the
//     Python defaults (tv+animation → 动漫, tv → 电视剧, movie → 电影;
//     "{title} ({year}) {tmdb-id}/Season N/{title}.SxxExx.ext");
//   - atomic STRM write-out (temp file + rename in the same directory);
//   - a qBittorrent WebUI client (login, tesee-category listing,
//     completion checks, stop/start with 4.x pause/resume fallback);
//   - cloud-first orchestration for completed qB downloads: rapid
//     upload to the cloud target first, verify it landed (same name,
//     same size), only then write the STRM pointing at the cloud
//     logical path — no local archive copy, the qB source is never
//     moved or deleted (kept seeding). Same name + same size already
//     in the cloud counts as uploaded; same name + different size is
//     skipped_conflict (never overwritten). Upload/verify failure
//     falls back to a local archive copy and records a failed state
//     retried after a throttle interval (default 1h); a later
//     successful retry deletes the recorded fallback copy.
//
// Write paths are off by default: Engine and CloudFirst carry an
// Enabled flag whose zero value (false) means dry-run — plans are
// computed and returned, nothing is uploaded, moved or written.
// Cloud dependencies (Uploader / Verifier / StrmWriter / fallback /
// retry state) are injected as interfaces so the orchestration is
// fully mockable in tests and the concrete 115/光鸭 clients can land
// in a later batch without touching this package.
//
// This package holds no credentials and no machine-specific paths;
// callers supply roots, URLs and secrets from settings.
package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DefaultWatchSubdir is the root-level watch folder cloud transfers
// land in (the 115 API root has no mount-prefix folder, so the watch
// directory is "sylink" at the root). Callers join it onto whatever
// logical root their cloud client exposes.
const DefaultWatchSubdir = "sylink"

// TeseeCategory is the qBittorrent category Tesea tags its own
// torrents with; only those are listed/managed by the archive monitor.
const TeseeCategory = "tesee"

// Status is an archive result status, mirroring the Python strings so
// history records stay comparable across implementations.
type Status string

const (
	StatusPlanned Status = "planned"
	StatusSuccess Status = "success"
	// StatusStaged: recognized + renamed + moved into the sylink
	// staging dir; the sylink archive task finishes the job
	// (STRM + library) on the fast follow-up poll.
	StatusStaged          Status = "staged"
	StatusDryRun          Status = "dry_run"
	StatusSkippedConflict Status = "skipped_conflict"
	// StatusSkippedExisting: the episode/work is already in the
	// library (fixed-mapping task with skip_existing); terminal,
	// source left in place, no retry, no notification.
	StatusSkippedExisting Status = "skipped_existing"
	StatusUnmatched       Status = "unmatched"
	StatusFailed          Status = "failed"
	// StatusThrottled means a previous cloud failure is still inside
	// the retry-throttle window; nothing was attempted or written.
	StatusThrottled Status = "throttled"
)

// VideoExts are the extensions considered archivable video files.
var VideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".ts": true,
	".mov": true, ".wmv": true, ".flv": true, ".m4v": true,
	".mpg": true, ".mpeg": true, ".rmvb": true,
}

// IsVideo reports whether name has a video extension.
func IsVideo(name string) bool {
	return VideoExts[strings.ToLower(path.Ext(filepath.ToSlash(name)))]
}

// AudioExts are the extensions considered archivable audio files
// (music / audiobook tasks archive these straight to STRM without
// TMDB recognition).
var AudioExts = map[string]bool{
	".mp3": true, ".flac": true, ".m4a": true, ".m4b": true,
	".aac": true, ".ogg": true, ".opus": true, ".wav": true,
	".ape": true, ".wma": true,
}

// IsAudio reports whether name has an audio extension.
func IsAudio(name string) bool {
	return AudioExts[strings.ToLower(path.Ext(filepath.ToSlash(name)))]
}

// Match is the recognition result the archiver needs (a TMDB match).
type Match struct {
	ID            int64
	Title         string
	Year          int    // 0 = unknown, omitted from names
	MediaType     string // "tv" or "movie"
	GenreIDs      []int
	OriginCountry []string
	// Rating/PosterPath/Overview ride along for the post-archive
	// rich notification; planning/naming never reads them.
	// PosterPath is the TMDB-relative path ("/abc.jpg").
	Rating     float64
	PosterPath string
	Overview   string
}

// Recognition couples a Match (nil = unmatched) with season/episode.
// Nil Season/Episode default to 1 for TV naming, as in Python.
type Recognition struct {
	Match   *Match
	Season  *int
	Episode *int
	Note    string
	// Transient: the unmatched verdict came from a transient
	// external failure (TMDB search/details error), not from
	// the filename. The monitor throttles and retries instead
	// of terminally processing the file (A3: only deterministic
	// unmatched is terminal).
	Transient bool
	// TransientNoCap: transient because configuration is
	// missing (TMDB key unset). Throttle-retry without
	// consuming the retry cap, so filling the key later
	// recovers without a file change.
	TransientNoCap bool
}

// Task is one archive task's path configuration. Roots are logical
// paths (local filesystem or cloud logical tree); PlanTarget only
// joins strings and never touches the filesystem.
type Task struct {
	WatchDir   string
	TargetRoot string
	StrmRoot   string // empty = no STRM
	// DryRun forces plan-only execution even when the engine is
	// enabled (per-task演练开关, as in Python).
	DryRun bool
	// DeleteEmptyDir removes emptied source directories after a
	// local archive move (never the watch root itself).
	DeleteEmptyDir bool
}

// Plan is a computed archive target. Status is StatusPlanned when the
// plan is usable, otherwise StatusUnmatched / StatusFailed with Error.
type Plan struct {
	Status     Status
	Relpath    string // POSIX-style, relative to TargetRoot
	TargetPath string // TargetRoot/Relpath (logical)
	StrmPath   string // StrmRoot/<relpath with .strm>, "" if no StrmRoot
	Subdir     string // category subdirectory chosen
	Error      string
	// Transient/TransientNoCap mirror Recognition (unmatched
	// plans only): monitor retry semantics, see Recognition.
	Transient      bool
	TransientNoCap bool
}

// Result is the outcome of executing (or rehearsing) one archive.
type Result struct {
	Status     Status
	SourcePath string
	// TaskID is the archive_tasks id that produced this
	// result (qB executor stamps it; 0 = unknown). It flows
	// into RecordEvent.TaskID (schema v55 provenance).
	TaskID     int64
	TargetPath string
	StrmPath   string
	Plan       Plan
	Cloud      bool // cloud-first path was used
	// AlreadyInCloud: same name+size was already at the target, so no
	// upload happened (idempotent re-run).
	AlreadyInCloud bool
	// FallbackPath is the local copy retained after a cloud failure.
	FallbackPath string
	Error        string
	// Detail is a non-error note for the history record, e.g.
	// same-name+same-size already at target with the source
	// retained un-deleted (P3-15: that must be explicit, not
	// a silent success).
	Detail string
	// DisplayTitle is the readable work title for history
	// records when the source filename carries none (garbled
	// TOKEN-subscription dirs); empty = use the filename.
	DisplayTitle string
}

// CategoryRule is one ordered category-directory rule. Empty fields
// match anything; GenreID 0 means "any" (TMDB genre ids are positive).
type CategoryRule struct {
	MediaType string
	GenreID   int
	Origin    []string // match if any origin country is in this set
	OriginNot []string // reject if any origin country is in this set
	Subdir    string
}

// DefaultCategoryRules is the 自动归类 fallback (16 =
// animation, 99 = documentary): documentary first, then
// animation, then CN/HK/TW drama to 国产剧， other-origin
// drama to 欧美剧. A TV match with no origin country falls
// through to 电视剧 (undecided) rather than guessing.
func DefaultCategoryRules() []CategoryRule {
	return []CategoryRule{
		{GenreID: 99, Subdir: "纪录片"},
		{MediaType: "tv", GenreID: 16, Subdir: "动漫"},
		{MediaType: "tv", Origin: []string{"CN", "HK", "TW"}, Subdir: "国产剧"},
		{MediaType: "tv", OriginNot: []string{"CN", "HK", "TW"}, Subdir: "欧美剧"},
		{MediaType: "tv", Subdir: "电视剧"},
		{MediaType: "movie", Subdir: "电影"},
	}
}

// Categorizer picks the category subdirectory for a match.
type Categorizer interface {
	Category(m Match) string
}

// RuleCategorizer is the ordered-rule Categorizer. Empty Rules means
// DefaultCategoryRules.
type RuleCategorizer struct{ Rules []CategoryRule }

func (c RuleCategorizer) Category(m Match) string {
	rules := c.Rules
	if len(rules) == 0 {
		rules = DefaultCategoryRules()
	}
	for _, r := range rules {
		if r.Subdir == "" {
			continue
		}
		if r.MediaType != "" && !strings.EqualFold(r.MediaType, m.MediaType) {
			continue
		}
		if r.GenreID != 0 && !containsInt(m.GenreIDs, r.GenreID) {
			continue
		}
		if len(r.Origin) > 0 && !originIntersects(r.Origin, m.OriginCountry) {
			continue
		}
		if len(r.OriginNot) > 0 && (len(m.OriginCountry) == 0 ||
			originIntersects(r.OriginNot, m.OriginCountry)) {
			// OriginNot needs a known origin: with none, the
			// match is undecided, not "foreign".
			continue
		}
		return r.Subdir
	}
	if m.MediaType == "tv" {
		if containsInt(m.GenreIDs, 16) {
			return "动漫"
		}
		return "电视剧"
	}
	return "电影"
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func originIntersects(want, have []string) bool {
	set := make(map[string]bool, len(have))
	for _, h := range have {
		set[strings.ToUpper(h)] = true
	}
	for _, w := range want {
		if set[strings.ToUpper(w)] {
			return true
		}
	}
	return false
}

// Namer builds the target relative path (POSIX style) for a match.
type Namer interface {
	Relpath(m Match, season, episode *int, ext, subdir string) string
}

// DefaultNamer is the Python naming scheme:
//
//	tv:    {subdir}/{title} ({year}) {tmdb-id}/Season {n}/{title}.S{n:02d}E{m:02d}{ext}
//	movie: {subdir}/{title} ({year}) {tmdb-id}/{title}({year}){ext}
//
// Year 0 omits the year segment; nil season/episode default to 1.
type DefaultNamer struct{}

var illegalChars = regexp.MustCompile(`[/\\:*?"<>|\x00-\x1f]`)
var multiSpace = regexp.MustCompile(`\s+`)

// CleanTitle replaces path-illegal characters with spaces and trims.
func CleanTitle(title string) string {
	cleaned := multiSpace.ReplaceAllString(illegalChars.ReplaceAllString(title, " "), " ")
	cleaned = strings.Trim(cleaned, " .")
	if cleaned == "" {
		return "未命名"
	}
	return cleaned
}

func (DefaultNamer) Relpath(m Match, season, episode *int, ext, subdir string) string {
	title := CleanTitle(m.Title)
	ext = strings.ToLower(ext)
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	subdir = strings.Trim(strings.TrimSpace(subdir), "/")
	yearPart := ""
	if m.Year != 0 {
		yearPart = fmt.Sprintf(" (%d)", m.Year)
	}
	folder := fmt.Sprintf("%s%s {tmdb-%d}", title, yearPart, m.ID)
	parts := []string{}
	if subdir != "" {
		parts = append(parts, subdir)
	}
	parts = append(parts, folder)
	if m.MediaType == "tv" {
		s, e := 1, 1
		if season != nil {
			s = *season
		}
		if episode != nil {
			e = *episode
		}
		parts = append(parts, "Season "+strconv.Itoa(s),
			fmt.Sprintf("%s.S%02dE%02d%s", title, s, e, ext))
	} else {
		yearFile := ""
		if m.Year != 0 {
			yearFile = fmt.Sprintf("(%d)", m.Year)
		}
		parts = append(parts, title+yearFile+ext)
	}
	return strings.Join(parts, "/")
}

// maxStrmComponentBytes caps one path component below the common
// 255-byte filesystem limit, leaving room for temp-file suffixes.
const maxStrmComponentBytes = 240

// truncateComponent shortens one path component to the byte cap,
// UTF-8 safely, preserving ext (e.g. ".strm") and appending a short
// hash of the original name so distinct long names that share a
// prefix do not collide onto the same STRM.
func truncateComponent(name, ext string) string {
	if len(name) <= maxStrmComponentBytes {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "~" + hex.EncodeToString(sum[:4]) + ext
	stem := strings.TrimSuffix(name, ext)
	budget := maxStrmComponentBytes - len(suffix)
	if budget < 0 {
		budget = 0
	}
	for len(stem) > budget {
		_, size := utf8.DecodeLastRuneInString(stem)
		if size == 0 {
			size = 1
		}
		stem = stem[:len(stem)-size]
	}
	stem = strings.TrimRight(stem, " .")
	if stem == "" {
		stem = "track"
	}
	return stem + suffix
}

// StrmRelpath maps a media relpath to its .strm sibling relpath.
// Every component (directories and the file name) is truncated to
// the filesystem-safe byte cap: cloud music trees contain album /
// track names over 255 bytes, which otherwise fail the STRM write
// with "file name too long" on every retry.
func StrmRelpath(relpath string) string {
	base := relpath[strings.LastIndex(relpath, "/")+1:]
	var out string
	if i := strings.LastIndex(base, "."); i >= 0 {
		out = relpath[:len(relpath)-len(base)+i] + ".strm"
	} else {
		out = relpath + ".strm"
	}
	parts := strings.Split(out, "/")
	for i, p := range parts {
		if i == len(parts)-1 {
			parts[i] = truncateComponent(p, ".strm")
		} else {
			parts[i] = truncateComponent(p, "")
		}
	}
	return strings.Join(parts, "/")
}

// Planner computes archive plans. Nil fields use the defaults.
type Planner struct {
	Categorizer Categorizer
	Namer       Namer
}

func (p Planner) categorizer() Categorizer {
	if p.Categorizer != nil {
		return p.Categorizer
	}
	return RuleCategorizer{}
}

func (p Planner) namer() Namer {
	if p.Namer != nil {
		return p.Namer
	}
	return DefaultNamer{}
}

// PlanTarget is pure: recognition → target/STRM logical paths, no I/O.
// Mount-mode and cloud-API-mode share it so targets agree.
func (p Planner) PlanTarget(task Task, sourceName string, rec Recognition) Plan {
	plan := Plan{Status: StatusFailed}
	if rec.Match == nil {
		plan.Status = StatusUnmatched
		plan.Transient = rec.Transient
		plan.TransientNoCap = rec.TransientNoCap
		plan.Error = rec.Note
		if plan.Error == "" {
			plan.Error = "未匹配到 TMDB"
		}
		return plan
	}
	targetRoot := strings.TrimRight(task.TargetRoot, "/")
	if targetRoot == "" {
		plan.Error = "任务未配置 target_root"
		return plan
	}
	ext := strings.ToLower(path.Ext(filepath.ToSlash(sourceName)))
	plan.Subdir = p.categorizer().Category(*rec.Match)
	plan.Relpath = p.namer().Relpath(*rec.Match, rec.Season, rec.Episode, ext, plan.Subdir)
	if strings.HasPrefix(plan.Relpath, "/") || hasDotDot(plan.Relpath) {
		plan.Error = "目标路径越界（不在 target_root 内）"
		plan.Relpath = ""
		return plan
	}
	plan.TargetPath = targetRoot + "/" + plan.Relpath
	if strmRoot := strings.TrimRight(task.StrmRoot, "/"); strmRoot != "" {
		plan.StrmPath = strmRoot + "/" + StrmRelpath(plan.Relpath)
	}
	plan.Status = StatusPlanned
	return plan
}

func hasDotDot(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// PlanTarget is Planner{}.PlanTarget with default rules/naming.
func PlanTarget(task Task, sourceName string, rec Recognition) Plan {
	return Planner{}.PlanTarget(task, sourceName, rec)
}

// StrmContent is the exact STRM body: the target logical path, no
// trailing newline (matching the Python write_text behaviour players
// already consume).
func StrmContent(targetPath string) string { return targetPath }
