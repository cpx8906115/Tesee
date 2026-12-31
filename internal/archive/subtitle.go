package archive

// Subtitle-only archive mode (A组 2026-12-18, setting
// archive_subtitle_only, default OFF): an archive run that
// processes ONLY subtitle files, filing each beside the already
// archived episode/movie it belongs to, and never touches video.
//
// Why this exists: the normal pipeline is video-only end to end
// (IsVideo gates stability/poll/qB collection), so a subtitle pack
// dropped in the watch dir was silently ignored forever. With the
// mode on, the caller routes candidates here instead:
//
// - video (and any non-subtitle) sources are reported
// StatusSkipped with the reason recorded, byte-for-byte
// untouched — "仅字幕模式不动视频" is enforced here, not just
// by the caller's filtering;
// - a subtitle is recognised (injected recognizer / Recognition)
// and planned with the normal naming rules, preserving its
// language suffix (Show.S02E03.zh.srt →
// {title}.S02E03.zh.srt) so the media scanner's sidecar
// matching (same stem as the.strm/video) picks it up;
// - it lands in the EXISTING series/movie directory only: if
// that directory is not already there, the subtitle is
// StatusSkipped with the reason recorded and nothing is
// created — subtitle-only mode must not conjure empty series
// shells for titles that were never archived. A missing
// "Season N" subdir inside an existing series folder is
// created (the series itself is matched, just a new season);
// - no STRM is written for a subtitle (it is a sidecar, not a
// media item). When Task.StrmRoot is set the subtitle goes
// under StrmRoot (beside the.strm the scanner walks), else
// under TargetRoot (local mount-mode library).
//
// This is the local-filesystem executor, mirroring Engine.
// ArchiveLocal's gates: Engine.Enabled / Task.DryRun rehearse
// only, existing targets are never overwritten (same name+size =
// idempotent success with the source retained and noted,
// different size = StatusSkippedConflict), moves go through the
// same no-overwrite moveFile + orphan intent ledger. Cloud-API
// sources (115/光鸭 listings) need the caller's existence check
// against the drive before reusing PlanSubtitle — the plan is
// pure and shared, the move here is local only.

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/episodemark"
)

// KeyArchiveSubtitleOnly is the settings key for subtitle-only
// archive mode (whitelisted in settingsapi, default OFF).
const KeyArchiveSubtitleOnly = "archive_subtitle_only"

// StatusSkipped marks a subtitle-only outcome that was
// deliberately not archived, with the reason in Result.Error /
// Result.Detail (video in subtitle-only mode, no matched series
// directory, unrecognised title, unparseable season/episode).
// Distinct from StatusUnmatched (normal pipeline: no TMDB match,
// retryable) — a skip here is terminal for this run and must be
// visible in the archive history, not retried as a failure.
const StatusSkipped Status = "skipped"

// SubtitleExts are the extensions considered archivable subtitle
// files — the same set the media scanner indexes as sidecars
// (mediaserver subtitleExts), so nothing archived here is
// invisible to the player.
var SubtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sup": true,
}

// IsSubtitle reports whether name has a subtitle extension.
func IsSubtitle(name string) bool {
	return SubtitleExts[strings.ToLower(path.Ext(filepath.ToSlash(name)))]
}

// SettingGetter is the slice of store.Settings this package needs
// (kept as an interface so archive stays DB-free).
type SettingGetter interface {
	Get(ctx context.Context, key, def string) (string, error)
}

// SubtitleOnlyEnabled reads archive_subtitle_only (default OFF).
// A nil getter or a read error means OFF: a settings hiccup must
// never silently switch the archive pipeline into a mode that
// stops archiving video.
func SubtitleOnlyEnabled(ctx context.Context, g SettingGetter) bool {
	if g == nil {
		return false
	}
	raw, err := g.Get(ctx, KeyArchiveSubtitleOnly, "")
	if err != nil {
		return false
	}
	return boolx.Parse(raw, false)
}

