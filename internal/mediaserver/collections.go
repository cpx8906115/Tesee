package mediaserver

import (
	"context"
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
// collection_auto_backfill setting is "0", or when nothing remains
// unchecked — so the caller can tick cheaply forever. TMDB is the
// only external call (rate-limited by the client); no cloud drive
// is touched.
func (s *Service) TryAutoGenerateCollections(ctx context.Context, limit int) (res *AutoGenerateResult, ran bool, err error) {
	if v, _ := s.settings.Get(ctx, "collection_auto_backfill", "1"); v == "0" {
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
			if err := tx.QueryRow(ctx, `
INSERT INTO collections(name, source, tmdb_collection_id)
VALUES($1,'tmdb',$2) RETURNING id`, g.name, g.collectionID).Scan(&id); err != nil {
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

type boxSetRow struct {
	id         int64
	name       string
	overview   string
	childCount int
	coverItem  int64
	createdAt  time.Time
	updatedAt  time.Time
}

// boxSetQuery selects collections with live-member counts and a
// cover member (first member with a poster). The count in
// /Items/Counts uses the same FROM so the advertised number
// always matches the listable sets.
const boxSetSelect = `
SELECT c.id, c.name, c.overview, c.created_at, c.updated_at,
  (SELECT COUNT(*) FROM collection_items ci
   JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
   WHERE ci.collection_id=c.id),
  COALESCE((SELECT ci.item_id FROM collection_items ci
   JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
     AND i.poster_path<>''
   WHERE ci.collection_id=c.id ORDER BY ci.sort, ci.added_at LIMIT 1),0)
FROM collections c`

func (s *Service) boxSetDTO(row boxSetRow, sid string) map[string]any {
	dto := map[string]any{
		"Name": row.name, "ServerId": sid,
		"Id": collectionViewID(row.id), "Type": "BoxSet",
		"IsFolder": true, "ChildCount": row.childCount,
		"RecursiveItemCount": row.childCount,
		"DateCreated":        embyTime(row.createdAt),
		"DateLastModified":   embyTime(row.updatedAt),
		"ImageTags":          map[string]any{},
		"UserData":           emptyUserData(),
	}
	if row.overview != "" {
		dto["Overview"] = row.overview
	}
	if row.coverItem > 0 {
		dto["ImageTags"] = map[string]any{
			"Primary": imageTag(row.name, row.updatedAt),
		}
		dto["PrimaryImageAspectRatio"] = 2.0 / 3.0
	}
	return dto
}

func scanBoxSet(rows interface{ Scan(...any) error }) (boxSetRow, error) {
	var row boxSetRow
	err := rows.Scan(&row.id, &row.name, &row.overview,
		&row.createdAt, &row.updatedAt, &row.childCount, &row.coverItem)
	return row, err
}

// boxSetDTOs lists box sets (name order), optionally
// search-filtered, paged by limit/offset. Total is the full
// filtered count.
func (s *Service) boxSetDTOs(ctx context.Context, sid, search string, limit, offset int) ([]any, int, error) {
	where := ""
	args := []any{}
	if search != "" {
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search)
		args = append(args, "%"+esc+"%")
		where = ` WHERE c.name ILIKE $1 ESCAPE '\'`
	}
	var total int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM collections c`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx, boxSetSelect+where+
		fmt.Sprintf(` ORDER BY lower(c.name), c.id LIMIT $%d OFFSET $%d`,
			len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		row, err := scanBoxSet(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, s.boxSetDTO(row, sid))
	}
	return out, total, rows.Err()
}

func (s *Service) boxSetDTOByID(ctx context.Context, id int64, sid string) (map[string]any, error) {
	row, err := scanBoxSet(s.pool.QueryRow(ctx,
		boxSetSelect+` WHERE c.id=$1`, id))
	if err != nil {
		return nil, err
	}
	return s.boxSetDTO(row, sid), nil
}

func (s *Service) embyCollectionsPage(w http.ResponseWriter, r *http.Request, search string, limit, offset int) {
	out, total, err := s.boxSetDTOs(r.Context(), s.ServerID(r.Context()), search, limit, offset)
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
	s.embyCollectionsPage(w, r, qget(r, "SearchTerm", "searchTerm"), limit, start)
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
	dto, err := s.boxSetDTOByID(r.Context(), parseCollectionPathID(r), s.ServerID(r.Context()))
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
	if _, err := s.boxSetDTOByID(r.Context(), collID, ""); err != nil {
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
