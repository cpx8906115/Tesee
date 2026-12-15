package migrate

// Minimal read-only SQLite database reader (pure Go, no CGO, no new
// dependency — the single static binary constraint rules out the
// usual drivers, and shelling out to sqlite3 is impossible in the
// scratch image).
//
// Scope: exactly what the Tesee importer needs.
//   - table b-trees (interior 0x05 / leaf 0x0D), overflow pages
//   - record serial types: NULL, integers, float64, text, blob
//   - WAL overlay: committed frames from a sibling "-wal" file are
//     applied over the base file, so a live Tesee database can be
//     read without checkpointing or modifying it. Frames with a bad
//     checksum (torn tail) stop the replay, mirroring SQLite.
//   - UTF-8 text (what Tesee writes); UTF-16le/be are decoded too.
//
// Memory model (production OOM fix): the base file is never loaded
// whole. OpenSource reads only the 100-byte header, the WAL frame
// stream and sqlite_master (table definitions); base pages are then
// fetched on demand with ReadAt through a small LRU page cache.
// Committed WAL overlay pages are retained in memory (they are the
// snapshot of uncheckpointed data; a WAL is normally checkpoint-
// bounded, and evicting them would silently resurrect stale base
// pages). Tables are scanned row by row (Source.Scan) or, for small
// tables only, materialised on demand (Source.Table, never cached);
// nothing keeps every table resident. A 284MB production source
// with ~207k ms_items rows previously materialised all tables at
// once (one map per row) and was OOM-killed (exit 137) inside the
// 768MB container, which also hosts the embedded PostgreSQL.
//
// Not supported: WITHOUT ROWID tables, index b-trees, virtual
// tables, incremental vacuum pointer-map pages (not needed to read
// table data). The source file is opened O_RDONLY and never written.
//
// A Source is not safe for concurrent use (the page cache is
// unsynchronised); the importer is single-threaded.

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"unicode/utf16"
)

// Value is one SQLite cell: nil, int64, float64, string or []byte.
type Value = any

// Row is one table row plus its rowid. Values are stored in a slice
// aligned with the table's column order, sharing one column-index
// map per table definition — the previous map-per-row layout cost
// roughly a kilobyte of map buckets per row before any cell data,
// which dominated memory on wide tables such as ms_items. A Row
// handed to a Scan callback is only guaranteed valid during the
// callback; copy out anything that must outlive it.
type Row struct {
	RowID int64
	idx   map[string]int
	vals  []Value
}

// Col returns the value of the named column, or nil when the column
// is absent (older source schema) or NULL.
func (r Row) Col(name string) Value {
	if i, ok := r.idx[name]; ok && i < len(r.vals) {
		return r.vals[i]
	}
	return nil
}

// Table is a fully materialised source table. Only materialise
// small tables (the importer streams everything via Source.Scan;
// settings is the one deliberate exception because it is sorted
// before mapping). Materialisations are never cached by Source:
// the caller owns the Table and releases it by dropping it.
type Table struct {
	Name    string
	Columns []string
	Rows    []Row
}

// tableDef is everything OpenSource retains per table: the b-tree
// root and column layout. No row data.
type tableDef struct {
	name    string
	root    uint32
	columns []string
	colIdx  map[string]int
	alias   []bool // per column: INTEGER PRIMARY KEY (value = rowid)
}

// Source is an open Tesee SQLite database: definitions plus a
// paged reader over the base file. Call Close when done.
type Source struct {
	Path string
	// WALFrames is how many committed WAL frames were overlaid.
	WALFrames int

	file   *sqliteFile
	defs   map[string]*tableDef
	names  []string // sorted table names
	closed bool
}

// TableNames returns the sorted names of all user tables.
func (s *Source) TableNames() []string {
	return append([]string{}, s.names...)
}

// HasTable reports whether the source has the named table.
func (s *Source) HasTable(name string) bool {
	_, ok := s.defs[name]
	return ok
}

// Close releases the base file handle, the WAL overlay and the page
// cache. It is idempotent; scans after Close return an error.
func (s *Source) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.file == nil {
		return nil
	}
	s.file.overlay = nil
	s.file.cache = nil
	s.file.lru = nil
	return s.file.f.Close()
}

