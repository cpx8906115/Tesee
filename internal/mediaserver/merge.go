package mediaserver

import "context"

// Presentation-layer merge of duplicate series shells.
//
// The same show scanned from two roots of one library (115 +
// Guangya) lands as two series rows with the same (library_id,
// tmdb_id), each holding only its root's seasons/episodes — a
// player opening the smaller shell saw a fraction of the show
// (牧神记: 98 eps on one root, only E88 on the other). Storage
// and scanning stay untouched; every read path presents the
// group as one series:
//
//   - lists keep only the canonical shell (most distinct
//     episodes, tie: lowest id);
//   - seasons/episodes of any shell are the union across the
//     group, deduped by season number / (season, episode),
//     keeping one playable copy (in-progress > played >
//     larger file > lowest id, so resume state survives);
//   - episode/unplayed counts and the season child count are
//     computed over the distinct union, so badges read the
//     merged total and a played copy marks the episode played;
//   - season/episode rows in list results have SeriesID /
//     ParentID rewritten to the canonical series/season ids,
//     so clients see one consistent tree.
//
// Series without a TMDB id never merge across shells (no
// reliable identity), but duplicate episode copies inside one
// shell still dedupe. Movies are not merged (version picker
// territory).

// ownEpisodeCount counts distinct (season, episode) under one
// shell — the canonical-shell ranking key. seriesIDExpr is the
// shell id expression; epAlias must be unique in the query.
func ownEpisodeCount(seriesIDExpr, epAlias string) string {
	// Missing episodes (file gone, awaiting deletion rounds)
	// never count; episode_no=0 rows have no identity to fold
	// on, so each counts as its own row.
	return `(SELECT COUNT(*) FROM (SELECT DISTINCT ` + epAlias + `.season_no,` + epAlias + `.episode_no,
		CASE WHEN ` + epAlias + `.episode_no>0 THEN 0 ELSE ` + epAlias + `.id END
		FROM items ` + epAlias + ` WHERE ` + epAlias + `.type='episode'
		AND ` + epAlias + `.missing_rounds=0
		AND ` + epAlias + `.series_id=` + seriesIDExpr + `) d_` + epAlias + `)`
}

// seasonOwnEpisodeCount counts distinct episodes of one season
// number under one shell — the canonical-season ranking key.
func seasonOwnEpisodeCount(seasonAlias, seriesIDExpr, epAlias string) string {
	return `(SELECT COUNT(*) FROM (SELECT DISTINCT ` + epAlias + `.episode_no,
		CASE WHEN ` + epAlias + `.episode_no>0 THEN 0 ELSE ` + epAlias + `.id END
		FROM items ` + epAlias + `
		WHERE ` + epAlias + `.type='episode' AND ` + epAlias + `.missing_rounds=0
		AND ` + epAlias + `.series_id=` + seriesIDExpr + `
		AND ` + epAlias + `.season_no=` + seasonAlias + `.season_no) d_` + epAlias + `)`
}

// canonicalSeriesPred keeps, per (library, tmdb) group, only the
// shell with the most distinct episodes (tie: lowest id).
// Non-series rows and tmdb-less series always pass.
func canonicalSeriesPred(alias string) string {
	own := ownEpisodeCount(alias+".id", "ce")
	other := ownEpisodeCount("o.id", "oe")
	return `(` + alias + `.type<>'series' OR ` + alias + `.tmdb_id=0 OR NOT EXISTS (
		SELECT 1 FROM items o WHERE o.type='series' AND o.missing_rounds=0
		AND o.tmdb_id>0 AND o.library_id=` + alias + `.library_id AND o.tmdb_id=` + alias + `.tmdb_id
		AND o.id<>` + alias + `.id
		AND (` + other + ` > ` + own + ` OR (` + other + ` = ` + own + ` AND o.id<` + alias + `.id))))`
}

// CanonicalSeriesSQL exports canonicalSeriesPred for list
// queries outside this package (pinyin title index).
func CanonicalSeriesSQL(alias string) string { return canonicalSeriesPred(alias) }

