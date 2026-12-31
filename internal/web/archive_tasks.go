package web

// Archive task CRUD (A组 2026-12-20): /api/archive/tasks over the
// archive_tasks table (the executor's watch sources). The older
// GET /api/archive-tasks is a different surface — the records
// aggregate （归档记录/待转存） — and stays untouched.
//
// Safety defaults mirror the table: a newly created task is
// disabled + dry-run unless the caller explicitly says otherwise,
// so creating a task can never start moving files by accident.
// PUT merges: omitted fields keep their stored values (pointer
// fields distinguish "omitted" from an explicit false/0/"").
//
// 防误改 (2026-12-20 A组7): saves carry a field-level diff
// (diffArchiveTask). Dangerous changes — drive/watch/target/
// strm/category_rules/naming_templates/interval/fixed mapping,
// enabling, leaving
// dry-run, turning on delete-empty-dir; on create, going live
// (enabled && !dry_run) — are refused with 409 confirm_required
// plus the diff unless the body sets confirm:true, so a stray
// edit cannot silently redirect archiving even if the UI preview
// is bypassed. Every create/update/delete writes an audit_log
// row (field old→new, no secrets) in the same transaction.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/jackc/pgx/v5"
)

// archiveTaskRow is the wire shape of one archive_tasks row.
type archiveTaskRow struct {
	ID            int64           `json:"id"`
	Name          string          `json:"name"`
	Drive         string          `json:"drive"`
	WatchDir      string          `json:"watch_dir"`
	TargetRoot    string          `json:"target_root"`
	StrmRoot      string          `json:"strm_root"`
	CategoryRules json.RawMessage `json:"category_rules"`
	// NamingTemplates (v55): '{}' = default naming; only
	// non-default components are stored (Normalized).
	NamingTemplates json.RawMessage `json:"naming_templates"`
	Enabled         bool            `json:"enabled"`
	UseAI           bool            `json:"use_ai"`
	DryRun          bool            `json:"dry_run"`
	DeleteEmptyDir  bool            `json:"delete_empty_dir"`
	IntervalMinutes int             `json:"interval_minutes"`
	FixedTMDBID     int64           `json:"fixed_tmdb_id"`
	FixedMediaType  string          `json:"fixed_media_type"`
	FixedSeason     int             `json:"fixed_season"`
	SkipExisting    bool            `json:"skip_existing"`
	LastTriggerAt   *time.Time      `json:"last_trigger_at,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// archiveTaskInput is the create/update body. Every field is a
// pointer so PUT can merge and POST can tell "explicit" from
// "omitted" for the safe defaults.
type archiveTaskInput struct {
	Name          *string         `json:"name"`
	Drive         *string         `json:"drive"`
	WatchDir      *string         `json:"watch_dir"`
	TargetRoot    *string         `json:"target_root"`
	StrmRoot      *string         `json:"strm_root"`
	CategoryRules json.RawMessage `json:"category_rules"`
	// NamingTemplates: omitted = keep stored; explicit null
	// or {} = back to default naming.
	NamingTemplates json.RawMessage `json:"naming_templates"`
	Enabled         *bool           `json:"enabled"`
	UseAI           *bool           `json:"use_ai"`
	DryRun          *bool           `json:"dry_run"`
	DeleteEmptyDir  *bool           `json:"delete_empty_dir"`
	IntervalMinutes *int            `json:"interval_minutes"`
	FixedTMDBID     *int64          `json:"fixed_tmdb_id"`
	FixedMediaType  *string         `json:"fixed_media_type"`
	FixedSeason     *int            `json:"fixed_season"`
	SkipExisting    *bool           `json:"skip_existing"`
	// Confirm acknowledges a dangerous diff (see file header);
	// not a stored field.
	Confirm *bool `json:"confirm"`
}

// archiveTaskChange is one field's old→new in a save preview /
// audit detail. Values are display strings (no secrets exist in
// archive_tasks).
type archiveTaskChange struct {
	Field     string `json:"field"`
	Label     string `json:"label"`
	Old       string `json:"old"`
	New       string `json:"new"`
	Dangerous bool   `json:"dangerous"`
	Impact    string `json:"impact,omitempty"`
}

// canonicalRules normalizes category_rules JSON so a re-save
// with different whitespace/key order is not a phantom change
// (stored jsonb text never matches the form's pretty JSON).
func canonicalRules(raw json.RawMessage) string {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// canonicalNaming normalizes naming_templates JSON for diff /
// storage: parse, drop default-equal components, re-marshal.
// Invalid JSON returns the raw text (validation rejects it on
// save before diffing; stored rows are always valid).
func canonicalNaming(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "{}"
	}
	var t archive.NamingTemplates
	if json.Unmarshal(raw, &t) != nil {
		return string(raw)
	}
	b, err := json.Marshal(t.Normalized())
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// archiveTaskCreateBase is the safe-default row a create diffs
// against (mirrors mergeArchiveTaskInput's create defaults).
func archiveTaskCreateBase() archiveTaskRow {
	return archiveTaskRow{Drive: "local", CategoryRules: json.RawMessage("[]"),
		NamingTemplates: json.RawMessage("{}"),
		Enabled:         false, UseAI: true, DryRun: true, DeleteEmptyDir: true,
		IntervalMinutes: 5}
}

func archiveTaskBool(b bool) string {
	if b {
		return "开"
	}
	return "关"
}

// diffArchiveTask lists what saving next over base changes.
// On create, base is the safe-default row: directory/drive/
// interval/fixed choices are the point of the form (preview
// only), and only going live immediately is dangerous.
func diffArchiveTask(base, next archiveTaskRow, create bool) []archiveTaskChange {
	var out []archiveTaskChange
	add := func(field, label, oldV, newV string, dangerous bool, impact string) {
		if oldV == newV {
			return
		}
		if create && field != "enabled" && field != "dry_run" {
			dangerous = false
		}
		out = append(out, archiveTaskChange{Field: field, Label: label,
			Old: oldV, New: newV, Dangerous: dangerous, Impact: impact})
	}
	add("name", "名称", base.Name, next.Name, false, "")
	add("drive", "网盘", base.Drive, next.Drive, true,
		"改在另一个网盘/本地源上监控与归档")
	add("watch_dir", "监控目录", base.WatchDir, next.WatchDir, true,
		"之后只扫新目录，旧目录的新文件不再归档")
	add("target_root", "目标根目录", base.TargetRoot, next.TargetRoot, true,
		"之后归档文件落到新根目录下")
	add("strm_root", "STRM 根目录", base.StrmRoot, next.StrmRoot, true,
		"之后 STRM 写到新根目录下")
	add("category_rules", "分类规则", canonicalRules(base.CategoryRules),
		canonicalRules(next.CategoryRules), true, "分类落点子目录随之改变")
	add("naming_templates", "命名模板", canonicalNaming(base.NamingTemplates),
		canonicalNaming(next.NamingTemplates), true,
		"之后归档的目录/文件名按新模板生成（已归档文件不改名）")
	add("enabled", "启用", archiveTaskBool(base.Enabled),
		archiveTaskBool(next.Enabled), !base.Enabled && next.Enabled,
		"启用后按间隔自动运行")
	add("dry_run", "预演", archiveTaskBool(base.DryRun),
		archiveTaskBool(next.DryRun), base.DryRun && !next.DryRun,
		"关闭预演后真实移动/落盘")
	add("interval_minutes", "间隔（分钟）",
		strconv.Itoa(base.IntervalMinutes), strconv.Itoa(next.IntervalMinutes),
		true, "轮询频率改变，过小会增加网盘请求")
	add("fixed_tmdb_id", "固定映射 TMDB ID",
		strconv.FormatInt(base.FixedTMDBID, 10),
		strconv.FormatInt(next.FixedTMDBID, 10), true,
		"监控目录全部文件按固定作品归档")
	add("fixed_media_type", "固定映射类型", base.FixedMediaType,
		next.FixedMediaType, true, "固定映射的电影/电视剧类型改变")
	add("fixed_season", "固定映射季", strconv.Itoa(base.FixedSeason),
		strconv.Itoa(next.FixedSeason), true, "固定映射归入的季改变")
	add("use_ai", "AI 辅助识别", archiveTaskBool(base.UseAI),
		archiveTaskBool(next.UseAI), false, "")
	add("delete_empty_dir", "删除空目录", archiveTaskBool(base.DeleteEmptyDir),
		archiveTaskBool(next.DeleteEmptyDir),
		!base.DeleteEmptyDir && next.DeleteEmptyDir,
		"归档后会删除源端空目录")
	add("skip_existing", "跳过已存在", archiveTaskBool(base.SkipExisting),
		archiveTaskBool(next.SkipExisting), false, "")
	if create && !(next.Enabled && !next.DryRun) {
		// Not going live: enabling alone (dry-run) or leaving
		// dry-run while disabled moves nothing yet.
		for i := range out {
			out[i].Dangerous = false
		}
	}
	return out
}

func archiveTaskNeedsConfirm(changes []archiveTaskChange) bool {
	for _, c := range changes {
		if c.Dangerous {
			return true
		}
	}
	return false
}

// confirmArchiveTaskSave refuses an unconfirmed dangerous diff
// with the diff itself, so any client can preview and retry
// with confirm:true. Returns false when the save must stop.
func confirmArchiveTaskSave(w http.ResponseWriter, in archiveTaskInput,
	changes []archiveTaskChange) bool {
	if !archiveTaskNeedsConfirm(changes) ||
		(in.Confirm != nil && *in.Confirm) {
		return true
	}
	httpx.WriteJSON(w, 409, map[string]any{
		"error":   "包含危险变更，请核对影响后确认保存",
		"code":    "confirm_required",
		"changes": changes,
	})
	return false
}

func archiveTaskActor(r *http.Request) string {
	if u := auth.UserFromContext(r.Context()); u != nil {
		return u.Username
	}
	return ""
}

// auditArchiveTask writes the change record inside tx; callers
// roll back on error so a change never lands unaudited.
func auditArchiveTask(ctx context.Context, tx pgx.Tx, actor, action string,
	t archiveTaskRow, changes []archiveTaskChange) error {
	detail := map[string]any{
		"task_id": t.ID, "name": t.Name, "drive": t.Drive,
		"watch_dir": t.WatchDir, "target_root": t.TargetRoot,
		"enabled": t.Enabled, "dry_run": t.DryRun,
		"naming_templates": json.RawMessage(canonicalNaming(t.NamingTemplates)),
	}
	if len(changes) > 0 {
		detail["changes"] = changes
	}
	return store.WriteAudit(ctx, tx, actor, action,
		"archive_task", strconv.FormatInt(t.ID, 10), detail)
}

const archiveTaskCols = `id, name, drive, watch_dir, target_root, strm_root,
	category_rules, naming_templates, enabled, use_ai, dry_run,
	delete_empty_dir, interval_minutes, fixed_tmdb_id,
	fixed_media_type, fixed_season, skip_existing,
	last_trigger_at, created_at, updated_at`

func scanArchiveTask(row pgx.Row) (archiveTaskRow, error) {
	var t archiveTaskRow
	var rules, naming []byte
	err := row.Scan(&t.ID, &t.Name, &t.Drive, &t.WatchDir, &t.TargetRoot,
		&t.StrmRoot, &rules, &naming, &t.Enabled, &t.UseAI, &t.DryRun,
		&t.DeleteEmptyDir, &t.IntervalMinutes, &t.FixedTMDBID,
		&t.FixedMediaType, &t.FixedSeason, &t.SkipExisting,
		&t.LastTriggerAt, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return t, err
	}
	if len(rules) == 0 {
		rules = []byte("[]")
	}
	t.CategoryRules = json.RawMessage(rules)
	if len(naming) == 0 {
		naming = []byte("{}")
	}
	t.NamingTemplates = json.RawMessage(naming)
	return t, nil
}

// mergeArchiveTaskInput applies in onto base (zero base = create
// defaults) and validates the result. Pure: unit-tested without DB.
func mergeArchiveTaskInput(base archiveTaskRow, in archiveTaskInput, create bool) (archiveTaskRow, error) {
	t := base
	if create {
		// Safe defaults; explicit fields below override.
		t.Drive = "local"
		t.CategoryRules = json.RawMessage("[]")
		t.NamingTemplates = json.RawMessage("{}")
		t.Enabled = false
		t.UseAI = true
		t.DryRun = true
		t.DeleteEmptyDir = true
		t.IntervalMinutes = 5
	}
	if in.Name != nil {
		t.Name = strings.TrimSpace(*in.Name)
	}
	if in.Drive != nil {
		t.Drive = strings.ToLower(strings.TrimSpace(*in.Drive))
	}
	if in.WatchDir != nil {
		t.WatchDir = strings.TrimSpace(*in.WatchDir)
	}
	if in.TargetRoot != nil {
		t.TargetRoot = strings.TrimSpace(*in.TargetRoot)
	}
	if in.StrmRoot != nil {
		t.StrmRoot = strings.TrimSpace(*in.StrmRoot)
	}
	if len(in.CategoryRules) > 0 && string(in.CategoryRules) != "null" {
		if err := validateCategoryRules(in.CategoryRules); err != nil {
			return t, err
		}
		t.CategoryRules = in.CategoryRules
	}
	if len(in.NamingTemplates) > 0 {
		normalized, err := validateNamingTemplates(in.NamingTemplates)
		if err != nil {
			return t, err
		}
		t.NamingTemplates = normalized
	}
	if in.Enabled != nil {
		t.Enabled = *in.Enabled
	}
	if in.UseAI != nil {
		t.UseAI = *in.UseAI
	}
	if in.DryRun != nil {
		t.DryRun = *in.DryRun
	}
	if in.DeleteEmptyDir != nil {
		t.DeleteEmptyDir = *in.DeleteEmptyDir
	}
	if in.IntervalMinutes != nil {
		t.IntervalMinutes = *in.IntervalMinutes
	}
	if in.FixedTMDBID != nil {
		t.FixedTMDBID = *in.FixedTMDBID
	}
	if in.FixedMediaType != nil {
		t.FixedMediaType = strings.ToLower(strings.TrimSpace(*in.FixedMediaType))
	}
	if in.FixedSeason != nil {
		t.FixedSeason = *in.FixedSeason
	}
	if in.SkipExisting != nil {
		t.SkipExisting = *in.SkipExisting
	}
	if err := validateArchiveTask(t); err != nil {
		return t, err
	}
	return t, nil
}

// validateNamingTemplates parses + statically validates a
// naming_templates body and returns the normalized JSON to
// store (default-equal components dropped, '{}' = default).
// Explicit null clears to default. Unknown keys / non-string
// values / overlong components are rejected, never stored.
func validateNamingTemplates(raw json.RawMessage) (json.RawMessage, error) {
	if string(raw) == "null" {
		return json.RawMessage("{}"), nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("naming_templates 必须是模板对象")
	}
	for k := range fields {
		switch k {
		case "folder", "season", "tv_file", "movie_file":
		default:
			return nil, fmt.Errorf("naming_templates 含未知字段 %s", k)
		}
	}
	var t archive.NamingTemplates
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("naming_templates 各组件必须是字符串")
	}
	for _, v := range []string{t.Folder, t.Season, t.TVFile, t.MovieFile} {
		if len([]rune(v)) > 500 {
			return nil, fmt.Errorf("naming_templates 单个模板不能超过 500 字")
		}
	}
	if errs := archive.ValidateNamingTemplates(t); len(errs) > 0 {
		return nil, fmt.Errorf("命名模板无效：%s", strings.Join(errs, "；"))
	}
	b, err := json.Marshal(t.Normalized())
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func validateArchiveTask(t archiveTaskRow) error {
	switch t.Drive {
	case "p115", "guangya", "local":
	default:
		return fmt.Errorf("drive 必须是 p115、guangya 或 local")
	}
	if t.WatchDir == "" {
		return fmt.Errorf("watch_dir 不能为空")
	}
	if t.TargetRoot == "" {
		return fmt.Errorf("target_root 不能为空")
	}
	if t.IntervalMinutes < 1 {
		return fmt.Errorf("interval_minutes 至少为 1")
	}
	if t.IntervalMinutes > 10080 {
		return fmt.Errorf("interval_minutes 不能超过 10080")
	}
	// Fixed mapping: all-or-nothing, season only for TV.
	if t.FixedTMDBID < 0 {
		return fmt.Errorf("fixed_tmdb_id 不能为负数")
	}
	if t.FixedSeason < 0 {
		return fmt.Errorf("fixed_season 不能为负数")
	}
	if t.FixedTMDBID == 0 {
		if t.FixedMediaType != "" || t.FixedSeason != 0 {
			return fmt.Errorf("未设置 fixed_tmdb_id 时不能设置 fixed_media_type/fixed_season")
		}
		return nil
	}
	if t.FixedMediaType != "movie" && t.FixedMediaType != "tv" {
		return fmt.Errorf("fixed_media_type 必须是 movie 或 tv")
	}
	if t.FixedMediaType == "movie" && t.FixedSeason != 0 {
		return fmt.Errorf("电影固定映射不能设置 fixed_season")
	}
	return nil
}

// validateCategoryRules checks the stored JSON shape the planner
// parses ([{media_type,genre_id,origin,origin_not,subdir}]); a rule
// without subdir is silently dropped by the planner, so reject it
// here instead of storing a no-op.
func validateCategoryRules(raw json.RawMessage) error {
	var items []struct {
		MediaType string `json:"media_type"`
		GenreID   int    `json:"genre_id"`
		Subdir    string `json:"subdir"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("category_rules 必须是规则数组")
	}
	if len(items) > 100 {
		return fmt.Errorf("category_rules 最多 100 条")
	}
	for i, it := range items {
		if strings.TrimSpace(it.Subdir) == "" {
			return fmt.Errorf("category_rules[%d].subdir 不能为空", i)
		}
		switch strings.ToLower(strings.TrimSpace(it.MediaType)) {
		case "", "movie", "tv":
		default:
			return fmt.Errorf("category_rules[%d].media_type 必须是 movie 或 tv", i)
		}
		if it.GenreID < 0 {
			return fmt.Errorf("category_rules[%d].genre_id 不能为负数", i)
		}
	}
	return nil
}

