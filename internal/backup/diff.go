package backup

// Diff preview + restore. The backup file is parsed as a stream of
// COPY blocks (the shape both pg_dump --format=plain and the
// built-in exporter produce). Rows are compared by primary key with
// type-aware value normalization, so e.g. pg_dump's boolean "t" and
// the live database's "true" do not show up as a false overwrite.

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// --- schema introspection --------------------------------------------

type columnInfo struct {
	Name      string
	Type      string // format_type, usable as a cast target
	NotNull   bool
	Identity  bool
	Generated bool
	HasDef    bool
}

type tableInfo struct {
	Name    string
	Columns []columnInfo
	PK      []string
	// FKCols maps a column to the table it references.
	FKCols map[string]string
	// Deps are other tables this one references (parents first).
	Deps map[string]bool
}

func (t *tableInfo) column(name string) (columnInfo, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return columnInfo{}, false
}

// dumpColumns are the columns written to a backup: everything except
// generated columns (PostgreSQL recomputes those).
func (t *tableInfo) dumpColumns() []columnInfo {
	var out []columnInfo
	for _, c := range t.Columns {
		if !c.Generated {
			out = append(out, c)
		}
	}
	return out
}

func colNames(cols []columnInfo) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return out
}

func (s *Service) introspect(ctx context.Context) (map[string]*tableInfo, error) {
	pool := s.pool()
	tables := map[string]*tableInfo{}
	get := func(name string) *tableInfo {
		t, ok := tables[name]
		if !ok {
			t = &tableInfo{Name: name, FKCols: map[string]string{}, Deps: map[string]bool{}}
			tables[name] = t
		}
		return t
	}
	rows, err := pool.Query(ctx, `
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod),
       a.attnotnull, a.attidentity <> '', a.attgenerated <> '',
       a.atthasdef
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.relkind = 'r'
ORDER BY c.relname, a.attnum`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var table string
		var c columnInfo
		if err := rows.Scan(&table, &c.Name, &c.Type, &c.NotNull,
			&c.Identity, &c.Generated, &c.HasDef); err != nil {
			rows.Close()
			return nil, err
		}
		t := get(table)
		t.Columns = append(t.Columns, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = pool.Query(ctx, `
SELECT c.relname, a.attname
FROM pg_index i
JOIN pg_class c ON c.oid = i.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY(i.indkey)
WHERE i.indisprimary
ORDER BY c.relname, array_position(i.indkey, a.attnum)`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var table, col string
		if err := rows.Scan(&table, &col); err != nil {
			rows.Close()
			return nil, err
		}
		t := get(table)
		t.PK = append(t.PK, col)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = pool.Query(ctx, `
SELECT src.relname, dst.relname, a.attname
FROM pg_constraint con
JOIN pg_class src ON src.oid = con.conrelid
JOIN pg_class dst ON dst.oid = con.confrelid
JOIN pg_namespace n ON n.oid = src.relnamespace AND n.nspname = 'public'
JOIN pg_attribute a ON a.attrelid = src.oid AND a.attnum = ANY(con.conkey)
WHERE con.contype = 'f'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var src, dst, col string
		if err := rows.Scan(&src, &dst, &col); err != nil {
			rows.Close()
			return nil, err
		}
		t := get(src)
		t.FKCols[col] = dst
		if dst != src {
			t.Deps[dst] = true
		}
	}
	rows.Close()
	return tables, rows.Err()
}

// orderTables topologically sorts parents before children. Cycles
// (none in the current schema) fall back to alphabetical order for
// the remaining tables.
func orderTables(tables map[string]*tableInfo) []*tableInfo {
	names := make([]string, 0, len(tables))
	for n := range tables {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []*tableInfo
	done := map[string]bool{}
	for len(out) < len(names) {
		progress := false
		for _, n := range names {
			if done[n] {
				continue
			}
			ready := true
			for dep := range tables[n].Deps {
				if _, ok := tables[dep]; ok && !done[dep] {
					ready = false
					break
				}
			}
			if ready {
				out = append(out, tables[n])
				done[n] = true
				progress = true
			}
		}
		if !progress {
			for _, n := range names {
				if !done[n] {
					out = append(out, tables[n])
					done[n] = true
				}
			}
		}
	}
	return out
}

// --- COPY parsing ------------------------------------------------------

type copyBlock struct {
	Table   string
	Columns []string
}

// parseCopy streams a backup file, calling fn for each data row.
// Rows are []string with nil marking SQL NULL (via *string).
func parseCopy(path string, fn func(block copyBlock, row []*string) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Transparent gzip: new backups are .sql.gz, legacy ones
	// plain .sql — sniff the magic bytes, not the name, so a
	// renamed file still restores.
	br := bufio.NewReader(f)
	if magic, err := br.Peek(2); err == nil &&
		magic[0] == 0x1f && magic[1] == 0x8b {
		gr, err := gzip.NewReader(br)
		if err != nil {
			return fmt.Errorf("gzip backup: %w", err)
		}
		defer gr.Close()
		// Single stream only: trailing bytes are the SHA
		// check's business (tamper detection in Restore),
		// not a parse error — same as plain .sql comments.
		gr.Multistream(false)
		return parseCopyReader(gr, fn)
	}
	return parseCopyReader(br, fn)
}

var copyRE = regexp.MustCompile(
	`^COPY\s+(?:(?:"([^"]+)"|([A-Za-z_][\w$]*))\.)?(?:"([^"]+)"|([A-Za-z_][\w$]*))\s*\(([^)]*)\)\s+FROM stdin;`)

func parseCopyReader(r io.Reader, fn func(block copyBlock, row []*string) error) error {
	br := bufio.NewReaderSize(r, 1<<20)
	var block *copyBlock
	lineNo := 0
	for {
		line, err := br.ReadString('\n')
		lineNo++
		trimmed := strings.TrimRight(line, "\r\n")
		if block != nil {
			if trimmed == `\.` {
				block = nil
			} else if trimmed != "" || len(block.Columns) == 1 {
				fields := strings.Split(trimmed, "\t")
				if len(fields) != len(block.Columns) {
					return fmt.Errorf("line %d: %s row has %d fields, want %d",
						lineNo, block.Table, len(fields), len(block.Columns))
				}
				row := make([]*string, len(fields))
				for i, f := range fields {
					if f == `\N` {
						row[i] = nil
					} else {
						v := unescapeCopy(f)
						row[i] = &v
					}
				}
				if err := fn(*block, row); err != nil {
					return err
				}
			}
		} else if m := copyRE.FindStringSubmatch(trimmed); m != nil {
			table := m[3]
			if table == "" {
				table = m[4]
			}
			var cols []string
			for _, c := range strings.Split(m[5], ",") {
				c = strings.TrimSpace(c)
				c = strings.Trim(c, `"`)
				cols = append(cols, strings.ReplaceAll(c, `""`, `"`))
			}
			block = &copyBlock{Table: table, Columns: cols}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if block != nil {
		return fmt.Errorf("truncated COPY block for %s", block.Table)
	}
	return nil
}

func unescapeCopy(f string) string {
	if !strings.Contains(f, `\`) {
		return f
	}
	var b strings.Builder
	b.Grow(len(f))
	for i := 0; i < len(f); i++ {
		if f[i] != '\\' || i+1 >= len(f) {
			b.WriteByte(f[i])
			continue
		}
		i++
		switch f[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		default:
			b.WriteByte(f[i])
		}
	}
	return b.String()
}

func countCopyRows(path string) (map[string]int, error) {
	counts := map[string]int{}
	err := parseCopy(path, func(block copyBlock, row []*string) error {
		counts[block.Table]++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(counts) == 0 {
		// A dump of an empty database still has COPY blocks with no
		// rows; counts stays empty but that is not an error here.
		// Preview/restore validate separately.
		return counts, nil
	}
	return counts, nil
}

// --- value normalization -----------------------------------------------

func canonical(v *string, typ string) string {
	if v == nil {
		return "\x00NULL"
	}
	s := *v
	switch {
	case typ == "boolean":
		switch strings.ToLower(s) {
		case "t", "true", "yes", "on", "1":
			return "true"
		case "f", "false", "no", "off", "0":
			return "false"
		}
		return s
	case typ == "jsonb" || typ == "json":
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			if raw, err := json.Marshal(parsed); err == nil {
				return string(raw)
			}
		}
		return s
	case strings.Contains(typ, "timestamp") || typ == "date" ||
		strings.Contains(typ, "time"):
		for _, layout := range []string{
			"2006-01-02 15:04:05.999999999-07",
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05.999999999",
			time.RFC3339Nano,
			"2006-01-02",
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC().Format(time.RFC3339Nano)
			}
		}
		return s
	case typ == "double precision" || typ == "real" || typ == "numeric":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return strconv.FormatFloat(f, 'g', -1, 64)
		}
		return s
	case typ == "bigint" || typ == "integer" || typ == "smallint":
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return strconv.FormatInt(n, 10)
		}
		return s
	case typ == "bytea":
		return strings.ToLower(s)
	default:
		return s
	}
}

func rowHash(cols []columnInfo, row []*string) string {
	h := sha256.New()
	for i, c := range cols {
		h.Write([]byte(c.Name))
		h.Write([]byte{0x1f})
		h.Write([]byte(canonical(row[i], c.Type)))
		h.Write([]byte{0x1e})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// --- preview -----------------------------------------------------------

// Mode is a restore mode.
type Mode string

const (
	ModeMerge     Mode = "merge"
	ModeOverwrite Mode = "overwrite"
)

// TableDiff is the per-table preview classification.
type TableDiff struct {
	Table       string   `json:"table"`
	BackupRows  int      `json:"backup_rows"`
	CurrentRows int      `json:"current_rows"`
	Insert      int      `json:"insert"`       // in backup only: 新增
	Identical   int      `json:"identical"`    // same key, same content: 合并无变化
	Overwrite   int      `json:"overwrite"`    // same key, different: 覆盖
	CurrentOnly int      `json:"current_only"` // merge keeps, overwrite deletes
	Skipped     string   `json:"skipped,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	// Sample primary keys per category (capped).
	Samples map[string][]string `json:"samples,omitempty"`
}

// Preview is the restore diff plus the confirm token.
type Preview struct {
	Name          string      `json:"name"`
	Mode          Mode        `json:"mode"`
	SHA256        string      `json:"sha256"`
	SchemaVersion int         `json:"schema_version"`        // current
	BackupSchema  int         `json:"backup_schema_version"` // from backup, 0 if absent
	Tables        []TableDiff `json:"tables"`
	Warnings      []string    `json:"warnings,omitempty"`
	Token         string      `json:"token"`
	ExpiresAt     time.Time   `json:"expires_at"`
}

type previewToken struct {
	name    string
	mode    Mode
	sha256  string
	expires time.Time
}

const sampleCap = 10

// PreviewRestore classifies every backed-up row against the live
// database and issues a single-use confirm token bound to the file
// hash and mode. Nothing is written.
func (s *Service) PreviewRestore(ctx context.Context, name string, mode Mode) (Preview, error) {
	if mode != ModeMerge && mode != ModeOverwrite {
		return Preview{}, errors.New("mode must be merge or overwrite")
	}
	path, err := s.path(name)
	if err != nil {
		return Preview{}, err
	}
	sum, _, err := hashFile(path)
	if err != nil {
		return Preview{}, err
	}
	tables, err := s.introspect(ctx)
	if err != nil {
		return Preview{}, err
	}

	// Pass 1: hash backup rows by primary key.
	type backupTable struct {
		cols   []columnInfo // common columns, backup order
		rawIdx []int        // index into the COPY row per common col
		rows   map[string]string
		count  int
		diff   *TableDiff
	}
	backup := map[string]*backupTable{}
	var order []string
	backupSchema := 0
	err = parseCopy(path, func(block copyBlock, row []*string) error {
		bt, ok := backup[block.Table]
		if !ok {
			bt = &backupTable{rows: map[string]string{},
				diff: &TableDiff{Table: block.Table, Samples: map[string][]string{}}}
			backup[block.Table] = bt
			order = append(order, block.Table)
			cur, exists := tables[block.Table]
			if reason, skip := skippedOnRestore[block.Table]; skip {
				bt.diff.Skipped = reason
			} else if !exists {
				bt.diff.Skipped = "table does not exist in current schema"
				bt.diff.Warnings = append(bt.diff.Warnings,
					"restore will refuse: unknown table "+block.Table)
			} else {
				for i, colName := range block.Columns {
					if c, ok := cur.column(colName); ok && !c.Generated {
						bt.cols = append(bt.cols, c)
						bt.rawIdx = append(bt.rawIdx, i)
					} else {
						bt.diff.Warnings = append(bt.diff.Warnings,
							"column "+colName+" not in current schema; ignored")
					}
				}
				inBackup := map[string]bool{}
				for _, c := range bt.cols {
					inBackup[c.Name] = true
				}
				for _, pk := range cur.PK {
					if !inBackup[pk] {
						bt.diff.Warnings = append(bt.diff.Warnings,
							"primary key column "+pk+" missing from backup")
					}
				}
				for _, c := range cur.Columns {
					if !inBackup[c.Name] && !c.Generated && c.NotNull && !c.HasDef && !c.Identity {
						bt.diff.Warnings = append(bt.diff.Warnings,
							"current column "+c.Name+" is NOT NULL without default and absent from backup; insert may fail")
					}
				}
			}
		}
		bt.count++
		bt.diff.BackupRows++
		if block.Table == "schema_migrations" {
			for i, c := range block.Columns {
				if c == "version" && row[i] != nil {
					if v, err := strconv.Atoi(*row[i]); err == nil && v > backupSchema {
						backupSchema = v
					}
				}
			}
		}
		if bt.diff.Skipped != "" {
			return nil
		}
		cur := tables[block.Table]
		common := make([]*string, len(bt.cols))
		for i, idx := range bt.rawIdx {
			common[i] = row[idx]
		}
		key := pkKey(cur, bt.cols, common)
		bt.rows[key] = rowHash(bt.cols, common)
		return nil
	})
	if err != nil {
		return Preview{}, err
	}
	if len(backup) == 0 {
		return Preview{}, errors.New("no COPY data found in backup file")
	}

	// Pass 2: compare against live rows.
	preview := Preview{Name: name, Mode: mode, SHA256: sum, BackupSchema: backupSchema}
	preview.SchemaVersion = s.schemaVersion(ctx)
	if backupSchema != 0 && backupSchema != preview.SchemaVersion {
		preview.Warnings = append(preview.Warnings, fmt.Sprintf(
			"backup schema v%d, current schema v%d; common columns only are compared/restored",
			backupSchema, preview.SchemaVersion))
	}
	sort.Strings(order)
	for _, tableName := range order {
		bt := backup[tableName]
		diff := bt.diff
		if diff.Skipped == "" {
			cur := tables[tableName]
			if err := s.classifyCurrent(ctx, cur, bt.cols, bt.rows, diff); err != nil {
				return Preview{}, err
			}
		}
		preview.Tables = append(preview.Tables, *diff)
	}
	// Tables in the live DB but absent from the backup are retained
	// in both modes; say so when overwriting.
	if mode == ModeOverwrite {
		for name := range tables {
			if _, ok := backup[name]; !ok {
				if _, skip := skippedOnRestore[name]; !skip {
					preview.Warnings = append(preview.Warnings,
						"table "+name+" not in backup; current rows retained")
				}
			}
		}
		sort.Strings(preview.Warnings)
	}

	token, err := randomToken()
	if err != nil {
		return Preview{}, err
	}
	preview.Token = token
	preview.ExpiresAt = s.now().Add(15 * time.Minute)
	s.tokenMu.Lock()
	// Drop expired tokens opportunistically.
	for k, t := range s.tokens {
		if s.now().After(t.expires) {
			delete(s.tokens, k)
		}
	}
	s.tokens[token] = &previewToken{name: name, mode: mode, sha256: sum, expires: preview.ExpiresAt}
	s.tokenMu.Unlock()
	return preview, nil
}

func pkKey(t *tableInfo, cols []columnInfo, row []*string) string {
	if len(t.PK) == 0 {
		// No primary key: identity is the whole row.
		return rowHash(cols, row)
	}
	byName := map[string]int{}
	for i, c := range cols {
		byName[c.Name] = i
	}
	parts := make([]string, len(t.PK))
	for i, pk := range t.PK {
		idx, ok := byName[pk]
		if !ok {
			parts[i] = "\x00missing"
			continue
		}
		c, _ := t.column(pk)
		parts[i] = canonical(row[idx], c.Type)
	}
	return strings.Join(parts, "\x1f")
}

func displayKey(key string) string {
	return strings.ReplaceAll(key, "\x1f", " / ")
}

func (s *Service) classifyCurrent(ctx context.Context, cur *tableInfo,
	cols []columnInfo, backupRows map[string]string, diff *TableDiff) error {
	sel := make([]string, len(cols))
	for i, c := range cols {
		sel[i] = quoteIdent(c.Name) + "::text"
	}
	rows, err := s.pool().Query(ctx, fmt.Sprintf(
		"SELECT %s FROM public.%s", strings.Join(sel, ", "), quoteIdent(cur.Name)))
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	addSample := func(cat, key string) {
		if len(diff.Samples[cat]) < sampleCap {
			diff.Samples[cat] = append(diff.Samples[cat], displayKey(key))
		}
	}
	for rows.Next() {
		vals := make([]*string, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		diff.CurrentRows++
		key := pkKey(cur, cols, vals)
		seen[key] = true
		bh, inBackup := backupRows[key]
		switch {
		case !inBackup:
			diff.CurrentOnly++
			addSample("current_only", key)
		case bh == rowHash(cols, vals):
			diff.Identical++
		default:
			diff.Overwrite++
			addSample("overwrite", key)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for key := range backupRows {
		if !seen[key] {
			diff.Insert++
			addSample("insert", key)
		}
	}
	return nil
}

func randomToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// --- restore -----------------------------------------------------------

// RestoreResult reports what a confirmed restore applied.
type RestoreResult struct {
	Name       string         `json:"name"`
	Mode       Mode           `json:"mode"`
	Applied    map[string]int `json:"applied"` // rows inserted/upserted per table
	Deleted    map[string]int `json:"deleted,omitempty"`
	PreBackup  string         `json:"pre_backup,omitempty"`
	FinishedAt time.Time      `json:"finished_at"`
}

// Restore applies a previously previewed restore. The token must
// match the preview (name, mode, file hash) and is single-use.
func (s *Service) Restore(ctx context.Context, name string, mode Mode, token string) (RestoreResult, error) {
	path, err := s.path(name)
	if err != nil {
		return RestoreResult{}, err
	}
	s.tokenMu.Lock()
	tok, ok := s.tokens[token]
	if ok {
		delete(s.tokens, token) // single use, even on failure
	}
	s.tokenMu.Unlock()
	if !ok || tok.name != name || tok.mode != mode {
		return RestoreResult{}, errors.New("invalid or expired preview token; run preview again")
	}
	if s.now().After(tok.expires) {
		return RestoreResult{}, errors.New("preview token expired; run preview again")
	}
	sum, _, err := hashFile(path)
	if err != nil {
		return RestoreResult{}, err
	}
	if sum != tok.sha256 {
		return RestoreResult{}, errors.New("backup file changed since preview; run preview again")
	}
	if !s.mu.TryLock() {
		return RestoreResult{}, ErrBusy
	}
	defer s.mu.Unlock()

	result := RestoreResult{Name: name, Mode: mode,
		Applied: map[string]int{}, Deleted: map[string]int{}}
	if mode == ModeOverwrite {
		pre, err := s.createLocked(ctx, "pre-restore", "")
		if err != nil {
			return RestoreResult{}, fmt.Errorf("pre-restore backup: %w", err)
		}
		result.PreBackup = pre.Name
	}
	if err := s.applyRestore(ctx, path, mode, &result); err != nil {
		return RestoreResult{}, err
	}
	result.FinishedAt = s.now()
	return result, nil
}

func (s *Service) applyRestore(ctx context.Context, path string, mode Mode, result *RestoreResult) error {
	tables, err := s.introspect(ctx)
	if err != nil {
		return err
	}
	// First pass: which tables/columns does the file carry?
	fileCols := map[string][]string{}
	if err := parseCopy(path, func(block copyBlock, row []*string) error {
		if _, ok := fileCols[block.Table]; !ok {
			fileCols[block.Table] = block.Columns
		}
		return nil
	}); err != nil {
		return err
	}
	if len(fileCols) == 0 {
		return errors.New("no COPY data found in backup file")
	}
	type plan struct {
		table  *tableInfo
		cols   []columnInfo
		rawIdx []int
	}
	plans := map[string]*plan{}
	for tableName, cols := range fileCols {
		if _, skip := skippedOnRestore[tableName]; skip {
			continue
		}
		cur, exists := tables[tableName]
		if !exists {
			return fmt.Errorf("table %s does not exist in current schema; restore refused", tableName)
		}
		p := &plan{table: cur}
		for i, colName := range cols {
			if c, ok := cur.column(colName); ok && !c.Generated {
				p.cols = append(p.cols, c)
				p.rawIdx = append(p.rawIdx, i)
			}
		}
		if len(p.cols) == 0 {
			return fmt.Errorf("table %s has no restorable columns", tableName)
		}
		plans[tableName] = p
	}
	ordered := orderTables(tables)

	tx, err := s.pool().Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); err != nil {
		return err
	}

	if mode == ModeOverwrite {
		// Sessions reference users and are never restored; clearing
		// them is both required (FK) and correct (everyone logs in
		// again against the restored user table).
		for i := len(ordered) - 1; i >= 0; i-- {
			t := ordered[i]
			if _, ok := plans[t.Name]; !ok && t.Name != "sessions" {
				continue
			}
			tag, err := tx.Exec(ctx, "DELETE FROM public."+quoteIdent(t.Name))
			if err != nil {
				return fmt.Errorf("clear %s: %w", t.Name, err)
			}
			result.Deleted[t.Name] = int(tag.RowsAffected())
		}
	}

	// Self-referencing FK columns are inserted as NULL and patched
	// after every table is in, so row order inside a table (e.g.
	// items parent/series) cannot violate the FK mid-restore.
	type patch struct {
		table string
		pk    []string
		pkVal []*string
		col   string
		val   *string
		typ   string
	}
	var patches []patch

	// Buffer rows per table in file order, flushing in batches. The
	// file order from pg_dump/builtin is parents-first; batches are
	// flushed when the table changes or the batch fills.
	var curPlan *plan
	var batch [][]*string
	flush := func() error {
		if curPlan == nil || len(batch) == 0 {
			return nil
		}
		n, err := insertBatch(ctx, tx, curPlan.table, curPlan.cols, batch, mode)
		if err != nil {
			return err
		}
		result.Applied[curPlan.table.Name] += n
		batch = batch[:0]
		return nil
	}
	err = parseCopy(path, func(block copyBlock, row []*string) error {
		p, ok := plans[block.Table]
		if !ok {
			return nil
		}
		if curPlan != p {
			if err := flush(); err != nil {
				return err
			}
			curPlan = p
		}
		common := make([]*string, len(p.cols))
		for i, idx := range p.rawIdx {
			common[i] = row[idx]
		}
		// Null out nullable self-reference columns, remember to patch.
		for i, c := range p.cols {
			if p.table.FKCols[c.Name] == p.table.Name && !c.NotNull &&
				common[i] != nil && len(p.table.PK) > 0 {
				byName := map[string]int{}
				for j, cc := range p.cols {
					byName[cc.Name] = j
				}
				pkVal := make([]*string, len(p.table.PK))
				complete := true
				for j, pk := range p.table.PK {
					idx, ok := byName[pk]
					if !ok {
						complete = false
						break
					}
					pkVal[j] = common[idx]
				}
				if complete {
					v := common[i]
					patches = append(patches, patch{
						table: p.table.Name, pk: p.table.PK, pkVal: pkVal,
						col: c.Name, val: v, typ: c.Type,
					})
					common[i] = nil
				}
			}
		}
		batch = append(batch, common)
		if len(batch)*len(p.cols) >= 20000 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}

	for _, p := range patches {
		where := make([]string, len(p.pk))
		args := []any{}
		if p.val == nil {
			args = append(args, nil)
		} else {
			args = append(args, *p.val)
		}
		t := tables[p.table]
		for i, pk := range p.pk {
			c, _ := t.column(pk)
			where[i] = fmt.Sprintf("%s = $%d::%s", quoteIdent(pk), i+2, c.Type)
			if p.pkVal[i] == nil {
				args = append(args, nil)
			} else {
				args = append(args, *p.pkVal[i])
			}
		}
		q := fmt.Sprintf("UPDATE public.%s SET %s = $1::%s WHERE %s",
			quoteIdent(p.table), quoteIdent(p.col), p.typ, strings.Join(where, " AND "))
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			return fmt.Errorf("patch %s.%s: %w", p.table, p.col, err)
		}
	}

	// Reset identity/serial sequences past the restored maxima.
	for _, t := range ordered {
		if _, ok := plans[t.Name]; !ok {
			continue
		}
		for _, c := range t.Columns {
			// Identity columns, plus serial-style integer defaults.
			// (Plain text/boolean defaults also have HasDef but no
			// sequence to reset.)
			numeric := c.Type == "bigint" || c.Type == "integer" || c.Type == "smallint"
			if !c.Identity && !(c.HasDef && numeric) {
				continue
			}
			// pg_get_serial_sequence returns NULL for plain defaults;
			// guard in SQL so non-sequence defaults are no-ops.
			q := fmt.Sprintf(`
SELECT setval(seq, COALESCE((SELECT MAX(%s) FROM public.%s), 1),
              EXISTS(SELECT 1 FROM public.%s))
FROM (SELECT pg_get_serial_sequence($1, $2) AS seq) s WHERE seq IS NOT NULL`,
				quoteIdent(c.Name), quoteIdent(t.Name), quoteIdent(t.Name))
			if _, err := tx.Exec(ctx, q, "public."+t.Name, c.Name); err != nil {
				return fmt.Errorf("reset sequence %s.%s: %w", t.Name, c.Name, err)
			}
		}
	}
	return tx.Commit(ctx)
}

func insertBatch(ctx context.Context, tx pgx.Tx, t *tableInfo,
	cols []columnInfo, batch [][]*string, mode Mode) (int, error) {
	var sb strings.Builder
	sb.WriteString("INSERT INTO public.")
	sb.WriteString(quoteIdent(t.Name))
	sb.WriteString(" (")
	sb.WriteString(quoteIdents(colNames(cols)))
	sb.WriteString(") OVERRIDING SYSTEM VALUE VALUES ")
	args := make([]any, 0, len(batch)*len(cols))
	for r, row := range batch {
		if r > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("(")
		for i, c := range cols {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "$%d::%s", len(args)+1, c.Type)
			if row[i] == nil {
				args = append(args, nil)
			} else {
				args = append(args, *row[i])
			}
		}
		sb.WriteString(")")
	}
	if mode == ModeMerge && len(t.PK) > 0 {
		pkSet := map[string]bool{}
		for _, pk := range t.PK {
			pkSet[pk] = true
		}
		var sets []string
		for _, c := range cols {
			if !pkSet[c.Name] {
				sets = append(sets, quoteIdent(c.Name)+" = EXCLUDED."+quoteIdent(c.Name))
			}
		}
		sb.WriteString(" ON CONFLICT (" + quoteIdents(t.PK) + ")")
		if len(sets) == 0 {
			sb.WriteString(" DO NOTHING")
		} else {
			sb.WriteString(" DO UPDATE SET " + strings.Join(sets, ", "))
		}
	}
	tag, err := tx.Exec(ctx, sb.String(), args...)
	if err != nil {
		return 0, fmt.Errorf("insert into %s: %w", t.Name, err)
	}
	return int(tag.RowsAffected()), nil
}
