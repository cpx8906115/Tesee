package mediaserver

// Web-player support endpoints data (batch 5): version picker,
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
WHERE type=$1 AND id<>$2 AND tmdb_id=$3 AND tmdb_id>0`
	args := []any{it.Type, it.ID, it.TmdbID}
	if it.TmdbID <= 0 {
		q = `
SELECT id, name, path, source_path, is_strm, file_size, added_at
FROM items
WHERE type=$1 AND id<>$2 AND name=$3 AND year=$4`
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
// (season/episode order), or ErrNotFound.
func (s *Service) NextEpisode(ctx context.Context, it *Item) (*Item, error) {
	if it.Type != ItemEpisode || it.SeriesID == 0 {
		return nil, ErrNotFound
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
SELECT id FROM items
WHERE series_id=$1 AND type='episode'
  AND (season_no, episode_no, id) > ($2, $3, $4)
ORDER BY season_no, episode_no, id LIMIT 1`,
		it.SeriesID, it.SeasonNo, it.EpisodeNo, it.ID).Scan(&id)
	if err != nil {
		return nil, ErrNotFound
	}
	return s.GetItem(ctx, id, 0)
}

// StreamItem serves playback for the web player (cookie auth is
// applied by the caller). 404 when the item is not playable.
func (s *Service) StreamItem(w http.ResponseWriter, r *http.Request, id int64) {
	it, err := s.GetItem(r.Context(), id, 0)
	if err != nil || !it.Playable() {
		http.Error(w, "not playable", http.StatusNotFound)
		return
	}
	s.serveStream(w, r, it)
}
