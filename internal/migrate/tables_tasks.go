package migrate

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Archive watch tasks (Tesee tasks -> archive_tasks, schema v10).
//
// Safety posture, mirroring the gate settings the importer refuses
// to carry over: a task is always imported DISABLED, whatever its
// Tesee enabled flag said, and re-imports never touch enabled or
// dry_run on an existing row — those two are operator switches in
// Tesea now, and an incremental re-run must not silently re-arm
// (or disarm) archiving against production cloud drives. The
// operator enables each task explicitly after a dry-run poll.
// dry_run itself is preserved from the source on first import.
//
// Idempotency: import_id_map (tasks, old id) first, then the
// archive_tasks.source_id unique column, then a natural-key match
// (name+watch_dir+target_root) restricted to rows without a
// source_id so two distinct Tesee tasks can never merge.
// qb_archive_task_id (a Tesee task id in settings) is remapped to
// the new archive_tasks id when it unambiguously names an imported
// task.
func (e *engine) importArchiveTasks() error {
	rep := e.rep("tasks", "archive_tasks")
	now := time.Now().UTC()
	// Columns an update may overwrite. enabled/dry_run/created_at
	// are insert-only (see file doc).
	updateCols := []string{"name", "drive", "watch_dir", "target_root",
		"strm_root", "category_rules", "use_ai", "delete_empty_dir",
		"interval_minutes", "last_trigger_at", "last_trigger_source",
		"updated_at"}
	compare := []string{"name", "drive", "watch_dir", "target_root",
		"strm_root", "category_rules", "use_ai", "delete_empty_dir",
		"interval_minutes", "last_trigger_source"}
	remap := map[int64]int64{} // Tesee task id -> archive_tasks id
	anyEnabled := false

	count, present, err := e.scanTable(rep, "tasks", func(r Row) error {
		name := strings.TrimSpace(sStr(r, "name"))
		watch := strings.TrimSpace(sStr(r, "watch_dir"))
		target := strings.TrimSpace(sStr(r, "target_root"))
		strm := strings.TrimSpace(sStr(r, "strm_root"))
		if watch == "" {
			rep.Skip++
			e.warn("tasks 有 watch_dir 为空的行，已跳过（无法归档）")
			return nil
		}
		rules := canonicalCategoryRules(sStr(r, "category_rules"))
		if rules == "" {
			rules = "[]"
			e.warn("tasks.category_rules 不是合法 JSON 数组，已按默认分类规则导入")
		}
		interval := sInt(r, "interval_minutes")
		if interval <= 0 {
			interval = 5
		}
		// Python defaults: use_ai/dry_run/delete_empty_dir default
		// 1, enabled defaults 0. A missing column (older source)
		// must not read as an explicit 0.
		boolOr := func(col string, def bool) bool {
			if r.Col(col) == nil {
				return def
			}
			return sBool(r, col)
		}
		if boolOr("enabled", false) {
			anyEnabled = true
		}
		vals := []any{name, archiveDriveFor(watch), watch, target, strm,
			rules, boolOr("use_ai", true), boolOr("delete_empty_dir", true),
			interval, sTime(r, "last_trigger_at"),
			sStr(r, "last_trigger_source"), now}

		existing, _ := e.lookupMap("tasks", r.RowID)
		if existing == 0 {
			id, found, err := e.findID(
				"SELECT id FROM archive_tasks WHERE source_id=$1", r.RowID)
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		if existing == 0 {
			id, found, err := e.findID(`
SELECT id FROM archive_tasks
WHERE source_id IS NULL AND name=$1 AND watch_dir=$2 AND target_root=$3
ORDER BY id LIMIT 1`, name, watch, target)
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}

		var id int64
		if existing == 0 {
			insertCols := append([]string{"source_id", "enabled", "dry_run",
				"created_at"}, updateCols...)
			insertVals := append([]any{r.RowID, false,
				boolOr("dry_run", true),
				timeOr(sTime(r, "created"), now)}, vals...)
			var err error
			id, err = e.insertRow("archive_tasks", insertCols, insertVals)
			if err != nil {
				return err
			}
			rep.Insert++
		} else {
			overwrite, err := e.classify("archive_tasks", existing,
				updateCols, vals, compare)
			if err != nil {
				return err
			}
			if err := e.updateRow("archive_tasks", updateCols, vals, existing); err != nil {
				return err
			}
			if overwrite {
				rep.Overwrite++
			} else {
				rep.Merge++
			}
			id = existing
		}
		remap[r.RowID] = id
		return e.recordMap("tasks", r.RowID, "archive_tasks", id)
	})
	if err != nil || !present {
		return err
	}
	if count > 0 {
		if anyEnabled {
			e.warn("归档任务已导入但默认全部禁用（enabled 不随导入开启）；" +
				"请先 dry_run 演练一轮 poll 再逐个启用")
		}
		if err := e.remapQBArchiveTaskID(remap); err != nil {
			return err
		}
	}
	return nil
}

// archiveDriveFor derives the drive hint from the watch_dir mount
// prefix (the executor re-derives the mode per run; this column is
// for display/filtering and as a fallback hint).
func archiveDriveFor(watchDir string) string {
	w := "/" + strings.Trim(strings.TrimSpace(watchDir), "/") + "/"
	switch {
	case strings.Contains(w, "/115open/"):
		return "p115"
	case strings.Contains(w, "光鸭"):
		return "guangya"
	default:
		return "local"
	}
}

// canonicalCategoryRules returns canonical JSON array text, or ""
// when the source value is present but not a JSON array. Empty
// source means "default rules" and canonicalises to "[]".
func canonicalCategoryRules(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "[]"
	}
	var parsed []any
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return ""
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return ""
	}
	return string(out)
}

// remapQBArchiveTaskID rewrites the qb_archive_task_id setting
// (a Tesee tasks.id) to the imported archive_tasks id. It only
// fires when the value names an imported task and cannot already
// be a new id (re-run safety); ambiguous values are left alone
// with a warning rather than guessed.
func (e *engine) remapQBArchiveTaskID(remap map[int64]int64) error {
	var raw string
	err := e.tx.QueryRow(e.ctx,
		"SELECT value FROM settings WHERE key='qb_archive_task_id'").Scan(&raw)
	if err != nil {
		return nil // unset: auto-select, nothing to remap
	}
	oldID, perr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if perr != nil || oldID <= 0 {
		return nil
	}
	newID, ok := remap[oldID]
	if !ok || newID == oldID {
		return nil // unknown task or already correct
	}
	if e.dry {
		e.warn("qb_archive_task_id=%d 将重映射为导入后的 archive_tasks id", oldID)
		return nil
	}
	for _, id := range remap {
		if id == oldID {
			e.warn("qb_archive_task_id=%d 与新 archive_tasks id 重叠，未自动重映射，请人工确认", oldID)
			return nil
		}
	}
	_, err = e.tx.Exec(e.ctx,
		"UPDATE settings SET value=$1, updated_at=now() WHERE key='qb_archive_task_id'",
		strconv.FormatInt(newID, 10))
	return err
}
