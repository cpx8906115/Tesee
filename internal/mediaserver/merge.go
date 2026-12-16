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
		SELECT 1 FROM items o WHERE o.type='series'
		AND o.library_id=` + alias + `.library_id AND o.tmdb_id=` + alias + `.tmdb_id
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
	return `(` + alias + `.type<>'season' OR NOT EXISTS (
		SELECT 1 FROM items o
		JOIN items pi ON pi.id=` + alias + `.parent_id
		JOIN items g ON g.id=o.parent_id AND g.type='series'
			AND ((pi.tmdb_id>0 AND g.library_id=pi.library_id AND g.tmdb_id=pi.tmdb_id)
				OR (pi.tmdb_id=0 AND g.id=pi.id))
		WHERE o.type='season' AND o.season_no=` + alias + `.season_no AND o.id<>` + alias + `.id
		AND (` + other + ` > ` + own + `
			OR (` + other + ` = ` + own + ` AND (` + otherShell + ` > ` + ownShell + `
				OR (` + otherShell + ` = ` + ownShell + ` AND o.id<` + alias + `.id))))))`
}

// episodeStateRank ranks an episode copy by the user's state:
// in-progress (2) > played (1) > untouched (0), so dedupe
// never hides the copy carrying the resume point.
func episodeStateRank(alias, userParam string) string {
	return `COALESCE((SELECT CASE WHEN p.position_ticks>0 AND NOT p.played THEN 2
		WHEN p.played THEN 1 ELSE 0 END FROM play_states p
		WHERE p.item_id=` + alias + `.id AND p.user_id=` + userParam + `),0)`
}

