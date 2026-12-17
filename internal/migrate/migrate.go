// Package migrate imports a Tesee (Python/SQLite) database into
// Tesea's PostgreSQL, for the batch-6 cutover.
//
// Retirement evaluation (2026-12-16 B组): RETAINED whole. This is
// the public Python->Go upgrade path documented in README
// (tesea import-tesee, including the --only-* backfill modes), so
// deleting it would strand every remaining Tesee install. The
// startup legacy-key unification (settingsapi.UnifyLegacyKeys,
// radar.CleanupLegacyKeys) is part of the same path and also
// stays: importSettings copies source settings verbatim except
// tg_admin_ids, so a source carrying hdhaven_token /
// juying_cookie / radar_channel_names etc. relies on that
// unification on first boot (and on backup restores of old
// databases). Revisit only when the Python upgrade path is
// explicitly dropped as a major-version break.
//
// Contract:
//   - The source mymedia.db (and its secret.key / -wal) is only ever
//     opened read-only; nothing writes back to Tesee, and no write
//     path is enabled: cloud_write_enabled / tg_poll_enabled are
//     explicitly not imported, so gates stay off until the operator flips
//     them after cutover.
//   - Preview runs the exact same mapping code as Execute inside a
//     READ ONLY transaction, simulating inserts with synthetic ids,
//     and reports per-table insert / merge / overwrite / skip counts
//     without writing anything.
//   - Execute requires an explicit confirmation flag and runs in one
//     transaction: either the whole import lands or none of it does.
//   - Re-runs are idempotent: natural keys where they exist, plus
//     the import_id_map identity table (migration v5) for append-only
//     ledgers, so an incremental re-run in the cutover window only
//     applies the delta. Existing rows are updated in place
//     (overwrite) or left identical (merge); nothing is deleted —
//     rows removed in Tesee are not removed here.
package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpx8906115/Tesee/internal/store"
)

// Options selects the source database and key.
type Options struct {
	// SourcePath is the Tesee mymedia.db file (read-only).
	SourcePath string
	// SourceKeyPath is Tesee's secret.key. Empty defaults to
	// secret.key beside SourcePath when it exists.
	SourceKeyPath string
	// AllowMissingSecrets lets Execute proceed when some enc:
	// settings cannot be decrypted (they are skipped and warned
	// about). Default false: credentials must not silently drop.
	AllowMissingSecrets bool
	// OnlyPeopleMedia imports only people/item_people/
	// media_streams/subtitles (post-cutover backfill without
	// overwriting live items/settings).
	OnlyPeopleMedia bool
	// OnlyExtra imports only sub_rules/subtitle_completion_records/
	// pt_download_ledger (schema v11 backfill without touching
	// live items/settings/subscriptions; parent references
	// resolve through the existing import_id_map).
	OnlyExtra bool
	// OnlyArchiveTasks imports only tasks -> archive_tasks
	// (schema v10 backfill; tasks land disabled, live
	// items/settings untouched except the qb_archive_task_id
	// remap).
	OnlyArchiveTasks bool
}

// TableReport is the per-table diff summary. Insert = new target
// row; Merge = existing row matched and already equal (or only
// non-destructively filled); Overwrite = existing row matched and
// fields changed; Skip = source row not imported (see warnings).
type TableReport struct {
	Source     string `json:"source"`
	Target     string `json:"target"`
	SourceRows int    `json:"source_rows"`
	Insert     int    `json:"insert"`
	Merge      int    `json:"merge"`
	Overwrite  int    `json:"overwrite"`
	Skip       int    `json:"skip"`
}

// SkippedTable is a source table deliberately not imported.
type SkippedTable struct {
	Table  string `json:"table"`
	Rows   int    `json:"rows"`
	Reason string `json:"reason"`
}

// Report is the preview/execute result, JSON-serialisable for the
// CLI (--json) and a future admin API.
type Report struct {
	Source        string         `json:"source"`
	DryRun        bool           `json:"dry_run"`
	WALFrames     int            `json:"wal_frames_applied"`
	Tables        []TableReport  `json:"tables"`
	SkippedTables []SkippedTable `json:"skipped_tables,omitempty"`
	Warnings      []string       `json:"warnings,omitempty"`
	SecretsOK     int            `json:"secrets_decrypted"`
	SecretsFailed int            `json:"secrets_failed"`
	Totals        TableReport    `json:"totals"`
}

