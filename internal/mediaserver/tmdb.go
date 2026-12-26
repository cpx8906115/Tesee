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
// the Service-coupled scrape/apply tail below is per-repo;
// applyMeta writes the tmdb_collection_* columns too (schema v21
// added them), same as manual scraping. Type aliases preserve
// identity.
type (
	TMDBClient       = tmdb.Client
	TMDBMeta         = tmdb.Meta
	TMDBCandidate    = tmdb.Candidate
	tmdbSearchResult = tmdb.SearchResult
	SettingsGetter   = tmdb.SettingsGetter
)

var TMDBFromSettings = tmdb.FromSettings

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
    OR (scrape_status='' AND (poster_path='' OR name ~ '^Season [0-9]+$'))
    OR (type='series' AND tmdb_id>0 AND runtime_ticks=0
      AND EXISTS (SELECT 1 FROM items e
        WHERE e.series_id=items.id AND e.type='episode'
          AND e.runtime_ticks=0 AND e.missing_rounds=0)
      AND (scraped_at IS NULL
        OR scraped_at < now() - interval '24 hours')))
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

const (
	// scrapeApplyThreshold is the minimum search confidence
	// that auto-applies; below it the item waits in
	// needs_review with its existing metadata untouched.
	scrapeApplyThreshold = 0.5
	// searchAmbiguityMargin: a runner-up (different TMDB id,
	// itself above threshold) this close to the best score
	// means the search did not actually decide — same-name
	// remakes/sequels used to be settled by result order.
	searchAmbiguityMargin = 0.10
)

// scrapeIdentity is what the item's path says it is, kept apart
// from it.Name/it.Year: those may already carry a wrong scrape,
// and searching by them re-finds (and re-applies) the same wrong
// match forever. pathTitle/pathYear stay empty/0 when the path
// yields nothing trustworthy, which disables the hint check
// rather than guessing.
type scrapeIdentity struct {
	searchName string
	searchYear int
	pathTitle  string
	pathYear   int
	season     int // -1 unknown, 0 specials
	seasonSet  bool
}

// cleanSearchTitle strips parenthetical qualifiers
// ("凡人修仙传（真人" — they break TMDB search/confidence; the
// bare title matches).
func cleanSearchTitle(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "（("); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// reTrailingSeason catches a season marker at the very end of a
// dir name ("诛仙.2024.S02"): ParseName strips ".S02" as a file
// extension, so its SeasonSet never fires for season-pack dirs.
var reTrailingSeason = regexp.MustCompile(`(?i)[ ._-]S(\d{1,2})(?:E\d{1,4})?$`)

