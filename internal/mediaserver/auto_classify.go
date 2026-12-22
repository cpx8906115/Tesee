package mediaserver

// 自动归类 (2026-12-21): physical-library assignment by scraped
// metadata instead of by scan root alone. The 光鸭「剧集」root
// is a legacy mixed folder (CN/HK/TW + KR/US/JP/… drama all in
// one tree) mounted under 国产剧， so 624 of its 1048 series
// were foreign. Roots stay as scan sources; this pass decides
// which library a title *belongs* to and stamps
// items.library_source='auto' so the scanner upsert preserves
// the assignment instead of reverting to the root's library on
// the next scan. No media file moves — library_id only.
//
// Rules (existing library names; a missing target library
// disables that branch, titles stay put):
//   movie  + 纪录 genre            -> 纪录片
//   movie                          -> 电影
//   series + 纪录 genre            -> 纪录片
//   series + 动画 genre            -> 国漫 (foreign animation
//                                     included: 国漫 is the
//                                     animation shelf, 日漫/美漫
//                                     stock already lives there)
//   series + CN/HK/TW origin       -> 国产剧
//   series + other origin          -> 欧美剧 (the foreign-drama
//                                     shelf; KR/JP/TH included)
//   series + no origin + no genre  -> undecided, stays
//
// Single-episode series are NOT reclassified as movies: they
// carry a TMDB series id, only one episode is collected. They
// follow the same country rule as any other series.

import (
	"context"
	"fmt"
	"sort"
)

// AutoClassifyMove is one from->to title count.
type AutoClassifyMove struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Titles int    `json:"titles"`
}

// AutoClassifyResult summarises one pass.
type AutoClassifyResult struct {
	MovedTitles int                `json:"moved_titles"`
	UpdatedRows int64              `json:"updated_rows"`
	Undecided   int                `json:"undecided"`
	Moves       []AutoClassifyMove `json:"moves"`
}

// autoClassifyTargetSQL is the shared target-library expression.
// $1..$5 are the library ids for 电影/国产剧/国漫/纪录片/欧美剧
// (0 = library does not exist, branch disabled). Returns NULL
// for undecided titles. Alias i = items row (movie/series).
const autoClassifyTargetSQL = `
CASE
  WHEN i.type='movie' AND $4>0 AND i.genres ?| ARRAY['纪录','Documentary'] THEN $4
  WHEN i.type='movie' AND $1>0 THEN $1
  WHEN i.type='series' AND $4>0 AND i.genres ?| ARRAY['纪录','Documentary'] THEN $4
  WHEN i.type='series' AND $3>0 AND i.genres ?| ARRAY['动画','Animation'] THEN $3
  WHEN i.type='series' AND $2>0 AND i.countries ?| ARRAY['CN','HK','TW'] THEN $2
  WHEN i.type='series' AND $5>0 AND jsonb_array_length(i.countries)>0
       AND NOT (i.countries ?| ARRAY['CN','HK','TW']) THEN $5
  ELSE NULL
END`

// AutoClassifyLibraries runs one classification pass over all
// movie/series titles, moving misplaced ones (with their
// seasons/episodes) to the target library. Idempotent: a
// second pass moves 0. Children of an already-classified
// series that were scanned in later under the root library
// are re-aligned to the series library.
func (s *Service) AutoClassifyLibraries(ctx context.Context) (*AutoClassifyResult, error) {
	ids := map[string]int64{}
	rows, err := s.pool.Query(ctx, `SELECT id,name FROM libraries`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, err
		}
		ids[name] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	args := []any{ids["电影"], ids["国产剧"], ids["国漫"], ids["纪录片"], ids["欧美剧"]}

	res := &AutoClassifyResult{}
	// Move counts before applying (for the report/log).
	mrows, err := s.pool.Query(ctx, `
SELECT lf.name, lt.name, count(*)
FROM items i
JOIN libraries lf ON lf.id=i.library_id
JOIN libraries lt ON lt.id=(`+autoClassifyTargetSQL+`)
WHERE i.type IN ('movie','series') AND i.library_id<>(`+autoClassifyTargetSQL+`)
GROUP BY lf.name, lt.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("auto classify count: %w", err)
	}
	for mrows.Next() {
		var m AutoClassifyMove
		if err := mrows.Scan(&m.From, &m.To, &m.Titles); err != nil {
			mrows.Close()
			return nil, err
		}
		res.Moves = append(res.Moves, m)
		res.MovedTitles += m.Titles
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(res.Moves, func(a, b int) bool {
		if res.Moves[a].From != res.Moves[b].From {
			return res.Moves[a].From < res.Moves[b].From
		}
		return res.Moves[a].To < res.Moves[b].To
	})
	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM items i
WHERE i.type IN ('movie','series') AND (`+autoClassifyTargetSQL+`) IS NULL`, args...).
		Scan(&res.Undecided); err != nil {
		return nil, fmt.Errorf("auto classify undecided: %w", err)
	}

	// Apply: titles first, then their seasons/episodes, then
	// re-align stray children of auto-classified series.
	tag, err := s.pool.Exec(ctx, `
UPDATE items i
SET library_id=t.target, library_source='auto', updated_at=now()
FROM (SELECT i.id, (`+autoClassifyTargetSQL+`) AS target
      FROM items i WHERE i.type IN ('movie','series')) t
WHERE i.id=t.id AND t.target IS NOT NULL
  AND i.library_id<>t.target`, args...)
	if err != nil {
		return nil, fmt.Errorf("auto classify titles: %w", err)
	}
	res.UpdatedRows += tag.RowsAffected()

	// Children follow via series_id (idx_items_series); the
	// parent_id arm covers the handful of seasons with no
	// series_id. Keep both arms index-friendly: an OR over
	// series_id/parent_id/subquery seq-scans items per parent
	// and the first production pass ground for minutes.
	for _, join := range []string{"c.series_id=p.id", "c.parent_id=p.id AND c.series_id IS NULL"} {
		tag, err = s.pool.Exec(ctx, `
UPDATE items c
SET library_id=p.library_id, library_source='auto', updated_at=now()
FROM items p
WHERE p.type='series' AND p.library_source='auto'
  AND c.type IN ('season','episode')
  AND `+join+`
  AND (c.library_id<>p.library_id OR c.library_source<>'auto')`)
		if err != nil {
			return nil, fmt.Errorf("auto classify children: %w", err)
		}
		res.UpdatedRows += tag.RowsAffected()
	}
	return res, nil
}