// Importer runs previews and executions against one Tesea store.
type Importer struct {
	Store    *store.Store
	Settings *store.Settings
}

// Preview computes the diff without writing (read-only transaction).
func (im *Importer) Preview(ctx context.Context, opts Options) (*Report, error) {
	return im.run(ctx, opts, true)
}

// Execute imports. confirm must be true — the CLI maps this to an
// explicit --confirm flag so a bare invocation can never write.
func (im *Importer) Execute(ctx context.Context, opts Options, confirm bool) (*Report, error) {
	if !confirm {
		return nil, errors.New("migrate: execute requires explicit confirmation")
	}
	return im.run(ctx, opts, false)
}

func (im *Importer) run(ctx context.Context, opts Options, dry bool) (*Report, error) {
	if opts.SourcePath == "" {
		return nil, errors.New("migrate: source path required")
	}
	onlyModes := 0
	for _, on := range []bool{opts.OnlyPeopleMedia, opts.OnlyExtra,
		opts.OnlyArchiveTasks} {
		if on {
			onlyModes++
		}
	}
	if onlyModes > 1 {
		return nil, errors.New(
			"migrate: --only-* 补导模式不能同时使用")
	}
	src, err := OpenSource(opts.SourcePath)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	e := &engine{
		ctx: ctx, dry: dry, src: src, settings: im.Settings,
		onlyPeople: opts.OnlyPeopleMedia,
		idMap:      map[idKey]int64{},
		userByName: map[string]int64{},
		libByKey:   map[string]int64{},
		rootByKey:  map[string]int64{},
		rootPaths:  map[int64][]rootRef{},
		ptCookies:  map[int64]string{},
		warnSeen:   map[string]bool{},
		repIdx:     map[string]*TableReport{},
	}
	// Preallocate: rep() hands out pointers into Tables and steps
	// hold them across later rep() calls (importItems holds both
	// ms_items and ms_items(person)); appends must never
	// reallocate and strand those pointers.
	e.report.Tables = make([]TableReport, 0, 64)
	e.report.Source = opts.SourcePath
	e.report.DryRun = dry
	e.report.WALFrames = src.WALFrames

	keyPath := opts.SourceKeyPath
	if keyPath == "" {
		keyPath = filepath.Join(filepath.Dir(opts.SourcePath), "secret.key")
	}
	if fk, err := LoadFernetKey(keyPath); err == nil {
		e.fernet = fk
	} else if opts.SourceKeyPath != "" {
		return nil, err
	} else {
		e.warn("未找到源 secret.key（%s）：enc: 密文设置将无法解密", keyPath)
	}

	txOpts := pgx.TxOptions{}
	if dry {
		txOpts.AccessMode = pgx.ReadOnly
	}
	tx, err := im.Store.Pool().BeginTx(ctx, txOpts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	e.tx = tx

	if err := e.preloadIDMap(); err != nil {
		return nil, err
	}
	steps := []func() error{
		e.importSettings,
		e.importUsers,
		e.importLibraries,
		e.importItems,
		e.importItemPeople,
		e.importMediaStreams,
		e.importSubtitles,
		e.importPlayStates,
		e.importPlayRecords,
		e.importSubRules,
		e.importSubs,
		e.importCandidates,
		e.importSubtitleRecords,
		e.importUnlockLog,
		e.importTransfers,
		e.importArchiveHistory,
		e.importQBArchive,
		e.importPTSites, // also writes remapped pt_site_cookie_* settings
		e.importPTSubs,
		e.importPTCheckins,
		e.importPTDownloads,
		e.importCheckins,
		e.importTasks,
		e.importArchiveTasks,
	}
	if opts.OnlyPeopleMedia {
		steps = []func() error{
			e.importItems, e.importItemPeople,
			e.importMediaStreams, e.importSubtitles,
		}
	}
	if opts.OnlyExtra {
		steps = []func() error{
			e.importSubRules, e.importSubtitleRecords,
			e.importPTDownloads,
		}
	}
	if opts.OnlyArchiveTasks {
		steps = []func() error{e.importArchiveTasks}
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return &e.report, err
		}
		// Each step streams one source table and drops it (plus any
		// per-table lookup maps) on return. Hand the freed heap back
		// to the OS between steps: the container also hosts the
		// embedded PostgreSQL, so Go retaining a post-ms_items heap
		// as RSS counts against the same 768MB cgroup limit that
		// OOM-killed the old all-tables-resident importer. The cost
		// is one GC per table against a small live heap.
		debug.FreeOSMemory()
	}
	if err := e.accountSkippedTables(); err != nil {
		return &e.report, err
	}
	e.finishReport()

	if !dry && e.report.SecretsFailed > 0 && !opts.AllowMissingSecrets {
		return &e.report, fmt.Errorf(
			"migrate: %d 个 secret 无法解密，已回滚（确认可丢弃时加 --allow-missing-secrets）",
			e.report.SecretsFailed)
	}
	if dry {
		return &e.report, nil // deferred rollback; nothing written
	}
	if err := tx.Commit(ctx); err != nil {
		return &e.report, fmt.Errorf("migrate: commit: %w", err)
	}
	return &e.report, nil
}