func trailingSeasonNo(component string) (int, bool) {
	m := reTrailingSeason.FindStringSubmatch(strings.TrimSpace(component))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

func usablePathTitle(s string) bool {
	if s == "" {
		return false
	}
	_, generic := genericSeasonNo(s)
	return !generic
}

// scrapeIdentityOf derives the search title/year from the path
// first: the item's own file/dir name ("第一滴血3 (1988).mkv",
// "诛仙.2024.S02"), or the parent dir when the item itself is a
// bare season dir ("太空堡垒卡拉狄加 (2003) {tmdb-71365}/Season
// 0"). The parent is only trusted with a year/hint of its own
// or when the stored name is itself generic — otherwise a
// category dir ("国漫/Season 5") would become the search title
// and override a real stored name. it.Name/it.Year are the
// fallback, not the source.
func scrapeIdentityOf(it *Item) scrapeIdentity {
	id := scrapeIdentity{season: -1}
	if it == nil {
		return id
	}
	base := ParseName(filepath.Base(it.Path))
	parent := ParseName(filepath.Base(filepath.Dir(it.Path)))
	switch {
	case base.SeasonSet:
		id.season, id.seasonSet = base.Season, true
	case parent.SeasonSet:
		id.season, id.seasonSet = parent.Season, true
	default:
		if n, ok := genericSeasonNo(filepath.Base(it.Path)); ok {
			id.season, id.seasonSet = n, true
		} else if n, ok := trailingSeasonNo(filepath.Base(it.Path)); ok {
			id.season, id.seasonSet = n, true
		} else if n, ok := trailingSeasonNo(filepath.Base(filepath.Dir(it.Path))); ok {
			id.season, id.seasonSet = n, true
		}
	}
	nameTitle := it.Name
	if parsed := ParseName(it.Name); parsed.Title != "" {
		nameTitle = parsed.Title
	}
	nameTitle = cleanSearchTitle(nameTitle)
	baseTitle := cleanSearchTitle(base.Title)
	parentTitle := cleanSearchTitle(parent.Title)
	switch {
	case usablePathTitle(baseTitle):
		id.pathTitle, id.pathYear = baseTitle, base.Year
		// "Movie (2020)/Movie.mkv": the year lives on the
		// folder that repeats the title.
		if id.pathYear == 0 && parentTitle == baseTitle && parent.Year > 0 {
			id.pathYear = parent.Year
		}
	case usablePathTitle(parentTitle) &&
		(parent.Year > 0 || parent.TmdbID > 0 || !usablePathTitle(nameTitle)):
		id.pathTitle, id.pathYear = parentTitle, parent.Year
	}
	if id.pathTitle != "" {
		id.searchName = id.pathTitle
		// Path year only, even when 0: pairing the path title
		// with it.Year mixes sources, and it.Year may be the
		// wrong scrape's year — that pair would year-block
		// the correct candidate. Unknown year plus the
		// ambiguity check is the safer failure mode.
		id.searchYear = id.pathYear
	} else {
		id.searchName = nameTitle
		id.searchYear = it.Year
	}
	return id
}

// pickSearchMatch scores every result and reports the best and
// the best different-id runner-up. ambiguous is the
// needs_review trigger: both above threshold and within
// searchAmbiguityMargin, so result order must not decide.
func pickSearchMatch(mediaType string, id scrapeIdentity,
	results []tmdbSearchResult) (best, runnerUp int, bestConf, runnerUpConf float64, ambiguous bool) {
	best, runnerUp = -1, -1
	type scored struct {
		idx  int
		conf float64
	}
	byID := map[int64]scored{}
	var order []int64
	for i, r := range results {
		c := tmdb.ConfidenceFor(mediaType, id.season, id.searchName, id.searchYear, r)
		// Triple validation, year leg (identity invariant):
		// a known path year clashing by >1 with the candidate
		// vetoes it outright — exact-title TV namesakes used
		// to apply on the dented score alone （完美世界 2021
		// vs the 2000 namesake). TV season years (known
		// season >=2 or specials) are exempt: that year is
		// the season's, not first-air. Type is already scoped
		// by the search namespace; country breaks remaining
		// same-title ties below.
		if id.searchYear > 0 && r.Year() > 0 {
			diff := r.Year() - id.searchYear
			if diff < 0 {
				diff = -diff
			}
			if diff > 1 && !(mediaType == "tv" && (id.season == 0 || id.season >= 2)) {
				c = 0
			}
		}
		if prev, ok := byID[r.ID]; !ok {
			order = append(order, r.ID)
			byID[r.ID] = scored{i, c}
		} else if c > prev.conf {
			byID[r.ID] = scored{i, c}
		}
	}
	for _, tmdbID := range order {
		s := byID[tmdbID]
		switch {
		case best < 0 || s.conf > bestConf:
			runnerUp, runnerUpConf = best, bestConf
			best, bestConf = s.idx, s.conf
		case runnerUp < 0 || s.conf > runnerUpConf:
			runnerUp, runnerUpConf = s.idx, s.conf
		}
	}
	ambiguous = best >= 0 && runnerUp >= 0 &&
		bestConf >= scrapeApplyThreshold &&
		runnerUpConf >= scrapeApplyThreshold &&
		bestConf-runnerUpConf <= searchAmbiguityMargin+1e-9
	if ambiguous && hasCJKTitle(id.searchName) {
		// Triple validation, country leg: a CJK search title
		// with same-title/year/type candidates is decided by
		// origin country when exactly one side is CN/TW/HK
		// （黑盒子 CN vs GB namesake). Both or neither stays
		// ambiguous -> needs_review, never a guess.
		bestCN := originIsCJK(results[best].OriginCountry)
		runnerCN := originIsCJK(results[runnerUp].OriginCountry)
		if bestCN != runnerCN {
			if runnerCN {
				best, runnerUp = runnerUp, best
				bestConf, runnerUpConf = runnerUpConf, bestConf
			}
			ambiguous = false
		}
	}
	return best, runnerUp, bestConf, runnerUpConf, ambiguous
}

// hasCJKTitle reports whether a title carries CJK characters
// (country-evidence gate for search tiebreaks).
func hasCJKTitle(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

// originIsCJK reports whether an origin-country list is
// CN/TW/HK.
func originIsCJK(countries []string) bool {
	for _, c := range countries {
		if c == "CN" || c == "TW" || c == "HK" {
			return true
		}
	}
	return false
}

// hintYearMismatch is the only sanity check on a {tmdb-…}
// hint's metadata (identity invariant, 0.10.63): an explicit
// hint plus a compatible year direct-matches, and title
// similarity may never veto it — translated/alias folder
// titles ("Perfect World {tmdb-124003}" for 《完美世界》,
// "Liao Zhai" for 《新聊斋》) are exactly the packs that carry
// hints. Only a >1 year clash between path and meta refuses
// the hint (wrong-id marker / remake namesake), and TV paths
// carrying an explicit season are exempt: their year is the
// season's, not first-air. Unknown years never block.
func hintYearMismatch(mediaType string, id scrapeIdentity, meta *TMDBMeta) bool {
	if meta == nil || id.pathYear == 0 || meta.Year == 0 {
		return false
	}
	if mediaType == "tv" && id.seasonSet {
		return false
	}
	diff := meta.Year - id.pathYear
	if diff < 0 {
		diff = -diff
	}
	return diff > 1
}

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
  identity_key=CASE WHEN tmdb_id>0
    THEN 'tmdb:tv:' || tmdb_id ELSE $6 END,
  updated_at=now()
WHERE id=$1`, it.ID, name, poster, backdrop, overview,
		localIdentityKey(ItemSeries, base, it.Year))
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
//   - a {tmdb-…} hint wins (confidence 1.0) unless its metadata
//     obviously contradicts the path title+year (hintYearMismatch);
//   - search uses the path-parsed title/year, not the stored
//     name/year (which may already be a wrong scrape), picks the
//     best candidate, and applies nothing below 0.5 or when a
//     different-id runner-up is within the ambiguity margin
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
		} else if h := ParseName(filepath.Base(filepath.Dir(it.Path))).TmdbID; h > 0 &&
			!usablePathTitle(cleanSearchTitle(ParseName(filepath.Base(it.Path)).Title)) {
			// Bare season dir under a hinted show dir
			// ("太空堡垒卡拉狄加 (2003) {tmdb-71365}/Season 0").
			// Only then: a titled item under a hinted folder
			// (a movie special inside a show dir) must not
			// inherit the folder's id into the wrong media type.
			it.TmdbHint = h
		} else if it.Type == ItemSeries {
			var childTmdb int64
			_ = s.pool.QueryRow(ctx, `
SELECT tmdb_id FROM items WHERE series_id=$1 AND type='episode' AND tmdb_id>0
GROUP BY tmdb_id ORDER BY count(*) DESC LIMIT 1`, it.ID).Scan(&childTmdb)
			it.TmdbHint = childTmdb
		}
	}
	identity := scrapeIdentityOf(it)
	var meta *TMDBMeta
	conf := 0.0
	hintUsed := false
	search := func() error {
		hintUsed = false
		// Path-parsed title/year first (scrapeIdentityOf): the
		// stored name may already be a wrong scrape, and
		// searching by it just re-finds the wrong match.
		var results []tmdbSearchResult
		results, err = client.Search(ctx, mediaType, identity.searchName, identity.searchYear)
		if err == nil {
			best, runnerUp, bestConf, runnerUpConf, ambiguous :=
				pickSearchMatch(mediaType, identity, results)
			conf = bestConf
			if best < 0 || conf < scrapeApplyThreshold || ambiguous {
				if ambiguous {
					s.log.Warn("tmdb search ambiguous; needs review",
						"item", it.ID, "search", identity.searchName,
						"year", identity.searchYear,
						"best_id", results[best].ID, "best_conf", bestConf,
						"runner_up_id", results[runnerUp].ID,
						"runner_up_conf", runnerUpConf)
				}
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
		hintUsed = err == nil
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
	if hintUsed && hintYearMismatch(mediaType, identity, meta) {
		// The hint locks in whatever id the archive wrote;
		// when that id's metadata obviously contradicts the
		// path (year clash + near-unrelated title/original),
		// surface it for a human instead of re-applying the
		// wrong scrape. Existing metadata stays untouched.
		s.log.Warn("tmdb hint year contradicts path; needs review",
			"item", it.ID, "hint", it.TmdbHint,
			"path_title", identity.pathTitle, "path_year", identity.pathYear,
			"meta_title", meta.Title, "meta_original", meta.OriginalName,
			"meta_year", meta.Year)
		s.execLog(ctx,
			`UPDATE items SET scrape_status='needs_review',scraped_at=now(),updated_at=now() WHERE id=$1`,
			it.ID)
		return nil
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
	// Countries (schema v35): TMDB origin list wins when
	// present; the fetched-at marker stamps either way so the
	// backfill eligibility drains (a title TMDB lists no
	// origin for is checked, not owed another fetch).
	countries := it.Countries
	if len(m.OriginCountry) > 0 {
		countries = m.OriginCountry
	}
	if countries == nil {
		countries = []string{}
	}
	countriesJSON, _ := json.Marshal(countries)
	runtimeTicks := it.RuntimeTicks
	if m.RuntimeMin > 0 && runtimeTicks == 0 && !locked["runtime_ticks"] {
		// Movies: feature runtime. Series: TMDB
		// episode_run_time (Details folds it into
		// RuntimeMin) — previously dropped for series, so
		// every newly ingested episode stayed runtime=0 and
		// could never cross the 90% played threshold
		// (2026-12-18 audit P1-2). Fill-only: a known
		// runtime (probed / client-measured / exact season
		// data from 时长回填） is never overwritten by a
		// rescrape's average.
		runtimeTicks = int64(m.RuntimeMin) * runtimeTicksPerMinute
	}
	_, err := s.pool.Exec(ctx, `
UPDATE items SET name=$2,sort_name=$2,overview=$3,year=$4,tmdb_id=$5,
  community_rating=$6,genres=$7,poster_path=$8,backdrop_path=$9,
  runtime_ticks=$10,match_confidence=$11,scrape_status='ok',
  tmdb_collection_id=$12,tmdb_collection_name=$13,
  tmdb_collection_checked_at=now(),
  countries=$14,countries_fetched_at=now(),identity_key=$15,
  scraped_at=now(),updated_at=now()
WHERE id=$1`, it.ID, name, overview, year, m.TmdbID, rating,
		genresJSON, poster, backdrop, runtimeTicks, conf,
		m.CollectionID, m.CollectionName, countriesJSON,
		tmdbIdentityKey(it.Type, m.TmdbID))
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
		if runtimeTicks > 0 {
			// Backfill runtime=0 episodes across the whole
			// merge group (dual-root shells included); only
			// zeros, so a probed/client-measured episode
			// runtime is never overwritten by the series
			// average. This is also the stock-repair path:
			// any rescrape of the series fills its episodes.
			s.execLog(ctx, `
UPDATE items e SET runtime_ticks=$2
WHERE e.type='episode' AND e.runtime_ticks=0
  AND e.series_id IN (
    SELECT g.id FROM items g WHERE g.type='series' AND (
      (g.tmdb_id>0 AND g.library_id=$3 AND g.tmdb_id=$4)
      OR g.id=$1))`, it.ID, runtimeTicks, it.LibraryID, m.TmdbID)
		}
	}
	// Identity metadata merge: every shell of this identity
	// now presents the canonical metadata (small wrong-art
	// shells aligned, canonical filled from donors).
	s.mergeIdentityMetadataForItem(ctx, it.ID)
	return nil
}
