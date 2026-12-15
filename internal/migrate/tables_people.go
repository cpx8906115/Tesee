package migrate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// People / media streams / external subtitles (schema v9).
//
// Source shapes (Tesee):
//   - people are ms_items rows type='person' (library_id NULL),
//     linked to works by ms_item_people(item_id, person_id, role,
//     kind, sort_order) — 313,127 links in production. Person rows
//     are imported inside importItems' single ms_items pass (no
//     third scan of the giant table) into the dedicated people
//     table and counted under their own report line
//     "ms_items(person) -> people"; the ms_items line excludes
//     them, so totals never double-count a source row.
//   - ms_media_streams(item_id PK, streams_json, size_bytes,
//     container, bitrate, probed_at, source, updated_at) — 51,947
//     rows, including source='probe_failed' markers with '[]'
//     streams, which are imported as-is so the probe retry
//     cadence survives cutover.
//   - ms_subtitles(id, item_id, path, language, codec, index_no),
//     UNIQUE(item_id, path).
//
// Identity / idempotency: people resolve by import_id_map
// ("ms_items_person", kept apart from "ms_items" so a person id
// can never be mistaken for an item id) and then by tmdb_id;
// links/streams/subtitles have natural primary/unique keys and
// need no id map. Like the rest of the importer nothing is
// deleted: a link whose role changed in Tesee imports as a new
// link and the stale one remains until a rescan replaces the
// item's credits wholesale.
//
// Volume: the three link/stream/subtitle tables are written in
// 1000-row batches (one statement per batch) instead of the
// per-row shape used for items/ledgers. Preview runs the same
// batch classification against the pre-import state (LEFT JOIN
// the VALUES batch to the target) inside the read-only
// transaction, so insert/merge/overwrite counts match Execute
// exactly. A seen-key map per table keeps preview exact when
// two source rows collapse onto one target key (duplicate-tmdb
// people merged, items deduped by root+path); it is dropped when
// the step returns and run() returns the heap to the OS.

const peopleBatchSize = 1000

var personKinds = map[string]bool{
	"Actor": true, "Director": true, "Writer": true,
	"Creator": true, "Producer": true,
}

type personVals struct {
	id       int64
	tmdbID   int64
	name     string
	sortName string
	overview string
	poster   string
}

// importPerson upserts one ms_items type='person' row into people.
// Non-destructive like Tesee's ms_upsert_person: empty incoming
// name/overview/poster never clears a stored value.
func (e *engine) importPerson(rep *TableReport, r Row, now time.Time) error {
	name := strings.TrimSpace(sStr(r, "name"))
	tmdbID := sInt(r, "tmdb_id")
	if name == "" && tmdbID == 0 {
		rep.Skip++
		return nil
	}
	sortName := sStr(r, "sort_name")
	if sortName == "" {
		sortName = name
	}
	in := personVals{tmdbID: tmdbID, name: name, sortName: sortName,
		overview: sStr(r, "overview"), poster: sStr(r, "poster_path")}

	if e.personByTmdb == nil {
		e.personByTmdb = map[int64]personVals{}
	}
	existing, _ := e.lookupMap("ms_items_person", r.RowID)
	var old *personVals
	if existing == 0 && tmdbID > 0 {
		if seen, ok := e.personByTmdb[tmdbID]; ok {
			existing = seen.id
			cp := seen
			old = &cp
		} else if id, found, err := e.findID(
			"SELECT id FROM people WHERE tmdb_id=$1", tmdbID); err != nil {
			return err
		} else if found {
			existing = id
		}
	}
	if existing > 0 && old == nil {
		var o personVals
		o.id = existing
		err := e.tx.QueryRow(e.ctx,
			"SELECT tmdb_id,name,sort_name,overview,poster_path FROM people WHERE id=$1",
			existing).Scan(&o.tmdbID, &o.name, &o.sortName, &o.overview, &o.poster)
		if err != nil {
			// Stale id-map entry (person deleted in Tesea):
			// fall through to insert.
			existing = 0
		} else {
			old = &o
		}
	}
	if old != nil {
		if in.name == "" {
			in.name = old.name
		}
		if in.sortName == "" {
			in.sortName = old.sortName
		}
		if in.overview == "" {
			in.overview = old.overview
		}
		if in.poster == "" {
			in.poster = old.poster
		}
		if in.tmdbID == 0 {
			in.tmdbID = old.tmdbID
		} else if in.tmdbID != old.tmdbID && existing > 0 {
			// Another person already owns the incoming tmdb id:
			// keep the stored one rather than fail the import.
			if id, found, err := e.findID(
				"SELECT id FROM people WHERE tmdb_id=$1", in.tmdbID); err != nil {
				return err
			} else if found && id != existing {
				e.warn("人物 %s 的 tmdb_id 与已有物冲突，保留原值", in.name)
				in.tmdbID = old.tmdbID
			}
		}
	}

	cols := []string{"tmdb_id", "name", "sort_name", "overview",
		"poster_path", "added_at", "updated_at"}
	vals := []any{in.tmdbID, in.name, in.sortName, in.overview, in.poster,
		timeOr(sTime(r, "added_at"), now),
		timeOr(sTime(r, "updated_at"), now)}
	var targetID int64
	if existing == 0 {
		id, err := e.insertRow("people", cols, vals)
		if err != nil {
			return err
		}
		targetID = id
		rep.Insert++
	} else {
		targetID = existing
		want := in
		want.id = existing
		if old != nil && *old == want {
			rep.Merge++
		} else {
			rep.Overwrite++
		}
		if err := e.updateRow("people", cols, vals, existing); err != nil {
			return err
		}
	}
	in.id = targetID
	if in.tmdbID > 0 {
		e.personByTmdb[in.tmdbID] = in
	}
	return e.recordMap("ms_items_person", r.RowID, "people", targetID)
}