type rootRef struct {
	id   int64
	path string
}

type engine struct {
	ctx        context.Context
	tx         pgx.Tx
	dry        bool
	onlyPeople bool
	src        *Source
	fernet     *Fernet
	settings   *store.Settings
	report     Report

	repIdx   map[string]*TableReport
	warnSeen map[string]bool

	idMap            map[idKey]int64   // (source table, source id) -> target id
	idTables         map[string]string // interned idMap table names
	synthetic        int64             // dry-run fake ids: -1, -2, ...
	userByName       map[string]int64
	libByKey         map[string]int64 // name\x00type -> id
	rootByKey        map[string]int64 // libID\x00path -> id
	rootPaths        map[int64][]rootRef
	ptCookies        map[int64]string // old pt site id -> raw settings value
	settingsExisting map[string]existingSetting
	placeholderUsers int
	personByTmdb     map[int64]personVals // in-run people dedupe (dry-run synthetic ids)
}

func (e *engine) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if e.warnSeen[msg] {
		return
	}
	e.warnSeen[msg] = true
	e.report.Warnings = append(e.report.Warnings, msg)
}

func (e *engine) rep(source, target string) *TableReport {
	key := source + "->" + target
	if r, ok := e.repIdx[key]; ok {
		return r
	}
	e.report.Tables = append(e.report.Tables, TableReport{Source: source, Target: target})
	r := &e.report.Tables[len(e.report.Tables)-1]
	e.repIdx[key] = r
	return r
}

// scanTable streams one source table through fn (see Source.Scan),
// records its row count in rep, and reports whether it exists.
// This is the engine's get/drop: the table is read from the file
// row by row and nothing of it is retained after the step returns,
// so peak memory is one row plus the step's own lookup maps, never
// every table at once.
func (e *engine) scanTable(rep *TableReport, name string, fn func(Row) error) (count int, present bool, err error) {
	// Count first (leaf cells only, no record parsing) so the
	// report's SourceRows is the full source size even when a step
	// fails midway, exactly as when tables were materialised up
	// front. The extra b-tree walk touches leaf pages only and is
	// negligible next to the per-row target queries.
	count, present, err = e.src.RowCount(name)
	if err != nil || !present {
		return count, present, err
	}
	rep.SourceRows = count
	_, _, err = e.src.Scan(name, fn)
	return count, true, err
}

func (e *engine) finishReport() {
	sort.Strings(e.report.Warnings)
	var t TableReport
	t.Source, t.Target = "TOTAL", ""
	for _, tr := range e.report.Tables {
		t.SourceRows += tr.SourceRows
		t.Insert += tr.Insert
		t.Merge += tr.Merge
		t.Overwrite += tr.Overwrite
		t.Skip += tr.Skip
	}
	e.report.Totals = t
}

