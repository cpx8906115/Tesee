package migrate

import (
	"strconv"
	"strings"
	"time"
)

// Subscription rules / subtitle completion records / PT download
// ledger (schema v11, B-group import completion).
//
// Source shapes (Tesee, app/db.py):
//   - tesee_sub_rules(id, name, sort, enabled, media_type,
//     include_words, exclude_words, resolution, uploader, sources,
//     min_size, max_size, max_points, free_only, pans, min_eps,
//     auto_unlock, auto_transfer, wait_upgrade, target_res, ep_min,
//     ep_max, min_resolution, subtitle_req, max_points_per_ep) —
//     the ~2 seeded rules （电影规则/剧集规则） plus any user edits.
//     No timestamps in the source; created_at is the import time.
//   - mp_subtitle_records(id, item_id TEXT, title, season, episode,
//     language, provider, status, saved_path, error, created) —
//     item_id is the Emby item id as text, which for Tesee's own
//     media server is the ms_items id; season/episode are NULL for
//     movies and preserved as NULL.
//   - pt_downloads(id, sub_id NULL, site_id, torrent_id, title,
//     episodes_json, size_bytes, free, seeders, status, error,
//     created, updated), UNIQUE(site_id, torrent_id) — the
//     anti-duplicate-push ledger; status='pushed' rows are also the
//     episode-coverage basis, so no row is ever skipped.
//
// Identity / idempotency: the target tables carry source_id (the
// Tesee row id) as a UNIQUE idempotency key, and the mapping is
// also recorded in import_id_map like every other table. A re-run
// therefore merges in place; a row whose fields drifted in Tesee
// (or in Tesea) classifies as overwrite and is rewritten, except
// that a pure merge writes nothing at all, so created_at /
// updated_at never churn on an idempotent re-run.
//
// Parent references (subtitle item, PT sub/site) resolve through
// the identity map — in a full import the parents were imported
// earlier in the same run, in an --only-extra backfill they come
// from the cutover import already in import_id_map. An unresolvable
// parent (deleted in Tesee, external Emby id, --only-extra before
// any full import) leaves the FK NULL and keeps the raw source
// reference in source_item_id / source_sub_id / source_site_id;
// the record itself is never dropped. A later full import
// re-resolves the FK and counts the row as overwrite.

