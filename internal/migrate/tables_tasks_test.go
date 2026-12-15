package migrate_test

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/migrate"
)

// Minimal synthetic SQLite writer for a tasks+settings source db
// (the shared fixture has no tasks table; regenerating it would
// churn every other table's counts).

const synthPageSize = 4096

func synthVarint(v int64) []byte {
	if v == 0 {
		return []byte{0}
	}
	var groups []byte
	for v > 0 {
		groups = append([]byte{byte(v & 0x7f)}, groups...)
		v >>= 7
	}
	for i := 0; i < len(groups)-1; i++ {
		groups[i] |= 0x80
	}
	return groups
}

func synthRecord(vals ...any) []byte {
	var types, body []byte
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			types = append(types, synthVarint(0)...)
		case int64:
			types = append(types, synthVarint(4)...)
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], uint32(x))
			body = append(body, b[:]...)
		case string:
			types = append(types, synthVarint(int64(13+2*len(x)))...)
			body = append(body, x...)
		}
	}
	out := append([]byte{byte(1 + len(types))}, types...)
	return append(out, body...)
}

func synthCell(rowid int64, record []byte) []byte {
	out := synthVarint(int64(len(record)))
	out = append(out, synthVarint(rowid)...)
	return append(out, record...)
}

func synthLeaf(hdrOff int, cells [][]byte) []byte {
	page := make([]byte, synthPageSize)
	page[hdrOff] = 0x0D
	binary.BigEndian.PutUint16(page[hdrOff+3:], uint16(len(cells)))
	content := hdrOff + 8 + 2*len(cells)
	binary.BigEndian.PutUint16(page[hdrOff+5:], uint16(content))
	off := content
	for i, cell := range cells {
		binary.BigEndian.PutUint16(page[hdrOff+8+2*i:], uint16(off))
		copy(page[off:], cell)
		off += len(cell)
	}
	return page
}

const tasksDDL = `CREATE TABLE tasks (
    id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, watch_dir TEXT,
    target_root TEXT, strm_root TEXT, category_rules TEXT,
    enabled INTEGER DEFAULT 0, use_ai INTEGER DEFAULT 1,
    dry_run INTEGER DEFAULT 1, delete_empty_dir INTEGER DEFAULT 1,
    interval_minutes INTEGER DEFAULT 5, last_trigger_at TEXT,
    last_trigger_source TEXT, created TEXT, updated TEXT)`