// skippedReasons documents every source table not mapped, so the
// preview accounts for the whole source database.
var skippedReasons = map[string]string{
	"sessions":            "登录会话不迁移（切换后重新登录）",
	"ms_tokens":           "Emby 令牌不迁移（客户端重新登录）",
	"ms_api_keys":         "API key 哈希格式不兼容，不迁移",
	"login_attempts":      "登录限流状态不迁移",
	"tesee_sub_seen":      "候选已见台账由 sub_candidates 覆盖，不单独导入",
	"url_cache":           "直链缓存不迁移（播放直链为内存缓存）",
	"guangya_path_cache":  "光鸭路径缓存不迁移（可重建）",
	"tmdb_search_cache":   "TMDB 搜索缓存不迁移",
	"mp_discover_cache":   "发现榜单缓存不迁移",
	"mp_library_scan":     "缺集扫描缓存不迁移",
	"mp_subtitle_missing": "缺字幕扫描缓存不迁移",
	"mp_chat_history":     "AI 助手对话不迁移",
	"mp_pending_actions":  "AI 待确认动作不迁移",
	"staging_uploads":     "暂存上云状态不迁移（切换时应为空）",
	"file_states":         "归档文件稳定状态不迁移",
	"rapid_tasks":         "秒传任务定义目标表已建（v12），导入映射未做，暂不导入",
	"rapid_runs":          "秒传运行记录不迁移",
	"rapid_history":       "秒传历史目标表已建（v12），导入映射未做，暂不导入",
	"rapid_states":        "秒传增量状态不迁移",
	"clean_tasks":         "清理任务定义不迁移",
	"clean_runs":          "清理运行记录不迁移",
	"sync_tasks":          "STRM 同步子系统已退役，不迁移",
	"sync_runs":           "STRM 同步运行记录不迁移",
	"tesee_app_logs":      "全局日志不迁移",
	"slow_requests":       "慢请求观测不迁移",
	"settings_audit":      "设置审计不迁移",
	"settings_snapshots":  "设置快照不迁移（含旧密文）",
	"tesee_radar_state":   "雷达频道状态不迁移",
	"tesee_tg_state":      "TG 状态不迁移（offset 等重新同步）",
}

var mappedTables = map[string]bool{
	"settings": true, "ms_users": true, "ms_libraries": true,
	"ms_items": true, "ms_item_people": true, "ms_media_streams": true,
	"ms_subtitles": true, "ms_playstate": true, "play_records": true,
	"tesee_subs": true, "tesee_candidates": true,
	"tesee_unlock_log": true, "tesee_transfers": true,
	"history": true, "mp_download_archive_log": true,
	"pt_sites": true, "pt_subs": true, "pt_checkins": true,
	"tesee_checkin_log": true, "tesee_tasks": true,
	"tasks":           true,
	"tesee_sub_rules": true, "mp_subtitle_records": true,
	"pt_downloads": true,
}

func (e *engine) accountSkippedTables() error {
	for _, name := range e.src.TableNames() {
		if mappedTables[name] {
			continue
		}
		// Count without materialising: skipped tables include some
		// of the largest in the source (people/streams/logs).
		rows, _, err := e.src.RowCount(name)
		if err != nil {
			return err
		}
		reason := skippedReasons[name]
		if reason == "" {
			reason = "未映射（未知表，需人工确认）"
			e.warn("源表 %s 未映射，已跳过（%d 行）", name, rows)
		}
		e.report.SkippedTables = append(e.report.SkippedTables, SkippedTable{
			Table: name, Rows: rows, Reason: reason,
		})
	}
	return nil
}

// --- identity map ---------------------------------------------------

// idKey keys the identity map without allocating a concatenated
// string per entry: ms_items alone contributes ~207k entries that
// must live for the whole run (play states/records resolve through
// them), and the old "table\x00id" string keys retained a fresh
// allocation for every one. Table names are interned so the key's
// string header points at one shared copy per table.
type idKey struct {
	table string
	id    int64
}

func (e *engine) internTable(name string) string {
	if e.idTables == nil {
		e.idTables = map[string]string{}
	}
	if v, ok := e.idTables[name]; ok {
		return v
	}
	e.idTables[name] = name
	return name
}