// seasonDedupePred keeps one season row per season number in a
// merge group (or per shell when tmdb-less): the copy whose
// shell holds the most episodes of that season, then the
// fuller shell, then lowest id. Non-season rows always pass.
// The group join probes idx_items_series_group, then seasons
// by parent index — no per-row scans.
func seasonDedupePred(alias string) string {
	own := seasonOwnEpisodeCount(alias, alias+".parent_id", "se")
	other := seasonOwnEpisodeCount("o", "o.parent_id", "soe")
	ownShell := ownEpisodeCount(alias+".parent_id", "spe")
	otherShell := ownEpisodeCount("o.parent_id", "spoe")
	// Orphan season rows (parent is an old season/folder row or
	// NULL, tmdb_id often 0) identify their show through their
	// episodes' series_id. Without this they duplicated the
	// normal season card of the same number (tmdb=0 orphans
	// never matched the parent-shell group join above).
	orphan := `(NOT EXISTS (SELECT 1 FROM items px WHERE px.id=` + alias + `.parent_id AND px.type='series'))`
	otherOrphan := `(NOT EXISTS (SELECT 1 FROM items px WHERE px.id=o.parent_id AND px.type='series'))`
	// alias orphan's episodes belong to o's shell group.
	orphanInOtherGroup := `EXISTS (
		SELECT 1 FROM items e
		JOIN items es ON es.id=e.series_id AND es.type='series'
		JOIN items g ON g.id=o.parent_id AND g.type='series'
			AND ((es.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=es.library_id AND g.tmdb_id=es.tmdb_id)
				OR g.id=es.id)
		WHERE e.parent_id=` + alias + `.id AND e.type='episode' AND e.missing_rounds=0)`
	// Both orphan, same episode group: fuller direct child set
	// wins, then lowest id.
	bothOrphanSameGroup := `EXISTS (
		SELECT 1 FROM items e1
		JOIN items es1 ON es1.id=e1.series_id AND es1.type='series'
		JOIN items e2 ON e2.parent_id=o.id AND e2.type='episode' AND e2.missing_rounds=0
		JOIN items es2 ON es2.id=e2.series_id AND es2.type='series'
			AND ((es1.tmdb_id>0 AND es2.tmdb_id>0 AND es2.library_id=es1.library_id AND es2.tmdb_id=es1.tmdb_id)
				OR es2.id=es1.id)
		WHERE e1.parent_id=` + alias + `.id AND e1.type='episode' AND e1.missing_rounds=0)`
	directCount := func(a string) string {
		return `(SELECT COUNT(DISTINCT e.episode_no) FROM items e
			WHERE e.parent_id=` + a + `.id AND e.type='episode' AND e.missing_rounds=0)`
	}
	return `(` + alias + `.type<>'season' OR NOT EXISTS (
		SELECT 1 FROM items o
		WHERE o.type='season' AND o.missing_rounds=0 AND o.season_no=` + alias + `.season_no AND o.id<>` + alias + `.id
		AND (
			-- Normal group dedupe (parent shells).
			(EXISTS (
				SELECT 1 FROM items pi
				JOIN items g ON g.id=o.parent_id AND g.type='series'
					AND ((pi.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=pi.library_id AND g.tmdb_id=pi.tmdb_id)
						OR (pi.tmdb_id=0 AND g.id=pi.id))
				WHERE pi.id=` + alias + `.parent_id)
			AND (` + other + ` > ` + own + `
				OR (` + other + ` = ` + own + ` AND (` + otherShell + ` > ` + ownShell + `
					OR (` + otherShell + ` = ` + ownShell + ` AND o.id<` + alias + `.id)))))
			-- Orphan alias vs normal season of its show: the
			-- normal card wins (episode union still reaches
			-- the orphan's episodes by season number).
			OR (` + orphan + ` AND NOT ` + otherOrphan + ` AND ` + orphanInOtherGroup + `)
			-- Orphan vs orphan of the same show/season.
			OR (` + orphan + ` AND ` + otherOrphan + ` AND ` + bothOrphanSameGroup + `
				AND (` + directCount("o") + ` > ` + directCount(alias) + `
					OR (` + directCount("o") + ` = ` + directCount(alias) + ` AND o.id<` + alias + `.id)))
		)))`
}

