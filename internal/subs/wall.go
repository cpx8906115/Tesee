package subs

import (
	"context"
	"net/url"
	"strconv"
	"time"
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

	// Accepted range0 packs: wall shows 已接受整包·等待入库对账
	// with the reconcile time instead of looking idle.
	subIDs := make([]int64, 0, len(subs))
	for _, s := range subs {
		subIDs = append(subIDs, s.ID)
	}
	acceptedPack := map[int64]time.Time{}
	rows, err = e.pool.Query(ctx, `
SELECT sub_id, MIN(updated_at) FROM sub_candidates
WHERE sub_id = ANY($1) AND status='accepted' AND episode_from<=0
GROUP BY sub_id`, subIDs)
	if err == nil {
		for rows.Next() {
			var subID int64
			var at time.Time
			if rows.Scan(&subID, &at) == nil {
				acceptedPack[subID] = at
			}
		}
		rows.Close()
	}

	epLists, epSums, epNext := e.episodeStatesForWall(ctx, subIDs)
	for i := range subs {
		s := &subs[i]
		if sum, ok := epSums[s.ID]; ok && sum.Total > 0 {
			s.EpisodeSummary = &sum
			s.Episodes = epLists[s.ID]
			s.NextReconcileAt = epNext[s.ID]
		}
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
		// HaveCount is range-scoped like MissingCount: with a
		// followed range, episodes outside it are neither
		// have nor missing on the card.
		if s.EpisodeFrom > 0 || s.EpisodeTo > 0 {
			lo := s.EpisodeFrom
			if lo <= 0 {
				lo = 1
			}
			hi := s.EpisodeTo
			if hi <= 0 {
				hi = s.TotalEpisodes
			}
			for ep := range have {
				if ep >= lo && (hi <= 0 || ep <= hi) {
					s.HaveCount++
				}
			}
		} else {
			s.HaveCount = len(have)
		}
		eps := make([]int, 0, len(have))
		for ep := range have {
			eps = append(eps, ep)
		}
		e.loadAiring(ctx, s)
		if m := capMissingToAired(*s, eps, MissingEpisodes(*s, eps)); m != nil {
			s.MissingCount = len(m)
		}
		if at, ok := acceptedPack[s.ID]; ok && s.MediaType != MediaMovie {
			s.AcceptedPack = true
			reconcileAt := at.Add(range0ReconcileAfter)
			s.ReconcileAt = &reconcileAt
		}
	}
	return subs, nil
}
