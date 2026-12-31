package archiveexec

// Operator preview / failure surfaces (P0 B1 + B3), mounted by
// RegisterOrphanAdmin alongside the orphan endpoints (same
// store/settings wiring, admin-only):
//
//	GET  /api/archive/naming/variables   variable registry + defaults
//	POST /api/archive/naming/preview     render templates on a sample
//	POST /api/archive/recognize-preview  full archive recognition chain
//	GET  /api/archive/failures           aggregated failure inbox
//	POST /api/archive/failures/retry     retry one exact key
//
// Naming templates persist per task (schema v55
// archive_tasks.naming_templates; see archive.NamingTemplates
// and the task CRUD in internal/web). Preview and
// recognize-preview accept the form's (possibly unsaved)
// templates in the body so the form can show exactly what
// saving would land; responses carry persistence:"archive_tasks"
// naming where the saved value lives.
//
// Failure retry is keyed precisely — orphan:{id},
// stability:{watch_key}, qb:{hash}, record:{id} — never "retry
// everything". A record key retries exactly by its v55
// source_path (poll watch_key / qB torrent); legacy rows
// without a path fall back to a unique title-basename match
// among failing stability rows, and an ambiguous/missing
// match refuses instead of guessing a source.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/auth"
)

// namingPersistenceNote is the machine-readable marker for
// where saved templates live (v55 archive_tasks column).
const namingPersistenceNote = "archive_tasks"

func registerOpsAdmin(reg func(string, http.HandlerFunc), s *orphanService) {
	reg("GET /api/archive/naming/variables", s.namingVariables)
	reg("POST /api/archive/naming/preview", s.namingPreview)
	reg("POST /api/archive/recognize-preview", s.recognizePreview)
	reg("GET /api/archive/failures", s.archiveFailures)
	reg("POST /api/archive/failures/retry", s.archiveFailureRetry)
}

func (s *orphanService) namingVariables(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, 200, map[string]any{
		"variables":   archive.NamingVariables,
		"defaults":    archive.DefaultNamingTemplates(),
		"persistence": namingPersistenceNote,
		"note":        "命名模板随任务保存（archive_tasks.naming_templates），保存后归档即按模板命名；空/默认组件等价于现行默认命名。",
	})
}

// namingPreviewInput is the shared sample shape: templates plus
// the match they render against. Zero sample fields get a
// readable 示例剧 sample so the form preview works before the
// operator types anything.
type namingPreviewInput struct {
	Templates archive.NamingTemplates `json:"templates"`
	Title     string                  `json:"title"`
	Year      int                     `json:"year"`
	TMDBID    int64                   `json:"tmdb_id"`
	MediaType string                  `json:"media_type"`
	Season    *int                    `json:"season"`
	Episode   *int                    `json:"episode"`
	Ext       string                  `json:"ext"`
	Category  string                  `json:"category"`
}

func (in *namingPreviewInput) sample() (archive.Match, *int, *int, string, string) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = "示例剧"
	}
	mt := strings.ToLower(strings.TrimSpace(in.MediaType))
	if mt != "movie" && mt != "tv" {
		mt = "tv"
	}
	id := in.TMDBID
	if id <= 0 {
		id = 42
	}
	year := in.Year
	if year == 0 && strings.TrimSpace(in.Title) == "" {
		year = 2024
	}
	ext := strings.TrimSpace(in.Ext)
	if ext == "" {
		ext = ".mkv"
	}
	cat := strings.TrimSpace(in.Category)
	if cat == "" {
		if mt == "movie" {
			cat = "电影"
		} else {
			cat = "电视剧"
		}
	}
	return archive.Match{ID: id, Title: title, Year: year, MediaType: mt},
		in.Season, in.Episode, ext, cat
}

func (s *orphanService) namingPreview(w http.ResponseWriter, r *http.Request) {
	var in namingPreviewInput
	if !httpx.DecodeJSON(w, r, &in) {
		return
	}
	m, season, episode, ext, cat := in.sample()
	p := archive.PreviewNaming(in.Templates, m, season, episode, ext, cat)
	httpx.WriteJSON(w, 200, map[string]any{
		"valid":                 p.Valid,
		"errors":                p.Errors,
		"relpath":               p.Relpath,
		"strm_relpath":          p.StrmRelpath,
		"default_relpath":       p.DefaultRel,
		"equivalent_to_default": p.Equivalent,
		"templates":             in.Templates.WithDefaults(),
		"variables":             archive.NamingVariables,
		"persistence":           namingPersistenceNote,
	})
}