func (s *Source) def(name string) (*tableDef, bool, error) {
	if s.closed {
		return nil, false, errors.New("sqlite: source is closed")
	}
	d, ok := s.defs[name]
	return d, ok, nil
}

// Scan streams the named table row by row in rowid order (table
// b-tree order), invoking fn per row and retaining nothing between
// rows beyond the page cache. It returns the number of rows seen
// (including a row whose fn returned an error) and whether the
// table exists; an absent table is not an error, mirroring older
// Tesee schemas that lack newer tables. fn may be called again on
// a later Scan to re-read the table from the file (ms_items is
// scanned twice: mapping pass, then parent/series wiring pass).
func (s *Source) Scan(name string, fn func(Row) error) (count int, present bool, err error) {
	d, ok, err := s.def(name)
	if err != nil || !ok {
		return 0, ok, err
	}
	var fnErr error
	err = s.file.walkTable(d.root, func(rec record) error {
		count++
		if err := fn(d.row(rec)); err != nil {
			fnErr = err
			return errStopScan
		}
		return nil
	})
	if fnErr != nil {
		return count, true, fnErr
	}
	if err != nil {
		return count, true, fmt.Errorf("table %s: %w", name, err)
	}
	return count, true, nil
}

var errStopScan = errors.New("sqlite: scan stopped by callback")

