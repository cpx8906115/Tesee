package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// collectionMu serializes auto-generation runs: the background
// backfill and a manual trigger must not fetch/sync concurrently.
var collectionMu sync.Mutex

// TMDB collection auto-generation (batch 2): backfill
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
			// No updated_at bump: these are Teseo-only columns the
			// sync merge never reads, and bumping it only churns
			// rows the next sync overwrites anyway.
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
  WHERE type='movie' AND tmdb_collection_id > 0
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