// recognizePreviewInput carries the (possibly unsaved) task-form
// state so the test reflects what saving would do: roots,
// category rules, fixed mapping, use_ai and templates.
type recognizePreviewInput struct {
	Name          string                   `json:"name"` // file name or full path
	TaskID        int64                    `json:"task_id"`
	UseAI         *bool                    `json:"use_ai"`
	TargetRoot    string                   `json:"target_root"`
	StrmRoot      string                   `json:"strm_root"`
	CategoryRules json.RawMessage          `json:"category_rules"`
	FixedTMDBID   int64                    `json:"fixed_tmdb_id"`
	FixedType     string                   `json:"fixed_media_type"`
	FixedSeason   int                      `json:"fixed_season"`
	Templates     *archive.NamingTemplates `json:"templates"`
}

// recognizePreview runs the exact archive recognition chain
// (fixed mapping → hint → local exact → TMDB search scoring →
// optional AI fallback) and plans the landing path with the
// draft templates. Read-only: nothing is moved, renamed or
// recorded; the only writes are the recognizer's own TMDB search
// cache, same as a real poll round.
func (s *orphanService) recognizePreview(w http.ResponseWriter, r *http.Request) {
	var in recognizePreviewInput
	if !httpx.DecodeJSON(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请输入要识别的文件名或路径"})
		return
	}
	if len([]rune(name)) > 1000 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "文件名过长"})
		return
	}
	task := Task{TargetRoot: "/媒体", UseAI: false}
	if in.TaskID > 0 {
		tasks, err := loadTasks(r.Context(), s.st.Pool(), false)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
			return
		}
		found := false
		for _, t := range tasks {
			if t.ID == in.TaskID {
				task, found = t, true
				break
			}
		}
		if !found {
			httpx.WriteJSON(w, 404, map[string]string{"error": "归档任务不存在"})
			return
		}
	}
	// Unsaved form state overrides the stored task, field by field.
	if strings.TrimSpace(in.TargetRoot) != "" {
		task.TargetRoot = strings.TrimSpace(in.TargetRoot)
	}
	if strings.TrimSpace(in.StrmRoot) != "" {
		task.StrmRoot = strings.TrimSpace(in.StrmRoot)
	}
	if len(in.CategoryRules) > 0 && string(in.CategoryRules) != "null" {
		task.CategoryRules = parseCategoryRules(in.CategoryRules)
	}
	if in.FixedTMDBID > 0 {
		task.FixedTMDBID = in.FixedTMDBID
		task.FixedMediaType = strings.ToLower(strings.TrimSpace(in.FixedType))
		task.FixedSeason = in.FixedSeason
	}
	useAI := task.UseAI
	if in.UseAI != nil {
		useAI = *in.UseAI
	}
	if in.Templates != nil {
		// Explicit form state wins over the stored templates,
		// including an all-default/empty set (clearing back to
		// default naming must preview as default).
		task.NamingTemplates = in.Templates.Normalized()
	}

	cfg := s.cfg(r.Context())
	rec := cfg.recognizerFor()
	var out Outcome
	if task.FixedTMDBID > 0 {
		out = rec.RecognizeFixed(r.Context(), name,
			task.FixedTMDBID, task.FixedMediaType, task.FixedSeason)
	} else {
		// Local preview of a real file: supply siblings + size
		// exactly like the poll/qB paths, so the bare-number
		// pack guard and duration veto judge the same evidence
		// (A5: preview used to search "02" as a movie title).
		var rc RecognizeContext
		if fi, err := os.Stat(name); err == nil && !fi.IsDir() {
			rc.FileSize = fi.Size()
			if ents, err := os.ReadDir(filepath.Dir(name)); err == nil {
				for _, e := range ents {
					if !e.IsDir() {
						rc.Siblings = append(rc.Siblings, e.Name())
					}
				}
			}
		}
		out = rec.RecognizeTaskContext(r.Context(), name, useAI, rc)
	}
	plan := task.planner().PlanTarget(task.archiveTask(),
		path.Base(filepath.ToSlash(name)), out.Recognition)

	resp := map[string]any{
		"parsed": map[string]any{
			"title": out.Parsed.Title, "year": out.Parsed.Year,
			"season": out.Parsed.Season, "episode": out.Parsed.Episode,
			"tmdb_id": out.Parsed.TmdbID, "is_episode": out.Parsed.IsEpisode,
		},
		"matched":     out.Recognition.Match != nil,
		"confidence":  out.Confidence,
		"note":        out.Recognition.Note,
		"use_ai":      useAI,
		"persistence": namingPersistenceNote,
		"plan": map[string]any{
			"status": string(plan.Status), "relpath": plan.Relpath,
			"target_path": plan.TargetPath, "strm_path": plan.StrmPath,
			"category": plan.Subdir, "error": plan.Error,
		},
	}
	if errs := archive.ValidateNamingTemplates(task.NamingTemplates); errs != nil {
		resp["naming_errors"] = errs
	} else {
		resp["naming_errors"] = []string{}
	}
	if m := out.Recognition.Match; m != nil {
		resp["match"] = map[string]any{
			"tmdb_id": m.ID, "title": m.Title, "year": m.Year,
			"media_type": m.MediaType, "rating": m.Rating,
			"genre_ids": m.GenreIDs, "origin_country": m.OriginCountry,
		}
		if out.Recognition.Season != nil {
			resp["season"] = *out.Recognition.Season
		}
		if out.Recognition.Episode != nil {
			resp["episode"] = *out.Recognition.Episode
		}
	}
	httpx.WriteJSON(w, 200, resp)
}

