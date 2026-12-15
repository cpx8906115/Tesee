package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/cpx8906115/teseecore/tmdb"
)

// The TMDB client (search/details/candidates/confidence) lives in
// the shared teseecore/tmdb module; these aliases keep existing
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

// ScrapeItem scrapes one item (episode → its series). Exported for
// the admin API / lazy loading.
func (s *Service) ScrapeItem(ctx context.Context, id int64) error {
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return fmt.Errorf("tmdb api key not configured")
	}
	return s.scrapeWith(ctx, client, id)
}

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
	if it.Type == ItemEpisode && it.SeriesID > 0 {
		it, err = s.GetItem(ctx, it.SeriesID, 0)
		if err != nil {
			return err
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

	var meta *TMDBMeta
	conf := 0.0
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
		var results []tmdbSearchResult
		results, err = client.Search(ctx, mediaType, it.Name, it.Year)
		if err == nil {
			best := -1
			for i, r := range results {
				if c := confidence(it.Name, it.Year, r); c > conf {
					conf, best = c, i
				}
			}
			if best < 0 || conf < 0.5 {
				s.execLog(ctx, `
UPDATE items SET scrape_status='needs_review',match_confidence=$2,
  scraped_at=now(),updated_at=now() WHERE id=$1`, it.ID, conf)
				return nil
			}
			meta, err = client.Details(ctx, mediaType, results[best].ID)
		}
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
	// Episodes/seasons inherit the series poster for clients that
	// ask for episode Primary images.
	if it.Type == ItemSeries && poster != "" {
		s.execLog(ctx, `
UPDATE items SET poster_path=$2,backdrop_path=$3,updated_at=now()
WHERE series_id=$1 AND poster_path=''`, it.ID, poster, backdrop)
	}
	return nil
}
