package migrate

// Memory regression test for the production importer OOM: a
// 284MB source with ~207k ms_items rows was OOM-killed (exit 137)
// in the 768MB container because OpenSource loaded the whole file
// and materialised every table (one map per row) at once.
//
// Rather than committing a multi-megabyte binary fixture, this
// test synthesises a valid SQLite file at run time (page size
// 4096, two-level interior b-tree, ~12MB of text payload in one
// table — scaled down from production but with the same shape:
// payload >> page cache) and asserts that open + RowCount + two
// full scans retain only a bounded heap: the LRU page cache
// (<=4MB, here 512 pages = 2MB) plus table definitions. The old
// model retained the file bytes plus every row, which would blow
// the threshold below several times over.

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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

// synthRecord encodes nil / int64 (4-byte serial) / string values.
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
	hdrLen := 1 + len(types) // header-length varint itself is 1 byte here
	out := append([]byte{byte(hdrLen)}, types...)
	return append(out, body...)
}

func synthCell(rowid int64, record []byte) []byte {
	out := synthVarint(int64(len(record)))
	out = append(out, synthVarint(rowid)...)
	return append(out, record...)
}

// synthLeafPage builds a leaf page (header at hdrOff, 100 for
// page 1) holding cells sequentially after the pointer array.
func synthLeafPage(t *testing.T, hdrOff int, cells [][]byte) []byte {
	t.Helper()
	page := make([]byte, synthPageSize)
	page[hdrOff] = 0x0D
	binary.BigEndian.PutUint16(page[hdrOff+3:], uint16(len(cells)))
	content := hdrOff + 8 + 2*len(cells)
	binary.BigEndian.PutUint16(page[hdrOff+5:], uint16(content))
	off := content
	for i, cell := range cells {
		if off+len(cell) > synthPageSize {
			t.Fatalf("synthetic leaf overflow: %d cells", len(cells))
		}
		binary.BigEndian.PutUint16(page[hdrOff+8+2*i:], uint16(off))
		copy(page[off:], cell)
		off += len(cell)
	}
	return page
}

type synthChild struct {
	pgno     uint32
	maxRowID int64
}

func synthInteriorPage(t *testing.T, children []synthChild) []byte {
	t.Helper()
	page := make([]byte, synthPageSize)
	page[0] = 0x05
	cells := children[:len(children)-1] // last child is the right pointer
	binary.BigEndian.PutUint16(page[3:], uint16(len(cells)))
	binary.BigEndian.PutUint32(page[8:], children[len(children)-1].pgno)
	content := 12 + 2*len(cells)
	binary.BigEndian.PutUint16(page[5:], uint16(content))
	off := content
	for i, ch := range cells {
		cell := make([]byte, 4)
		binary.BigEndian.PutUint32(cell, ch.pgno)
		cell = append(cell, synthVarint(ch.maxRowID)...)
		if off+len(cell) > synthPageSize {
			t.Fatalf("synthetic interior overflow: %d children", len(children))
		}
		binary.BigEndian.PutUint16(page[12+2*i:], uint16(off))
		copy(page[off:], cell)
		off += len(cell)
	}
	return page
}

// writeSynthDB writes a database with a small "meta" table and a
// "big" table of rows x payloadLen text payload, streaming pages
// to disk so the builder itself retains almost nothing (the heap
// baseline in the test must not include the fixture).
func writeSynthDB(t *testing.T, path string, rows, payloadLen int) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	next := uint32(2) // page 1 reserved for header + sqlite_master
	writePage := func(pgno uint32, page []byte) {
		if _, err := f.WriteAt(page, int64(pgno-1)*synthPageSize); err != nil {
			t.Fatal(err)
		}
	}

	metaRoot := next
	next++
	writePage(metaRoot, synthLeafPage(t, 0, [][]byte{
		synthCell(1, synthRecord(nil, "a")),
		synthCell(2, synthRecord(nil, "b")),
	}))

	// Big-table leaves, packed until the next cell would not fit.
	var children []synthChild
	var cells [][]byte
	cellsBytes := 0
	flushLeaf := func(maxRowID int64) {
		if len(cells) == 0 {
			return
		}
		writePage(next, synthLeafPage(t, 0, cells))
		children = append(children, synthChild{pgno: next, maxRowID: maxRowID})
		next++
		cells, cellsBytes = nil, 0
	}
	payload := strings.Repeat("x", payloadLen)
	for i := 1; i <= rows; i++ {
		cell := synthCell(int64(i), synthRecord(nil, payload, int64(i)))
		if len(cells) > 0 && 8+2*(len(cells)+1)+cellsBytes+len(cell) > synthPageSize {
			flushLeaf(int64(i - 1))
		}
		cells = append(cells, cell)
		cellsBytes += len(cell)
	}
	flushLeaf(int64(rows))

	// Interior levels until a single root remains.
	for len(children) > 1 {
		groups := (len(children) + 399) / 400
		per := (len(children) + groups - 1) / groups
		var level []synthChild
		for start := 0; start < len(children); start += per {
			end := start + per
			if end > len(children) {
				end = len(children)
			}
			group := children[start:end]
			writePage(next, synthInteriorPage(t, group))
			level = append(level, synthChild{
				pgno: next, maxRowID: group[len(group)-1].maxRowID,
			})
			next++
		}
		children = level
	}
	bigRoot := children[0].pgno

	// Page 1: database header + sqlite_master leaf.
	page1 := synthLeafPage(t, 100, [][]byte{
		synthCell(1, synthRecord("table", "meta", "meta", int64(metaRoot),
			"CREATE TABLE meta (id INTEGER PRIMARY KEY, note TEXT)")),
		synthCell(2, synthRecord("table", "big", "big", int64(bigRoot),
			"CREATE TABLE big (id INTEGER PRIMARY KEY, payload TEXT, n INTEGER)")),
	})
	copy(page1, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(page1[16:], synthPageSize)
	page1[18], page1[19] = 1, 1 // file format write/read versions
	page1[21], page1[22], page1[23] = 64, 32, 32
	binary.BigEndian.PutUint32(page1[24:], 1)       // change counter
	binary.BigEndian.PutUint32(page1[28:], next-1)  // database size in pages
	binary.BigEndian.PutUint32(page1[40:], 1)       // schema cookie
	binary.BigEndian.PutUint32(page1[44:], 4)       // schema format
	binary.BigEndian.PutUint32(page1[56:], 1)       // UTF-8
	binary.BigEndian.PutUint32(page1[92:], 1)       // version-valid-for
	binary.BigEndian.PutUint32(page1[96:], 3046001) // SQLite version
	writePage(1, page1)
}