// --- failure inbox (B3) -------------------------------------------

// archiveFailure is one aggregated failure row. Key is the exact
// retry key; RetryNote says how the retry resolves (exact
// source_path, or the legacy unique-match fallback).
type archiveFailure struct {
	Key        string    `json:"key"`
	Kind       string    `json:"kind"` // record | orphan | stability | qb
	Title      string    `json:"title"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason"` // classified bucket
	Detail     string    `json:"detail,omitempty"`
	Drive      string    `json:"drive,omitempty"`
	TargetPath string    `json:"target_path,omitempty"`
	Attempts   int       `json:"attempts,omitempty"`
	Retryable  bool      `json:"retryable"`
	RetryNote  string    `json:"retry_note,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Provenance (v55 archive_records.source_path/task_id;
	// orphans/stability rows carry their equivalents). Empty
	// on legacy record rows written before v55.
	SourcePath string `json:"source_path,omitempty"`
	TaskID     int64  `json:"task_id,omitempty"`
}

// classifyFailureReason buckets a failure detail into the
// operator-facing reason groups. Order matters: auth before
// network (a login expiry often mentions both), conflict before
// generic failure.
func classifyFailureReason(status, detail string) string {
	d := strings.ToLower(detail)
	switch {
	case status == "unmatched" || strings.Contains(detail, "未匹配") ||
		strings.Contains(detail, "未识别") || strings.Contains(detail, "置信度"):
		return "识别未命中"
	case status == "skipped_conflict" || strings.Contains(detail, "冲突") ||
		strings.Contains(d, "conflict") || strings.Contains(detail, "已存在"):
		return "目标冲突"
	case strings.Contains(detail, "登录") || strings.Contains(d, "401") ||
		strings.Contains(d, "unauthorized") || strings.Contains(detail, "过期"):
		return "登录失效"
	case strings.Contains(detail, "风控") || strings.Contains(d, "429") ||
		strings.Contains(detail, "限流") || strings.Contains(detail, "频繁"):
		return "风控限流"
	case strings.Contains(detail, "STRM") || strings.Contains(d, "strm"):
		return "STRM 写入"
	case strings.Contains(d, "timeout") || strings.Contains(detail, "超时") ||
		strings.Contains(d, "connection") || strings.Contains(detail, "网络"):
		return "网络异常"
	default:
		return "其他失败"
	}
}

const archiveFailuresLimit = 200

// archiveFailures aggregates every place an archive failure can
// sit — records, open orphans, throttled stability rows, failed
// qB states — into one inbox with per-reason/per-kind counts.
// Counts are over the full set (SQL counts), items are the
// newest archiveFailuresLimit; total is the denominator so the
// UI never presents a truncated list as the whole.
func (s *orphanService) archiveFailures(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pool := s.st.Pool()
	items := []archiveFailure{}

	// Records: failed/unmatched/conflict history not yet hidden
	// by a later success.
	rows, err := pool.Query(ctx, `
SELECT id, drive, title, target_path, status,
       COALESCE(detail->>'detail', ''), created_at,
       source_path, task_id
FROM archive_records
WHERE NOT hidden AND status IN ('failed','unmatched','skipped_conflict')
ORDER BY created_at DESC, id DESC LIMIT $1`, archiveFailuresLimit)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}
	for rows.Next() {
		var f archiveFailure
		var id int64
		if err := rows.Scan(&id, &f.Drive, &f.Title, &f.TargetPath,
			&f.Status, &f.Detail, &f.UpdatedAt,
			&f.SourcePath, &f.TaskID); err != nil {
			rows.Close()
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
			return
		}
		f.Kind = "record"
		f.Key = fmt.Sprintf("record:%d", id)
		f.Reason = classifyFailureReason(f.Status, f.Detail)
		f.Retryable = true
		if f.SourcePath != "" {
			f.RetryNote = "按记录的源路径精确重试（解除该文件节流）"
		} else {
			// Legacy row (pre-v55, no provenance): unique
			// title match, resolved at retry time.
			f.RetryNote = "旧记录无源路径：按标题唯一匹配监控文件后解除节流"
		}
		items = append(items, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}

	// Open orphans (post-move failures) + stale inflight intents.
	orphans, err := s.pg.ListOrphans(ctx, archiveFailuresLimit)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}
	for _, o := range orphans {
		if o.Status == archive.OrphanStatusInflight &&
			time.Since(o.UpdatedAt) < time.Hour {
			continue // probably still running
		}
		title := path.Base(filepath.ToSlash(o.TargetPath))
		if title == "." || title == "/" || title == "" {
			title = path.Base(filepath.ToSlash(o.SourcePath))
		}
		items = append(items, archiveFailure{
			Key: fmt.Sprintf("orphan:%d", o.ID), Kind: "orphan",
			Title: title, Status: o.Status,
			Reason: classifyFailureReason(o.Status, o.Detail+" "+o.Kind),
			Detail: o.Detail, Drive: o.Drive,
			TargetPath: o.TargetPath, Attempts: o.Attempts,
			Retryable: true, RetryNote: "孤儿对账修复（核实落点后补齐重命名/STRM/记录）",
			UpdatedAt: o.UpdatedAt, SourcePath: o.SourcePath, TaskID: o.TaskID,
		})
	}

	// Throttled stability rows: files the poll keeps failing on.
	// signature is JSON; legacy rows are skipped by the LIKE guard.
	srows, err := pool.Query(ctx, `
SELECT watch_key, signature, updated_at FROM archive_stability
WHERE watch_key NOT LIKE 'retry:%' AND signature LIKE '{%'
  AND COALESCE((signature::jsonb->>'fail_count')::int, 0) > 0
  AND COALESCE((signature::jsonb->>'processed')::boolean, false) = false
ORDER BY updated_at DESC LIMIT $1`, archiveFailuresLimit)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}
	for srows.Next() {
		var key, sig string
		var at time.Time
		if err := srows.Scan(&key, &sig, &at); err != nil {
			srows.Close()
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
			return
		}
		var st struct {
			FailCount int    `json:"fail_count"`
			LastError string `json:"last_error"`
		}
		_ = json.Unmarshal([]byte(sig), &st)
		items = append(items, archiveFailure{
			Key: "stability:" + key, Kind: "stability",
			Title:  path.Base(filepath.ToSlash(key)),
			Status: "failed", Reason: classifyFailureReason("failed", st.LastError),
			Detail: st.LastError, Attempts: st.FailCount,
			Retryable: true, RetryNote: "解除该文件的失败节流，下轮轮询立即重试",
			UpdatedAt: at, SourcePath: key,
		})
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}

	// Failed/partial qB torrents.
	qrows, err := pool.Query(ctx, `
SELECT hash, name, status, COALESCE(detail#>>'{}', detail::text, ''),
       attempts, updated_at
FROM qb_archive_state WHERE status IN ('failed','partial')
ORDER BY updated_at DESC LIMIT $1`, archiveFailuresLimit)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}
	for qrows.Next() {
		var f archiveFailure
		var hash string
		if err := qrows.Scan(&hash, &f.Title, &f.Status, &f.Detail,
			&f.Attempts, &f.UpdatedAt); err != nil {
			qrows.Close()
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
			return
		}
		f.Kind, f.Drive = "qb", "qb"
		f.Key = "qb:" + hash
		f.Reason = classifyFailureReason(f.Status, f.Detail)
		f.Retryable = true
		f.RetryNote = "重置该种子的重试计数与节流，下轮 qB 轮询重试"
		items = append(items, f)
	}
	qrows.Close()
	if err := qrows.Err(); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档失败查询失败"})
		return
	}

	// Full-set denominator + group counts (items may truncate).
	var total int
	_ = pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM archive_records
         WHERE NOT hidden AND status IN ('failed','unmatched','skipped_conflict'))
     + (SELECT count(*) FROM archive_orphans
         WHERE status='open' OR (status='inflight' AND updated_at < now() - interval '1 hour'))
     + (SELECT count(*) FROM archive_stability
         WHERE watch_key NOT LIKE 'retry:%' AND signature LIKE '{%'
           AND COALESCE((signature::jsonb->>'fail_count')::int, 0) > 0
           AND COALESCE((signature::jsonb->>'processed')::boolean, false) = false)
     + (SELECT count(*) FROM qb_archive_state
         WHERE status IN ('failed','partial'))`).Scan(&total)
	if total < len(items) {
		total = len(items)
	}
	byReason := map[string]int{}
	byKind := map[string]int{}
	for _, f := range items {
		byReason[f.Reason]++
		byKind[f.Kind]++
	}
	// Newest first across kinds.
	sortFailuresByTime(items)
	truncated := total > len(items)
	if len(items) > archiveFailuresLimit {
		items = items[:archiveFailuresLimit]
		truncated = true
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"total": total, "shown": len(items), "truncated": truncated,
		"by_reason": byReason, "by_kind": byKind, "items": items,
	})
}