// episodeStateRank ranks an episode copy by the user's state:
// in-progress (2) > played (1) > untouched (0), so dedupe
// never hides the copy carrying the resume point.
func episodeStateRank(alias, userParam string) string {
	return `COALESCE((SELECT CASE WHEN p.position_ticks>0 AND NOT p.played THEN 2
		WHEN p.played THEN 1 ELSE 0 END FROM play_states p
		WHERE p.item_id=` + alias + `.id AND p.user_id=` + userParam + `),0)`
}

// copySizeExpr is a copy's real media size in bytes: the probed
// media_streams.size_bytes when known, else the local file size.
// items.file_size must never rank STRM copies — for a .strm it
// is the length of the pointer text, so ranking by it picked
// the copy with the longest URL, not the largest media (618
// duplicate episodes presented the wrong copy, 2026-12-18
// audit P1-1). Unprobed STRMs therefore size 0 and fall through
// to the id tiebreaker instead of a fabricated size.
func copySizeExpr(alias string) string {
	return `COALESCE(NULLIF((SELECT ms.size_bytes FROM media_streams ms
		WHERE ms.item_id=` + alias + `.id),0),
		CASE WHEN ` + alias + `.is_strm THEN 0 ELSE ` + alias + `.file_size END)`
}

// copyPlayableRank is 1 for a copy with a playable source, 0
// for an empty-source row (dangling-symlink STRM ingested
// without a target): empty-source copies always rank last, so
// a playable sibling wins dedupe/NextUp/next-episode even when
// the empty copy carries play state.
func copyPlayableRank(alias string) string {
	// A local file plays via path even when source_path is
	// empty (imported rows); only a STRM without a target is
	// unplayable.
	return `(CASE WHEN ` + alias + `.is_strm
		AND COALESCE(` + alias + `.source_path,'')='' THEN 0 ELSE 1 END)`
}

// copyRankTuple is the full duplicate-copy ranking shared by
// episode dedupe, NextUp, next-episode, versions and prefetch:
// playable source first, then user state (resume survives),
// then real size, then lowest id. Playable outranks state: an
// in-progress empty-source copy cannot play at all, while its
// playable sibling can (state cascades mark both played).
func copyRankTuple(alias, userParam string) string {
	return `(` + copyPlayableRank(alias) + `, ` +
		episodeStateRank(alias, userParam) + `, ` +
		copySizeExpr(alias) + `, -` + alias + `.id)`
}

// episodeDedupePred keeps one copy per (season, episode) in a
// merge group (or per shell when tmdb-less), ranked by
// copyRankTuple (playable source, user state, real size, id).
// Non-episode rows and orphan episodes always pass.
func episodeDedupePred(alias, userParam string) string {
	// episode_no=0 rows have no identity to fold on (specials /
	// unnumbered extras): each stays visible, matching
	// ownEpisodeCount. Folding them collapsed every unnumbered
	// extra of a season into a single list row.
	return `(` + alias + `.type<>'episode' OR ` + alias + `.episode_no=0 OR ` + alias + `.series_id IS NULL OR NOT EXISTS (
		SELECT 1 FROM items o
		JOIN items isr ON isr.id=` + alias + `.series_id
		JOIN items g ON g.id=o.series_id AND g.type='series'
			AND ((isr.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=isr.library_id AND g.tmdb_id=isr.tmdb_id)
				OR (isr.tmdb_id=0 AND g.id=isr.id))
		WHERE o.type='episode' AND o.missing_rounds=0 AND o.season_no=` + alias + `.season_no
		AND o.episode_no=` + alias + `.episode_no AND o.id<>` + alias + `.id
		AND ` + copyRankTuple("o", userParam) + `
			> ` + copyRankTuple(alias, userParam) + `))`
}