func (d Deps) listArchiveTasks(w http.ResponseWriter, r *http.Request) {
	rows, err := d.Store.Pool().Query(r.Context(),
		`SELECT `+archiveTaskCols+` FROM archive_tasks ORDER BY id`)
	if err != nil {
		slog.Default().Warn("archive tasks list failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
		return
	}
	defer rows.Close()
	out := []archiveTaskRow{}
	for rows.Next() {
		t, err := scanArchiveTask(rows)
		if err != nil {
			slog.Default().Warn("archive task scan failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
			return
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
		return
	}
	httpx.WriteJSON(w, 200, out)
}

func decodeArchiveTaskInput(w http.ResponseWriter, r *http.Request) (archiveTaskInput, bool) {
	var in archiveTaskInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请求无效"})
		return in, false
	}
	return in, true
}

func (d Deps) createArchiveTask(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeArchiveTaskInput(w, r)
	if !ok {
		return
	}
	t, err := mergeArchiveTaskInput(archiveTaskRow{}, in, true)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	changes := diffArchiveTask(archiveTaskCreateBase(), t, true)
	if !confirmArchiveTaskSave(w, in, changes) {
		return
	}
	tx, err := d.Store.Pool().Begin(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务创建失败"})
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	created, err := scanArchiveTask(tx.QueryRow(r.Context(), `
INSERT INTO archive_tasks(name, drive, watch_dir, target_root, strm_root,
	category_rules, naming_templates, enabled, use_ai, dry_run,
	delete_empty_dir, interval_minutes, fixed_tmdb_id,
	fixed_media_type, fixed_season, skip_existing)
VALUES($1,$2,$3,$4,$5,$6::jsonb,$7::jsonb,$8,$9,$10,$11,$12,$13,$14,$15,$16)
RETURNING `+archiveTaskCols,
		t.Name, t.Drive, t.WatchDir, t.TargetRoot, t.StrmRoot,
		string(t.CategoryRules), canonicalNaming(t.NamingTemplates),
		t.Enabled, t.UseAI, t.DryRun,
		t.DeleteEmptyDir, t.IntervalMinutes, t.FixedTMDBID,
		t.FixedMediaType, t.FixedSeason, t.SkipExisting))
	if err != nil {
		slog.Default().Warn("archive task create failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务创建失败"})
		return
	}
	if err := auditArchiveTask(r.Context(), tx, archiveTaskActor(r),
		"archive_task_create", created, changes); err != nil {
		slog.Default().Warn("archive task create audit failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务创建失败"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务创建失败"})
		return
	}
	httpx.WriteJSON(w, 201, created)
}

func archiveTaskPathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "id 无效"})
		return 0, false
	}
	return id, true
}