// DiscoverLocalSubtitles recursively lists subtitle files under
// root, mirroring DiscoverLocal (hidden dirs and the
// ".tesee-staging" area skipped; missing root = empty, no error).
func DiscoverLocalSubtitles(root string) ([]FileObs, error) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	var out []FileObs
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip, don't abort the scan
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == ".tesee-staging") {
				return filepath.SkipDir
			}
			return nil
		}
		if !IsSubtitle(d.Name()) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		out = append(out, FileObs{Path: p, Size: fi.Size(), Mtime: fi.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// CollectSubtitleFiles expands a content_path (single file or
// directory tree) to its sorted subtitle files, mirroring
// CollectVideoFiles for the qB monitor's subtitle-only routing.
func CollectSubtitleFiles(contentPath string) []string {
	if contentPath == "" {
		return nil
	}
	info, err := os.Stat(contentPath)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		if IsSubtitle(contentPath) {
			return []string{contentPath}
		}
		return nil
	}
	obs, err := DiscoverLocalSubtitles(contentPath)
	if err != nil {
		return nil
	}
	files := make([]string, len(obs))
	for i, o := range obs {
		files[i] = o.Path
	}
	return files
}

// subtitleLangTokens are filename tokens worth preserving as the
// sidecar language/flag suffix. Anything else after the episode
// marker (release group, quality, …) is dropped so the archived
// name stays {stem}.{lang}.ext for the scanner's stem matching.
var subtitleLangTokens = map[string]bool{
	"zh": true, "cn": true, "chi": true, "zho": true,
	"chs": true, "cht": true, "sc": true, "tc": true,
	"zh-cn": true, "zh-tw": true, "zh-hans": true, "zh-hant": true,
	"简体": true, "繁体": true, "简": true, "繁": true,
	"简中": true, "繁中": true, "双语": true, "中字": true,
	"en": true, "eng": true, "ja": true, "jpn": true, "jp": true,
	"ko": true, "kor": true, "kr": true,
	"forced": true, "default": true, "sdh": true, "cc": true,
}

// subtitleLangSuffix extracts the language/flag suffix to keep
// between the media stem and the subtitle extension, e.g.
// "Show.S02E03.zh.forced.srt" → ".zh.forced",
// "Movie.2024.简体.ass" → ".简体", "Show.S02E03.srt" → "".
func subtitleLangSuffix(name string) string {
	base := filepath.Base(filepath.ToSlash(name))
	stem := strings.TrimSuffix(base, path.Ext(base))
	var tail string
	if loc := episodemark.SeasonEpisode.FindStringIndex(stem); loc != nil {
		// Everything after SxxExx is suffix territory; keep
		// only known language/flag tokens from it.
		tail = stem[loc[1]:]
		if kept := langTokensIn(tail); len(kept) > 0 {
			return "." + strings.Join(kept, ".")
		}
		return ""
	}
	// Movie / no episode marker: only trailing language tokens
	// count (Movie.2024.zh → zh; a title token is never eaten
	// because the scan stops at the first non-language token).
	tokens := splitNameTokens(stem)
	var kept []string
	for i := len(tokens) - 1; i >= 0; i-- {
		tok := strings.ToLower(tokens[i])
		if !subtitleLangTokens[tok] {
			break
		}
		kept = append([]string{tok}, kept...)
	}
	if len(kept) == 0 {
		return ""
	}
	return "." + strings.Join(kept, ".")
}

func langTokensIn(tail string) []string {
	var kept []string
	for _, tok := range splitNameTokens(tail) {
		if low := strings.ToLower(tok); subtitleLangTokens[low] {
			kept = append(kept, low)
		}
	}
	return kept
}

// splitNameTokens splits a filename stem on the usual separators
// and strips bracket wrappers ([zh] / / (forced)).
func splitNameTokens(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '.', '_', ' ', '\t', '&':
			return true
		}
		return false
	})
	out := fields[:0]
	for _, f := range fields {
		f = strings.Trim(f, "[]()（）")
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// subtitleRoot picks where sidecars land: beside the STRMs when a
// STRM root is configured (that is the tree the scanner walks),
// else the archive target root itself.
func subtitleRoot(task Task) string {
	if root := strings.TrimRight(task.StrmRoot, "/"); root != "" {
		return root
	}
	return strings.TrimRight(task.TargetRoot, "/")
}

// PlanSubtitle is pure: recognition → subtitle target path, no
// I/O. Season/episode come from the recognition, falling back to
// the filename's SxxExx marker; a TV subtitle with neither is
// StatusSkipped (never guessed into S01E01 the way video naming
// defaults — a wrong-episode subtitle is worse than none). The
// existing-directory check is ArchiveSubtitleLocal's job (it
// needs the filesystem); Plan.StrmPath is always empty.
func (p Planner) PlanSubtitle(task Task, sourceName string, rec Recognition) Plan {
	plan := Plan{Status: StatusSkipped}
	if !IsSubtitle(sourceName) {
		plan.Error = subtitleSkipReason(sourceName)
		return plan
	}
	if rec.Match == nil {
		plan.Error = "无匹配剧集：未识别到条目，字幕跳过"
		if rec.Note != "" {
			plan.Error += "（" + rec.Note + "）"
		}
		return plan
	}
	root := subtitleRoot(task)
	if root == "" {
		plan.Status = StatusFailed
		plan.Error = "任务未配置 target_root/strm_root"
		return plan
	}
	season, episode := rec.Season, rec.Episode
	if rec.Match.MediaType == "tv" && (season == nil || episode == nil) {
		if s, e, ok := parseSeasonEpisode(sourceName); ok {
			if season == nil {
				season = &s
			}
			if episode == nil {
				episode = &e
			}
		}
	}
	if rec.Match.MediaType == "tv" && episode == nil {
		plan.Error = "无法识别季集：文件名无 SxxExx 且识别结果无季集，字幕跳过"
		return plan
	}
	ext := subtitleLangSuffix(sourceName) +
		strings.ToLower(path.Ext(filepath.ToSlash(sourceName)))
	plan.Subdir = p.categorizer().Category(*rec.Match)
	plan.Relpath = p.namer().Relpath(*rec.Match, season, episode, ext, plan.Subdir)
	if strings.HasPrefix(plan.Relpath, "/") || hasDotDot(plan.Relpath) {
		plan.Status = StatusFailed
		plan.Error = "目标路径越界（不在归档根目录内）"
		plan.Relpath = ""
		return plan
	}
	plan.TargetPath = root + "/" + plan.Relpath
	plan.Status = StatusPlanned
	return plan
}

// PlanSubtitle is Planner{}.PlanSubtitle with default rules/naming.
func PlanSubtitle(task Task, sourceName string, rec Recognition) Plan {
	return Planner{}.PlanSubtitle(task, sourceName, rec)
}

func parseSeasonEpisode(name string) (season, episode int, ok bool) {
	m := episodemark.SeasonEpisode.FindStringSubmatch(filepath.Base(name))
	if m == nil {
		return 0, 0, false
	}
	season, _ = strconv.Atoi(m[1])
	episode, _ = strconv.Atoi(m[2])
	return season, episode, true
}

// subtitleSkipReason is the recorded reason a non-subtitle source
// was left alone in subtitle-only mode.
func subtitleSkipReason(source string) string {
	if IsVideo(source) {
		return "仅字幕模式：跳过视频文件，不动视频"
	}
	return "仅字幕模式：非字幕文件跳过"
}

// ArchiveSubtitleLocal archives one subtitle file into its
// existing series/movie directory. Non-subtitle sources, unmatched
// titles and missing series directories return StatusSkipped with
// the reason in Error and Detail (record both in history); the
// source is left exactly where it was in every skip case.
func (e Engine) ArchiveSubtitleLocal(ctx context.Context, task Task, source string, rec Recognition) Result {
	res := Result{SourcePath: source}
	if !IsSubtitle(source) {
		res.Status = StatusSkipped
		res.Error = subtitleSkipReason(source)
		res.Detail = res.Error
		return res
	}
	plan := e.Planner.PlanSubtitle(task, filepath.Base(source), rec)
	res.Plan = plan
	res.Status = plan.Status
	res.TargetPath = plan.TargetPath
	res.Error = plan.Error
	if plan.Status != StatusPlanned {
		res.Detail = plan.Error
		return res
	}
	target, err := containedJoin(subtitleRoot(task), plan.Relpath)
	if err != nil {
		res.Status, res.Error = StatusFailed, "目标路径越界（不在归档根目录内）"
		res.Detail = res.Error
		return res
	}
	res.TargetPath = target
	// The series/movie folder must already exist (see file doc):
	// for TV that is the parent of "Season N", for a movie the
	// file's own folder.
	seriesDir := filepath.Dir(target)
	if rec.Match != nil && rec.Match.MediaType == "tv" {
		seriesDir = filepath.Dir(seriesDir)
	}
	if info, err := os.Stat(seriesDir); err != nil || !info.IsDir() {
		res.Status = StatusSkipped
		res.Error = fmt.Sprintf("无匹配剧集目录：%s 不存在，字幕跳过（不新建剧集目录）", seriesDir)
		res.Detail = res.Error
		return res
	}
	if !e.Enabled || task.DryRun {
		res.Status = StatusDryRun
		res.Error = ""
		res.Detail = "仅字幕模式演练：字幕将归档到 " + target
		return res
	}
	if info, err := os.Stat(target); err == nil {
		srcInfo, serr := os.Stat(source)
		if serr == nil && !info.IsDir() && info.Size() == srcInfo.Size() {
			res.Status = StatusSuccess
			res.AlreadyInCloud = true
			res.Detail = "目标已有同名同大小字幕（未核实内容一致），源文件留置未删：" + source
			res.Error = ""
			return res
		}
		res.Status = StatusSkippedConflict
		res.Error = "目标字幕已存在且大小不同，跳过不覆盖，待人工核查后重试"
		res.Detail = res.Error
		return res
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		res.Status, res.Error = StatusFailed, err.Error()
		res.Detail = res.Error
		return res
	}
	orphan := Orphan{Drive: e.Drive, TaskID: e.TaskID,
		SourcePath: source, TargetPath: target}
	if info, err := os.Stat(source); err == nil {
		orphan.Size = info.Size()
	}
	if e.Orphans != nil {
		if err := e.Orphans.BeginIntent(ctx, orphan); err != nil {
			res.Status = StatusFailed
			res.Error = "归档意图台账写入失败，未移动源文件：" + err.Error()
			res.Detail = res.Error
			return res
		}
	}
	if err := moveFile(source, target); err != nil {
		res.Status, res.Error = StatusFailed, err.Error()
		res.Detail = res.Error
		if e.Orphans != nil {
			// Nothing landed (or the copy landed and the source
			// remains): keep the ledger truthful either way.
			if _, statErr := os.Stat(target); statErr != nil {
				CloseIntentOrReport(ctx, e.Orphans, source, target, "", &res)
			} else {
				orphan.Kind = OrphanSourceNotRemoved
				orphan.Detail = err.Error()
				MarkOpenOrReport(ctx, e.Orphans, orphan, &res)
			}
		}
		return res
	}
	// Success leaves the intent row for the caller's
	// RecordArchive to close in its transaction, exactly like
	// ArchiveLocal.
	if task.DeleteEmptyDir {
		watch := task.WatchDir
		if watch == "" {
			watch = filepath.Dir(source)
		}
		deleteEmptyDirsUpTo(filepath.Dir(source), watch)
	}
	res.Status = StatusSuccess
	res.Error = ""
	res.Detail = "仅字幕模式：字幕已归档到已有剧集目录"
	return res
}

// SubtitleRecognizer recognises one subtitle source (title match;
// season/episode may be left nil to fall back to the filename).
type SubtitleRecognizer func(ctx context.Context, source string) (Recognition, error)

// ArchiveSubtitlesLocal runs subtitle-only archiving over a batch:
// every source gets exactly one Result (same order), videos and
// other non-subtitles are skipped without invoking the recognizer,
// recognizer errors / no-match become StatusSkipped with the
// reason recorded. A nil recognizer skips every subtitle with
// "未配置识别器" rather than guessing.
func (e Engine) ArchiveSubtitlesLocal(ctx context.Context, task Task, sources []string, recognize SubtitleRecognizer) []Result {
	results := make([]Result, 0, len(sources))
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			results = append(results, Result{
				Status: StatusSkipped, SourcePath: source,
				Error: "已取消：" + err.Error(), Detail: "已取消：" + err.Error(),
			})
			continue
		}
		if !IsSubtitle(source) {
			results = append(results, e.ArchiveSubtitleLocal(ctx, task, source, Recognition{}))
			continue
		}
		if recognize == nil {
			reason := "无匹配剧集：未配置字幕识别器，字幕跳过"
			results = append(results, Result{
				Status: StatusSkipped, SourcePath: source,
				Error: reason, Detail: reason,
			})
			continue
		}
		rec, err := recognize(ctx, source)
		if err != nil {
			reason := "无匹配剧集：识别失败，字幕跳过（" + err.Error() + "）"
			results = append(results, Result{
				Status: StatusSkipped, SourcePath: source,
				Error: reason, Detail: reason,
			})
			continue
		}
		results = append(results, e.ArchiveSubtitleLocal(ctx, task, source, rec))
	}
	return results
}