func (e *engine) preloadIDMap() error {
	// Schema v17 dropped import_id_map from the runtime schema
	// (27MB of one-time cutover state); the importer owns and
	// recreates it on demand, so a deliberate re-import still
	// works and stays idempotent.
	if !e.dry {
		if _, err := e.tx.Exec(e.ctx, `CREATE TABLE IF NOT EXISTS import_id_map (
    source_table TEXT NOT NULL,
    source_id    TEXT NOT NULL,
    target_table TEXT NOT NULL,
    target_id    BIGINT NOT NULL,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(source_table, source_id)
)`); err != nil {
			return fmt.Errorf("import_id_map create: %w", err)
		}
	} else {
		// Dry-run runs in a read-only transaction: no DDL. An
		// absent table just means an empty identity map.
		var exists bool
		if err := e.tx.QueryRow(e.ctx,
			"SELECT to_regclass('import_id_map') IS NOT NULL").Scan(&exists); err != nil {
			return fmt.Errorf("import_id_map probe: %w", err)
		}
		if !exists {
			return nil
		}
	}
	rows, err := e.tx.Query(e.ctx,
		"SELECT source_table, source_id, target_id FROM import_id_map")
	if err != nil {
		return fmt.Errorf("import_id_map load: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st, sid string
		var tid int64
		if err := rows.Scan(&st, &sid, &tid); err != nil {
			return err
		}
		id, err := strconv.ParseInt(sid, 10, 64)
		if err != nil {
			continue // non-numeric source id: never looked up by rowid
		}
		e.idMap[idKey{e.internTable(st), id}] = tid
	}
	return rows.Err()
}

func (e *engine) lookupMap(sourceTable string, sourceID int64) (int64, bool) {
	id, ok := e.idMap[idKey{sourceTable, sourceID}]
	return id, ok
}

func (e *engine) recordMap(sourceTable string, sourceID int64, targetTable string, targetID int64) error {
	e.idMap[idKey{e.internTable(sourceTable), sourceID}] = targetID
	if e.dry {
		return nil
	}
	_, err := e.tx.Exec(e.ctx, `
INSERT INTO import_id_map(source_table, source_id, target_table, target_id)
VALUES($1,$2,$3,$4)
ON CONFLICT(source_table, source_id)
DO UPDATE SET target_table=EXCLUDED.target_table,
              target_id=EXCLUDED.target_id, updated_at=now()`,
		sourceTable, strconv.FormatInt(sourceID, 10), targetTable, targetID)
	return err
}

// --- generic row write helpers --------------------------------------

func placeholders(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "$" + strconv.Itoa(i+1)
	}
	return strings.Join(parts, ",")
}

// insertRow inserts and returns the new id (synthetic in dry-run).
func (e *engine) insertRow(table string, cols []string, vals []any) (int64, error) {
	if e.dry {
		e.synthetic--
		return e.synthetic, nil
	}
	var id int64
	err := e.tx.QueryRow(e.ctx, fmt.Sprintf(
		"INSERT INTO %s(%s) VALUES(%s) RETURNING id",
		table, strings.Join(cols, ","), placeholders(len(cols))), vals...).Scan(&id)
	return id, err
}

// insertExec inserts into a table without an id column.
func (e *engine) insertExec(table string, cols []string, vals []any) error {
	if e.dry {
		return nil
	}
	_, err := e.tx.Exec(e.ctx, fmt.Sprintf(
		"INSERT INTO %s(%s) VALUES(%s)",
		table, strings.Join(cols, ","), placeholders(len(cols))), vals...)
	return err
}

func (e *engine) updateRow(table string, cols []string, vals []any, id int64) error {
	if e.dry || id < 0 {
		return nil
	}
	sets := make([]string, len(cols))
	for i, c := range cols {
		sets[i] = fmt.Sprintf("%s=$%d", c, i+1)
	}
	args := append(append([]any{}, vals...), id)
	_, err := e.tx.Exec(e.ctx, fmt.Sprintf(
		"UPDATE %s SET %s WHERE id=$%d",
		table, strings.Join(sets, ","), len(cols)+1), args...)
	return err
}

