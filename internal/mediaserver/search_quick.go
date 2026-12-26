package mediaserver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// QuickSearch is the topbar/search-page typeahead path. The full
// ListItems query pays for a total COUNT, wide DTO columns, art
// fallback, play-state/favorite joins, child/episode/unplayed
// laterals, canonical-shell ranking and quality badges — none of
// which a typeahead renders. On NAS that measured 1.0–2.6s per
// keystroke under background load (2026-12-23), while the actual
// name match is ~5–15ms. QuickSearch selects only the rendered
// fields and skips the total; duplicate series/movie shells
// fold by the canonical-shell predicate over the matched set
// (identity-index probe per match), with a Go identity dedupe
// over the small over-fetch as a belt.
// collapse folds marked two-part sets into one BoxSet card
// (:8320 typeahead); the :8220 management typeahead keeps
// parts individually reachable.
func (s *Service) QuickSearch(ctx context.Context, query string, limit int, collapse bool) ([]Item, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []Item{}, nil
	}
	if limit <= 0 {
		limit = 8
	}
	if limit > 50 {
		limit = 50
	}
	escaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	args := []any{query, escaper.Replace(query)}
	charsCond := ""
	if chars, ok := cjkChars(query); ok {
		args = append(args, strings.Join(chars, ","))
		charsCond = fmt.Sprintf(" AND i.name_chars @> string_to_array($%d, ',')", len(args))
	}
	excludeCond := ""
	if collapse {
		excludeCond = " AND " + collapseMemberExclusionSQL(CollapseMarked)
	}
	args = append(args, limit*3)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
SELECT i.id, i.library_id, i.type, i.name, i.year, i.tmdb_id, i.identity_key,
  i.added_at,
  CASE WHEN lower(i.name)=lower($1) THEN 0
       WHEN lower(i.name) LIKE lower($2) || '%%' ESCAPE '\' THEN 1
       WHEN lower(i.sort_name) LIKE lower($2) || '%%' ESCAPE '\' THEN 2
       ELSE 3 END,
  CASE WHEN i.type='series' THEN (
    SELECT COUNT(*) FROM (
      SELECT DISTINCT e.season_no, e.episode_no,
        CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
      FROM items e
      JOIN items g ON g.id=e.series_id AND g.type='series'
        AND (`+identityGroupMatch("i", "g")+`
          OR (i.identity_key='' AND g.id=i.id))
      WHERE e.type='episode' AND e.missing_rounds=0
    ) d
  ) ELSE 0 END
FROM items i
WHERE i.missing_rounds=0 AND i.parent_id IS NULL
  AND i.type = ANY(ARRAY['movie','series','video','album','audiobook'])
  AND (i.name ILIKE '%%' || $2 || '%%' ESCAPE '\'
    OR i.sort_name ILIKE '%%' || $2 || '%%' ESCAPE '\')%s
  AND (i.type<>'series' OR EXISTS (
    SELECT 1 FROM items e WHERE e.series_id=i.id
      AND e.type='episode' AND e.missing_rounds=0))
  AND (i.type NOT IN ('album','audiobook') OR EXISTS (
    SELECT 1 FROM items c WHERE c.parent_id=i.id
      AND c.type='audio' AND c.missing_rounds=0))
  AND `+canonicalShellPred("i")+excludeCond+`
ORDER BY
  CASE WHEN lower(i.name)=lower($1) THEN 0
       WHEN lower(i.name) LIKE lower($2) || '%%' ESCAPE '\' THEN 1
       WHEN lower(i.sort_name) LIKE lower($2) || '%%' ESCAPE '\' THEN 2
       ELSE 3 END,
  i.added_at DESC, i.id DESC
LIMIT $%d`, charsCond, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type hit struct {
		rank    int
		addedAt time.Time
		it      Item
	}
	var hits []hit
	seenShell := map[string]bool{}
	for rows.Next() {
		var it Item
		var identityKey string
		var addedAt time.Time
		var rank int
		if err := rows.Scan(&it.ID, &it.LibraryID, &it.Type, &it.Name,
			&it.Year, &it.TmdbID, &identityKey, &addedAt, &rank,
			&it.EpisodeCount); err != nil {
			return nil, err
		}
		if (it.Type == ItemSeries || it.Type == ItemMovie) &&
			(identityKey != "" || it.TmdbID > 0) {
			key := fmt.Sprintf("%d:%s:%s:%d", it.LibraryID, it.Type,
				identityKey, it.TmdbID)
			if seenShell[key] {
				continue
			}
			seenShell[key] = true
		}
		it.AddedAt = addedAt
		hits = append(hits, hit{rank: rank, addedAt: addedAt, it: it})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if collapse {
		zero := int64(0)
		boxes, err := s.collapsedBoxSets(ctx, ItemFilter{
			ParentID: &zero, Search: query, Sort: "added_desc",
			Types:                []string{ItemMovie, ItemSeries, ItemVideo},
			ExcludeBoxSetMembers: CollapseMarked,
			InjectBoxSets:        CollapseMarked,
		}, CollapseMarked)
		if err != nil {
			return nil, err
		}
		lowerQ := strings.ToLower(query)
		for i := range boxes {
			rank := 3
			switch name := strings.ToLower(boxes[i].name); {
			case name == lowerQ:
				rank = 0
			case strings.HasPrefix(name, lowerQ):
				rank = 1
			}
			hits = append(hits, hit{rank: rank,
				addedAt: boxes[i].addedAt, it: boxes[i].pseudoItem()})
		}
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].rank != hits[j].rank {
				return hits[i].rank < hits[j].rank
			}
			if !hits[i].addedAt.Equal(hits[j].addedAt) {
				return hits[i].addedAt.After(hits[j].addedAt)
			}
			return hits[i].it.ID > hits[j].it.ID
		})
	}
	out := []Item{}
	for _, h := range hits {
		out = append(out, h.it)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// EscapeLike escapes LIKE/ILIKE wildcards so %/_ in a user query
// search literally (shared by the 8360 music search, which used
// to pass the raw query: searching "%" matched every track).
func EscapeLike(q string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
}

// NameCharsCond returns the name_chars GIN pre-filter condition
// for a pure-CJK query ("" when not applicable), appending its
// arg. placeholder is the 1-based index the new arg will take.
// Without it a substring ILIKE over ~141k tracks seq-scans;
// ListItems/QuickSearch already pre-filter this way.
func NameCharsCond(query string, placeholder int) (string, string, bool) {
	chars, ok := cjkChars(query)
	if !ok {
		return "", "", false
	}
	return fmt.Sprintf(" AND i.name_chars @> string_to_array($%d, ',')", placeholder),
		strings.Join(chars, ","), true
}

// SearchCond returns the WHERE fragment + args for a user
// search term against items alias i: escaped ILIKE over name
// and sort_name (pinyin) plus the name_chars GIN pre-filter
// for pure-CJK queries. placeholder is the 1-based index the
// escaped term will occupy; the name_chars arg (when
// applicable) takes placeholder+1. Shared by Subsonic,
// Navidrome-native and OpenAPI search so "%" never matches
// the whole library on any surface.
func SearchCond(query string, placeholder int) (string, []any) {
	cond := fmt.Sprintf(` AND (i.name ILIKE '%%'||$%d||'%%' ESCAPE '\'`+
		` OR i.sort_name ILIKE '%%'||$%d||'%%' ESCAPE '\')`,
		placeholder, placeholder)
	args := []any{EscapeLike(query)}
	if chars, arg, ok := NameCharsCond(query, placeholder+1); ok {
		cond += chars
		args = append(args, arg)
	}
	return cond, args
}
