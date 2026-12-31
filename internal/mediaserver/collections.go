package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// collectionMu serializes auto-generation runs: the background
// backfill and a manual trigger must not fetch/sync concurrently.
var collectionMu sync.Mutex

// TMDB collection auto-generation: backfill
// belongs_to_collection for movies that have a TMDB id but were
// never checked, then sync source='tmdb' collections from the
// grouping. Manual collections are never touched.

// ErrTMDBNotConfigured is returned when auto-generation needs TMDB
// but no API key is configured. Nothing is fabricated in that case.
var ErrTMDBNotConfigured = errors.New("tmdb api key not configured")

// AutoGenerateResult is the POST /api/collections/auto-generate
// response contract.
type AutoGenerateResult struct {
	// Checked counts movie items whose TMDB detail was fetched and
	// recorded this run (duplicate copies of one TMDB movie share a
	// single fetch and all count as checked).
	Checked int `json:"checked"`
	// Failed counts distinct TMDB movies whose detail fetch failed;
	// they stay unchecked and are retried on the next run.
	Failed int `json:"failed"`
	// Created/Updated count source='tmdb' collections inserted /
	// changed (renamed, member-synced or pruned) this run.
	Created int `json:"created"`
	Updated int `json:"updated"`
	// Collections/Members are the totals of auto-generated
	// collections and their members after the run.
	Collections int `json:"collections"`
	Members     int `json:"members"`
	// Remaining counts movie items still awaiting a TMDB
	// collection check after this run.
	Remaining int `json:"remaining"`
}

// AutoGenerateCollections checks up to limit unchecked movies
// (default 200, max 1000; the TMDB client's rate limiter paces the
// fetches, failures are skipped) and then re-syncs every
// tmdb-sourced collection from current membership: groups with at
// least two distinct TMDB movies get a collection (one member item
// per TMDB movie, sorted by year), smaller/vanished groups lose
// theirs. Idempotent: a re-run with nothing new creates/updates 0.
func (s *Service) AutoGenerateCollections(ctx context.Context, limit int) (*AutoGenerateResult, error) {
	collectionMu.Lock()
	defer collectionMu.Unlock()
	return s.autoGenerateCollections(ctx, limit)
}