func (d Deps) getArchiveTask(ctx context.Context, id int64) (archiveTaskRow, error) {
	return scanArchiveTask(d.Store.Pool().QueryRow(ctx,
		`SELECT `+archiveTaskCols+` FROM archive_tasks WHERE id=$1`, id))
}

func (d Deps) updateArchiveTask(w http.ResponseWriter, r *http.Request) {
	id, ok := archiveTaskPathID(w, r)
	if !ok {
		return
	}
	in, ok := decodeArchiveTaskInput(w, r)
	if !ok {
		return
	}
	base, err := d.getArchiveTask(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteJSON(w, 404, map[string]string{"error": "归档任务不存在"})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
		return
	}
	t, err := mergeArchiveTaskInput(base, in, false)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	changes := diffArchiveTask(base, t, false)
	if !confirmArchiveTaskSave(w, in, changes) {
		return
	}
	tx, err := d.Store.Pool().Begin(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务更新失败"})
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	updated, err := scanArchiveTask(tx.QueryRow(r.Context(), `
UPDATE archive_tasks SET name=$2, drive=$3, watch_dir=$4, target_root=$5,
	strm_root=$6, category_rules=$7::jsonb,
	naming_templates=$8::jsonb, enabled=$9, use_ai=$10,
	dry_run=$11, delete_empty_dir=$12, interval_minutes=$13,
	fixed_tmdb_id=$14, fixed_media_type=$15, fixed_season=$16,
	skip_existing=$17, updated_at=now()
WHERE id=$1 RETURNING `+archiveTaskCols,
		id, t.Name, t.Drive, t.WatchDir, t.TargetRoot, t.StrmRoot,
		string(t.CategoryRules), canonicalNaming(t.NamingTemplates),
		t.Enabled, t.UseAI, t.DryRun,
		t.DeleteEmptyDir, t.IntervalMinutes, t.FixedTMDBID,
		t.FixedMediaType, t.FixedSeason, t.SkipExisting))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteJSON(w, 404, map[string]string{"error": "归档任务不存在"})
		return
	}
	if err != nil {
		slog.Default().Warn("archive task update failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务更新失败"})
		return
	}
	if len(changes) > 0 {
		if err := auditArchiveTask(r.Context(), tx, archiveTaskActor(r),
			"archive_task_update", updated, changes); err != nil {
			slog.Default().Warn("archive task update audit failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务更新失败"})
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务更新失败"})
		return
	}
	httpx.WriteJSON(w, 200, updated)
}

