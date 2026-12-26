package mediaserver

// BoxSet shelf collapse (2026-12-26, 《天使在美国》上下部没合并):
// a work split into two parts is one shelf card. Collections
// marked collapse_shelf (the verified 上/下 pairs, schema v50)
// fold on every shelf surface — Emby Items/Latest/search,
// 8320 home/library/rule/search/favorites — while the
// collection detail (ParentId=collection-{id}) still lists
// every part and resume/history keep the playable member.
// An Emby client sending CollapseBoxSetItems=true folds every
// collection instead (standard Emby semantics); explicitly
// listing BoxSet in IncludeItemTypes injects every box set
// without hiding unmarked members.
//
// Mechanics: ListItems excludes folding members in SQL
// (collapseMemberExclusionSQL), fetches the matching box sets
// (scope = any member matching the same filter, or a display
// name search hit), then merges the two sequences by the
// requested sort. Count and Limit/StartIndex (or the web
// cursor) cover the merged sequence: the item side is fetched
// as narrow sort keys up to offset+limit+boxsets, merged in
// Go, and only the page's items are materialised wide.

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"time"
)

// collapseEligible reports whether a filter is a shelf list
// that may fold: top-level or unscoped, not a children/resume
// listing, and its type set can contain collection members
// (movie/series/video). Anything else keeps members visible.
func collapseEligible(f ItemFilter) bool {
	if f.Resume || f.SeriesID > 0 {
		return false
	}
	if f.ParentID != nil && *f.ParentID != 0 {
		return false
	}
	if len(f.Types) == 0 {
		return true
	}
	for _, t := range f.Types {
		if t == ItemMovie || t == ItemSeries || t == ItemVideo {
			return true
		}
	}
	return false
}

// collapseModeCond is the collections-side predicate for a mode.
func collapseModeCond(mode CollapseMode) string {
	if mode == CollapseAll {
		return "TRUE"
	}
	return "c.collapse_shelf"
}

// liveMemberCountExpr counts a collection's live distinct
// members (identity-folded, same口径 as boxSetSelect).
const liveMemberCountExpr = `(SELECT COUNT(DISTINCT CASE
  WHEN m2.type IN ('series','movie') AND m2.identity_key<>''
  THEN m2.type || ':g:' || m2.library_id || ':' || m2.identity_key
  ELSE m2.type || ':id:' || m2.id END)
  FROM collection_items ci2
  JOIN items m2 ON m2.id=ci2.item_id AND m2.missing_rounds=0
  WHERE ci2.collection_id=c.id)`

// collapseMemberExclusionSQL hides items i that belong to a
// folding collection with at least two live members (a set
// down to one part shows that part again instead of a
// one-card box set). Two index-friendly branches: the member
// row itself, and any identity sibling of a member (the
// presented canonical copy may not be the row the collection
// names).
func collapseMemberExclusionSQL(mode CollapseMode) string {
	cond := collapseModeCond(mode)
	return fmt.Sprintf(`(NOT EXISTS (
    SELECT 1 FROM collection_items ci
    JOIN collections c ON c.id=ci.collection_id AND %[1]s
    WHERE ci.item_id=i.id AND %[2]s >= 2)
  AND NOT EXISTS (
    SELECT 1 FROM items m
    JOIN collection_items ci ON ci.item_id=m.id
    JOIN collections c ON c.id=ci.collection_id AND %[1]s
    WHERE i.type IN ('series','movie') AND i.identity_key<>''
      AND m.type=i.type AND m.library_id=i.library_id
      AND m.identity_key=i.identity_key AND m.missing_rounds=0
      AND %[2]s >= 2))`, cond, liveMemberCountExpr)
}

// CollapseMemberExclusionSQL exposes the member-exclusion
// predicate (alias i) for the 8320 pinyin index query, which
// builds its own item scan outside ListItems.
func CollapseMemberExclusionSQL(mode CollapseMode) string {
	return collapseMemberExclusionSQL(mode)
}