// presentationKeyExpr is the distinct-counting form of the
// three dedupe predicates above: every row that survives
// presentation maps to one key, and duplicate copies of one
// presented row share it —
//   - series with tmdb: (library, tmdb) group;
//   - season under a tmdb series: (library, tmdb, season_no),
//     under a tmdb-less series: (parent, season_no);
//   - episode numbered under a tmdb series: (library, tmdb,
//     season, episode), under a tmdb-less series: (series,
//     season, episode);
//   - everything else (movies, folders, unnumbered episodes,
//     orphans whose parent/series row is gone or not a series —
//     the dedupe predicates never fold those): the row itself.
//
// Requires LEFT JOINs `par` (i.parent_id) and `sr`
// (i.series_id) in the counting query. COUNT over
// SELECT DISTINCT key replaces COUNT over the dedupe
// predicates, whose per-row NOT EXISTS ranking (own-episode
// counts per candidate pair) made a no-ParentId list count
// scan-rank the whole library; the distinct form is one pass
// plus a hash aggregate, the same口径 stats() already uses.
// One deliberate divergence, shared with stats(): keys are
// counted over live (missing_rounds=0) rows, so in the
// transient window where a missing copy outranks its live
// sibling in a dedupe predicate, the total can include a key
// the page suppresses until missing-deletion converges.
func presentationKeyExpr() string {
	return `CASE
		WHEN i.type='series' AND i.tmdb_id>0
			THEN 'series:t:' || i.library_id || ':' || i.tmdb_id
		WHEN i.type='season' AND par.type='series' AND par.tmdb_id>0
			THEN 'season:t:' || par.library_id || ':' || par.tmdb_id || ':' || i.season_no
		WHEN i.type='season' AND (par.id IS NULL OR par.type<>'series')
			-- Orphan season row: key by its episodes' series
			-- group (tmdb=0 included), matching seasonDedupePred;
			-- fall back to its own tmdb id, then its row id.
			THEN COALESCE((SELECT CASE WHEN es.tmdb_id>0
				THEN 'season:t:' || es.library_id || ':' || es.tmdb_id || ':' || i.season_no
				ELSE 'season:s:' || es.id || ':' || i.season_no END
				FROM items e JOIN items es ON es.id=e.series_id AND es.type='series'
				WHERE e.parent_id=i.id AND e.type='episode' AND e.missing_rounds=0
				ORDER BY e.id LIMIT 1),
				CASE WHEN i.tmdb_id>0
				THEN 'season:t:' || i.library_id || ':' || i.tmdb_id || ':' || i.season_no
				ELSE 'season:id:' || i.id END)
		WHEN i.type='season' AND par.type='series'
			THEN 'season:s:' || i.parent_id || ':' || i.season_no
		WHEN i.type='episode' AND i.episode_no>0 AND sr.type='series' AND sr.tmdb_id>0
			THEN 'episode:t:' || sr.library_id || ':' || sr.tmdb_id || ':' || i.season_no || ':' || i.episode_no
		WHEN i.type='episode' AND i.episode_no>0 AND sr.type='series'
			THEN 'episode:s:' || i.series_id || ':' || i.season_no || ':' || i.episode_no
		ELSE i.type || ':id:' || i.id END`
}

// groupEpisodes scans the merged group's episodes for the
// series row i (join form so the planner probes the group via
// idx_items_series_group, then episodes by series index; the
// IN-subquery + OR-branch form seq-scanned every episode).
func groupEpisodes(epAlias string) string {
	return `FROM items ` + epAlias + `
		JOIN items g ON g.id=` + epAlias + `.series_id AND g.type='series'
			AND ((i.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
				OR (i.tmdb_id=0 AND g.id=i.id))
		WHERE ` + epAlias + `.type='episode' AND ` + epAlias + `.missing_rounds=0`
}