func (d Deps) deleteArchiveTask(w http.ResponseWriter, r *http.Request) {
	id, ok := archiveTaskPathID(w, r)
	if !ok {
		return
	}
	// Snapshot first: the audit row records what was deleted.
	base, err := d.getArchiveTask(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteJSON(w, 404, map[string]string{"error": "归档任务不存在"})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务删除失败"})
		return
	}
	tx, err := d.Store.Pool().Begin(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务删除失败"})
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	tag, err := tx.Exec(r.Context(),
		`DELETE FROM archive_tasks WHERE id=$1`, id)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务删除失败"})
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.WriteJSON(w, 404, map[string]string{"error": "归档任务不存在"})
		return
	}
	if err := auditArchiveTask(r.Context(), tx, archiveTaskActor(r),
		"archive_task_delete", base, nil); err != nil {
		slog.Default().Warn("archive task delete audit failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务删除失败"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务删除失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true, "deleted": id})
}

// runArchiveTask queues one archive-poll round through the
// scheduler (same mutex/bookkeeping as scheduled runs). The poll
// loads every enabled task, so this is "run now", not a single-task
// executor; a disabled task is refused instead of fake-queued,
// because the poll would skip it. dry_run tasks run in dry mode.
func (d Deps) runArchiveTask(w http.ResponseWriter, r *http.Request) {
	id, ok := archiveTaskPathID(w, r)
	if !ok {
		return
	}
	t, err := d.getArchiveTask(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteJSON(w, 404, map[string]string{"error": "归档任务不存在"})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "归档任务查询失败"})
		return
	}
	if !t.Enabled {
		httpx.WriteJSON(w, 409, map[string]string{"error": "任务未启用，先启用再运行"})
		return
	}
	if d.Scheduler == nil {
		httpx.WriteJSON(w, 503, map[string]string{"error": "调度器未就绪"})
		return
	}
	known := false
	for _, name := range d.Scheduler.Names() {
		if name == "archive-poll" {
			known = true
		}
	}
	if !known {
		httpx.WriteJSON(w, 503, map[string]string{"error": "归档轮询任务未注册"})
		return
	}
	_, _ = d.Store.Pool().Exec(r.Context(), `
UPDATE archive_tasks SET last_trigger_at=now(),
	last_trigger_source='manual' WHERE id=$1`, id)
	go func() {
		defer logx.Recover(nil, "manual-archive-poll")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()
		if err := d.Scheduler.Trigger(ctx, "archive-poll"); err != nil &&
			!errors.Is(err, scheduler.ErrAlreadyRunning) {
			slog.Default().Warn("manual archive-poll failed",
				"task", id, "err", err)
		}
	}()
	httpx.WriteJSON(w, 202, map[string]any{
		"ok": true, "queued": true, "job": "archive-poll",
		"task_id": id, "dry_run": t.DryRun,
	})
}
