package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/core/tmdb"
)

// The TMDB client (search/details/candidates/confidence) lives in
// the shared core/tmdb module; these aliases keep existing
// call sites (scanner, archive recognizer, tests) unchanged. Only
// the Service-coupled scrape/apply tail below is per-repo: Teseo's
// applyMeta also writes the tmdb_collection_* columns (its schema
// has them, Tesea's does not), so that part deliberately stays
// forked. Type aliases preserve identity.
type (
	TMDBClient       = tmdb.Client
	TMDBMeta         = tmdb.Meta
	TMDBCandidate    = tmdb.Candidate
	tmdbSearchResult = tmdb.SearchResult
	SettingsGetter   = tmdb.SettingsGetter
)

var (
	TMDBFromSettings = tmdb.FromSettings
	confidence       = tmdb.Confidence
)

func (s *Service) tmdbFromSettings(ctx context.Context) *TMDBClient {
	if s.tmdbOverride != nil {
		return s.tmdbOverride
	}
	return TMDBFromSettings(ctx, s.settings)
}

// scrapeConcurrency bounds parallel scrapes. The TMDB client's
// slot rate limiter (tmdb_rate_ms) still caps request rate; the
// workers overlap DB apply/read latency with network waits
// instead of serializing search+details+apply per item.
const scrapeConcurrency = 4

func (s *Service) scrapeMany(ctx context.Context, ids []int64) int {
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return 0
	}
	seen := map[int64]bool{}
	var uniq []int64
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	var done atomic.Int64
	sem := make(chan struct{}, scrapeConcurrency)
	var wg sync.WaitGroup
	for _, id := range uniq {
		wg.Add(1)
		sem <- struct{}{}
		go func(id int64) {
			defer logx.Recover(s.log, "tmdb-scrape")
			defer wg.Done()
			defer func() { <-sem }()
			if err := s.scrapeWith(ctx, client, id); err != nil {
				s.log.Warn("tmdb scrape failed", "item", id, "err", err)
				return
			}
			done.Add(1)
		}(id)
	}
	wg.Wait()
	return int(done.Load())
}

// scrapeBacklog retries up to limit existing unscraped
// movie/series rows of one root (tmdb_id=0, status empty/error;
// needs_review rows wait for a human and are not retried).
// Imported rows can carry a tmdb_id yet never have been scraped
// (scrape_status=”): the 诛仙 season-pack shells sat in 国漫 as
// bare "Season 2"/"Season 3" with no poster because the old
// backlog only picked tmdb_id=0. Those are picked too — once
// attempted the status leaves ” (ok/error/needs_review), so a
// title TMDB genuinely has no poster for is not rescraped on
// every scan. Called from scanRoot so a failed first scrape is
// not forever.
func (s *Service) scrapeBacklog(ctx context.Context, rootID int64, limit int) int {
	rows, err := s.pool.Query(ctx, `
SELECT id FROM items
WHERE root_id=$1 AND type IN ('movie','series')
  AND missing_rounds=0
  AND ((tmdb_id=0 AND scrape_status IN ('','error'))
    OR (scrape_status='' AND (poster_path='' OR name ~ '^Season [0-9]+$')))
ORDER BY id LIMIT $2`, rootID, limit)
	if err != nil {
		s.log.Warn("scrape backlog query failed", "err", err)
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return 0
	}
	return s.scrapeMany(ctx, ids)
}

// ScrapeItem scrapes one item (episode/season → its series). Exported for
// the admin API / lazy loading.
func (s *Service) ScrapeItem(ctx context.Context, id int64) error {
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return fmt.Errorf("tmdb api key not configured")
	}
	return s.scrapeWith(ctx, client, id)
}

// errNeedsReview: search found no confident candidate; status
// already persisted, nothing to apply, not a failure.
var errNeedsReview = errors.New("tmdb match needs review")