func sortFailuresByTime(items []archiveFailure) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].UpdatedAt.After(items[j-1].UpdatedAt); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

// archiveFailureRetry retries exactly one key. It never widens:
// an ambiguous or missing target is a 409 with the reason, not a
// best-effort sweep.
func (s *orphanService) archiveFailureRetry(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key string `json:"key"`
	}
	if !httpx.DecodeJSON(w, r, &in) {
		return
	}
	key := strings.TrimSpace(in.Key)
	kind, rest, ok := strings.Cut(key, ":")
	if !ok || rest == "" {
		httpx.WriteJSON(w, 400, map[string]string{"error": "key 无效（应为 orphan:/stability:/qb:/record: 前缀）"})
		return
	}
	actor := ""
	if u := auth.UserFromContext(r.Context()); u != nil {
		actor = u.Username
	}
	var msg string
	var err error
	switch kind {
	case "orphan":
		var id int64
		id, err = strconv.ParseInt(rest, 10, 64)
		if err == nil {
			msg, err = s.act(r.Context(), id, "repair", actor, "失败收件箱重试")
		}
	case "stability":
		msg, err = s.retryStability(r.Context(), rest)
	case "qb":
		msg, err = s.retryQB(r.Context(), rest)
	case "record":
		var id int64
		id, err = strconv.ParseInt(rest, 10, 64)
		if err == nil {
			msg, err = s.retryRecord(r.Context(), id)
		}
	default:
		httpx.WriteJSON(w, 400, map[string]string{"error": "未知失败类型：" + kind})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 409, map[string]string{"error": err.Error(), "key": key})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true, "key": key, "message": msg})
}