// TryAutoGenerateCollections is the background-backfill entry: it
// skips (ran=false) when a run is already in progress, when the
// metadata_auto_backfill_enabled setting is "0", or when nothing remains
// unchecked — so the caller can tick cheaply forever. TMDB is the
// only external call (rate-limited by the client); no cloud drive
// is touched.
func (s *Service) TryAutoGenerateCollections(ctx context.Context, limit int) (res *AutoGenerateResult, ran bool, err error) {
	if v, _ := s.settings.Get(ctx, "metadata_auto_backfill_enabled", "1"); v == "0" {
		return nil, false, nil
	}
	if !collectionMu.TryLock() {
		return nil, false, nil
	}
	defer collectionMu.Unlock()
	var remaining int
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM items
WHERE type='movie' AND tmdb_id > 0 AND tmdb_collection_checked_at IS NULL`).
		Scan(&remaining); err != nil {
		return nil, false, err
	}
	if remaining == 0 {
		return nil, false, nil
	}
	res, err = s.autoGenerateCollections(ctx, limit)
	return res, true, err
}

func (s *Service) autoGenerateCollections(ctx context.Context, limit int) (*AutoGenerateResult, error) {
	started := time.Now()
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	res := &AutoGenerateResult{}

	// Distinct unchecked TMDB movies, oldest items first.
	rows, err := s.pool.Query(ctx, `
SELECT tmdb_id FROM items
WHERE type='movie' AND tmdb_id > 0 AND tmdb_collection_checked_at IS NULL
GROUP BY tmdb_id ORDER BY MIN(id) LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	var tmdbIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		tmdbIDs = append(tmdbIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// dirtyGroups: TMDB collection ids this batch touched. The
	// grouping sync below only reconciles those groups instead of
	// every auto collection on every 200-movie backfill tick
	// (hundreds of DELETE+upsert pairs). A batch that checks
	// nothing (manual re-run) still does a full reconcile, which
	// is also the safety net for membership drift the batch
	// cannot see (sync deletions, representative changes).
	dirtyGroups := map[int64]bool{}
	if len(tmdbIDs) > 0 {
		client := s.tmdbFromSettings(ctx)
		if client == nil {
			return nil, ErrTMDBNotConfigured
		}
		for _, tmdbID := range tmdbIDs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			meta, err := client.Details(ctx, "movie", tmdbID)
			if errors.Is(err, tmdb.ErrNotFound) {
				// TMDB id gone upstream: mark
				// checked with no collection instead of
				// re-fetching it every 5-minute backfill tick
				// forever (2026-12-15 A组). A later rescan /
				// rematch can still correct the id.
				tag, uerr := s.pool.Exec(ctx, `
UPDATE items SET tmdb_collection_id=0, tmdb_collection_name='',
  tmdb_collection_checked_at=now()
WHERE type='movie' AND tmdb_id=$1`, tmdbID)
				if uerr != nil {
					return nil, uerr
				}
				res.Checked += int(tag.RowsAffected())
				s.log.Info("collection backfill: tmdb 404, marked checked",
					"tmdb_id", tmdbID)
				continue
			}
			if err != nil {
				res.Failed++
				s.log.Warn("collection backfill: tmdb detail failed",
					"tmdb_id", tmdbID, "err", err)
				continue
			}
			// No updated_at bump: collection bookkeeping is
			// not user-visible activity (Latest ordering).
			tag, err := s.pool.Exec(ctx, `
UPDATE items SET tmdb_collection_id=$2, tmdb_collection_name=$3,
  tmdb_collection_checked_at=now()
WHERE type='movie' AND tmdb_id=$1`, tmdbID, meta.CollectionID, meta.CollectionName)
			if err != nil {
				return nil, err
			}
			res.Checked += int(tag.RowsAffected())
			if meta.CollectionID > 0 {
				dirtyGroups[meta.CollectionID] = true
			}
		}
	}

	var onlyGroups []int64 // nil = full reconcile
	if len(tmdbIDs) > 0 {
		onlyGroups = make([]int64, 0, len(dirtyGroups))
		for id := range dirtyGroups {
			onlyGroups = append(onlyGroups, id)
		}
	}
	if err := s.syncTMDBCollections(ctx, res, onlyGroups); err != nil {
		return nil, err
	}
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM items
WHERE type='movie' AND tmdb_id > 0 AND tmdb_collection_checked_at IS NULL`).
		Scan(&res.Remaining); err != nil {
		return nil, err
	}
	s.log.Info("collection auto-generate done",
		"duration", time.Since(started).Round(time.Millisecond).String(),
		"checked", res.Checked, "failed", res.Failed,
		"created", res.Created, "updated", res.Updated,
		"collections", res.Collections, "members", res.Members,
		"remaining", res.Remaining, "incremental", onlyGroups != nil,
		"groups_synced", len(onlyGroups))
	return res, nil
}

// syncTMDBCollections reconciles source='tmdb' collections with
// the current tmdb_collection grouping, in one transaction.
// onlyGroups nil = every group; non-nil restricts the reconcile
// (including stale pruning) to those TMDB collection ids — the
// incremental path for backfill batches. Collections/Members in
// res are always the post-run totals.
func (s *Service) syncTMDBCollections(ctx context.Context, res *AutoGenerateResult, onlyGroups []int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Desired groups: >=2 distinct TMDB movies; one representative
	// item per movie (lowest id), members ordered by year.
	rows, err := tx.Query(ctx, `
SELECT tmdb_collection_id,
       MAX(tmdb_collection_name),
       ARRAY_AGG(item_id ORDER BY year, name, item_id)
FROM (
  SELECT DISTINCT ON (tmdb_collection_id, tmdb_id)
         tmdb_collection_id, tmdb_collection_name, tmdb_id,
         id AS item_id, year, name
  FROM items
  WHERE type='movie' AND tmdb_collection_id > 0 AND missing_rounds=0
    AND ($1::bigint[] IS NULL OR tmdb_collection_id = ANY($1))
  ORDER BY tmdb_collection_id, tmdb_id, id
) reps
GROUP BY tmdb_collection_id
HAVING COUNT(*) >= 2`, onlyGroups)
	if err != nil {
		return err
	}
	type group struct {
		collectionID int64
		name         string
		members      []int64
	}
	var groups []group
	desired := map[int64]bool{}
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.collectionID, &g.name, &g.members); err != nil {
			rows.Close()
			return err
		}
		if g.name == "" {
			g.name = fmt.Sprintf("TMDB 合集 %d", g.collectionID)
		}
		groups = append(groups, g)
		desired[g.collectionID] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Preload existing auto collections once (was one SELECT per
	// group, plus one INSERT per member — thousands of round trips
	// per backfill batch once most movies are checked).
	type existing struct {
		id     int64
		name   string
		source string
	}
	byTMDB := map[int64]existing{}
	rows, err = tx.Query(ctx, `
SELECT id, name, source, tmdb_collection_id FROM collections
WHERE tmdb_collection_id > 0
  AND ($1::bigint[] IS NULL OR tmdb_collection_id = ANY($1))`, onlyGroups)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e existing
		var tmdbCollectionID int64
		if err := rows.Scan(&e.id, &e.name, &e.source, &tmdbCollectionID); err != nil {
			rows.Close()
			return err
		}
		byTMDB[tmdbCollectionID] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, g := range groups {
		ex, found := byTMDB[g.collectionID]
		id, existingName := ex.id, ex.name
		changed, created := false, false
		if !found {
			// A newly (re)created known two-part set starts
			// folded with its Chinese display name (schema
			// v50 marks the stock rows the same way). The
			// update path below never touches collapse_shelf
			// or display_name, so a manual unmark/rename on
			// an existing row survives every re-sync.
			displayName, collapse := knownCollapseCollections[g.collectionID]
			if err := tx.QueryRow(ctx, `
INSERT INTO collections(name, source, tmdb_collection_id, collapse_shelf, display_name)
VALUES($1,'tmdb',$2,$3,$4) RETURNING id`,
				g.name, g.collectionID, collapse, displayName).Scan(&id); err != nil {
				return err
			}
			res.Created++
			created = true
		} else if existingName != g.name {
			if _, err := tx.Exec(ctx, `
UPDATE collections SET name=$2, source='tmdb', updated_at=now() WHERE id=$1`,
				id, g.name); err != nil {
				return err
			}
			changed = true
		}
		// Member sync: drop stale members, upsert desired with
		// year-order sort. Count a collection as updated only when
		// something actually changed (idempotent re-runs report 0).
		tag, err := tx.Exec(ctx, `
DELETE FROM collection_items
WHERE collection_id=$1 AND NOT (item_id = ANY($2))`, id, g.members)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			changed = true
		}
		tag, err = tx.Exec(ctx, `
INSERT INTO collection_items(collection_id, item_id, sort)
SELECT $1, item_id, ord - 1 FROM unnest($2::bigint[]) WITH ORDINALITY AS u(item_id, ord)
ON CONFLICT(collection_id, item_id) DO UPDATE SET sort=EXCLUDED.sort
WHERE collection_items.sort <> EXCLUDED.sort`, id, g.members)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			changed = true
		}
		if changed && !created {
			res.Updated++
		}
	}

	// Prune auto collections whose group shrank below 2 or vanished.
	var stale []int64
	for tmdbCollectionID, e := range byTMDB {
		if e.source == "tmdb" && !desired[tmdbCollectionID] {
			stale = append(stale, e.id)
		}
	}
	if len(stale) > 0 {
		tag, err := tx.Exec(ctx,
			`DELETE FROM collections WHERE id = ANY($1)`, stale)
		if err != nil {
			return err
		}
		res.Updated += int(tag.RowsAffected())
	}
	// Post-run totals (the incremental path only visited its own
	// groups, so counting visited groups would under-report).
	if err := tx.QueryRow(ctx, `
SELECT (SELECT COUNT(*) FROM collections WHERE source='tmdb'),
       (SELECT COUNT(*) FROM collection_items ci
        JOIN collections c ON c.id = ci.collection_id
        WHERE c.source='tmdb')`).Scan(&res.Collections, &res.Members); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// --- Emby BoxSet presentation -------------------------------------
//
// Counts advertised BoxSetCount=508 while every BoxSet query
// returned empty (2026-12-18 audit P2-6): collections existed
// only in the web API. Box sets now present through Emby too:
// IncludeItemTypes=BoxSet, /Collections, /Collections/{id},
// /Collections/{id}/Items and ParentId=<boxset>. Ids carry a
// "collection-" prefix (like lib-/person-) so they can never
// collide with item ids; bare numeric ids are accepted on the
// /Collections routes.

func collectionViewID(id int64) string { return fmt.Sprintf("collection-%d", id) }

func parseCollectionViewID(v string) (int64, bool) {
	if strings.HasPrefix(v, "collection-") {
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "collection-"), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// knownCollapseCollections are the verified two-part works
// （上/下 or 前/后 exactly, no third part) that fold into one
// shelf card, keyed by TMDB collection id with their Chinese
// display name. Schema v50 marks the stock rows; sync applies
// the same defaults when such a set is first created. Sets
// with a third part or a whole-film duplicate stay unmarked
// （魔法少女小圆/赛德克·巴莱/饥饿游戏， verified 2026-12-26).
var knownCollapseCollections = map[int64]string{
	1485296: "天使在美国",
	968880:  "美少女战士Cosmos 剧场版",
	248534:  "蝙蝠侠：黑暗骑士归来",
	96677:   "赤壁",
	1273939: "败犬",
}

type boxSetRow struct {
	id               int64
	name             string // effective display name
	rawName          string
	overview         string
	childCount       int
	coverItem        int64
	coverPoster      string
	coverBackdrop    string
	createdAt        time.Time
	updatedAt        time.Time
	year             int
	rating           float64
	addedAt          time.Time // newest member added_at (shelf sort key)
	memberUpdatedAt  time.Time
	runtimeTicks     int64
	genres           []string
	libraryID        int64
	collapseShelf    bool
	tmdbCollectionID int64
	played           bool
	favorite         bool
	playCount        int
	lastPlayed       *time.Time
}

// boxSetSelect aggregates live members per collection: distinct
// identity child count, cover member art, and the shelf sort
// keys (year = first part's year, rating = member average,
// added = when the set completed). $1 is the requesting user
// for play-state aggregation. The count in /Items/Counts uses
// the collections table directly so the advertised number
// always matches the listable sets.
const boxSetSelect = `
SELECT c.id, COALESCE(NULLIF(c.display_name,''), c.name), c.name,
  COALESCE(NULLIF(c.overview,''), agg.overview, ''),
  c.created_at, c.updated_at, c.collapse_shelf, c.tmdb_collection_id,
  COALESCE(agg.child_count,0), COALESCE(agg.cover_item,0),
  COALESCE(agg.cover_poster,''), COALESCE(agg.cover_backdrop,''),
  COALESCE(agg.year,0), COALESCE(agg.rating,0),
  COALESCE(agg.added_at, c.created_at),
  COALESCE(agg.updated_at, c.updated_at),
  COALESCE(agg.runtime,0), COALESCE(agg.genres,'[]'::jsonb),
  COALESCE(agg.library_id,0),
  COALESCE(agg.played,false), COALESCE(agg.favorite,false),
  COALESCE(agg.play_count,0), agg.last_played
FROM (SELECT * FROM collections c WHERE %s) c
LEFT JOIN LATERAL (
  SELECT
    COUNT(DISTINCT CASE
      WHEN i.type IN ('series','movie') AND i.identity_key<>''
      THEN i.type || ':g:' || i.library_id || ':' || i.identity_key
      ELSE i.type || ':id:' || i.id END) AS child_count,
    COALESCE((SELECT ci2.item_id FROM collection_items ci2
      JOIN items i2 ON i2.id=ci2.item_id AND i2.missing_rounds=0
        AND i2.poster_path<>''
      WHERE ci2.collection_id=c.id
      ORDER BY ci2.sort, ci2.added_at LIMIT 1),0) AS cover_item,
    COALESCE((SELECT i2.poster_path FROM collection_items ci2
      JOIN items i2 ON i2.id=ci2.item_id AND i2.missing_rounds=0
        AND i2.poster_path<>''
      WHERE ci2.collection_id=c.id
      ORDER BY ci2.sort, ci2.added_at LIMIT 1),'') AS cover_poster,
    COALESCE((SELECT i2.backdrop_path FROM collection_items ci2
      JOIN items i2 ON i2.id=ci2.item_id AND i2.missing_rounds=0
        AND i2.backdrop_path<>''
      WHERE ci2.collection_id=c.id
      ORDER BY ci2.sort, ci2.added_at LIMIT 1),'') AS cover_backdrop,
    COALESCE(MIN(i.year) FILTER (WHERE i.year>0),0) AS year,
    COALESCE(AVG(i.community_rating)
      FILTER (WHERE i.community_rating>0),0) AS rating,
    MAX(i.added_at) AS added_at,
    MAX(i.updated_at) AS updated_at,
    COALESCE(SUM(i.runtime_ticks),0) AS runtime,
    (SELECT COALESCE(jsonb_agg(DISTINCT g),'[]'::jsonb)
     FROM collection_items ci3
     JOIN items i3 ON i3.id=ci3.item_id AND i3.missing_rounds=0,
       jsonb_array_elements_text(COALESCE(i3.genres,'[]'::jsonb)) g
     WHERE ci3.collection_id=c.id) AS genres,
    COALESCE(MIN(i.library_id),0) AS library_id,
    COALESCE((SELECT i4.overview FROM collection_items ci4
      JOIN items i4 ON i4.id=ci4.item_id AND i4.missing_rounds=0
        AND i4.overview<>''
      WHERE ci4.collection_id=c.id
      ORDER BY ci4.sort, ci4.added_at LIMIT 1),'') AS overview,
    COALESCE(BOOL_AND(COALESCE(ps.played,false)),false) AS played,
    COALESCE(BOOL_OR(COALESCE(ps.favorite,false)),false) AS favorite,
    COALESCE(SUM(ps.play_count),0)::int AS play_count,
    MAX(ps.last_played_at) AS last_played
  FROM collection_items ci
  JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
  LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$1
  WHERE ci.collection_id=c.id
) agg ON true`

func scanBoxSet(rows interface{ Scan(...any) error }) (boxSetRow, error) {
	var row boxSetRow
	var genres []byte
	err := rows.Scan(&row.id, &row.name, &row.rawName, &row.overview,
		&row.createdAt, &row.updatedAt, &row.collapseShelf,
		&row.tmdbCollectionID, &row.childCount, &row.coverItem,
		&row.coverPoster, &row.coverBackdrop, &row.year, &row.rating,
		&row.addedAt, &row.memberUpdatedAt, &row.runtimeTicks,
		&genres, &row.libraryID, &row.played, &row.favorite,
		&row.playCount, &row.lastPlayed)
	if err == nil && len(genres) > 0 {
		_ = json.Unmarshal(genres, &row.genres)
	}
	return row, err
}

// queryBoxSetRows runs boxSetSelect with a caller WHERE/order.
// args[0] must be the user id ($1 in the aggregate); where
// placeholders number from there.
func (s *Service) queryBoxSetRows(ctx context.Context, where, order string, args []any, limit, offset int) ([]boxSetRow, error) {
	// The WHERE filters collections before the member
	// aggregate lateral, so a marked-only shelf query
	// aggregates five sets, not all 513.
	if where == "" {
		where = "TRUE"
	}
	q := fmt.Sprintf(boxSetSelect, where)
	if order != "" {
		q += " ORDER BY " + order
	}
	if limit > 0 {
		args = append(args, limit, offset)
		q += fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []boxSetRow{}
	for rows.Next() {
		row, err := scanBoxSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// boxSetSearchCond matches a search term against the display
// name, the raw collection name, and any live member's
// name/sort_name — a Chinese term finds the set whose TMDB
// name is English （天使在美国） and a part title （千禧年降临）
// finds its set. placeholder is the escaped term's index.
func boxSetSearchCond(placeholder int) string {
	return fmt.Sprintf(`(COALESCE(NULLIF(c.display_name,''),c.name)
      ILIKE '%%' || $%[1]d || '%%' ESCAPE '\'
    OR c.name ILIKE '%%' || $%[1]d || '%%' ESCAPE '\'
    OR EXISTS (SELECT 1 FROM collection_items ci
      JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
      WHERE ci.collection_id=c.id
        AND (i.name ILIKE '%%' || $%[1]d || '%%' ESCAPE '\'
          OR i.sort_name ILIKE '%%' || $%[1]d || '%%' ESCAPE '\')))`,
		placeholder)
}

func escapeLikeTerm(term string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
}

func (s *Service) boxSetDTO(row boxSetRow, sid string) map[string]any {
	userData := emptyUserData()
	userData["Played"] = row.played
	userData["IsFavorite"] = row.favorite
	userData["PlayCount"] = row.playCount
	// Badge口径 matches series: the number is the total part
	// count, real watch state rides in Played.
	userData["UnplayedItemCount"] = row.childCount
	if row.lastPlayed != nil {
		userData["LastPlayedDate"] = embyTime(*row.lastPlayed)
	}
	dto := map[string]any{
		"Name": row.name, "ServerId": sid,
		"Id": collectionViewID(row.id), "Type": "BoxSet",
		"IsFolder": true, "ChildCount": row.childCount,
		"RecursiveItemCount": row.childCount,
		"UnplayedItemCount":  row.childCount,
		"DateCreated":        embyTime(row.createdAt),
		"DateLastModified":   embyTime(row.updatedAt),
		"ImageTags":          map[string]any{},
		"UserData":           userData,
	}
	if row.libraryID > 0 {
		dto["ParentId"] = libraryViewID(row.libraryID)
	}
	if row.overview != "" {
		dto["Overview"] = row.overview
	}
	if row.year > 0 {
		dto["ProductionYear"] = row.year
	}
	if row.rating > 0 {
		dto["CommunityRating"] = row.rating
	}
	if row.runtimeTicks > 0 {
		dto["RunTimeTicks"] = row.runtimeTicks
	}
	if len(row.genres) > 0 {
		dto["Genres"] = row.genres
	}
	if row.tmdbCollectionID > 0 {
		dto["ProviderIds"] = map[string]any{
			"TmdbCollection": strconv.FormatInt(row.tmdbCollectionID, 10),
		}
	}
	if row.coverItem > 0 {
		dto["ImageTags"] = map[string]any{
			"Primary": imageTag(row.name, row.updatedAt),
		}
		dto["PrimaryImageAspectRatio"] = 2.0 / 3.0
	}
	if row.coverBackdrop != "" {
		dto["BackdropImageTags"] = []string{
			imageTag(row.coverBackdrop, row.updatedAt)}
	}
	return dto
}

// boxSetDTOs lists box sets (effective-name order), optionally
// search-filtered (display/raw/member names) and scoped to a
// library (any live member there), paged by limit/offset.
// Total is the full filtered count.
func (s *Service) boxSetDTOs(ctx context.Context, sid string, userID int64, search string, libraryID int64, limit, offset int) ([]any, int, error) {
	args := []any{userID}
	var conds []string
	if search != "" {
		args = append(args, escapeLikeTerm(search))
		conds = append(conds, boxSetSearchCond(len(args)))
	}
	if libraryID > 0 {
		args = append(args, libraryID)
		conds = append(conds, fmt.Sprintf(
			`EXISTS (SELECT 1 FROM collection_items ci
			   JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
			   WHERE ci.collection_id=c.id AND i.library_id=$%d)`,
			len(args)))
	}
	where := strings.Join(conds, " AND ")
	// $1 (user id) only feeds the aggregate in the row query;
	// reference it here so PG can type the parameter.
	countQ := `SELECT COUNT(*) FROM collections c WHERE $1::bigint >= 0`
	if where != "" {
		countQ += " AND (" + where + ")"
	}
	var total int
	if err := s.pool.QueryRow(ctx, countQ, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.queryBoxSetRows(ctx, where,
		"lower(COALESCE(NULLIF(c.display_name,''),c.name)), c.id",
		args, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	out := []any{}
	for _, row := range rows {
		out = append(out, s.boxSetDTO(row, sid))
	}
	return out, total, nil
}

func (s *Service) boxSetRowByID(ctx context.Context, id, userID int64) (boxSetRow, error) {
	rows, err := s.queryBoxSetRows(ctx, "c.id=$2", "",
		[]any{userID, id}, 1, 0)
	if err != nil {
		return boxSetRow{}, err
	}
	if len(rows) == 0 {
		return boxSetRow{}, ErrNotFound
	}
	return rows[0], nil
}

func (s *Service) boxSetDTOByID(ctx context.Context, id, userID int64, sid string) (map[string]any, error) {
	row, err := s.boxSetRowByID(ctx, id, userID)
	if err != nil {
		return nil, err
	}
	return s.boxSetDTO(row, sid), nil
}

func (s *Service) embyCollectionsPage(w http.ResponseWriter, r *http.Request, u *store.User, search string, libraryID int64, limit, offset int) {
	out, total, err := s.boxSetDTOs(r.Context(), s.ServerID(r.Context()),
		u.ID, search, libraryID, limit, offset)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": out, "TotalRecordCount": total, "StartIndex": offset,
	})
}

func (s *Service) embyCollections(w http.ResponseWriter, r *http.Request, u *store.User) {
	limit, start := pageParams(r, 100)
	s.embyCollectionsPage(w, r, u, qget(r, "SearchTerm", "searchTerm"), 0, limit, start)
}

func parseCollectionPathID(r *http.Request) int64 {
	raw := r.PathValue("collectionId")
	if id, ok := parseCollectionViewID(raw); ok {
		return id
	}
	id, _ := strconv.ParseInt(raw, 10, 64)
	return id
}

func (s *Service) embyCollectionDetail(w http.ResponseWriter, r *http.Request, u *store.User) {
	dto, err := s.boxSetDTOByID(r.Context(), parseCollectionPathID(r), u.ID, s.ServerID(r.Context()))
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "collection not found"})
		return
	}
	httpx.WriteJSON(w, 200, dto)
}

