package mediaserver

import (
	"context"
	"fmt"
	"strings"
)

// QuickSearch is the topbar/search-page typeahead path. The full
// ListItems query pays for a total COUNT, wide DTO columns, art
// fallback, play-state/favorite joins, child/episode/unplayed
// laterals, canonical-shell ranking and quality badges — none of
// which a typeahead renders. On NAS that measured 1.0–2.6s per
// keystroke under background load (2026-12-23), while the actual
// name match is ~5–15ms. QuickSearch selects only the rendered
// fields, skips the total, and dedupes duplicate series shells
// in Go over a small over-fetch.
func (s *Service) QuickSearch(ctx context.Context, query string, limit int) ([]Item, error) {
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
	args = append(args, limit*3)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
SELECT i.id, i.library_id, i.type, i.name, i.year, i.tmdb_id,
  CASE WHEN i.type='series' THEN (
    SELECT COUNT(*) FROM (
      SELECT DISTINCT e.season_no, e.episode_no,
        CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
      FROM items e
      JOIN items g ON g.id=e.series_id AND g.type='series'
        AND ((i.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
          OR (i.tmdb_id=0 AND g.id=i.id))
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
	out := []Item{}
	seenSeries := map[string]bool{}
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.ID, &it.LibraryID, &it.Type, &it.Name,
			&it.Year, &it.TmdbID, &it.EpisodeCount); err != nil {
			return nil, err
		}
		if it.Type == ItemSeries && it.TmdbID > 0 {
			key := fmt.Sprintf("%d:%d", it.LibraryID, it.TmdbID)
			if seenSeries[key] {
				continue
			}
			seenSeries[key] = true
		}
		out = append(out, it)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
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