// retryStability clears the failure throttle for one exact
// watch_key, preserving size/mtime/processed so the stability
// gate does not re-register the file from scratch.
func (s *orphanService) retryStability(ctx context.Context, watchKey string) (string, error) {
	st, found, err := s.pg.GetState(ctx, watchKey)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("监控状态不存在（文件可能已归档或被清理）：%s", watchKey)
	}
	if st.Processed {
		return "", fmt.Errorf("该文件已处理完成，无需重试：%s", watchKey)
	}
	st.FailCount = 0
	st.LastFailedAt = time.Time{}
	st.LastError = ""
	if err := s.pg.PutState(ctx, st); err != nil {
		return "", err
	}
	return "已解除失败节流，下轮归档轮询将重试：" + path.Base(filepath.ToSlash(watchKey)), nil
}

func (s *orphanService) retryQB(ctx context.Context, hash string) (string, error) {
	tag, err := s.st.Pool().Exec(ctx, `
UPDATE qb_archive_state
SET status='pending', attempts=0, last_attempt=NULL, updated_at=now()
WHERE hash=$1 AND status IN ('failed','partial')`, hash)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "", fmt.Errorf("qB 归档状态不存在或不在失败态：%s", hash)
	}
	return "已重置 qB 重试计数，下轮 qB 轮询将重试", nil
}