// upsertExtra is upsertByID keyed by the target's source_id
// column: existing rows are found by source_id first (the
// authoritative key for these tables), then by identity map.
// Unlike upsertByID a merge performs no UPDATE, so timestamps and
// any Tesea-side state survive an idempotent re-run untouched.
func (e *engine) upsertExtra(rep *TableReport, table, sourceTable string,
	sourceID int64, cols []string, vals []any, compare []string) error {
	existing, found, err := e.findID(
		"SELECT id FROM "+table+" WHERE source_id=$1", sourceID)
	if err != nil {
		return err
	}
	if !found {
		if mapped, ok := e.lookupMap(sourceTable, sourceID); ok && mapped > 0 {
			// Verify the mapped row still exists; a stale map
			// entry (row deleted in Tesea) falls through to
			// insert instead of updating nothing.
			if id, exists, err := e.findID(
				"SELECT id FROM "+table+" WHERE id=$1", mapped); err != nil {
				return err
			} else if exists {
				existing, found = id, true
			}
		}
	}
	var targetID int64
	if !found {
		id, err := e.insertRow(table, cols, vals)
		if err != nil {
			return err
		}
		targetID = id
		rep.Insert++
	} else {
		targetID = existing
		overwrite, err := e.classify(table, existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if overwrite {
			if err := e.updateRow(table, cols, vals, existing); err != nil {
				return err
			}
			rep.Overwrite++
		} else {
			rep.Merge++
		}
	}
	return e.recordMap(sourceTable, sourceID, table, targetID)
}

// resolveParent maps a source parent id to its target id via the
// identity map. It returns (nil, false) when unmapped or when the
// mapped target row no longer exists, so the caller stores a NULL
// FK instead of aborting the whole import on an FK violation.
// Dry-run synthetic ids (negative, parent inserted earlier in this
// preview) pass through unchecked: nothing is written, and the
// classification counts match Execute, where the parent receives
// a real id.
func (e *engine) resolveParent(sourceTable, targetTable string,
	sourceID int64) (any, bool, error) {
	id, ok := e.lookupMap(sourceTable, sourceID)
	if !ok {
		return nil, false, nil
	}
	if id < 0 {
		return id, true, nil
	}
	if _, exists, err := e.findID(
		"SELECT id FROM "+targetTable+" WHERE id=$1", id); err != nil {
		return nil, false, err
	} else if !exists {
		return nil, false, nil
	}
	return id, true, nil
}

// nullableInt preserves a source NULL (subtitle season/episode for
// movies, PT sub_id) instead of collapsing it to 0. The value is
// returned as any holding int64 or nil so classify's normalize
// compares it against the stored column correctly.
func nullableInt(r Row, col string) any {
	if r.Col(col) == nil {
		return nil
	}
	return sInt(r, col)
}

func (e *engine) importSubRules() error {
	rep := e.rep("tesee_sub_rules", "sub_rules")
	now := time.Now().UTC()
	cols := []string{"source_id", "name", "sort_order", "enabled",
		"media_type", "include_words", "exclude_words", "resolution",
		"uploader", "sources", "min_size", "max_size", "max_points",
		"free_only", "pans", "min_eps", "auto_unlock", "auto_transfer",
		"wait_upgrade", "target_res", "ep_min", "ep_max",
		"min_resolution", "subtitle_req", "max_points_per_ep",
		"updated_at"}
	compare := cols[1 : len(cols)-1] // everything but source_id/updated_at
	_, present, err := e.scanTable(rep, "tesee_sub_rules", func(r Row) error {
		pans := sStr(r, "pans")
		if pans == "" {
			pans = "guangya" // source column default
		}
		vals := []any{r.RowID, sStr(r, "name"), sInt(r, "sort"),
			sBool(r, "enabled"), sStr(r, "media_type"),
			sStr(r, "include_words"), sStr(r, "exclude_words"),
			sStr(r, "resolution"), sStr(r, "uploader"),
			sStr(r, "sources"), sStr(r, "min_size"), sStr(r, "max_size"),
			sInt(r, "max_points"), sBool(r, "free_only"), pans,
			sInt(r, "min_eps"), sBool(r, "auto_unlock"),
			sBool(r, "auto_transfer"), sBool(r, "wait_upgrade"),
			sStr(r, "target_res"), sInt(r, "ep_min"), sInt(r, "ep_max"),
			sStr(r, "min_resolution"), sStr(r, "subtitle_req"),
			sInt(r, "max_points_per_ep"), now}
		return e.upsertExtra(rep, "sub_rules", "tesee_sub_rules",
			r.RowID, cols, vals, compare)
	})
	if err != nil || !present {
		return err
	}
	return nil
}

func (e *engine) importSubtitleRecords() error {
	rep := e.rep("mp_subtitle_records", "subtitle_completion_records")
	now := time.Now().UTC()
	cols := []string{"source_id", "item_id", "source_item_id", "title",
		"season", "episode", "language", "provider", "status",
		"saved_path", "error", "created_at"}
	compare := cols[1 : len(cols)-1] // everything but source_id/created_at
	unresolved := 0
	_, present, err := e.scanTable(rep, "mp_subtitle_records", func(r Row) error {
		sourceItemID := strings.TrimSpace(sStr(r, "item_id"))
		var itemID any
		if sourceItemID != "" {
			resolved := false
			if n, perr := strconv.ParseInt(sourceItemID, 10, 64); perr == nil {
				var rerr error
				itemID, resolved, rerr = e.resolveParent("ms_items", "items", n)
				if rerr != nil {
					return rerr
				}
			}
			if !resolved {
				unresolved++
			}
		}
		vals := []any{r.RowID, itemID, sourceItemID, sStr(r, "title"),
			nullableInt(r, "season"), nullableInt(r, "episode"),
			sStr(r, "language"), sStr(r, "provider"), sStr(r, "status"),
			sStr(r, "saved_path"), sStr(r, "error"),
			timeOr(sTime(r, "created"), now)}
		return e.upsertExtra(rep, "subtitle_completion_records",
			"mp_subtitle_records", r.RowID, cols, vals, compare)
	})
	if err != nil || !present {
		return err
	}
	if unresolved > 0 {
		e.warn("mp_subtitle_records %d 行 item_id 未映射到 Tesea 条目，已保留源 item_id 导入",
			unresolved)
	}
	return nil
}

func (e *engine) importPTDownloads() error {
	rep := e.rep("pt_downloads", "pt_download_ledger")
	now := time.Now().UTC()
	cols := []string{"source_id", "sub_id", "source_sub_id", "site_id",
		"source_site_id", "torrent_id", "title", "episodes",
		"size_bytes", "free", "seeders", "status", "error",
		"created_at", "updated_at"}
	compare := cols[1 : len(cols)-2] // everything but source_id/timestamps
	unresolved := 0
	_, present, err := e.scanTable(rep, "pt_downloads", func(r Row) error {
		var subID, siteID any
		sourceSubID := nullableInt(r, "sub_id")
		if n, ok := sourceSubID.(int64); ok && n != 0 {
			resolved, rerr := false, error(nil)
			subID, resolved, rerr = e.resolveParent("pt_subs", "pt_subs", n)
			if rerr != nil {
				return rerr
			}
			if !resolved {
				unresolved++
			}
		}
		sourceSiteID := sInt(r, "site_id")
		if sourceSiteID != 0 {
			resolved, rerr := false, error(nil)
			siteID, resolved, rerr = e.resolveParent("pt_sites", "pt_sites", sourceSiteID)
			if rerr != nil {
				return rerr
			}
			if !resolved {
				unresolved++
			}
		}
		created := timeOr(sTime(r, "created"), now)
		vals := []any{r.RowID, subID, sourceSubID, siteID, sourceSiteID,
			sStr(r, "torrent_id"), sStr(r, "title"),
			sJSONList(r, "episodes_json"), sInt(r, "size_bytes"),
			sBool(r, "free"), sInt(r, "seeders"), sStr(r, "status"),
			sStr(r, "error"), created,
			timeOr(sTime(r, "updated"), created)}
		return e.upsertExtra(rep, "pt_download_ledger", "pt_downloads",
			r.RowID, cols, vals, compare)
	})
	if err != nil || !present {
		return err
	}
	if unresolved > 0 {
		e.warn("pt_downloads %d 个 sub_id/site_id 引用未映射，已保留源 id 导入（台账不丢行）",
			unresolved)
	}
	return nil
}