// scrapeWith first tries the season-pack inheritance: a bare
// "Season N" shell whose path names a show already in the
// library (诛仙/诛仙.2024.S02) IS that show's season, and its
// stored tmdb_id is a bogus season-entry id — scraping it
// applied 《我在养老院里学诛仙》 (tmdb 249261) to 诛仙 S2. With
// no {tmdb-…} hint in the path vouching for the id, inherit
// the show's name/poster and skip TMDB. Otherwise scrape,
// then repair a still-bare shell whatever the outcome was.
func (s *Service) scrapeWith(ctx context.Context, client *TMDBClient, id int64) error {
	if s.inheritGenericSeasonShell(ctx, id, true) {
		s.execLog(ctx, `
UPDATE items SET scrape_status='ok',scraped_at=now(),updated_at=now()
WHERE id=$1`, id)
		return nil
	}
	err := s.scrapeWithInner(ctx, client, id)
	s.inheritGenericSeasonShell(ctx, id, false)
	return err
}

var reGenericSeasonName = regexp.MustCompile(`^Season ([0-9]+)$`)

// genericSeasonNo reports whether name is the bare placeholder
// ("Season 2") an unscraped season-pack shell carries.
func genericSeasonNo(name string) (int, bool) {
	m := reGenericSeasonName.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// seasonDisplayName is the Chinese season label used everywhere
// a season is named without a TMDB season name.
func seasonDisplayName(no int) string {
	if no <= 0 {
		return "特别篇"
	}
	return fmt.Sprintf("第 %d 季", no)
}

// shellBaseTitle derives the show title and season number a
// generic "Season N" shell belongs to from its path:
// "…/诛仙/诛仙.2024.S02" → （诛仙， 2); a shell that is itself a
// season dir ("…/太空堡垒卡拉狄加 (2003) {tmdb-71365}/Season 0")
// takes the parent dir's title.
func shellBaseTitle(path string, genericNo int) (string, int) {
	parsed := ParseName(filepath.Base(path))
	seasonNo := genericNo
	if parsed.SeasonSet {
		seasonNo = parsed.Season
	}
	if parsed.Title != "" {
		if _, generic := genericSeasonNo(parsed.Title); !generic {
			return parsed.Title, seasonNo
		}
	}
	parent := ParseName(filepath.Base(filepath.Dir(path)))
	if parent.Title != "" {
		if _, generic := genericSeasonNo(parent.Title); !generic {
			return parent.Title, seasonNo
		}
	}
	return "", seasonNo
}

// inheritGenericSeasonShell fixes a series shell still named
// "Season N" after scraping (imported season pack whose TMDB
// id is a dead/merged season entry, or never scraped): it
// inherits the same-library show's name as "剧名 第 N 季" and
// that season's poster (falling back to the series poster),
// and pushes the art down to its season/episode rows that have
// none. No donor, no change — a real show TMDB has no poster
// for keeps its own name.
func (s *Service) inheritGenericSeasonShell(ctx context.Context, id int64, preScrape bool) bool {
	it, err := s.getItemAny(ctx, id, 0)
	if err != nil || it.Type != ItemSeries {
		return false
	}
	genericNo, ok := genericSeasonNo(it.Name)
	if !ok {
		return false
	}
	if preScrape && (it.TmdbHint > 0 ||
		ParseName(filepath.Base(it.Path)).TmdbID > 0 ||
		ParseName(filepath.Base(filepath.Dir(it.Path))).TmdbID > 0) {
		return false // a path hint vouches for the TMDB id; scrape it
	}
	base, seasonNo := shellBaseTitle(it.Path, genericNo)
	if base == "" {
		return false
	}
	var donorID int64
	var poster, backdrop, overview string
	err = s.pool.QueryRow(ctx, `
SELECT id,poster_path,backdrop_path,overview FROM items
WHERE type='series' AND library_id=$1 AND id<>$2 AND name=$3
  AND poster_path<>'' AND missing_rounds=0
ORDER BY (year=$4 AND year>0) DESC, id LIMIT 1`,
		it.LibraryID, it.ID, base, it.Year).
		Scan(&donorID, &poster, &backdrop, &overview)
	if err != nil {
		return false
	}
	// Prefer the donor's own poster for this season number.
	var seasonPoster string
	if err := s.pool.QueryRow(ctx, `
SELECT poster_path FROM items
WHERE type='season' AND season_no=$2 AND poster_path<>''
  AND (parent_id=$1 OR series_id=$1)
ORDER BY id LIMIT 1`, donorID, seasonNo).Scan(&seasonPoster); err == nil &&
		seasonPoster != "" {
		poster = seasonPoster
	}
	name := base + " " + seasonDisplayName(seasonNo)
	s.execLog(ctx, `
UPDATE items SET name=$2,sort_name=$2,
  poster_path=CASE WHEN poster_path='' THEN $3 ELSE poster_path END,
  backdrop_path=CASE WHEN backdrop_path='' THEN $4 ELSE backdrop_path END,
  overview=CASE WHEN overview='' THEN $5 ELSE overview END,
  updated_at=now()
WHERE id=$1`, it.ID, name, poster, backdrop, overview)
	s.execLog(ctx, `
UPDATE items SET
  name=CASE WHEN name='' OR name ~ '^Season [0-9]+$'
    THEN CASE WHEN season_no>0 THEN '第 '||season_no||' 季' ELSE '特别篇' END
    ELSE name END,
  sort_name=CASE WHEN name='' OR name ~ '^Season [0-9]+$'
    THEN CASE WHEN season_no>0 THEN '第 '||season_no||' 季' ELSE '特别篇' END
    ELSE sort_name END,
  poster_path=CASE WHEN poster_path='' THEN $2 ELSE poster_path END,
  backdrop_path=CASE WHEN backdrop_path='' THEN $3 ELSE backdrop_path END,
  updated_at=now()
WHERE series_id=$1 AND type='season'`, it.ID, poster, backdrop)
	s.execLog(ctx, `
UPDATE items SET poster_path=$2,
  backdrop_path=CASE WHEN backdrop_path='' THEN $3 ELSE backdrop_path END,
  updated_at=now()
WHERE series_id=$1 AND type='episode' AND poster_path=''`,
		it.ID, poster, backdrop)
	s.log.Info("season-pack shell inherited show name/poster",
		"item", it.ID, "name", name, "donor", donorID)
	return true
}

// scrapeWithInner applies TMDB metadata with Tesee's rules:
//   - a {tmdb-…} hint wins outright (confidence 1.0);
//   - search picks the best candidate; below 0.5 nothing is applied
//     (status needs_review, existing metadata untouched);
//   - a failed fetch never overwrites good existing metadata;
//   - locked fields are never overwritten.
func (s *Service) scrapeWithInner(ctx context.Context, client *TMDBClient, id int64) error {
	it, err := s.getItemAny(ctx, id, 0)
	if err != nil {
		return err
	}
	if (it.Type == ItemEpisode || it.Type == ItemSeason) && it.SeriesID > 0 && it.SeriesID != it.ID {
		it, err = s.getItemAny(ctx, it.SeriesID, 0)
		if err != nil {
			return err
		}
		// Dual-root shells can point series_id at another season
		// row; follow one more hop to the real series.
		if it.Type == ItemSeason && it.SeriesID > 0 && it.SeriesID != it.ID {
			it, err = s.getItemAny(ctx, it.SeriesID, 0)
			if err != nil {
				return err
			}
		}
	}
	if it.Type != ItemMovie && it.Type != ItemSeries {
		return fmt.Errorf("item type %s is not scrapable", it.Type)
	}
	mediaType := "movie"
	if it.Type == ItemSeries {
		mediaType = "tv"
	}
	hasGood := it.TmdbID > 0 && (it.Overview != "" || it.PosterPath != "")

	// Legacy rows may carry the hint only in the directory name
	// ("紫川[tmdb-153869]") or on their episodes (imported
	// metadata) while the series row itself has tmdb_id=0.
	if it.TmdbHint == 0 && it.TmdbID == 0 {
		if h := ParseName(filepath.Base(it.Path)).TmdbID; h > 0 {
			it.TmdbHint = h
		} else if it.Type == ItemSeries {
			var childTmdb int64
			_ = s.pool.QueryRow(ctx, `
SELECT tmdb_id FROM items WHERE series_id=$1 AND type='episode' AND tmdb_id>0
GROUP BY tmdb_id ORDER BY count(*) DESC LIMIT 1`, it.ID).Scan(&childTmdb)
			it.TmdbHint = childTmdb
		}
	}
	var meta *TMDBMeta
	conf := 0.0
	search := func() error {
		// Legacy season-pack series are named "Person of Interest
		// S05"; searching that verbatim scores below the apply
		// threshold, so search/confidence use the parsed title.
		searchName := it.Name
		if parsed := ParseName(it.Name); parsed.Title != "" {
			searchName = parsed.Title
		}
		// "凡人修仙传（真人" — parenthetical qualifiers break
		// TMDB search/confidence; the bare title matches.
		if i := strings.IndexAny(searchName, "（("); i > 0 {
			searchName = strings.TrimSpace(searchName[:i])
		}
		var results []tmdbSearchResult
		results, err = client.Search(ctx, mediaType, searchName, it.Year)
		if err == nil {
			best := -1
			for i, r := range results {
				if c := confidence(searchName, it.Year, r); c > conf {
					conf, best = c, i
				}
			}
			if best < 0 || conf < 0.5 {
				s.execLog(ctx, `
UPDATE items SET scrape_status='needs_review',match_confidence=$2,
  scraped_at=now(),updated_at=now() WHERE id=$1`, it.ID, conf)
				return errNeedsReview
			}
			meta, err = client.Details(ctx, mediaType, results[best].ID)
		}
		return err
	}
	switch {
	case it.TmdbHint > 0:
		meta, err = client.Details(ctx, mediaType, it.TmdbHint)
		conf = 1.0
	case it.TmdbID > 0:
		meta, err = client.Details(ctx, mediaType, it.TmdbID)
		conf = 0.98
		if it.MatchConfidence != nil {
			conf = *it.MatchConfidence
		}
	default:
		err = search()
	}
	if errors.Is(err, tmdb.ErrNotFound) && !hasGood &&
		(it.TmdbHint > 0 || it.TmdbID > 0) {
		// Dead hint/id (TMDB entry deleted/merged): retrying
		// the same id forever never scrapes. Fall back to a
		// title search when no good metadata would be lost.
		s.log.Warn("tmdb id not found; falling back to title search",
			"item", it.ID, "hint", it.TmdbHint, "tmdb_id", it.TmdbID)
		conf = 0
		err = search()
	}
	if errors.Is(err, errNeedsReview) {
		return nil // status already recorded by search()
	}
	if err != nil {
		// Failure must not clobber good metadata (batch-1 Tesee rule).
		status := "error"
		if hasGood {
			status = "ok" // keep showing the good copy
		}
		s.execLog(ctx,
			`UPDATE items SET scrape_status=$2,scraped_at=now() WHERE id=$1`,
			it.ID, status)
		return err
	}
	if hasGood && it.TmdbHint == 0 && meta.TmdbID != it.TmdbID {
		// A different candidate must not replace a confirmed match.
		s.execLog(ctx,
			`UPDATE items SET scrape_status='needs_review',scraped_at=now() WHERE id=$1`,
			it.ID)
		return nil
	}
	return s.applyMeta(ctx, it, meta, conf)
}

func (s *Service) applyMeta(ctx context.Context, it *Item, m *TMDBMeta, conf float64) error {
	locked := map[string]bool{}
	for _, f := range it.LockedFields {
		locked[f] = true
	}
	pick := func(field, newVal, oldVal string) string {
		if locked[field] || newVal == "" {
			return oldVal
		}
		return newVal
	}
	// A merged season entry's TMDB title can itself be the bare
	// "Season N"; never let it replace (or keep) a naked name —
	// inheritGenericSeasonShell names it from the show instead.
	title := m.Title
	if _, generic := genericSeasonNo(title); generic {
		title = ""
	}
	name := pick("name", title, it.Name)
	overview := pick("overview", m.Overview, it.Overview)
	poster := pick("poster_path", m.PosterPath, it.PosterPath)
	backdrop := pick("backdrop_path", m.BackdropPath, it.BackdropPath)
	year := it.Year
	if !locked["year"] && m.Year > 0 {
		year = m.Year
	}
	rating := it.CommunityRating
	if !locked["community_rating"] && m.Rating > 0 {
		rating = m.Rating
	}
	genres := it.Genres
	if !locked["genres"] && len(m.Genres) > 0 {
		genres = m.Genres
	}
	genresJSON, _ := json.Marshal(genres)
	runtimeTicks := it.RuntimeTicks
	if m.RuntimeMin > 0 && it.Type == ItemMovie {
		runtimeTicks = int64(m.RuntimeMin) * 60 * 10_000_000
	}
	_, err := s.pool.Exec(ctx, `
UPDATE items SET name=$2,sort_name=$2,overview=$3,year=$4,tmdb_id=$5,
  community_rating=$6,genres=$7,poster_path=$8,backdrop_path=$9,
  runtime_ticks=$10,match_confidence=$11,scrape_status='ok',
  scraped_at=now(),updated_at=now()
WHERE id=$1`, it.ID, name, overview, year, m.TmdbID, rating,
		genresJSON, poster, backdrop, runtimeTicks, conf)
	if err != nil {
		return err
	}
	// Seasons get their own TMDB season poster/name (falling back
	// to the series poster); episodes inherit the series poster
	// for clients that ask for episode Primary images. Only
	// empty/generic fields are filled — custom art/names stay.
	if it.Type == ItemSeries {
		seasonArt := map[int]tmdb.SeasonMeta{}
		for _, sn := range m.Seasons {
			seasonArt[sn.SeasonNumber] = sn
		}
		rows, qerr := s.pool.Query(ctx, `
SELECT id,season_no,name,poster_path FROM items
WHERE series_id=$1 AND type='season'`, it.ID)
		if qerr == nil {
			type seasonRow struct {
				id     int64
				no     int
				name   string
				poster string
			}
			var seasons []seasonRow
			for rows.Next() {
				var r seasonRow
				if rows.Scan(&r.id, &r.no, &r.name, &r.poster) == nil {
					seasons = append(seasons, r)
				}
			}
			rows.Close()
			for _, r := range seasons {
				sn := seasonArt[r.no]
				sp := sn.PosterPath
				if sp == "" {
					sp = poster
				}
				name := r.name
				if _, generic := genericSeasonNo(name); name == "" || generic {
					// TMDB zh season names are often still
					// "Season N"; prefer the Chinese form.
					if sn.Name != "" {
						if _, snGeneric := genericSeasonNo(sn.Name); !snGeneric {
							name = sn.Name
						} else {
							name = seasonDisplayName(r.no)
						}
					} else {
						name = seasonDisplayName(r.no)
					}
				}
				s.execLog(ctx, `
UPDATE items SET name=$2,sort_name=$2,
  poster_path=CASE WHEN poster_path='' THEN $3 ELSE poster_path END,
  backdrop_path=CASE WHEN backdrop_path='' THEN $4 ELSE backdrop_path END,
  overview=CASE WHEN overview='' THEN $5 ELSE overview END,
  tmdb_id=CASE WHEN tmdb_id=0 THEN $6 ELSE tmdb_id END,
  updated_at=now()
WHERE id=$1`, r.id, name, sp, backdrop, sn.Overview, m.TmdbID)
			}
		}
		if poster != "" {
			s.execLog(ctx, `
UPDATE items SET poster_path=$2,backdrop_path=$3,updated_at=now()
WHERE series_id=$1 AND type='episode' AND poster_path=''`, it.ID, poster, backdrop)
		}
	}
	return nil
}