func (s *Service) embyCollectionItems(w http.ResponseWriter, r *http.Request, u *store.User) {
	s.embyCollectionItemsFor(w, r, u, parseCollectionPathID(r))
}

// embyCollectionItemsFor lists a box set's live members in
// collection sort order, honouring IncludeItemTypes and
// Limit/StartIndex over the member list.
func (s *Service) embyCollectionItemsFor(w http.ResponseWriter, r *http.Request, u *store.User, collID int64) {
	if collID <= 0 {
		s.itemsResponse(w, r, []Item{}, 0, 0)
		return
	}
	if _, err := s.boxSetRowByID(r.Context(), collID, u.ID); err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "collection not found"})
		return
	}
	rows, err := s.pool.Query(r.Context(), `
SELECT ci.item_id FROM collection_items ci
JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
WHERE ci.collection_id=$1
ORDER BY ci.sort, ci.added_at, ci.item_id`, collID)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	// Members naming folded shells present the canonical card
	// once (manual collections may hold both copies).
	ids = s.CanonicalShellIDs(r.Context(), ids)
	items, err := s.GetItemsByIDs(r.Context(), ids, u.ID)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if types, _, present, ok := parseIncludeTypes(r); present {
		if !ok {
			s.itemsResponse(w, r, []Item{}, 0, 0)
			return
		}
		if len(types) > 0 {
			want := map[string]bool{}
			for _, t := range types {
				want[t] = true
			}
			kept := items[:0]
			for _, it := range items {
				if want[it.Type] {
					kept = append(kept, it)
				}
			}
			items = kept
		}
	}
	total := len(items)
	limit, start := pageParams(r, 100)
	if start > len(items) {
		start = len(items)
	}
	items = items[start:]
	if limit < len(items) {
		items = items[:limit]
	}
	s.itemsResponse(w, r, items, total, start)
}

// serveCollectionCover serves the cover member's poster for a
// box set image request.
func (s *Service) serveCollectionCover(w http.ResponseWriter, r *http.Request, collID int64) {
	var poster string
	err := s.pool.QueryRow(r.Context(), `
SELECT i.poster_path FROM collection_items ci
JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
  AND i.poster_path<>''
WHERE ci.collection_id=$1
ORDER BY ci.sort, ci.added_at LIMIT 1`, collID).Scan(&poster)
	if err != nil || poster == "" {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	s.serveImageFile(w, r, poster)
}

// boxSetMatchesSearch reports whether a term hits a set's
// display/raw/member names (Ids+SearchTerm filtering).
func (s *Service) boxSetMatchesSearch(ctx context.Context, id int64, term string) bool {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM collections c
		   WHERE c.id=$1 AND `+boxSetSearchCond(2)+`)`,
		id, escapeLikeTerm(term)).Scan(&ok)
	return err == nil && ok
}