// retryRecord resolves a record key to the exact file/torrent
// to retry. With v55 provenance the source_path is authoritative:
// poll records name their stability watch_key directly, qB
// records name the torrent content path (resolved to its unique
// failed qb_archive_state row by torrent name). Legacy rows
// without a path keep the old honest fallback: the title
// basename, only when unique among currently-failing stability
// rows. Ambiguous/missing refuses (409) rather than guessing.
func (s *orphanService) retryRecord(ctx context.Context, id int64) (string, error) {
	var title, status, source, sourcePath string
	var taskID int64
	err := s.st.Pool().QueryRow(ctx, `
SELECT title, status, source, source_path, task_id FROM archive_records
WHERE id=$1 AND NOT hidden
  AND status IN ('failed','unmatched','skipped_conflict')`, id).
		Scan(&title, &status, &source, &sourcePath, &taskID)
	if err != nil {
		return "", fmt.Errorf("归档记录不存在或已处理：%d", id)
	}
	if sourcePath != "" {
		if source == "qb" {
			return s.retryQBRecord(ctx, title, sourcePath)
		}
		// Poll (and any watch-source) record: source_path is
		// the stability watch_key itself.
		msg, err := s.retryStability(ctx, sourcePath)
		if err != nil {
			return "", fmt.Errorf("按源路径精确重试失败（%s）：%w", sourcePath, err)
		}
		return msg, nil
	}
	rows, err := s.st.Pool().Query(ctx, `
SELECT watch_key FROM archive_stability
WHERE watch_key NOT LIKE 'retry:%' AND signature LIKE '{%'
  AND COALESCE((signature::jsonb->>'fail_count')::int, 0) > 0
  AND COALESCE((signature::jsonb->>'processed')::boolean, false) = false`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var matches []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return "", err
		}
		if path.Base(filepath.ToSlash(key)) == title {
			matches = append(matches, key)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("找不到对应的监控文件（旧记录无源路径，标题无唯一匹配；文件可能已不在监控目录）：%s", title)
	case 1:
		return s.retryStability(ctx, matches[0])
	default:
		return "", fmt.Errorf("同名监控文件有 %d 个，旧记录无源路径无法精确重试：%s", len(matches), title)
	}
}

// retryQBRecord resolves a qB record (source_path = torrent
// content path, title = torrent name) to its qb_archive_state
// row. The hash is not on the record, so the name must match
// exactly one failed/partial torrent; otherwise refuse.
func (s *orphanService) retryQBRecord(ctx context.Context, title, sourcePath string) (string, error) {
	rows, err := s.st.Pool().Query(ctx, `
SELECT hash FROM qb_archive_state
WHERE name=$1 AND status IN ('failed','partial')`, title)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return "", err
		}
		hashes = append(hashes, h)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(hashes) {
	case 0:
		return "", fmt.Errorf("qB 归档状态不存在或不在失败态（源路径 %s）：%s", sourcePath, title)
	case 1:
		return s.retryQB(ctx, hashes[0])
	default:
		return "", fmt.Errorf("同名 qB 种子有 %d 个在失败态，无法精确重试：%s", len(hashes), title)
	}
}