// itemCountsLateral computes child/episode/unplayed counts in
// ONE pass over the merge group's episodes (grouped copies),
// replacing three correlated subqueries that each re-scanned
// the group. Semantics identical to the old union counts:
//   - series: child = distinct presented season rows in the
//     group (what the player's season list shows; counting
//     episode season_nos instead mismatched when a season had
//     episodes but no season row, or an empty season row),
//     episode = distinct (season, episode, fold-key),
//     unplayed = distinct episodes with no played copy;
//   - season: child = episode = distinct episodes of that
//     season across shells (plus direct children), unplayed
//     likewise;
//   - folder/album/audiobook: child = direct children,
//     episode/unplayed = 0;
//   - anything else: all zero (branches filter on i.type, so
//     movie/episode rows never scan episodes).
//
// episode_no=0 rows fold per-row (key=id), missing excluded.
// $USER is the requesting user id placeholder (itemCols).
func itemCountsLateral() string {
	played := `EXISTS (SELECT 1 FROM play_states p
		WHERE p.item_id=e.id AND p.user_id=$USER AND p.played)`
	return `
LEFT JOIN LATERAL (
	SELECT
		CASE WHEN i.type IN ('folder','album','audiobook') THEN
			(SELECT COUNT(*) FROM items c WHERE c.parent_id=i.id AND c.missing_rounds=0)
		WHEN i.type='series' THEN (SELECT COUNT(*) FROM (
			SELECT DISTINCT season_no FROM (
				SELECT sn.season_no FROM items sn
				JOIN items g ON g.id=sn.parent_id AND g.type='series'
					AND ((i.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
						OR (i.tmdb_id=0 AND g.id=i.id))
				WHERE sn.type='season' AND sn.missing_rounds=0
				UNION ALL
				-- Orphan season rows parenting group episodes
				-- (parent is an old season/folder row, not a
				-- shell) present in the season list too, so
				-- they count here — else ChildCount/SeasonCount
				-- disagreed with the list and EpisodeCount.
				SELECT sn.season_no FROM items sn
				JOIN items e ON e.parent_id=sn.id AND e.type='episode'
					AND e.missing_rounds=0
				JOIN items g ON g.id=e.series_id AND g.type='series'
					AND ((i.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
						OR (i.tmdb_id=0 AND g.id=i.id))
				WHERE sn.type='season' AND sn.missing_rounds=0
			) presented) seasons)
		WHEN i.type='season' THEN COUNT(*)
		ELSE 0 END AS child_count,
		CASE WHEN i.type IN ('series','season') THEN COUNT(*)
		ELSE 0 END AS episode_count,
		CASE WHEN i.type IN ('series','season') THEN
			COUNT(*) FILTER (WHERE NOT COALESCE(d.played,FALSE))
		ELSE 0 END AS unplayed_count
	FROM (
		SELECT season_no, episode_no, k, BOOL_OR(played) AS played FROM (
			SELECT e.season_no, e.episode_no,
				CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END AS k,
				` + played + ` AS played
			` + groupEpisodes("e") + ` AND i.type='series'
			UNION ALL
			SELECT i.season_no, e.episode_no,
				CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END,
				` + played + `
			FROM items e
			WHERE i.type='season' AND e.type='episode'
				AND e.missing_rounds=0
				AND e.parent_id=i.id AND e.season_no=i.season_no
			UNION ALL
			SELECT i.season_no, e.episode_no,
				CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END,
				` + played + `
			FROM items e
			JOIN items g ON g.id=e.series_id AND g.type='series'
			JOIN items par ON par.id=i.parent_id
			WHERE i.type='season' AND e.type='episode'
				AND e.missing_rounds=0 AND e.season_no=i.season_no
				AND ((par.tmdb_id>0 AND g.tmdb_id>0
					AND g.library_id=par.library_id
					AND g.tmdb_id=par.tmdb_id)
					OR (par.tmdb_id=0 AND g.id=par.id))
		) copies
		GROUP BY season_no, episode_no, k
	) d
) cnt ON TRUE`
}

// groupFavorite is the favorite flag OR-ed across the merge
// group (a favorite on any shell shows on the canonical one).
func groupFavorite() string {
	return `(COALESCE(ps.favorite,FALSE) OR (i.type='series' AND i.tmdb_id>0 AND EXISTS (
		SELECT 1 FROM items g
		JOIN play_states pf ON pf.item_id=g.id AND pf.user_id=$USER AND pf.favorite
		WHERE g.type='series' AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id AND i.tmdb_id>0)))`
}