// findID runs a query expected to return at most one id.
func (e *engine) findID(query string, args ...any) (int64, bool, error) {
	var id int64
	err := e.tx.QueryRow(e.ctx, query, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// classify compares incoming values against the existing row's
// compare columns: all equal => merge, any different => overwrite.
func (e *engine) classify(table string, id int64, cols []string, vals []any, compare []string) (bool, error) {
	// Returns overwrite=true when fields differ.
	if id < 0 {
		return false, nil // synthetic dry-run row: just "inserted"
	}
	idx := map[string]int{}
	for i, c := range cols {
		idx[c] = i
	}
	rows, err := e.tx.Query(e.ctx, fmt.Sprintf(
		"SELECT %s FROM %s WHERE id=$1", strings.Join(compare, ","), table), id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return true, rows.Err() // vanished: treat as overwrite
	}
	existing, err := rows.Values()
	if err != nil {
		return false, err
	}
	for i, c := range compare {
		j, ok := idx[c]
		if !ok {
			continue
		}
		if !valuesEqual(existing[i], vals[j]) {
			return true, nil
		}
	}
	return false, nil
}

// upsertByID is the common shape: known existing id (0 = insert),
// classify, write, count. Returns the target id.
func (e *engine) upsertByID(rep *TableReport, table string, existing int64,
	cols []string, vals []any, compare []string) (int64, error) {
	if existing == 0 {
		id, err := e.insertRow(table, cols, vals)
		if err != nil {
			return 0, err
		}
		rep.Insert++
		return id, nil
	}
	overwrite, err := e.classify(table, existing, cols, vals, compare)
	if err != nil {
		return 0, err
	}
	if err := e.updateRow(table, cols, vals, existing); err != nil {
		return 0, err
	}
	if overwrite {
		rep.Overwrite++
	} else {
		rep.Merge++
	}
	return existing, nil
}

func valuesEqual(a, b any) bool {
	return normalize(a) == normalize(b)
}

func normalize(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		// Canonicalise JSON text so formatting differences in
		// jsonb round-trips don't read as overwrites.
		if strings.HasPrefix(strings.TrimSpace(x), "[") ||
			strings.HasPrefix(strings.TrimSpace(x), "{") {
			var parsed any
			if json.Unmarshal([]byte(x), &parsed) == nil {
				out, _ := json.Marshal(parsed)
				return string(out)
			}
		}
		return x
	case []byte:
		return normalize(string(x))
	case bool:
		if x {
			return "1"
		}
		return "0"
	case int:
		return strconv.FormatInt(int64(x), 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case float32:
		return normalize(float64(x))
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case time.Time:
		if x.IsZero() {
			return ""
		}
		return strconv.FormatInt(x.Unix(), 10)
	case *time.Time:
		if x == nil {
			return ""
		}
		return strconv.FormatInt(x.Unix(), 10)
	default:
		// pgx decodes jsonb into map/slice values; canonicalise.
		if out, err := json.Marshal(x); err == nil {
			return normalize(string(out))
		}
		return fmt.Sprintf("%v", x)
	}
}

// --- source value accessors ------------------------------------------

func sStr(r Row, col string) string {
	switch v := r.Col(col).(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return ""
}

func sInt(r Row, col string) int64 {
	switch v := r.Col(col).(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if n == 0 {
			f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return int64(f)
		}
		return n
	}
	return 0
}

func sFloat(r Row, col string) float64 {
	switch v := r.Col(col).(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f
	}
	return 0
}

func sBool(r Row, col string) bool { return sInt(r, col) != 0 }

// shanghai is the assumed zone for naive source timestamps (Tesee
// writes UTC ISO with offset via now_iso; naive values come from
// Emby import / local-time fields).
var shanghai = time.FixedZone("Asia/Shanghai", 8*3600)

// sTime parses a source timestamp; nil when empty/unparseable.
func sTime(r Row, col string) *time.Time {
	switch v := r.Col(col).(type) {
	case int64:
		if v > 1_000_000_000 {
			t := time.Unix(v, 0).UTC()
			return &t
		}
	case float64:
		if v > 1_000_000_000 {
			t := time.Unix(int64(v), 0).UTC()
			return &t
		}
	case string:
		return parseTime(v)
	}
	return nil
}

func parseTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999",
		"2006-01-02",
	} {
		if strings.Contains(layout, "-07:00") || layout == time.RFC3339Nano {
			if t, err := time.Parse(layout, s); err == nil {
				return &t
			}
		} else if t, err := time.ParseInLocation(layout, s, shanghai); err == nil {
			return &t
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 1_000_000_000 {
		t := time.Unix(int64(f), 0).UTC()
		return &t
	}
	return nil
}

// timeOr returns t or a fallback for NOT NULL timestamp columns.
func timeOr(t *time.Time, fallback time.Time) time.Time {
	if t == nil {
		return fallback
	}
	return *t
}

// sJSONList parses a JSON array text column, returning canonical
// JSON text ('[]' when empty/invalid).
func sJSONList(r Row, col string) string {
	raw := strings.TrimSpace(sStr(r, col))
	if raw == "" {
		return "[]"
	}
	var parsed []any
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return "[]"
	}
	out, _ := json.Marshal(parsed)
	return string(out)
}

// detailJSON packs leftover source fields into a jsonb detail value,
// omitting empties so re-runs compare equal.
func detailJSON(fields map[string]any) string {
	clean := map[string]any{}
	for k, v := range fields {
		switch x := v.(type) {
		case nil:
		case string:
			if x != "" {
				clean[k] = x
			}
		case int64:
			if x != 0 {
				clean[k] = x
			}
		case int:
			if x != 0 {
				clean[k] = x
			}
		case bool:
			if x {
				clean[k] = x
			}
		default:
			clean[k] = v
		}
	}
	out, _ := json.Marshal(clean)
	return string(out)
}
