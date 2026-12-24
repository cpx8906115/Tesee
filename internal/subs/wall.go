package subs

import (
	"context"
	"net/url"
	"strconv"
)

// ListEnriched is List plus poster-wall enrichment （海报墙 +
// 缺集角标 + 入库状态， MpTtdLink-style, single-app): each
// subscription gains a same-origin poster proxy URL (from the
// in-library item, keyed by media_type+tmdb_id so a movie and a
// series sharing a TMDB id never cross) and have/missing episode
// counts judged against the library, the same口径 as Missing().
// Bulk queries only — no per-subscription round trips, so a
// 700-subscription wall stays three queries.
func (e *Engine) ListEnriched(ctx context.Context, status string) ([]Subscription, error) {
	subs, err := e.List(ctx, status)
	if err != nil || len(subs) == 0 {
		return subs, err
	}
	ids := make([]int64, 0, len(subs))
	seen := map[int64]bool{}
	for _, s := range subs {
		if s.TmdbID > 0 && !seen[s.TmdbID] {
			seen[s.TmdbID] = true
			ids = append(ids, s.TmdbID)
		}
	}
	if len(ids) == 0 {
		return subs, nil
	}

	// Posters: first non-empty poster_path per (type, tmdb_id).
	posters := map[string]string{}
	rows, err := e.pool.Query(ctx, `
SELECT type, tmdb_id, poster_path FROM items
WHERE tmdb_id = ANY($1) AND type IN ('movie','series')
  AND poster_path <> '' AND missing_rounds=0
ORDER BY id`, ids)
	if err == nil {
		for rows.Next() {
			var typ, path string
			var tmdb int64
			if rows.Scan(&typ, &tmdb, &path) == nil {
				key := typ + "/" + strconv.FormatInt(tmdb, 10)
				if _, ok := posters[key]; !ok {
					posters[key] = path
				}
			}
		}
		rows.Close()
	}

	// TV coverage: distinct in-library episodes per (tmdb, season).
	haveTV := map[[2]int64]map[int]bool{}
	rows, err = e.pool.Query(ctx, `
SELECT s.tmdb_id, e.season_no, e.episode_no FROM items e
JOIN items s ON s.id=e.series_id AND s.type='series'
WHERE s.tmdb_id = ANY($1) AND e.type='episode'
  AND e.missing_rounds=0 AND e.episode_no>0`, ids)
	if err == nil {
		for rows.Next() {
			var tmdb int64
			var season, ep int
			if rows.Scan(&tmdb, &season, &ep) == nil {
				k := [2]int64{tmdb, int64(season)}
				if haveTV[k] == nil {
					haveTV[k] = map[int]bool{}
				}
				haveTV[k][ep] = true
			}
		}
		rows.Close()
	}

	// Movie presence.
	haveMovie := map[int64]bool{}
	rows, err = e.pool.Query(ctx, `
SELECT DISTINCT tmdb_id FROM items
WHERE tmdb_id = ANY($1) AND type='movie' AND missing_rounds=0`, ids)
	if err == nil {
		for rows.Next() {
			var tmdb int64
			if rows.Scan(&tmdb) == nil {
				haveMovie[tmdb] = true
			}
		}
		rows.Close()
	}

	for i := range subs {
		s := &subs[i]
		typ := "series"
		if s.MediaType == MediaMovie {
			typ = "movie"
		}
		if p := posters[typ+"/"+strconv.FormatInt(s.TmdbID, 10)]; p != "" {
			s.Poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(p)
		}
		if s.MediaType == MediaMovie {
			if haveMovie[s.TmdbID] {
				s.HaveCount = 1
			} else {
				s.MissingCount = 1
			}
			continue
		}
		have := haveTV[[2]int64{s.TmdbID, int64(s.Season)}]
		s.HaveCount = len(have)
		eps := make([]int, 0, len(have))
		for ep := range have {
			eps = append(eps, ep)
		}
		if m := MissingEpisodes(*s, eps); m != nil {
			s.MissingCount = len(m)
		}
	}
	return subs, nil
}