// Table materialises the named table on demand (nil, nil when
// absent). The result is not cached: each call re-reads the table,
// and the caller releases it by dropping the reference. Prefer
// Scan for anything that can grow (ms_items, ledgers, caches).
func (s *Source) Table(name string) (*Table, error) {
	d, ok, err := s.def(name)
	if err != nil || !ok {
		return nil, err
	}
	t := &Table{Name: name, Columns: append([]string{}, d.columns...)}
	_, _, err = s.Scan(name, func(r Row) error {
		t.Rows = append(t.Rows, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// RowCount counts a table's rows by summing leaf cell counts,
// without parsing any record. It exists so skipped tables can be
// accounted for in the report without materialising them — some
// skipped tables (ms_item_people, ms_media_streams, logs) are
// among the largest in the source.
func (s *Source) RowCount(name string) (count int, present bool, err error) {
	d, ok, err := s.def(name)
	if err != nil || !ok {
		return 0, ok, err
	}
	n, err := s.file.countTable(d.root)
	if err != nil {
		return 0, true, fmt.Errorf("table %s: %w", name, err)
	}
	return n, true, nil
}

// row converts a raw record to a Row aligned with the definition.
func (d *tableDef) row(rec record) Row {
	vals := make([]Value, len(d.columns))
	for i := range d.columns {
		var v Value
		if i < len(rec.values) {
			v = rec.values[i]
		}
		// INTEGER PRIMARY KEY columns are stored as NULL in the
		// record; the value is the rowid.
		if v == nil && i < len(rec.values) && d.alias[i] {
			v = rec.rowid
		}
		vals[i] = v
	}
	return Row{RowID: rec.rowid, idx: d.colIdx, vals: vals}
}

// pageCacheBytes bounds the base-page LRU. B-tree scans are mostly
// sequential (leaves in rowid order, overflow chains forward), so
// a few megabytes keep interior pages hot without pinning the file.
const pageCacheBytes = 4 << 20

type pageEntry struct {
	pgno uint32
	data []byte
}

type sqliteFile struct {
	f        *os.File // base database, O_RDONLY, read via ReadAt
	size     int64
	pageSize int
	reserved int // reserved bytes per page (usually 0)
	encoding int // 1=utf8 2=utf16le 3=utf16be
	dbPages  uint32
	overlay  map[uint32][]byte // committed WAL pages, retained
	cache    map[uint32]*list.Element
	lru      *list.List // front = most recently used, of pageEntry
	cacheCap int        // max cached base pages
}

// page returns page n (1-based): the WAL overlay copy when one was
// committed, otherwise a base page fetched with ReadAt through the
// LRU cache. Returned slices stay valid after eviction (each load
// allocates its own buffer; eviction only drops the cache's
// reference), so a b-tree walk may hold a parent page while
// recursing into children that evict it.
func (f *sqliteFile) page(n uint32) ([]byte, error) {
	if n == 0 {
		return nil, fmt.Errorf("sqlite: page %d out of range", n)
	}
	if p, ok := f.overlay[n]; ok {
		return p, nil
	}
	if el, ok := f.cache[n]; ok {
		f.lru.MoveToFront(el)
		return el.Value.(pageEntry).data, nil
	}
	off := int64(n-1) * int64(f.pageSize)
	if off+int64(f.pageSize) > f.size {
		return nil, fmt.Errorf("sqlite: page %d out of range", n)
	}
	buf := make([]byte, f.pageSize)
	if _, err := f.f.ReadAt(buf, off); err != nil {
		return nil, fmt.Errorf("sqlite: read page %d: %w", n, err)
	}
	el := f.lru.PushFront(pageEntry{pgno: n, data: buf})
	f.cache[n] = el
	for f.lru.Len() > f.cacheCap {
		back := f.lru.Back()
		delete(f.cache, back.Value.(pageEntry).pgno)
		f.lru.Remove(back)
	}
	return buf, nil
}

// OpenSource opens path (and path+"-wal" when present) read-only
// and parses only the header, the WAL overlay and the table
// definitions from sqlite_master. No table rows are read; use
// Scan/Table/RowCount per table and Close when done.
func OpenSource(path string) (*Source, error) {
	fh, err := os.Open(path) // O_RDONLY; never written
	if err != nil {
		return nil, fmt.Errorf("open source db: %w", err)
	}
	src, err := openSource(path, fh)
	if err != nil {
		fh.Close()
		return nil, err
	}
	return src, nil
}

func openSource(path string, fh *os.File) (*Source, error) {
	st, err := fh.Stat()
	if err != nil {
		return nil, fmt.Errorf("open source db: %w", err)
	}
	if st.Size() < 100 {
		return nil, fmt.Errorf("open source db: %s is not a SQLite database", path)
	}
	hdr := make([]byte, 100)
	if _, err := fh.ReadAt(hdr, 0); err != nil {
		return nil, fmt.Errorf("open source db: %w", err)
	}
	if string(hdr[:16]) != "SQLite format 3\x00" {
		return nil, fmt.Errorf("open source db: %s is not a SQLite database", path)
	}
	f := &sqliteFile{f: fh, size: st.Size()}
	f.pageSize = int(binary.BigEndian.Uint16(hdr[16:18]))
	if f.pageSize == 1 {
		f.pageSize = 65536
	}
	if f.pageSize < 512 || f.pageSize&(f.pageSize-1) != 0 {
		return nil, fmt.Errorf("sqlite: bad page size %d", f.pageSize)
	}
	f.reserved = int(hdr[20])
	f.encoding = int(binary.BigEndian.Uint32(hdr[56:60]))
	f.dbPages = binary.BigEndian.Uint32(hdr[28:32])
	f.cache = map[uint32]*list.Element{}
	f.lru = list.New()
	f.cacheCap = pageCacheBytes / f.pageSize
	if f.cacheCap < 16 {
		f.cacheCap = 16
	}
	if f.cacheCap > 512 {
		f.cacheCap = 512
	}

	src := &Source{Path: path, file: f, defs: map[string]*tableDef{}}
	if wf, err := os.Open(path + "-wal"); err == nil {
		n, err := f.applyWAL(wf)
		wf.Close()
		if err != nil {
			return nil, err
		}
		src.WALFrames = n
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("open source wal: %w", err)
	}

	// sqlite_master is the table b-tree rooted at page 1. Only its
	// definitions are retained; each table's rows stay on disk
	// until scanned.
	type rawDef struct {
		name string
		root uint32
		sql  string
	}
	var raw []rawDef
	err = f.walkTable(1, func(rec record) error {
		// type, name, tbl_name, rootpage, sql
		if len(rec.values) < 5 || asString(rec.values[0]) != "table" {
			return nil
		}
		name := asString(rec.values[1])
		if strings.HasPrefix(name, "sqlite_") {
			return nil
		}
		root := asInt(rec.values[3])
		if root <= 0 {
			return nil // virtual table: no b-tree
		}
		raw = append(raw, rawDef{name, uint32(root), asString(rec.values[4])})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite_master: %w", err)
	}
	for _, d := range raw {
		cols, err := parseColumns(d.sql)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", d.name, err)
		}
		def := &tableDef{
			name: d.name, root: d.root, columns: cols,
			colIdx: make(map[string]int, len(cols)),
			alias:  make([]bool, len(cols)),
		}
		for i, c := range cols {
			def.colIdx[c] = i
			def.alias[i] = isRowIDAlias(d.sql, c)
		}
		if _, dup := src.defs[d.name]; !dup {
			src.names = append(src.names, d.name)
		}
		src.defs[d.name] = def
	}
	sort.Strings(src.names)
	return src, nil
}

// applyWAL streams the WAL file frame by frame (never loading it
// whole) and overlays committed frames. Returns frames applied.
// Overlay pages are retained for the life of the Source; pending
// frames of an uncommitted/torn tail transaction are dropped.
func (f *sqliteFile) applyWAL(wf *os.File) (int, error) {
	st, err := wf.Stat()
	if err != nil {
		return 0, fmt.Errorf("sqlite: stat WAL: %w", err)
	}
	if st.Size() < 32 {
		return 0, nil // empty/partial header: nothing committed
	}
	hdr := make([]byte, 32)
	if _, err := wf.ReadAt(hdr, 0); err != nil {
		return 0, fmt.Errorf("sqlite: read WAL header: %w", err)
	}
	magic := binary.BigEndian.Uint32(hdr[0:4])
	if magic != 0x377f0682 && magic != 0x377f0683 {
		return 0, fmt.Errorf("sqlite: bad WAL magic")
	}
	bigEndianChecksum := magic&1 == 1
	pageSize := int(binary.BigEndian.Uint32(hdr[8:12]))
	if pageSize != f.pageSize {
		return 0, fmt.Errorf("sqlite: WAL page size %d != db %d", pageSize, f.pageSize)
	}
	salt1 := binary.BigEndian.Uint32(hdr[16:20])
	salt2 := binary.BigEndian.Uint32(hdr[20:24])
	// Verify header checksum over the first 24 bytes.
	s1, s2 := walChecksum(hdr[:24], 0, 0, bigEndianChecksum)
	if s1 != binary.BigEndian.Uint32(hdr[24:28]) || s2 != binary.BigEndian.Uint32(hdr[28:32]) {
		return 0, fmt.Errorf("sqlite: WAL header checksum mismatch")
	}
	frameSize := int64(24 + pageSize)
	// Collect frames of the current transaction; only publish them
	// to the overlay when a commit frame (db size != 0) is seen, so
	// a torn/uncommitted tail is ignored exactly like SQLite
	// recovery. Frame buffers move into the overlay without copying.
	// Only the latest frame per page in the transaction is kept;
	// earlier versions of the same page are dropped as they are
	// superseded instead of being retained until commit.
	pending := map[uint32][]byte{}
	pendingFrames := 0
	applied := 0
	frameHdr := make([]byte, 24)
	for off := int64(32); off+frameSize <= st.Size(); off += frameSize {
		if _, err := wf.ReadAt(frameHdr, off); err != nil {
			return 0, fmt.Errorf("sqlite: read WAL frame: %w", err)
		}
		if binary.BigEndian.Uint32(frameHdr[8:12]) != salt1 ||
			binary.BigEndian.Uint32(frameHdr[12:16]) != salt2 {
			break // stale frame from an older WAL generation
		}
		data := make([]byte, pageSize)
		if _, err := wf.ReadAt(data, off+24); err != nil {
			return 0, fmt.Errorf("sqlite: read WAL frame: %w", err)
		}
		s1, s2 = walChecksum(frameHdr[:8], s1, s2, bigEndianChecksum)
		s1, s2 = walChecksum(data, s1, s2, bigEndianChecksum)
		if s1 != binary.BigEndian.Uint32(frameHdr[16:20]) ||
			s2 != binary.BigEndian.Uint32(frameHdr[20:24]) {
			break // torn frame: stop replay here
		}
		pgno := binary.BigEndian.Uint32(frameHdr[0:4])
		commitSize := binary.BigEndian.Uint32(frameHdr[4:8])
		pending[pgno] = data
		pendingFrames++
		if commitSize != 0 {
			if f.overlay == nil {
				f.overlay = map[uint32][]byte{}
			}
			for pgno, data := range pending {
				f.overlay[pgno] = data
			}
			applied += pendingFrames
			pending = map[uint32][]byte{}
			pendingFrames = 0
			f.dbPages = commitSize
		}
	}
	return applied, nil
}

func walChecksum(data []byte, s1, s2 uint32, bigEndian bool) (uint32, uint32) {
	for i := 0; i+8 <= len(data); i += 8 {
		var x, y uint32
		if bigEndian {
			x = binary.BigEndian.Uint32(data[i:])
			y = binary.BigEndian.Uint32(data[i+4:])
		} else {
			x = binary.LittleEndian.Uint32(data[i:])
			y = binary.LittleEndian.Uint32(data[i+4:])
		}
		s1 += x + s2
		s2 += y + s1
	}
	return s1, s2
}

type record struct {
	rowid  int64
	values []Value
}

// walkTable streams a table b-tree's records to fn in rowid order,
// retaining nothing between records.
func (f *sqliteFile) walkTable(root uint32, fn func(record) error) error {
	return f.walkPages(root, func(page []byte, hdrOff, nCells int) error {
		cellPtrOff := hdrOff + 8
		for i := 0; i < nCells; i++ {
			ptr := int(binary.BigEndian.Uint16(page[cellPtrOff+2*i : cellPtrOff+2*i+2]))
			if ptr >= len(page) {
				return fmt.Errorf("sqlite: cell pointer out of range")
			}
			rec, err := f.parseLeafCell(page[ptr:])
			if err != nil {
				return err
			}
			if err := fn(rec); err != nil {
				return err
			}
		}
		return nil
	})
}

// countTable counts leaf cells without parsing records.
func (f *sqliteFile) countTable(root uint32) (int, error) {
	n := 0
	err := f.walkPages(root, func(_ []byte, _, nCells int) error {
		n += nCells
		return nil
	})
	return n, err
}

// walkPages visits each leaf page of a table b-tree in rowid order.
// Interior pages are recursed into in cell order, then the right
// pointer. The visited page slice remains valid for the call even
// if the cache evicts it (see sqliteFile.page).
func (f *sqliteFile) walkPages(root uint32, visit func(page []byte, hdrOff, nCells int) error) error {
	var walk func(pgno uint32, depth int) error
	walk = func(pgno uint32, depth int) error {
		if depth > 64 {
			return fmt.Errorf("sqlite: b-tree too deep (corrupt?)")
		}
		page, err := f.page(pgno)
		if err != nil {
			return err
		}
		hdrOff := 0
		if pgno == 1 {
			hdrOff = 100 // database header precedes the page-1 b-tree header
		}
		if len(page) < hdrOff+8 {
			return fmt.Errorf("sqlite: short page %d", pgno)
		}
		typ := page[hdrOff]
		nCells := int(binary.BigEndian.Uint16(page[hdrOff+3 : hdrOff+5]))
		cellPtrOff := hdrOff + 8
		if typ == 0x05 {
			cellPtrOff = hdrOff + 12
		} else if typ != 0x0D {
			return fmt.Errorf("sqlite: page %d type %#x is not a table b-tree page", pgno, typ)
		}
		if cellPtrOff+2*nCells > len(page) {
			return fmt.Errorf("sqlite: cell pointer array out of range on page %d", pgno)
		}
		if typ == 0x0D {
			return visit(page, hdrOff, nCells)
		}
		for i := 0; i < nCells; i++ {
			ptr := int(binary.BigEndian.Uint16(page[cellPtrOff+2*i : cellPtrOff+2*i+2]))
			if ptr+4 > len(page) {
				return fmt.Errorf("sqlite: cell pointer out of range on page %d", pgno)
			}
			child := binary.BigEndian.Uint32(page[ptr : ptr+4])
			if err := walk(child, depth+1); err != nil {
				return err
			}
		}
		right := binary.BigEndian.Uint32(page[hdrOff+8 : hdrOff+12])
		return walk(right, depth+1)
	}
	return walk(root, 0)
}

func (f *sqliteFile) parseLeafCell(cell []byte) (record, error) {
	payloadLen, n := readVarint(cell)
	if n == 0 {
		return record{}, fmt.Errorf("sqlite: bad payload length varint")
	}
	cell = cell[n:]
	rowid, n := readVarint(cell)
	if n == 0 {
		return record{}, fmt.Errorf("sqlite: bad rowid varint")
	}
	cell = cell[n:]

	usable := f.pageSize - f.reserved
	payload := cell
	if int64(payloadLen) > int64(usable-35) {
		// Overflow: only a prefix is local (SQLite file format spec).
		m := ((usable - 12) * 32 / 255) - 23
		k := m + (int(payloadLen)-m)%(usable-4)
		local := m
		if k <= usable-35 {
			local = k
		}
		if len(cell) < local+4 {
			return record{}, fmt.Errorf("sqlite: truncated overflow cell")
		}
		buf := make([]byte, 0, payloadLen)
		buf = append(buf, cell[:local]...)
		next := binary.BigEndian.Uint32(cell[local : local+4])
		for next != 0 && int64(len(buf)) < payloadLen {
			op, err := f.page(next)
			if err != nil {
				return record{}, err
			}
			next = binary.BigEndian.Uint32(op[:4])
			chunk := op[4:usable]
			if remain := int64(payloadLen) - int64(len(buf)); int64(len(chunk)) > remain {
				chunk = chunk[:remain]
			}
			buf = append(buf, chunk...)
		}
		if int64(len(buf)) != payloadLen {
			return record{}, fmt.Errorf("sqlite: overflow payload %d bytes, want %d", len(buf), payloadLen)
		}
		payload = buf
	} else {
		if int64(len(cell)) < payloadLen {
			return record{}, fmt.Errorf("sqlite: truncated cell")
		}
		payload = cell[:payloadLen]
	}
	values, err := f.parseRecord(payload)
	if err != nil {
		return record{}, err
	}
	return record{rowid: rowid, values: values}, nil
}

func (f *sqliteFile) parseRecord(payload []byte) ([]Value, error) {
	hdrLen, n := readVarint(payload)
	if n == 0 || int64(len(payload)) < hdrLen {
		return nil, fmt.Errorf("sqlite: bad record header")
	}
	hdr := payload[n:hdrLen]
	body := payload[hdrLen:]
	var types []int64
	for len(hdr) > 0 {
		t, m := readVarint(hdr)
		if m == 0 {
			return nil, fmt.Errorf("sqlite: bad serial type")
		}
		types = append(types, t)
		hdr = hdr[m:]
	}
	values := make([]Value, 0, len(types))
	for _, t := range types {
		size := serialSize(t)
		if size < 0 || len(body) < size {
			return nil, fmt.Errorf("sqlite: record body truncated (serial %d)", t)
		}
		raw := body[:size]
		body = body[size:]
		switch {
		case t == 0:
			values = append(values, nil)
		case t >= 1 && t <= 6:
			var v int64
			for _, b := range raw {
				v = v<<8 | int64(b)
			}
			// sign-extend
			if size > 0 && raw[0]&0x80 != 0 {
				v |= -1 << (8 * size)
			}
			values = append(values, v)
		case t == 7:
			values = append(values, math.Float64frombits(binary.BigEndian.Uint64(raw)))
		case t == 8:
			values = append(values, int64(0))
		case t == 9:
			values = append(values, int64(1))
		case t >= 13 && t%2 == 1:
			values = append(values, f.decodeText(raw))
		case t >= 12 && t%2 == 0:
			cp := make([]byte, len(raw))
			copy(cp, raw)
			values = append(values, cp)
		default:
			return nil, fmt.Errorf("sqlite: reserved serial type %d", t)
		}
	}
	return values, nil
}

func serialSize(t int64) int {
	switch {
	case t == 0, t == 8, t == 9:
		return 0
	case t == 1:
		return 1
	case t == 2:
		return 2
	case t == 3:
		return 3
	case t == 4:
		return 4
	case t == 5:
		return 6
	case t == 6, t == 7:
		return 8
	case t >= 12:
		return int((t - 12) / 2)
	}
	return -1
}

func (f *sqliteFile) decodeText(raw []byte) string {
	switch f.encoding {
	case 2, 3:
		u := make([]uint16, 0, len(raw)/2)
		for i := 0; i+2 <= len(raw); i += 2 {
			if f.encoding == 2 {
				u = append(u, binary.LittleEndian.Uint16(raw[i:]))
			} else {
				u = append(u, binary.BigEndian.Uint16(raw[i:]))
			}
		}
		return string(utf16.Decode(u))
	default:
		return string(raw)
	}
}

func readVarint(b []byte) (int64, int) {
	var v int64
	for i := 0; i < 9 && i < len(b); i++ {
		if i == 8 {
			v = v<<8 | int64(b[i])
			return v, 9
		}
		v = v<<7 | int64(b[i]&0x7f)
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}
	return 0, 0
}

// parseColumns extracts column names from a CREATE TABLE statement in
// declaration order (the record layout order). Table-level
// constraints are skipped. Generated columns are not expected in
// Tesee; if present they would appear in the record too (stored) or
// not (virtual) — virtual ones would misalign, so reject them loudly.
func parseColumns(sql string) ([]string, error) {
	open := strings.Index(sql, "(")
	if open < 0 {
		return nil, fmt.Errorf("cannot parse CREATE TABLE")
	}
	// Find matching close paren.
	depth := 0
	end := -1
	for i := open; i < len(sql); i++ {
		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("cannot parse CREATE TABLE")
	}
	body := sql[open+1 : end]
	var cols []string
	for _, part := range splitTopLevel(body) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, rest := firstToken(part)
		switch strings.ToUpper(name) {
		case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
			continue
		}
		if strings.Contains(strings.ToUpper(rest), "GENERATED ALWAYS") &&
			!strings.Contains(strings.ToUpper(rest), "STORED") {
			return nil, fmt.Errorf("virtual generated column %s unsupported", name)
		}
		cols = append(cols, name)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("no columns parsed")
	}
	return cols, nil
}

func splitTopLevel(s string) []string {
	var parts []string
	depth := 0
	start := 0
	inStr := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr != 0 {
			if c == inStr {
				inStr = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			inStr = c
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func firstToken(s string) (string, string) {
	s = strings.TrimSpace(s)
	if len(s) > 0 && (s[0] == '"' || s[0] == '`' || s[0] == '[') {
		closeCh := s[0]
		if closeCh == '[' {
			closeCh = ']'
		}
		if i := strings.IndexByte(s[1:], closeCh); i >= 0 {
			return s[1 : 1+i], strings.TrimSpace(s[1+i+1:])
		}
	}
	i := strings.IndexAny(s, " \t\r\n(")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i:])
}

// isRowIDAlias reports whether column col is declared
// "INTEGER PRIMARY KEY" (possibly AUTOINCREMENT) in the DDL.
func isRowIDAlias(sql, col string) bool {
	open := strings.Index(sql, "(")
	if open < 0 {
		return false
	}
	for _, part := range splitTopLevel(sql[open+1:]) {
		name, rest := firstToken(strings.TrimSpace(part))
		if !strings.EqualFold(name, col) {
			continue
		}
		up := strings.ToUpper(rest)
		return strings.HasPrefix(up, "INTEGER") && strings.Contains(up, "PRIMARY KEY")
	}
	return false
}

func asString(v Value) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	}
	return ""
}

func asInt(v Value) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