// shelfKey is the merged-sequence sort key shared by item rows
// (narrow fetch) and box set cards.
type shelfKey struct {
	id         int64 // negative for box sets (-collection id)
	name       string
	year       int
	rating     float64
	addedAt    time.Time
	updatedAt  time.Time
	runtime    int64
	lastPlayed *time.Time
	playCount  int
	seasonNo   int
	episodeNo  int
	box        *boxSetRow // non-nil for box set cards
}

func (r *boxSetRow) shelfKey() shelfKey {
	return shelfKey{
		id: -r.id, name: r.name, year: r.year, rating: r.rating,
		addedAt: r.addedAt, updatedAt: r.memberUpdatedAt,
		runtime: r.runtimeTicks, lastPlayed: r.lastPlayed,
		playCount: r.playCount, box: r,
	}
}

// compareShelfKeys mirrors listOrder(sort) in Go. Negative =
// a sorts first. Every order ends in the id tiebreaker (box
// set ids are negative, so a box set precedes a same-key item
// in ascending-id orders and follows it in descending ones —
// the same rule the SQL keyset cursor applies).
func compareShelfKeys(sortName string, a, b shelfKey) int {
	cmpInt := func(x, y int) int {
		if x < y {
			return -1
		} else if x > y {
			return 1
		}
		return 0
	}
	cmpInt64 := func(x, y int64) int {
		if x < y {
			return -1
		} else if x > y {
			return 1
		}
		return 0
	}
	cmpTime := func(x, y time.Time) int {
		if x.Before(y) {
			return -1
		} else if x.After(y) {
			return 1
		}
		return 0
	}
	cmpName := func() int {
		return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
	}
	chain := func(cs ...int) int {
		for _, c := range cs {
			if c != 0 {
				return c
			}
		}
		return 0
	}
	switch sortName {
	case "added_asc":
		return chain(cmpTime(a.addedAt, b.addedAt), cmpInt64(a.id, b.id))
	case "name":
		return chain(cmpName(), cmpInt64(a.id, b.id))
	case "name_desc":
		return chain(-cmpName(), cmpInt64(b.id, a.id))
	case "year_desc":
		return chain(cmpInt(b.year, a.year), cmpName(), cmpInt64(a.id, b.id))
	case "year_asc":
		return chain(cmpInt(a.year, b.year), cmpName(), cmpInt64(a.id, b.id))
	case "rating_desc":
		if a.rating != b.rating {
			if a.rating > b.rating {
				return -1
			}
			return 1
		}
		return chain(cmpTime(b.addedAt, a.addedAt), cmpInt64(b.id, a.id))
	case "rating_asc":
		if a.rating != b.rating {
			if a.rating < b.rating {
				return -1
			}
			return 1
		}
		return chain(cmpTime(a.addedAt, b.addedAt), cmpInt64(a.id, b.id))
	case "played_desc", "played_asc":
		// NULLS LAST in both directions (listOrder).
		if (a.lastPlayed == nil) != (b.lastPlayed == nil) {
			if a.lastPlayed == nil {
				return 1
			}
			return -1
		}
		if a.lastPlayed != nil && b.lastPlayed != nil {
			if c := cmpTime(*a.lastPlayed, *b.lastPlayed); c != 0 {
				if sortName == "played_desc" {
					return -c
				}
				return c
			}
		}
		if sortName == "played_desc" {
			return chain(cmpTime(b.addedAt, a.addedAt), cmpInt64(b.id, a.id))
		}
		return chain(cmpTime(a.addedAt, b.addedAt), cmpInt64(a.id, b.id))
	case "playcount_desc":
		return chain(cmpInt(b.playCount, a.playCount),
			cmpTime(b.addedAt, a.addedAt), cmpInt64(b.id, a.id))
	case "playcount_asc":
		return chain(cmpInt(a.playCount, b.playCount),
			cmpTime(a.addedAt, b.addedAt), cmpInt64(a.id, b.id))
	case "runtime_desc":
		return chain(cmpInt64(b.runtime, a.runtime), cmpInt64(b.id, a.id))
	case "runtime_asc":
		return chain(cmpInt64(a.runtime, b.runtime), cmpInt64(a.id, b.id))
	case "episode":
		return chain(cmpInt(a.seasonNo, b.seasonNo),
			cmpInt(a.episodeNo, b.episodeNo), cmpInt64(a.id, b.id))
	case "latest_desc":
		la, lb := a.addedAt, b.addedAt
		if a.updatedAt.After(la) {
			la = a.updatedAt
		}
		if b.updatedAt.After(lb) {
			lb = b.updatedAt
		}
		return chain(cmpTime(lb, la), cmpInt64(b.id, a.id))
	case "latest_asc":
		la, lb := a.addedAt, b.addedAt
		if a.updatedAt.After(la) {
			la = a.updatedAt
		}
		if b.updatedAt.After(lb) {
			lb = b.updatedAt
		}
		return chain(cmpTime(la, lb), cmpInt64(a.id, b.id))
	default: // added_desc
		return chain(cmpTime(b.addedAt, a.addedAt), cmpInt64(b.id, a.id))
	}
}