func TestOpenSourceLargeTableMemoryBounded(t *testing.T) {
	const rows, payloadLen = 12000, 1000 // ~12MB payload, ~3000 leaf pages
	path := filepath.Join(t.TempDir(), "big.db")
	writeSynthDB(t, path, rows, payloadLen)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() < 10<<20 {
		t.Fatalf("synthetic db = %d bytes, want >10MB", st.Size())
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	src, err := OpenSource(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := src.file.cacheCap * src.file.pageSize; got > pageCacheBytes {
		t.Fatalf("page cache bound = %d bytes, want <= %d", got, pageCacheBytes)
	}
	if len(src.file.overlay) != 0 {
		t.Fatalf("overlay without WAL = %d pages", len(src.file.overlay))
	}
	if n, present, err := src.RowCount("big"); err != nil || !present || n != rows {
		t.Fatalf("RowCount(big) = %d present=%v err=%v, want %d", n, present, err, rows)
	}
	// Two full scans: the second re-reads pages evicted from the
	// small LRU during the first (~3000 leaves vs 512 cached).
	for pass := 0; pass < 2; pass++ {
		var prev, payloadBytes int64
		count, present, err := src.Scan("big", func(r Row) error {
			if r.RowID <= prev {
				t.Fatalf("pass %d: rowid %d after %d, want ascending", pass, r.RowID, prev)
			}
			prev = r.RowID
			if id, _ := r.Col("id").(int64); id != r.RowID {
				t.Fatalf("pass %d: id alias = %v, want %d", pass, r.Col("id"), r.RowID)
			}
			if n, _ := r.Col("n").(int64); n != r.RowID {
				t.Fatalf("pass %d: n = %v, want %d", pass, r.Col("n"), r.RowID)
			}
			payloadBytes += int64(len(r.Col("payload").(string)))
			return nil
		})
		if err != nil || !present || count != rows || payloadBytes != rows*payloadLen {
			t.Fatalf("pass %d: count=%d present=%v payload=%d err=%v",
				pass, count, present, payloadBytes, err)
		}
	}
	if _, present, err := src.Scan("absent", func(Row) error { return nil }); err != nil || present {
		t.Fatalf("Scan(absent) present=%v err=%v", present, err)
	}
	meta, err := src.Table("meta")
	if err != nil || meta == nil || len(meta.Rows) != 2 {
		t.Fatalf("Table(meta) = %+v, %v", meta, err)
	}
	// A callback error stops the scan and is returned unwrapped,
	// with count including the row that failed.
	stop := errors.New("stop")
	if n, present, err := src.Scan("meta", func(Row) error { return stop }); n != 1 || !present || !errors.Is(err, stop) {
		t.Fatalf("Scan callback error = count %d present=%v err=%v", n, present, err)
	}
	if len(src.file.cache) > src.file.cacheCap {
		t.Fatalf("cached pages = %d, cap %d", len(src.file.cache), src.file.cacheCap)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("file=%d payload=%d heap delta=%d cached pages=%d/%d",
		st.Size(), rows*payloadLen, delta, len(src.file.cache), src.file.cacheCap)
	// Retained heap must stay well under the payload size: page
	// cache (2MB here) + definitions + LRU overhead. Materialising
	// the table (old model) retains the 12MB payload plus a map
	// per row on top of the whole file image.
	if delta > 6<<20 {
		t.Fatalf("heap delta = %d bytes, want <= %d (streaming regression?)",
			delta, 6<<20)
	}

	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, _, err := src.Scan("big", func(Row) error { return nil }); err == nil {
		t.Fatal("Scan after Close must fail")
	}
}

func TestOpenSourceRejectsNonDatabase(t *testing.T) {
	dir := t.TempDir()
	if _, err := OpenSource(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("missing file must fail")
	}
	bad := filepath.Join(dir, "bad.db")
	if err := os.WriteFile(bad, []byte(strings.Repeat("nope", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSource(bad); err == nil {
		t.Fatal("non-SQLite file must fail")
	}
}
