package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/cpx8906115/Tesee/internal/logx"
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
// Called from scanRoot so a failed first scrape is not forever.
func (s *Service) scrapeBacklog(ctx context.Context, rootID int64, limit int) int {
	rows, err := s.pool.Query(ctx, `
SELECT id FROM items
WHERE root_id=$1 AND type IN ('movie','series') AND tmdb_id=0
  AND missing_rounds=0 AND scrape_status IN ('','error')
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

// scrapeWith applies TMDB metadata with Tesee's rules:
//   - a {tmdb-…} hint wins outright (confidence 1.0);
//   - search picks the best candidate; below 0.5 nothing is applied
//     (status needs_review, existing metadata untouched);
//   - a failed fetch never overwrites good existing metadata;
//   - locked fields are never overwritten.
func (s *Service) scrapeWith(ctx context.Context, client *TMDBClient, id int64) error {
	it, err := s.GetItem(ctx, id, 0)
	if err != nil {
		return err
	}
	if (it.Type == ItemEpisode || it.Type == ItemSeason) && it.SeriesID > 0 && it.SeriesID != it.ID {
		it, err = s.GetItem(ctx, it.SeriesID, 0)
		if err != nil {
			return err
		}
		// Dual-root shells can point series_id at another season
		// row; follow one more hop to the real series.
		if it.Type == ItemSeason && it.SeriesID > 0 && it.SeriesID != it.ID {
			it, err = s.GetItem(ctx, it.SeriesID, 0)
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
	name := pick("name", m.Title, it.Name)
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
				if name == "" || name == fmt.Sprintf("Season %d", r.no) {
					// TMDB zh season names are often still
					// "Season N"; prefer the Chinese form.
					if sn.Name != "" && sn.Name != fmt.Sprintf("Season %d", r.no) {
						name = sn.Name
					} else if r.no > 0 {
						name = fmt.Sprintf("第 %d 季", r.no)
					} else if r.no == 0 && sn.Name == "" {
						name = "特别篇"
					} else if sn.Name != "" {
						name = sn.Name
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
