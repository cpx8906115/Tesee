package mediaserver

// Web-player support endpoints data: version picker,
// next-episode, cookie-authenticated stream + progress. Media bytes
// are never proxied: local files Range, STRM/URL 302 (serveStream).

import (
	"context"
	"net/http"
	"strconv"
)

func itoa(n int) string { return strconv.Itoa(n) }

// Versions returns other playable items that are the same work:
// same TMDB id + type (and season/episode for episodes). Without a
// TMDB id it falls back to same name+year+type. Always includes self
// first so the picker can mark the current version.
func (s *Service) Versions(ctx context.Context, it *Item) ([]Item, error) {
	// Split the OR predicate by branch so each uses its index
	// (tmdb_type_ep / type_name_year) instead of a generic plan.
	q := `
SELECT id, name, path, source_path, is_strm, file_size, added_at
FROM items
WHERE type=$1 AND id<>$2 AND tmdb_id=$3 AND tmdb_id>0 AND missing_rounds=0`
	args := []any{it.Type, it.ID, it.TmdbID}
	if it.TmdbID <= 0 {
		q = `
SELECT id, name, path, source_path, is_strm, file_size, added_at
FROM items
WHERE type=$1 AND id<>$2 AND name=$3 AND year=$4 AND missing_rounds=0`
		args = []any{it.Type, it.ID, it.Name, it.Year}
	}
	if it.Type == ItemEpisode {
		q += " AND season_no=$" + itoa(len(args)+1) + " AND episode_no=$" + itoa(len(args)+2)
		args = append(args, it.SeasonNo, it.EpisodeNo)
	}
	q += `
ORDER BY file_size DESC, id
LIMIT 20`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Item{*it}
	for rows.Next() {
		var v Item
		v.Type = it.Type
		if err := rows.Scan(&v.ID, &v.Name, &v.Path, &v.SourcePath,
			&v.IsStrm, &v.FileSize, &v.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// NextEpisode returns the following episode in the same series
// (season/episode order, merged across duplicate shells), or
// ErrNotFound.
func (s *Service) NextEpisode(ctx context.Context, it *Item) (*Item, error) {
	if it.Type != ItemEpisode || it.SeriesID == 0 {
		return nil, ErrNotFound
	}
	var id int64
	// Union across duplicate shells (merge.go): the next
	// distinct (season, episode) in the group, best copy first.
	err := s.pool.QueryRow(ctx, `
SELECT e.id FROM items e
JOIN items s ON s.id=e.series_id
JOIN items cur ON cur.id=$1
WHERE e.type='episode' AND e.missing_rounds=0
  AND ((cur.tmdb_id>0 AND s.type='series'
		AND s.library_id=cur.library_id AND s.tmdb_id=cur.tmdb_id)
	OR (cur.tmdb_id=0 AND e.series_id=cur.id))
  AND (e.season_no, e.episode_no) > ($2, $3)
ORDER BY e.season_no, e.episode_no, e.file_size DESC, e.id LIMIT 1`,
		it.SeriesID, it.SeasonNo, it.EpisodeNo).Scan(&id)
	if err != nil {
		return nil, ErrNotFound
	}
	return s.GetItem(ctx, id, 0)
}

// streamItem loads only the fields stream serving + prefetch
// need. The full GetItem (child/episode-count subqueries,
// play-state join) ran twice on the 8320 path (handler check +
// StreamItem) before the first byte.
func (s *Service) streamItem(ctx context.Context, id int64) (*Item, error) {
	var it Item
	err := s.pool.QueryRow(ctx, `
SELECT id, type, path, COALESCE(source_path,''),
       COALESCE(series_id,0), season_no, episode_no
FROM items WHERE id=$1 AND missing_rounds=0`, id).Scan(&it.ID, &it.Type, &it.Path,
		&it.SourcePath, &it.SeriesID, &it.SeasonNo, &it.EpisodeNo)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// StreamItem serves playback for the web player (cookie auth is
// applied by the caller). 404 when the item is not playable.
// userID > 0 records the play start asynchronously (GET only;
// HEAD probes must not write play records).
func (s *Service) StreamItem(w http.ResponseWriter, r *http.Request, id, userID int64) {
	it, err := s.streamItem(r.Context(), id)
	if err != nil || !it.Playable() {
		http.Error(w, "not playable", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		s.RecordPlayStartAsync(r.Context(), userID, id, r.UserAgent())
	}
	s.serveStream(w, r, it)
}