// posterFallback / backdropFallback borrow art from a sibling
// shell when the canonical one has none. A season borrows from
// the same season number on a sibling shell first, then from
// the series itself (season posters are often missing on one
// root only, and the season list then showed placeholders
// despite the sibling shell carrying the art).
func artFallback(col string) string {
	return `CASE WHEN i.type='series' AND i.` + col + `='' AND i.tmdb_id>0 THEN
		COALESCE((SELECT g.` + col + ` FROM items g
			WHERE g.type='series' AND g.library_id=i.library_id
			AND g.tmdb_id=i.tmdb_id AND i.tmdb_id>0 AND g.` + col + `<>'' ORDER BY g.id LIMIT 1),'')
	WHEN i.type='season' AND i.` + col + `='' THEN
		COALESCE(
			(SELECT o.` + col + ` FROM items o
				JOIN items par ON par.id=i.parent_id
				JOIN items g ON g.id=o.parent_id AND g.type='series'
					AND ((par.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=par.library_id AND g.tmdb_id=par.tmdb_id)
						OR (par.tmdb_id=0 AND g.id=par.id))
				WHERE o.type='season' AND o.missing_rounds=0 AND o.season_no=i.season_no
					AND o.` + col + `<>'' ORDER BY o.id LIMIT 1),
			(SELECT g.` + col + ` FROM items g
				WHERE g.id=i.series_id AND g.` + col + `<>'' LIMIT 1),
			'')
	WHEN i.type='episode' AND i.` + col + `='' THEN
		COALESCE(
			(SELECT g.` + col + ` FROM items g
				JOIN items par ON par.id=i.series_id
				WHERE g.type='series' AND g.` + col + `<>''
				AND ((par.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=par.library_id AND g.tmdb_id=par.tmdb_id)
					OR (par.tmdb_id=0 AND g.id=par.id))
				ORDER BY g.id LIMIT 1),
			(SELECT o.` + col + ` FROM items o
				WHERE o.id=i.parent_id AND o.` + col + `<>''),
			'')
	WHEN i.type='audio' AND i.` + col + `='' THEN
		COALESCE((SELECT o.` + col + ` FROM items o
			WHERE o.id=i.parent_id AND o.` + col + `<>''),
			'')
	ELSE i.` + col + ` END`
}