// valuesClause builds "($1::bigint,$2::text,...),..." for a batch
// with per-column casts, plus the flat argument list. Casts pin
// the VALUES types so NULLs (size_bytes etc.) type-check.
func valuesClause(rows int, casts []string) string {
	var b strings.Builder
	n := 0
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for j, cast := range casts {
			if j > 0 {
				b.WriteByte(',')
			}
			n++
			fmt.Fprintf(&b, "$%d::%s", n, cast)
		}
		b.WriteByte(')')
	}
	return b.String()
}

// --- item_people ------------------------------------------------------

type peopleLink struct {
	itemID, personID int64
	role, kind       string
	sortOrder        int64
}

func (e *engine) importItemPeople() error {
	rep := e.rep("ms_item_people", "item_people")
	seen := map[peopleLink]int64{} // key sans sort_order -> last sort_order
	orphans := 0
	var batch []peopleLink
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := e.flushPeopleLinks(rep, batch)
		batch = batch[:0]
		return err
	}
	_, present, err := e.scanTable(rep, "ms_item_people", func(r Row) error {
		itemID, okI := e.lookupMap("ms_items", sInt(r, "item_id"))
		personID, okP := e.lookupMap("ms_items_person", sInt(r, "person_id"))
		if !okI || !okP {
			rep.Skip++
			orphans++
			return nil
		}
		kind := sStr(r, "kind")
		if !personKinds[kind] {
			kind = "Actor"
		}
		link := peopleLink{itemID: itemID, personID: personID,
			role: sStr(r, "role"), kind: kind}
		sortOrder := sInt(r, "sort_order")
		if prev, dup := seen[link]; dup {
			// Two source rows collapsed onto one target key.
			if prev == sortOrder {
				rep.Merge++
			} else {
				rep.Overwrite++
				seen[link] = sortOrder
				if !e.dry {
					if _, err := e.tx.Exec(e.ctx, `
UPDATE item_people SET sort_order=$5
WHERE item_id=$1 AND person_id=$2 AND kind=$3 AND role=$4`,
						itemID, personID, kind, link.role, sortOrder); err != nil {
						return err
					}
				}
			}
			return nil
		}
		seen[link] = sortOrder
		link.sortOrder = sortOrder
		batch = append(batch, link)
		if len(batch) >= peopleBatchSize {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if err := flush(); err != nil {
		return err
	}
	if orphans > 0 {
		e.warn("ms_item_people %d 行条目/人物未映射（孤儿或条目未导入），已跳过", orphans)
	}
	return nil
}

func (e *engine) flushPeopleLinks(rep *TableReport, batch []peopleLink) error {
	args := make([]any, 0, len(batch)*5)
	for _, l := range batch {
		args = append(args, l.itemID, l.personID, l.kind, l.role, l.sortOrder)
	}
	vals := valuesClause(len(batch),
		[]string{"bigint", "bigint", "text", "text", "integer"})
	// Classification reads the pre-import state in both modes;
	// Execute additionally upserts via a data-modifying CTE
	// (same snapshot, so `old` never sees its own inserts).
	query := fmt.Sprintf(`
WITH v(item_id,person_id,kind,role,sort_order) AS (VALUES %s),
old AS (
  SELECT v.item_id, v.person_id, v.kind, v.role, ip.sort_order AS old_sort
  FROM v LEFT JOIN item_people ip
    ON ip.item_id=v.item_id AND ip.person_id=v.person_id
   AND ip.kind=v.kind AND ip.role=v.role)
SELECT v.sort_order, o.old_sort FROM v
JOIN old o ON o.item_id=v.item_id AND o.person_id=v.person_id
          AND o.kind=v.kind AND o.role=v.role`, vals)
	if !e.dry {
		query = fmt.Sprintf(`
WITH v(item_id,person_id,kind,role,sort_order) AS (VALUES %s),
old AS (
  SELECT v.item_id, v.person_id, v.kind, v.role, ip.sort_order AS old_sort
  FROM v LEFT JOIN item_people ip
    ON ip.item_id=v.item_id AND ip.person_id=v.person_id
   AND ip.kind=v.kind AND ip.role=v.role),
up AS (
  INSERT INTO item_people(item_id,person_id,kind,role,sort_order)
  SELECT item_id,person_id,kind,role,sort_order FROM v
  ON CONFLICT(item_id,person_id,kind,role)
  DO UPDATE SET sort_order=EXCLUDED.sort_order
  WHERE item_people.sort_order <> EXCLUDED.sort_order
  RETURNING item_id)
SELECT v.sort_order, o.old_sort FROM v
JOIN old o ON o.item_id=v.item_id AND o.person_id=v.person_id
          AND o.kind=v.kind AND o.role=v.role`, vals)
	}
	rows, err := e.tx.Query(e.ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var sortOrder int64
		var oldSort *int64
		if err := rows.Scan(&sortOrder, &oldSort); err != nil {
			return err
		}
		n++
		switch {
		case oldSort == nil:
			rep.Insert++
		case *oldSort == sortOrder:
			rep.Merge++
		default:
			rep.Overwrite++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n != len(batch) {
		return fmt.Errorf("migrate: item_people batch classified %d/%d rows", n, len(batch))
	}
	return nil
}

// --- media_streams ------------------------------------------------------

type streamRow struct {
	itemID    int64
	streams   string // canonical JSON array text
	sizeBytes *int64
	container string
	bitrate   *int64
	probedAt  *time.Time
	source    string
	updatedAt *time.Time
}

func (s streamRow) hash() [32]byte {
	return sha256.Sum256([]byte(strings.Join([]string{
		s.streams, normalize(ptrOrNil(s.sizeBytes)), s.container,
		normalize(ptrOrNil(s.bitrate)), normalize(s.probedAt),
		s.source, normalize(s.updatedAt),
	}, "\x00")))
}

func ptrOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func (e *engine) importMediaStreams() error {
	rep := e.rep("ms_media_streams", "media_streams")
	seen := map[int64][32]byte{}
	orphans, invalid := 0, 0
	var batch []streamRow
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := e.flushMediaStreams(rep, batch)
		batch = batch[:0]
		return err
	}
	_, present, err := e.scanTable(rep, "ms_media_streams", func(r Row) error {
		itemID, ok := e.lookupMap("ms_items", sInt(r, "item_id"))
		if !ok {
			rep.Skip++
			orphans++
			return nil
		}
		raw := strings.TrimSpace(sStr(r, "streams_json"))
		if raw == "" {
			raw = "[]"
		}
		var parsed []any
		if json.Unmarshal([]byte(raw), &parsed) != nil {
			rep.Skip++
			invalid++
			return nil
		}
		canonical, _ := json.Marshal(parsed)
		row := streamRow{
			itemID: itemID, streams: string(canonical),
			container: sStr(r, "container"), source: sStr(r, "source"),
			probedAt: sTime(r, "probed_at"), updatedAt: sTime(r, "updated_at"),
		}
		if r.Col("size_bytes") != nil {
			v := sInt(r, "size_bytes")
			row.sizeBytes = &v
		}
		if r.Col("bitrate") != nil {
			v := sInt(r, "bitrate")
			row.bitrate = &v
		}
		h := row.hash()
		if prev, dup := seen[itemID]; dup {
			if prev == h {
				rep.Merge++
			} else {
				rep.Overwrite++
				seen[itemID] = h
				if !e.dry {
					if err := e.flushMediaStreams(&TableReport{},
						[]streamRow{row}); err != nil {
						return err
					}
				}
			}
			return nil
		}
		seen[itemID] = h
		batch = append(batch, row)
		if len(batch) >= peopleBatchSize {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if err := flush(); err != nil {
		return err
	}
	if orphans > 0 {
		e.warn("ms_media_streams %d 行条目未映射，已跳过", orphans)
	}
	if invalid > 0 {
		e.warn("ms_media_streams %d 行 streams_json 非 JSON 数组，已跳过", invalid)
	}
	return nil
}

func (e *engine) flushMediaStreams(rep *TableReport, batch []streamRow) error {
	args := make([]any, 0, len(batch)*8)
	for _, s := range batch {
		args = append(args, s.itemID, s.streams, s.sizeBytes, s.container,
			s.bitrate, s.probedAt, s.source, s.updatedAt)
	}
	vals := valuesClause(len(batch), []string{"bigint", "jsonb", "bigint",
		"text", "bigint", "timestamptz", "text", "timestamptz"})
	const cols = "item_id,streams,size_bytes,container,bitrate,probed_at,source,updated_at"
	query := fmt.Sprintf(`
WITH v(%s) AS (VALUES %s)
SELECT v.streams, v.size_bytes, v.container, v.bitrate, v.probed_at,
       v.source, v.updated_at,
       m.streams, m.size_bytes, m.container, m.bitrate, m.probed_at,
       m.source, m.updated_at, m.item_id IS NOT NULL
FROM v LEFT JOIN media_streams m ON m.item_id=v.item_id`, cols, vals)
	if !e.dry {
		query = fmt.Sprintf(`
WITH v(%s) AS (VALUES %s),
old AS (
  SELECT v.item_id, m.streams, m.size_bytes, m.container, m.bitrate,
         m.probed_at, m.source, m.updated_at,
         m.item_id IS NOT NULL AS existed
  FROM v LEFT JOIN media_streams m ON m.item_id=v.item_id),
up AS (
  INSERT INTO media_streams(%s) SELECT %s FROM v
  ON CONFLICT(item_id) DO UPDATE SET
    streams=EXCLUDED.streams, size_bytes=EXCLUDED.size_bytes,
    container=EXCLUDED.container, bitrate=EXCLUDED.bitrate,
    probed_at=EXCLUDED.probed_at, source=EXCLUDED.source,
    updated_at=EXCLUDED.updated_at
  WHERE (media_streams.streams, media_streams.size_bytes,
         media_streams.container, media_streams.bitrate,
         media_streams.probed_at, media_streams.source,
         media_streams.updated_at)
        IS DISTINCT FROM
        (EXCLUDED.streams, EXCLUDED.size_bytes, EXCLUDED.container,
         EXCLUDED.bitrate, EXCLUDED.probed_at, EXCLUDED.source,
         EXCLUDED.updated_at)
  RETURNING item_id)
SELECT v.streams, v.size_bytes, v.container, v.bitrate, v.probed_at,
       v.source, v.updated_at,
       o.streams, o.size_bytes, o.container, o.bitrate, o.probed_at,
       o.source, o.updated_at, o.existed
FROM v JOIN old o ON o.item_id=v.item_id`, cols, vals, cols, cols)
	}
	rows, err := e.tx.Query(e.ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		vals2, err := rows.Values()
		if err != nil {
			return err
		}
		n++
		existed, _ := vals2[14].(bool)
		if !existed {
			rep.Insert++
			continue
		}
		same := true
		for i := 0; i < 7; i++ {
			if !valuesEqual(vals2[i], vals2[i+7]) {
				same = false
				break
			}
		}
		if same {
			rep.Merge++
		} else {
			rep.Overwrite++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n != len(batch) {
		return fmt.Errorf("migrate: media_streams batch classified %d/%d rows", n, len(batch))
	}
	return nil
}

// --- item_subtitles -----------------------------------------------------

type subtitleRow struct {
	itemID   int64
	path     string
	language string
	codec    string
	indexNo  int64
}

func (e *engine) importSubtitles() error {
	rep := e.rep("ms_subtitles", "item_subtitles")
	type key struct {
		itemID int64
		path   string
	}
	seen := map[key]subtitleRow{}
	orphans := 0
	var batch []subtitleRow
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := e.flushSubtitles(rep, batch)
		batch = batch[:0]
		return err
	}
	_, present, err := e.scanTable(rep, "ms_subtitles", func(r Row) error {
		itemID, ok := e.lookupMap("ms_items", sInt(r, "item_id"))
		path := strings.TrimSpace(sStr(r, "path"))
		if !ok || path == "" {
			rep.Skip++
			orphans++
			return nil
		}
		row := subtitleRow{itemID: itemID, path: path,
			language: sStr(r, "language"), codec: sStr(r, "codec"),
			indexNo: sInt(r, "index_no")}
		k := key{itemID, path}
		if prev, dup := seen[k]; dup {
			if prev == row {
				rep.Merge++
			} else {
				rep.Overwrite++
				seen[k] = row
				if !e.dry {
					if err := e.flushSubtitles(&TableReport{},
						[]subtitleRow{row}); err != nil {
						return err
					}
				}
			}
			return nil
		}
		seen[k] = row
		batch = append(batch, row)
		if len(batch) >= peopleBatchSize {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if err := flush(); err != nil {
		return err
	}
	if orphans > 0 {
		e.warn("ms_subtitles %d 行条目未映射或路径为空，已跳过", orphans)
	}
	return nil
}

func (e *engine) flushSubtitles(rep *TableReport, batch []subtitleRow) error {
	args := make([]any, 0, len(batch)*5)
	for _, s := range batch {
		args = append(args, s.itemID, s.path, s.language, s.codec, s.indexNo)
	}
	vals := valuesClause(len(batch),
		[]string{"bigint", "text", "text", "text", "integer"})
	query := fmt.Sprintf(`
WITH v(item_id,path,language,codec,index_no) AS (VALUES %s)
SELECT v.language, v.codec, v.index_no,
       s.language, s.codec, s.index_no, s.item_id IS NOT NULL
FROM v LEFT JOIN item_subtitles s
  ON s.item_id=v.item_id AND s.path=v.path`, vals)
	if !e.dry {
		query = fmt.Sprintf(`
WITH v(item_id,path,language,codec,index_no) AS (VALUES %s),
old AS (
  SELECT v.item_id, v.path, s.language, s.codec, s.index_no,
         s.item_id IS NOT NULL AS existed
  FROM v LEFT JOIN item_subtitles s
    ON s.item_id=v.item_id AND s.path=v.path),
up AS (
  INSERT INTO item_subtitles(item_id,path,language,codec,index_no)
  SELECT item_id,path,language,codec,index_no FROM v
  ON CONFLICT(item_id,path) DO UPDATE SET
    language=EXCLUDED.language, codec=EXCLUDED.codec,
    index_no=EXCLUDED.index_no
  WHERE (item_subtitles.language, item_subtitles.codec,
         item_subtitles.index_no)
        IS DISTINCT FROM
        (EXCLUDED.language, EXCLUDED.codec, EXCLUDED.index_no)
  RETURNING item_id)
SELECT v.language, v.codec, v.index_no,
       o.language, o.codec, o.index_no, o.existed
FROM v JOIN old o ON o.item_id=v.item_id AND o.path=v.path`, vals)
	}
	rows, err := e.tx.Query(e.ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var lang, codec string
		var indexNo int64
		var oldLang, oldCodec *string
		var oldIndex *int64
		var existed bool
		if err := rows.Scan(&lang, &codec, &indexNo,
			&oldLang, &oldCodec, &oldIndex, &existed); err != nil {
			return err
		}
		n++
		switch {
		case !existed:
			rep.Insert++
		case oldLang != nil && *oldLang == lang &&
			oldCodec != nil && *oldCodec == codec &&
			oldIndex != nil && *oldIndex == indexNo:
			rep.Merge++
		default:
			rep.Overwrite++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n != len(batch) {
		return fmt.Errorf("migrate: item_subtitles batch classified %d/%d rows", n, len(batch))
	}
	return nil
}