// episodeDedupePred keeps one copy per (season, episode) in a
// merge group (or per shell when tmdb-less), ranked by
// episodeStateRank, then file size, then lowest id.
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
			AND ((isr.tmdb_id>0 AND g.library_id=isr.library_id AND g.tmdb_id=isr.tmdb_id)
				OR (isr.tmdb_id=0 AND g.id=isr.id))
		WHERE o.type='episode' AND o.season_no=` + alias + `.season_no
		AND o.episode_no=` + alias + `.episode_no AND o.id<>` + alias + `.id
		AND (` + episodeStateRank("o", userParam) + `, o.file_size, -o.id)
			> (` + episodeStateRank(alias, userParam) + `, ` + alias + `.file_size, -` + alias + `.id)))`
}

// groupEpisodes scans the merged group's episodes for the
// series row i (join form so the planner probes the group via
// idx_items_series_group, then episodes by series index; the
// IN-subquery + OR-branch form seq-scanned every episode).
func groupEpisodes(epAlias string) string {
	return `FROM items ` + epAlias + `
		JOIN items g ON g.id=` + epAlias + `.series_id AND g.type='series'
			AND ((i.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
				OR (i.tmdb_id=0 AND g.id=i.id))
		WHERE ` + epAlias + `.type='episode' AND ` + epAlias + `.missing_rounds=0`
}

// seasonGroupEpisodes is groupEpisodes for the season row i,
// plus episodes hanging directly under i (orphan seasons whose
// parent shell is gone). UNION dedupes the overlap; each
// branch stays indexable.
func seasonGroupEpisodeNos() string {
	// (episode_no, fold_key): positive episodes fold across
	// shells (key 0), episode_no=0 rows stay per-row (key=id).
	return `(SELECT e.episode_no, CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END AS k
		FROM items e
		WHERE e.type='episode' AND e.missing_rounds=0
		AND e.parent_id=i.id AND e.season_no=i.season_no
	UNION
		SELECT e.episode_no, CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
		FROM items e
		JOIN items g ON g.id=e.series_id AND g.type='series'
		JOIN items p ON p.id=i.parent_id
		WHERE e.type='episode' AND e.missing_rounds=0 AND e.season_no=i.season_no
		AND ((p.tmdb_id>0 AND g.library_id=p.library_id AND g.tmdb_id=p.tmdb_id)
			OR (p.tmdb_id=0 AND g.id=p.id)))`
}

func unionSeasonCount() string {
	return `CASE WHEN i.type='series' THEN
		(SELECT COUNT(DISTINCT e.season_no) ` + groupEpisodes("e") + `)
	WHEN i.type='season' THEN
		(SELECT COUNT(*) FROM ` + seasonGroupEpisodeNos() + ` d)
	WHEN i.type='folder' THEN
		(SELECT COUNT(*) FROM items c WHERE c.parent_id=i.id)
	ELSE 0 END`
}

func unionEpisodeCount() string {
	return `CASE WHEN i.type='series' THEN
		(SELECT COUNT(*) FROM (SELECT DISTINCT e.season_no, e.episode_no,
			CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END ` +
		groupEpisodes("e") + `) d)
	WHEN i.type='season' THEN
		(SELECT COUNT(*) FROM ` + seasonGroupEpisodeNos() + ` d)
	ELSE 0 END`
}

func unionUnplayedCount() string {
	// An episode is unplayed only when no copy in the group is
	// played: group copies by (season, episode) and OR the
	// played flags in one pass over the group's episodes.
	return `CASE WHEN i.type='series' THEN
		(SELECT COUNT(*) FROM (
			SELECT e.season_no, e.episode_no,
				CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END AS k,
				BOOL_OR(p.played) AS played
			FROM items e
			JOIN items g ON g.id=e.series_id AND g.type='series'
				AND ((i.tmdb_id>0 AND g.library_id=i.library_id AND g.tmdb_id=i.tmdb_id)
					OR (i.tmdb_id=0 AND g.id=i.id))
			LEFT JOIN play_states p ON p.item_id=e.id AND p.user_id=$USER AND p.played
			WHERE e.type='episode' AND e.missing_rounds=0
			GROUP BY e.season_no, e.episode_no, k) d
		 WHERE NOT COALESCE(played,FALSE))
	WHEN i.type='season' THEN
		(SELECT COUNT(*) FROM (
			SELECT episode_no, k, BOOL_OR(played) AS played FROM (
				SELECT e.episode_no, CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END AS k, p.played FROM items e
				LEFT JOIN play_states p ON p.item_id=e.id AND p.user_id=$USER AND p.played
				WHERE e.type='episode' AND e.missing_rounds=0 AND e.parent_id=i.id AND e.season_no=i.season_no
				UNION ALL
				SELECT e.episode_no, CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END, p.played FROM items e
				JOIN items g ON g.id=e.series_id AND g.type='series'
				JOIN items par ON par.id=i.parent_id
				LEFT JOIN play_states p ON p.item_id=e.id AND p.user_id=$USER AND p.played
				WHERE e.type='episode' AND e.missing_rounds=0 AND e.season_no=i.season_no
				AND ((par.tmdb_id>0 AND g.library_id=par.library_id AND g.tmdb_id=par.tmdb_id)
					OR (par.tmdb_id=0 AND g.id=par.id))) copies
			GROUP BY episode_no, k) d
		 WHERE NOT COALESCE(played,FALSE))
	ELSE 0 END`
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
					AND ((par.tmdb_id>0 AND g.library_id=par.library_id AND g.tmdb_id=par.tmdb_id)
						OR (par.tmdb_id=0 AND g.id=par.id))
				WHERE o.type='season' AND o.season_no=i.season_no
					AND o.` + col + `<>'' ORDER BY o.id LIMIT 1),
			(SELECT g.` + col + ` FROM items g
				WHERE g.id=i.series_id AND g.` + col + `<>'' LIMIT 1),
			'')
	WHEN i.type='episode' AND i.` + col + `='' THEN
		COALESCE(
			(SELECT g.` + col + ` FROM items g
				JOIN items par ON par.id=i.series_id
				WHERE g.type='series' AND g.` + col + `<>''
				AND ((par.tmdb_id>0 AND g.library_id=par.library_id AND g.tmdb_id=par.tmdb_id)
					OR (par.tmdb_id=0 AND g.id=par.id))
				ORDER BY g.id LIMIT 1),
			(SELECT o.` + col + ` FROM items o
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
SELECT s.id, (SELECT g.id FROM items g WHERE g.type='series' AND (
		(s.tmdb_id>0 AND g.library_id=s.library_id AND g.tmdb_id=s.tmdb_id)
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
		AND ((pi.tmdb_id>0 AND g.library_id=pi.library_id AND g.tmdb_id=pi.tmdb_id)
			OR (pi.tmdb_id=0 AND g.id=pi.id))
	WHERE o.type='season' AND o.season_no=sn.season_no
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