// canonicalizePresentation rewrites SeriesID/ParentID of
// season/episode rows in a list result to the canonical
// series/season ids, so clients see one tree regardless of
// which shell a copy hangs under. Best-effort: on error the
// rows keep their stored ids (still playable, unions still
// resolve through any shell).
func (s *Service) canonicalizePresentation(ctx context.Context, items []Item) {
	// Orphan seasons (parent_id points at an old season row, not
	// a series) and their episodes: the stored SeriesID/ParentID
	// named that old row, so DTOs pointed at a non-series. The
	// episodes' series_id is the real series; rewrite from it
	// before canonical-shell mapping.
	{
		var orphanSeasonIDs []int64
		for _, it := range items {
			if it.Type == ItemSeason {
				orphanSeasonIDs = append(orphanSeasonIDs, it.ID)
			}
			if it.Type == ItemEpisode && it.ParentID > 0 {
				orphanSeasonIDs = append(orphanSeasonIDs, it.ParentID)
			}
		}
		if len(orphanSeasonIDs) > 0 {
			rows, err := s.pool.Query(ctx, `
SELECT sn.id,
       (SELECT e.series_id FROM items e
        WHERE e.parent_id=sn.id AND e.type='episode'
          AND e.series_id IS NOT NULL AND e.series_id>0
        ORDER BY e.id LIMIT 1)
FROM items sn
WHERE sn.id=ANY($1) AND sn.type='season'
  AND NOT EXISTS (SELECT 1 FROM items p
                  WHERE p.id=sn.parent_id AND p.type='series')`, orphanSeasonIDs)
			if err == nil {
				realSeries := map[int64]int64{}
				for rows.Next() {
					var seasonID int64
					var seriesID *int64
					if err := rows.Scan(&seasonID, &seriesID); err == nil && seriesID != nil && *seriesID > 0 {
						realSeries[seasonID] = *seriesID
					}
				}
				rows.Close()
				for i := range items {
					if items[i].Type == ItemSeason {
						if sid, ok := realSeries[items[i].ID]; ok {
							items[i].SeriesID = sid
							items[i].ParentID = sid
						}
					}
					if items[i].Type == ItemEpisode {
						if sid, ok := realSeries[items[i].ParentID]; ok && items[i].SeriesID == 0 {
							items[i].SeriesID = sid
						}
					}
				}
			}
		}
	}
	seriesIDs := map[int64]bool{}
	seasonIDs := map[int64]bool{}
	for _, it := range items {
		switch it.Type {
		case ItemSeason:
			if it.SeriesID > 0 {
				seriesIDs[it.SeriesID] = true
			} else if it.ParentID > 0 {
				seriesIDs[it.ParentID] = true
			}
		case ItemEpisode:
			if it.SeriesID > 0 {
				seriesIDs[it.SeriesID] = true
			}
			if it.ParentID > 0 {
				seasonIDs[it.ParentID] = true
			}
		}
	}
	if len(seriesIDs) == 0 && len(seasonIDs) == 0 {
		return
	}
	canonSeries := map[int64]int64{}
	if len(seriesIDs) > 0 {
		ids := make([]int64, 0, len(seriesIDs))
		for id := range seriesIDs {
			ids = append(ids, id)
		}
		rows, err := s.pool.Query(ctx, `
SELECT s.id, (SELECT g.id FROM items g WHERE g.type='series' AND g.missing_rounds=0 AND (
		(s.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=s.library_id AND g.tmdb_id=s.tmdb_id)
		OR (s.tmdb_id=0 AND g.id=s.id))
	ORDER BY `+ownEpisodeCount("g.id", "ce")+` DESC, g.id LIMIT 1)
FROM items s WHERE s.id=ANY($1)`, ids)
		if err != nil {
			s.log.Warn("canonical series lookup failed", "err", err)
			return
		}
		for rows.Next() {
			var from, to int64
			if err := rows.Scan(&from, &to); err == nil && to > 0 {
				canonSeries[from] = to
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Warn("canonical series lookup incomplete", "err", err)
			return
		}
	}
	canonSeason := map[int64]int64{}
	if len(seasonIDs) > 0 {
		ids := make([]int64, 0, len(seasonIDs))
		for id := range seasonIDs {
			ids = append(ids, id)
		}
		rows, err := s.pool.Query(ctx, `
SELECT sn.id, (SELECT o.id FROM items o
	JOIN items pi ON pi.id=sn.parent_id
	JOIN items g ON g.id=o.parent_id AND g.type='series'
		AND ((pi.tmdb_id>0 AND g.tmdb_id>0 AND g.library_id=pi.library_id AND g.tmdb_id=pi.tmdb_id)
			OR (pi.tmdb_id=0 AND g.id=pi.id))
	WHERE o.type='season' AND o.missing_rounds=0 AND o.season_no=sn.season_no
	ORDER BY `+seasonOwnEpisodeCount("o", "o.parent_id", "soe")+` DESC,
		`+ownEpisodeCount("o.parent_id", "spoe")+` DESC, o.id LIMIT 1)
FROM items sn WHERE sn.id=ANY($1) AND sn.type='season'`, ids)
		if err != nil {
			s.log.Warn("canonical season lookup failed", "err", err)
			return
		}
		for rows.Next() {
			var from, to int64
			if err := rows.Scan(&from, &to); err == nil && to > 0 {
				canonSeason[from] = to
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Warn("canonical season lookup incomplete", "err", err)
			return
		}
	}
	for i := range items {
		it := &items[i]
		switch it.Type {
		case ItemSeason:
			key := it.SeriesID
			if key == 0 {
				key = it.ParentID
			}
			if c, ok := canonSeries[key]; ok {
				it.SeriesID = c
				it.ParentID = c
			}
		case ItemEpisode:
			if c, ok := canonSeries[it.SeriesID]; ok {
				it.SeriesID = c
			}
			if c, ok := canonSeason[it.ParentID]; ok {
				it.ParentID = c
			}
		}
	}
}