func writeTasksSourceDB(t *testing.T, path string) {
	t.Helper()
	taskRow := func(id int64, name, watch, target, strm, rules string,
		enabled, dryRun int64) []byte {
		return synthCell(id, synthRecord(nil, name, watch, target, strm,
			rules, enabled, int64(1), dryRun, int64(1), int64(5),
			nil, nil, "2026-12-01T00:00:00+08:00", "2026-12-01T00:00:00+08:00"))
	}
	tasksPage := synthLeaf(0, [][]byte{
		taskRow(7, "115归档", "/CloudNAS/115open/sylink",
			"/CloudNAS/115open/媒体", "/media/115open",
			`[{"media_type":"tv","genre_id":16,"subdir":"动漫"}]`, 1, 0),
		taskRow(9, "光鸭归档", "/CloudNAS/光鸭云盘/来自：分享",
			"/media/光鸭云盘", "/media/光鸭云盘", "", 1, 1),
		taskRow(11, "坏任务", "", "/media", "", "not-json", 0, 1),
	})
	settingsPage := synthLeaf(0, [][]byte{
		synthCell(1, synthRecord("qb_archive_task_id", "7", "2026-12-01")),
		synthCell(2, synthRecord("qb_archive_enabled", "1", "2026-12-01")),
	})
	page1 := synthLeaf(100, [][]byte{
		synthCell(1, synthRecord("table", "tasks", "tasks", int64(2), tasksDDL)),
		synthCell(2, synthRecord("table", "settings", "settings", int64(3),
			"CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT, updated TEXT)")),
	})
	copy(page1, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(page1[16:], synthPageSize)
	page1[18], page1[19] = 1, 1
	page1[21], page1[22], page1[23] = 64, 32, 32
	binary.BigEndian.PutUint32(page1[24:], 1)
	binary.BigEndian.PutUint32(page1[28:], 3)
	binary.BigEndian.PutUint32(page1[40:], 1)
	binary.BigEndian.PutUint32(page1[44:], 4)
	binary.BigEndian.PutUint32(page1[56:], 1)
	binary.BigEndian.PutUint32(page1[92:], 1)
	binary.BigEndian.PutUint32(page1[96:], 3046001)

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i, page := range [][]byte{page1, tasksPage, settingsPage} {
		if _, err := f.WriteAt(page, int64(i)*synthPageSize); err != nil {
			t.Fatal(err)
		}
	}
}

func TestImportArchiveTasksOnly(t *testing.T) {
	im, st, _ := openImporter(t)
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "mymedia.db")
	writeTasksSourceDB(t, src)
	opts := migrate.Options{SourcePath: src, OnlyArchiveTasks: true}

	// Preview: 2 insert + 1 skip (empty watch_dir), no writes.
	rep, err := im.Preview(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	tr := tableRep(t, rep, "tasks")
	if tr.SourceRows != 3 || tr.Insert != 2 || tr.Skip != 1 {
		t.Fatalf("preview tasks = %+v, want rows3 insert2 skip1", tr)
	}
	var n int
	if err := st.Pool().QueryRow(ctx,
		"SELECT count(*) FROM archive_tasks").Scan(&n); err != nil || n != 0 {
		t.Fatalf("preview wrote archive_tasks: n=%d err=%v", n, err)
	}
	warned := false
	for _, w := range rep.Warnings {
		if strings.Contains(w, "默认全部禁用") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("preview warnings = %v, want disabled-by-default warning", rep.Warnings)
	}

	// The qb_archive_task_id setting only exists after a settings
	// import; simulate it to exercise the remap.
	if _, err := st.Pool().Exec(ctx,
		`INSERT INTO settings(key,value) VALUES('qb_archive_task_id','7')`); err != nil {
		t.Fatal(err)
	}
	rep, err = im.Execute(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if tr := tableRep(t, rep, "tasks"); tr.Insert != 2 || tr.Skip != 1 {
		t.Fatalf("execute tasks = %+v", tr)
	}
	type row struct {
		id      int64
		drive   string
		enabled bool
		dryRun  bool
		rules   string
	}
	rows := map[string]row{}
	dbRows, err := st.Pool().Query(ctx,
		`SELECT name,id,drive,enabled,dry_run,category_rules::text
		 FROM archive_tasks`)
	if err != nil {
		t.Fatal(err)
	}
	defer dbRows.Close()
	for dbRows.Next() {
		var name string
		var r row
		if err := dbRows.Scan(&name, &r.id, &r.drive, &r.enabled,
			&r.dryRun, &r.rules); err != nil {
			t.Fatal(err)
		}
		rows[name] = r
	}
	if err := dbRows.Err(); err != nil {
		t.Fatal(err)
	}
	p115 := rows["115归档"]
	if p115.drive != "p115" || p115.enabled || p115.dryRun {
		t.Fatalf("115 task = %+v, want drive p115, disabled, dry_run preserved false", p115)
	}
	if !strings.Contains(p115.rules, "动漫") {
		t.Fatalf("category_rules = %s", p115.rules)
	}
	gy := rows["光鸭归档"]
	if gy.drive != "guangya" || gy.enabled || !gy.dryRun {
		t.Fatalf("guangya task = %+v, want guangya/disabled/dry_run", gy)
	}
	// qb_archive_task_id remapped 7 -> new id.
	var qbTask string
	if err := st.Pool().QueryRow(ctx,
		"SELECT value FROM settings WHERE key='qb_archive_task_id'").Scan(&qbTask); err != nil {
		t.Fatal(err)
	}
	if qbTask == "7" || qbTask == "" {
		t.Fatalf("qb_archive_task_id not remapped: %q (new id %d)", qbTask, p115.id)
	}

	// Operator flips switches; re-import must not touch them and
	// must be a pure merge.
	if _, err := st.Pool().Exec(ctx,
		"UPDATE archive_tasks SET enabled=true, dry_run=false"); err != nil {
		t.Fatal(err)
	}
	rep, err = im.Execute(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if tr := tableRep(t, rep, "tasks"); tr.Insert != 0 || tr.Overwrite != 0 ||
		tr.Merge != 2 {
		t.Fatalf("rerun tasks = %+v, want merge2", tr)
	}
	var enabledCount int
	if err := st.Pool().QueryRow(ctx,
		"SELECT count(*) FROM archive_tasks WHERE enabled AND NOT dry_run").
		Scan(&enabledCount); err != nil || enabledCount != 2 {
		t.Fatalf("operator switches clobbered: enabled=%d err=%v", enabledCount, err)
	}
	// Remapped setting stable on re-run.
	var qbTask2 string
	_ = st.Pool().QueryRow(ctx,
		"SELECT value FROM settings WHERE key='qb_archive_task_id'").Scan(&qbTask2)
	if qbTask2 != qbTask {
		t.Fatalf("qb_archive_task_id drifted: %q -> %q", qbTask, qbTask2)
	}
}