// collapsedBoxSets fetches the box sets to inject for filter f
// under mode: a set matches when any live member matches the
// filter scope (library/rule/types/genre/state/… — the same
// WHERE ListItems applies, minus search and minus the member
// exclusion itself), and, when searching, the term hits the
// display/raw name or any member name. When the inject mode
// equals the exclude mode (true collapse semantics) a set
// needs at least two live members; an explicit BoxSet listing
// (inject wider than exclude) includes every set.
func (s *Service) collapsedBoxSets(ctx context.Context, f ItemFilter, mode CollapseMode) ([]boxSetRow, error) {
	scope := f
	scope.Search = ""
	scope.SearchTokenized = false
	scope.ExcludeBoxSetMembers = CollapseNone
	scope.InjectBoxSets = CollapseNone
	scope.Cursor = ""
	scope.SamplePct = 0
	parts, err := buildListQueryParts(scope)
	if err != nil {
		return nil, err
	}
	args := append([]any{}, parts.countArgs...)
	conds := []string{collapseModeCond(mode)}
	if mode == f.ExcludeBoxSetMembers {
		conds = append(conds, liveMemberCountExpr+" >= 2")
	}
	scopeCond := fmt.Sprintf(
		`EXISTS (SELECT 1 FROM collection_items ci
		   JOIN items i ON i.id=ci.item_id
		   WHERE ci.collection_id=c.id AND (%s))`, parts.whereSQL)
	if mode != f.ExcludeBoxSetMembers {
		// Explicit BoxSet listing: an empty set has no member
		// to scope-match but still lists (pre-collapse mixed
		// Movie,BoxSet behaviour).
		scopeCond = "(" + scopeCond + ` OR NOT EXISTS (
		   SELECT 1 FROM collection_items ci
		   JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
		   WHERE ci.collection_id=c.id))`
	}
	conds = append(conds, scopeCond)
	if f.Search != "" {
		terms := []string{f.Search}
		if f.SearchTokenized {
			if toks := strings.Fields(f.Search); len(toks) > 1 {
				terms = toks
			}
		}
		for _, term := range terms {
			args = append(args, escapeLikeTerm(term))
			conds = append(conds, boxSetSearchCond(len(args)))
		}
	}
	rows, err := s.queryBoxSetRows(ctx,
		strings.Join(conds, " AND "), "", args, 0, 0)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return compareShelfKeys(f.Sort, rows[i].shelfKey(), rows[j].shelfKey()) < 0
	})
	return rows, nil
}

// pseudoItem renders a box set row as the shelf-card Item
// (Type boxset, ID -collectionID) the web surfaces render and
// the Emby DTO layer recognises.
func (r *boxSetRow) pseudoItem() Item {
	it := Item{
		ID: -r.id, CollectionID: r.id, CoverItemID: r.coverItem,
		LibraryID: r.libraryID, Type: ItemBoxSet, Name: r.name,
		Overview: r.overview, Year: r.year,
		CommunityRating: r.rating, RuntimeTicks: r.runtimeTicks,
		Genres: r.genres, ChildCount: r.childCount,
		AddedAt: r.addedAt, UpdatedAt: r.memberUpdatedAt,
		Played: r.played, Favorite: r.favorite,
		PlayCount: r.playCount, LastPlayedAt: r.lastPlayed,
		TmdbCollectionID: r.tmdbCollectionID,
	}
	if r.coverItem > 0 {
		it.PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", r.coverItem)
		it.BackdropURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=780", r.coverItem)
	}
	return it
}

