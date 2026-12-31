package mediaserver

// Manual scrape （手动刮削）: the admin picks the TMDB entry by
// hand when the automatic match keeps landing on the wrong
// title. Two admin endpoints (registered in admin.go):
//
//	GET  /api/media/items/{id}/scrape/candidates?q=&type=
//	POST /api/media/items/{id}/scrape/manual {tmdb_id, media_type}
//
// Episode/season items resolve to their series, exactly like
// the automatic ScrapeItem. Applying a candidate force-
// overwrites the old (possibly wrong) metadata — fields the
// new entry does not have are cleared instead of keeping the
// wrong scrape's poster/overview/year/... — and locks the
// scraped fields (locked_fields) plus pins tmdb_hint to the
// chosen id, so a later automatic rescrape re-fetches this
// entry and applyMeta cannot overwrite the manual choice.
// Known limit: a {tmdb-…} hint embedded in the file/dir name
// is re-read by the scanner on rescan and overwrites
// tmdb_hint (scanner.go upsert); locked_fields still protect
// the displayed metadata in that case, but tmdb_id could flip
// back — fixing that precedence belongs in the scanner.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cpx8906115/Tesee/core/imagex"
	"github.com/jackc/pgx/v5"
)

// manualScrapeCandidate is one TMDB search hit in the shape
// the manual-scrape dialog renders.
type manualScrapeCandidate struct {
	TmdbID        int64   `json:"tmdb_id"`
	MediaType     string  `json:"media_type"` // movie | tv
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title,omitempty"`
	Year          int     `json:"year,omitempty"`
	Rating        float64 `json:"rating,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	PosterURL     string  `json:"poster_url,omitempty"`
	// Current marks the entry the item is already scraped as.
	Current bool `json:"current,omitempty"`
}

type manualScrapeCandidatesResponse struct {
	ItemID     int64                   `json:"item_id"`
	TargetID   int64                   `json:"target_id"`
	TargetType string                  `json:"target_type"`
	Query      string                  `json:"query"`
	MediaType  string                  `json:"media_type"`
	Candidates []manualScrapeCandidate `json:"candidates"`
}

// errManualScrapeBadRequest marks caller errors (400) apart
// from TMDB/DB failures (502/500) for the admin handlers.
var errManualScrapeBadRequest = errors.New("manual scrape bad request")

func manualBadRequest(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errManualScrapeBadRequest,
		fmt.Sprintf(format, args...))
}

// manualScrapeErrText is the user-facing text of a
// manualBadRequest error, without the sentinel prefix.
func manualScrapeErrText(err error) string {
	return strings.TrimPrefix(err.Error(),
		errManualScrapeBadRequest.Error()+": ")
}

// manualScrapeTarget resolves an item to the row manual
// scraping acts on: episode/season → its series (including
// the dual-root hop where series_id points at another season
// row, mirroring scrapeWithInner). Only movie/series rows
// are scrapable.
func (s *Service) manualScrapeTarget(ctx context.Context, id int64) (*Item, error) {
	it, err := s.getItemAny(ctx, id, 0)
	if err != nil {
		return nil, err
	}
	for hop := 0; hop < 2 &&
		(it.Type == ItemEpisode || it.Type == ItemSeason) &&
		it.SeriesID > 0 && it.SeriesID != it.ID; hop++ {
		it, err = s.getItemAny(ctx, it.SeriesID, 0)
		if err != nil {
			return nil, err
		}
	}
	if it.Type != ItemMovie && it.Type != ItemSeries {
		return nil, manualBadRequest("该条目类型（%s）不支持刮削", it.Type)
	}
	return it, nil
}

// manualMediaTypeOf is the TMDB namespace an item type
// scrapes in.
func manualMediaTypeOf(itemType string) string {
	if itemType == ItemSeries {
		return "tv"
	}
	return "movie"
}

// ManualScrapeCandidates searches TMDB for the dialog. An
// empty q defaults to the path-parsed title (scrapeIdentityOf
// — the stored name may already be the wrong scrape) and an
// empty mediaType to the item's own type; the response echoes
// both so the dialog can prefill its inputs. Searching the
// other namespace is allowed for inspection, but applying
// requires the type to match the item (see
// ApplyManualScrape).
func (s *Service) ManualScrapeCandidates(ctx context.Context, id int64, q, mediaType string) (*manualScrapeCandidatesResponse, error) {
	target, err := s.manualScrapeTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	mediaType = strings.TrimSpace(mediaType)
	if mediaType == "" {
		mediaType = manualMediaTypeOf(target.Type)
	}
	if mediaType != "movie" && mediaType != "tv" {
		return nil, manualBadRequest("type 只能是 movie 或 tv")
	}
	identity := scrapeIdentityOf(target)
	q = strings.TrimSpace(q)
	year := 0
	if q == "" {
		q = identity.searchName
		year = identity.searchYear
	} else if q == identity.searchName {
		// Prefilled keyword sent back unchanged: keep the
		// path year filter. An edited keyword searches
		// unfiltered — the user is correcting the identity,
		// the old year may belong to the wrong scrape.
		year = identity.searchYear
	}
	if q == "" {
		return nil, manualBadRequest("请输入搜索关键词")
	}
	if len([]rune(q)) > 200 {
		return nil, manualBadRequest("搜索关键词过长")
	}
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return nil, fmt.Errorf("TMDB 未配置（缺少 API Key），无法搜索")
	}
	results, err := client.Search(ctx, mediaType, q, year)
	if err != nil {
		return nil, fmt.Errorf("TMDB 搜索失败：%w", err)
	}
	out := &manualScrapeCandidatesResponse{
		ItemID: id, TargetID: target.ID, TargetType: target.Type,
		Query: q, MediaType: mediaType,
		Candidates: []manualScrapeCandidate{},
	}
	seen := map[int64]bool{}
	for _, r := range results {
		if r.ID <= 0 || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		c := manualScrapeCandidate{
			TmdbID: r.ID, MediaType: mediaType,
			Title: r.TitleText(), OriginalTitle: r.OriginalText(),
			Year: r.Year(), Rating: r.VoteAverage,
			Overview: r.Overview,
			Current: mediaType == manualMediaTypeOf(target.Type) &&
				r.ID == target.TmdbID,
		}
		if r.PosterPath != "" {
			c.PosterURL = imagex.TMDBImageURL("w185", r.PosterPath)
		}
		out.Candidates = append(out.Candidates, c)
		if len(out.Candidates) >= 20 {
			break
		}
	}
	return out, nil
}

// manualLockedFields are the applyMeta fields a manual choice
// pins. runtime_ticks is deliberately not locked: applyMeta
// only fills a zero runtime, and locking it would block the
// episode-runtime backfill a correct series scrape enables.
var manualLockedFields = []string{
	"name", "overview", "poster_path", "backdrop_path",
	"year", "community_rating", "genres",
}

// mergeLockedFields unions existing locks with the manual set,
// preserving existing order.
func mergeLockedFields(existing []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, f := range append(append([]string{}, existing...), manualLockedFields...) {
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// TMDBDetails fetches one TMDB entry's details without
// writing anything — the read-only half of manual scraping,
// used by the operator CLI (tesea scrape-fix show) to judge
// which entry a mis-scraped file really is before applying.
func (s *Service) TMDBDetails(ctx context.Context, mediaType string, tmdbID int64) (*TMDBMeta, error) {
	if mediaType != "movie" && mediaType != "tv" {
		return nil, manualBadRequest("media_type 只能是 movie 或 tv")
	}
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return nil, fmt.Errorf("TMDB 未配置（缺少 API Key），无法查询")
	}
	return client.Details(ctx, mediaType, tmdbID)
}

// ApplyManualScrape fetches the chosen TMDB entry and force-
// applies it to the item (episode/season → series). The
// media type must match the item type: applying a TV entry to
// a movie row (or vice versa) would leave type/children
// semantics broken and the next automatic scrape would read
// the id in the wrong TMDB namespace. Converting an item's
// type is a separate operation.
func (s *Service) ApplyManualScrape(ctx context.Context, id, tmdbID int64, mediaType string) (*Item, error) {
	return s.ApplyManualScrapeExpected(ctx, id, tmdbID, mediaType, nil)
}

// ApplyManualScrapeExpected is ApplyManualScrape with the
// preview's optimistic-lock token (scrape_preview.go): when exp
// is provided the row must still match it — checked before the
// TMDB fetch and again inside the apply transaction under a row
// lock — or the apply refuses with errScrapeConflict (409).
func (s *Service) ApplyManualScrapeExpected(ctx context.Context, id, tmdbID int64, mediaType string, exp *scrapeExpected) (*Item, error) {
	if tmdbID <= 0 {
		return nil, manualBadRequest("tmdb_id 必须大于 0")
	}
	mediaType = strings.TrimSpace(mediaType)
	if mediaType != "movie" && mediaType != "tv" {
		return nil, manualBadRequest("media_type 只能是 movie 或 tv")
	}
	target, err := s.manualScrapeTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkExpected(target, exp); err != nil {
		return nil, err
	}
	if want := manualMediaTypeOf(target.Type); mediaType != want {
		kind := map[string]string{"movie": "电影", "tv": "电视剧"}
		return nil, manualBadRequest(
			"条目是%s，不能应用%s条目；请切换到%s后重新选择",
			kind[want], kind[mediaType], kind[want])
	}
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return nil, fmt.Errorf("TMDB 未配置（缺少 API Key），无法刮削")
	}
	meta, err := client.Details(ctx, mediaType, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("TMDB 详情获取失败：%w", err)
	}
	if meta.TmdbID <= 0 {
		meta.TmdbID = tmdbID
	}
	if err := s.applyManualMeta(ctx, target, meta, exp); err != nil {
		return nil, err
	}
	// Align any other shell already carrying this identity.
	s.mergeIdentityMetadataForItem(ctx, target.ID)
	s.log.Info("manual scrape applied",
		"item", id, "target", target.ID, "tmdb_id", meta.TmdbID,
		"media_type", mediaType, "title", meta.Title)
	return s.getItemAny(ctx, target.ID, 0)
}

// applyManualMeta writes meta over target (and, for a series,
// its whole merge group plus seasons/episodes) in one
// transaction. Unlike applyMeta nothing is fill-only: empty
// candidate fields clear the old values so no residue of the
// wrong scrape survives.
func (s *Service) applyManualMeta(ctx context.Context, target *Item, m *TMDBMeta, exp *scrapeExpected) error {
	// TMDB entry without a usable title falls back to what the
	// path says, then the stored name — never blank the item
	// (manualMetaName, shared with the preview diff).
	name := manualMetaName(target, m)
	genres := m.Genres
	if genres == nil {
		genres = []string{}
	}
	genresJSON, _ := json.Marshal(genres)
	countries := m.OriginCountry
	if countries == nil {
		countries = []string{}
	}
	countriesJSON, _ := json.Marshal(countries)
	lockedJSON, _ := json.Marshal(mergeLockedFields(target.LockedFields))
	// Runtime: a candidate value overwrites. With none, a
	// movie keeps its existing runtime (often probed from the
	// file, and clearing it would break the played threshold),
	// while a series clears it — a series runtime is only the
	// TMDB episode average, and the wrong show's average must
	// not backfill zero-runtime episodes later.
	runtimeTicks := target.RuntimeTicks
	if m.RuntimeMin > 0 {
		runtimeTicks = int64(m.RuntimeMin) * runtimeTicksPerMinute
	} else if target.Type == ItemSeries {
		runtimeTicks = 0
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if exp != nil && (exp.TmdbID != 0 || exp.UpdatedAt != "") {
		// Re-verify under a row lock: the pre-fetch check alone
		// leaves the TMDB-fetch window open for a concurrent
		// scrape/merge to change the row under this decision.
		var curTmdb int64
		var curUpdated = target.UpdatedAt
		if err := tx.QueryRow(ctx, `
SELECT tmdb_id, updated_at FROM items WHERE id=$1 FOR UPDATE`,
			target.ID).Scan(&curTmdb, &curUpdated); err != nil {
			return err
		}
		snapshot := *target
		snapshot.TmdbID, snapshot.UpdatedAt = curTmdb, curUpdated
		if err := checkExpected(&snapshot, exp); err != nil {
			return err
		}
	}

	// Merge-group shells: duplicate series rows of the same
	// (library, old tmdb_id) present as one show; fixing only
	// the canonical shell would resurrect the sibling as a
	// separate wrong-scraped duplicate. A tmdb-less target has
	// no reliable group identity, so it stands alone. Movies
	// are never merged.
	groupIDs := []int64{target.ID}
	if target.Type == ItemSeries && target.TmdbID > 0 {
		rows, err := tx.Query(ctx, `
SELECT id FROM items
WHERE type='series' AND library_id=$1
  AND (tmdb_id=$2 OR (identity_key<>'' AND identity_key=$3))`,
			target.LibraryID, target.TmdbID,
			tmdbIdentityKey(ItemSeries, target.TmdbID))
		if err != nil {
			return err
		}
		groupIDs = groupIDs[:0]
		for rows.Next() {
			var gid int64
			if err := rows.Scan(&gid); err != nil {
				rows.Close()
				return err
			}
			groupIDs = append(groupIDs, gid)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(groupIDs) == 0 {
			groupIDs = []int64{target.ID}
		}
	}

	if _, err := tx.Exec(ctx, `
UPDATE items SET name=$2,sort_name=$2,overview=$3,year=$4,
  tmdb_id=$5,tmdb_hint=$5,community_rating=$6,genres=$7,
  poster_path=$8,backdrop_path=$9,runtime_ticks=$10,
  match_confidence=1,scrape_status='ok',locked_fields=$11,
  tmdb_collection_id=$12,tmdb_collection_name=$13,
  tmdb_collection_checked_at=now(),
  countries=$14,countries_fetched_at=now(),identity_key=$15,
  scraped_at=now(),updated_at=now()
WHERE id = ANY($1)`,
		groupIDs, name, m.Overview, m.Year, m.TmdbID, m.Rating,
		genresJSON, m.PosterPath, m.BackdropPath, runtimeTicks,
		lockedJSON, m.CollectionID, m.CollectionName, countriesJSON,
		tmdbIdentityKey(target.Type, m.TmdbID)); err != nil {
		return err
	}

	// Credits imported for the wrong entry must not survive a
	// re-identification; there is no people refetch pipeline,
	// so a changed id clears them rather than showing the
	// wrong cast. Same-id refresh keeps them.
	if m.TmdbID != target.TmdbID {
		if _, err := tx.Exec(ctx, `
DELETE FROM item_people WHERE item_id = ANY($1)`, groupIDs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
UPDATE items SET people_fetched_at=NULL WHERE id = ANY($1)`,
			groupIDs); err != nil {
			return err
		}
	}

	if target.Type == ItemSeries {
		if err := applyManualSeasonsEpisodes(ctx, tx, groupIDs, target.TmdbID, m); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// applyManualSeasonsEpisodes force-propagates the new series
// identity to season/episode rows of every shell in the
// group: season name/poster/overview from the TMDB season
// entry (series art as fallback, cleared when the candidate
// has none), episode art from the series, tmdb_id repointed.
func applyManualSeasonsEpisodes(ctx context.Context, tx pgx.Tx,
	groupIDs []int64, oldTmdbID int64, m *TMDBMeta) error {
	seasonArt := map[int]struct {
		name, overview, poster string
	}{}
	for _, sn := range m.Seasons {
		seasonArt[sn.SeasonNumber] = struct {
			name, overview, poster string
		}{sn.Name, sn.Overview, sn.PosterPath}
	}
	// Season rows of the group, including orphan seasons
	// (parent is an old season/folder row) identified through
	// their episodes' series_id.
	rows, err := tx.Query(ctx, `
SELECT id,season_no FROM items
WHERE type='season' AND (series_id = ANY($1) OR parent_id = ANY($1)
  OR EXISTS (SELECT 1 FROM items e
    WHERE e.parent_id=items.id AND e.type='episode'
      AND e.series_id = ANY($1)))`, groupIDs)
	if err != nil {
		return err
	}
	type seasonRow struct {
		id int64
		no int
	}
	var seasons []seasonRow
	for rows.Next() {
		var r seasonRow
		if err := rows.Scan(&r.id, &r.no); err != nil {
			rows.Close()
			return err
		}
		seasons = append(seasons, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range seasons {
		sn := seasonArt[r.no]
		name := sn.name
		if _, generic := genericSeasonNo(name); name == "" || generic {
			// TMDB zh season names are often still
			// "Season N"; prefer the Chinese form (same
			// rule as applyMeta).
			name = seasonDisplayName(r.no)
		}
		poster := sn.poster
		if poster == "" {
			poster = m.PosterPath
		}
		if _, err := tx.Exec(ctx, `
UPDATE items SET name=$2,sort_name=$2,overview=$3,poster_path=$4,
  backdrop_path=$5,tmdb_id=$6,updated_at=now()
WHERE id=$1`, r.id, name, sn.overview, poster, m.BackdropPath,
			m.TmdbID); err != nil {
			return err
		}
	}
	// Episodes: art is inherited series art in this system, so
	// force it (clearing when the candidate has none) instead
	// of leaving the wrong show's poster on every episode.
	// tmdb_id only moves when it held the old series id (or
	// none) — an unrelated value is left alone.
	if _, err := tx.Exec(ctx, `
UPDATE items SET poster_path=$2,backdrop_path=$3,
  tmdb_id=CASE WHEN tmdb_id=0 OR tmdb_id=$4 THEN $5 ELSE tmdb_id END,
  updated_at=now()
WHERE series_id = ANY($1) AND type='episode'`,
		groupIDs, m.PosterPath, m.BackdropPath, oldTmdbID, m.TmdbID); err != nil {
		return err
	}
	// Episode runtime backfill from the correct series average,
	// zero-only like applyMeta (probed runtimes stay).
	if m.RuntimeMin > 0 {
		if _, err := tx.Exec(ctx, `
UPDATE items SET runtime_ticks=$2
WHERE series_id = ANY($1) AND type='episode' AND runtime_ticks=0`,
			groupIDs, int64(m.RuntimeMin)*runtimeTicksPerMinute); err != nil {
			return err
		}
	}
	return nil
}