// BoxSetPseudoItems materialises collapsed shelf cards by
// collection id, preserving input order (8320 search tails
// carry negative pseudo ids).
func (s *Service) BoxSetPseudoItems(ctx context.Context, collIDs []int64, userID int64) ([]Item, error) {
	if len(collIDs) == 0 {
		return []Item{}, nil
	}
	rows, err := s.queryBoxSetRows(ctx, "c.id = ANY($2)", "",
		[]any{userID, collIDs}, 0, 0)
	if err != nil {
		return nil, err
	}
	byID := map[int64]Item{}
	for i := range rows {
		byID[rows[i].id] = rows[i].pseudoItem()
	}
	out := make([]Item, 0, len(collIDs))
	for _, id := range collIDs {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

// mergedShelfKeys returns the merged sequence's sort keys up to
// the requested page end plus the full merged total. Item keys
// are fetched narrow (id + sort columns) under the same
// WHERE/order as the wide page query.
func (s *Service) mergedShelfKeys(ctx context.Context, f ItemFilter) ([]shelfKey, int, error) {
	boxes, err := s.collapsedBoxSets(ctx, f, f.InjectBoxSets)
	if err != nil {
		return nil, 0, err
	}
	parts, err := buildListQueryParts(f)
	if err != nil {
		return nil, 0, err
	}
	var itemTotal int
	if !f.SkipTotal {
		if err := s.pool.QueryRow(ctx, parts.countSQL, parts.countArgs...).
			Scan(&itemTotal); err != nil {
			return nil, 0, err
		}
	}
	// Item keys needed: every item that can land on or before
	// the page end. Offset paging: page end is offset+limit in
	// merged ranks, so that many items at most. Cursor paging:
	// the page is the first limit merged rows after the cursor.
	keyLimit := f.Offset + f.Limit + len(boxes)
	if f.Cursor != "" {
		keyLimit = f.Limit + len(boxes)
	}
	if f.Sort == "random" {
		keyLimit = f.Offset + f.Limit
	}
	join := ""
	if sortNeedsPlayState(f.Sort) {
		join = " LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$1"
	}
	args := append(append([]any{}, parts.pageWhereArgs...), keyLimit)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
SELECT i.id, i.name, i.year, i.community_rating, i.added_at,
  i.updated_at, i.runtime_ticks, i.season_no, i.episode_no,
  %s, %s
FROM items i%s WHERE %s AND $1::bigint >= 0 ORDER BY %s LIMIT $%d`,
		playStateKeyCols(f.Sort, "ps.last_played_at", "NULL::timestamptz"),
		playStateKeyCols(f.Sort, "COALESCE(ps.play_count,0)", "0"),
		join, parts.pageWhere, parts.order, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var keys []shelfKey
	for rows.Next() {
		var k shelfKey
		if err := rows.Scan(&k.id, &k.name, &k.year, &k.rating,
			&k.addedAt, &k.updatedAt, &k.runtime, &k.seasonNo,
			&k.episodeNo, &k.lastPlayed, &k.playCount); err != nil {
			return nil, 0, err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	boxKeys := make([]shelfKey, 0, len(boxes))
	for i := range boxes {
		boxKeys = append(boxKeys, boxes[i].shelfKey())
	}
	if f.Cursor != "" {
		// Box sets at or before the cursor were on earlier
		// pages; the item keys already start after it.
		cur, cerr := decodeCursor(f.Cursor, f.Sort)
		if cerr != nil {
			return nil, 0, cerr
		}
		ck := cursorShelfKey(cur)
		kept := boxKeys[:0]
		for _, bk := range boxKeys {
			if compareShelfKeys(f.Sort, bk, ck) > 0 {
				kept = append(kept, bk)
			}
		}
		boxKeys = kept
	}
	if f.Sort == "random" {
		// A shuffle has no stable merged order (Emby random
		// paging is likewise unstable): box sets join this
		// page's shuffle and the page slices from it.
		merged := append(keys, boxKeys...)
		rand.Shuffle(len(merged), func(i, j int) {
			merged[i], merged[j] = merged[j], merged[i]
		})
		total := itemTotal + len(boxes)
		if f.SkipTotal {
			total = len(merged)
		}
		return merged, total, nil
	}
	merged := make([]shelfKey, 0, len(keys)+len(boxKeys))
	i, j := 0, 0
	for i < len(keys) && j < len(boxKeys) {
		if compareShelfKeys(f.Sort, keys[i], boxKeys[j]) <= 0 {
			merged = append(merged, keys[i])
			i++
		} else {
			merged = append(merged, boxKeys[j])
			j++
		}
	}
	merged = append(merged, keys[i:]...)
	merged = append(merged, boxKeys[j:]...)
	total := itemTotal + len(boxes)
	if f.SkipTotal {
		total = len(merged)
	}
	return merged, total, nil
}

func playStateKeyCols(sortName, withPS, without string) string {
	if sortNeedsPlayState(sortName) {
		return withPS
	}
	return without
}

// cursorShelfKey rebuilds the sort key a web cursor encodes
// (cursor.go) so box sets page by the same keyset rule.
func cursorShelfKey(c *listCursor) shelfKey {
	k := shelfKey{
		id: c.ID, name: c.Name, year: c.Year, rating: c.Rating,
		addedAt:   time.UnixMicro(c.AddedMicro).UTC(),
		updatedAt: time.UnixMicro(c.AddedMicro).UTC(),
		seasonNo:  c.Season, episodeNo: c.Episode,
	}
	if c.LastPlayedMicro != nil {
		lp := time.UnixMicro(*c.LastPlayedMicro).UTC()
		k.lastPlayed = &lp
	}
	return k
}

// listItemsCollapsed is ListItems with BoxSet injection: merge
// keys, slice the page, materialise only the page's items.
func (s *Service) listItemsCollapsed(ctx context.Context, f ItemFilter) ([]Item, int, error) {
	merged, total, err := s.mergedShelfKeys(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	start := f.Offset
	if f.Cursor != "" || f.Sort == "random" {
		start = 0
		if f.Sort == "random" {
			start = f.Offset
		}
	}
	if start > len(merged) {
		start = len(merged)
	}
	end := start + f.Limit
	if end > len(merged) {
		end = len(merged)
	}
	page := merged[start:end]
	var ids []int64
	for _, k := range page {
		if k.box == nil {
			ids = append(ids, k.id)
		}
	}
	items, err := s.GetItemsByIDs(ctx, ids, f.UserID)
	if err != nil {
		return nil, 0, err
	}
	byID := map[int64]Item{}
	for _, it := range items {
		byID[it.ID] = it
	}
	out := make([]Item, 0, len(page))
	for _, k := range page {
		if k.box != nil {
			out = append(out, k.box.pseudoItem())
		} else if it, ok := byID[k.id]; ok {
			out = append(out, it)
		}
	}
	if f.SkipTotal {
		total = len(out)
	}
	return out, total, nil
}

// boxSetRow rebuilds the DTO row from a pseudo shelf card.
func (it *Item) boxSetRow() boxSetRow {
	return boxSetRow{
		id: it.CollectionID, name: it.Name, overview: it.Overview,
		childCount: it.ChildCount, coverItem: it.CoverItemID,
		createdAt: it.AddedAt, updatedAt: it.UpdatedAt,
		year: it.Year, rating: it.CommunityRating,
		addedAt: it.AddedAt, memberUpdatedAt: it.UpdatedAt,
		runtimeTicks: it.RuntimeTicks, genres: it.Genres,
		libraryID: it.LibraryID, tmdbCollectionID: it.TmdbCollectionID,
		played: it.Played, favorite: it.Favorite,
		playCount: it.PlayCount, lastPlayed: it.LastPlayedAt,
	}
}
