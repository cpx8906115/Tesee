package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Similar-id cache: scoring scans every top-level item of the type
// (~90ms at production scale on the 0.4-core container) on each
// detail view. Cache the ranked ids for 30min (media arrives via
// the 15min sync; recommendations may lag one cycle) and fetch the
// items fresh so play state stays current.
var similarCache = struct {
	sync.Mutex
	entries map[[2]int64]similarEntry
}{entries: map[[2]int64]similarEntry{}}

type similarEntry struct {
	ids     []int64
	expires time.Time
}

// Web discovery API: person pages and local similar-item
// recommendations. No external calls — everything is computed from
// items/item_people already in PostgreSQL.

// Person is the web person-page header.
type Person struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Overview  string `json:"overview,omitempty"`
	PosterURL string `json:"poster_url"`
	TmdbID    int64  `json:"tmdb_id,omitempty"`
}

// PersonWork is one credited top-level item on a person page: the
// item fields flattened, plus the person's role/kind on it.
type PersonWork struct {
	Item
	Role string `json:"role"`
	Kind string `json:"kind"`
}

// AttachPeople fills People (with poster_url) on items in place,
// inheriting series credits for seasons/episodes.
func (s *Service) AttachPeople(ctx context.Context, items []Item) {
	s.attachPeople(ctx, items)
}

// ServePersonPoster serves a person's poster image (TMDB redirect
// or local file with thumbnail variants, like item posters).
func (s *Service) ServePersonPoster(w http.ResponseWriter, r *http.Request, id int64) {
	s.servePersonImage(w, r, id)
}

// PersonDetail returns one person plus their credited works
// (movie/series/video only, one entry per item with the primary
// credit), newest first, and the REAL total number of credited
// works — decoupled from limit, so the person page no longer
// has to pass off len(items) (capped at limit) as the count.
// limit <= 0 means 200, capped at 500. Missing items are
// excluded from both the page and the total (GetItemsByIDs
// drops them anyway; they previously also ate limit slots).
func (s *Service) PersonDetail(ctx context.Context, id, userID int64, limit int) (*Person, []PersonWork, int, error) {
	p, err := s.getPerson(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, nil, 0, err
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	var total int
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(DISTINCT i.id)
FROM item_people l JOIN items i ON i.id = l.item_id
WHERE l.person_id = $1 AND i.type IN ('movie','series','video')
  AND i.missing_rounds=0
  AND `+canonicalSeriesPred("i"), id).Scan(&total); err != nil {
		return nil, nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `
SELECT item_id, role, kind FROM (
  SELECT DISTINCT ON (i.id) i.id AS item_id, l.role, l.kind,
         i.year, i.community_rating, i.name
  FROM item_people l JOIN items i ON i.id = l.item_id
  WHERE l.person_id = $1 AND i.type IN ('movie','series','video')
    AND i.missing_rounds=0
    AND `+canonicalSeriesPred("i")+`
  ORDER BY i.id, l.sort_order, l.kind, l.role
) w
ORDER BY year DESC, community_rating DESC, name
LIMIT $2`, id, limit)
	if err != nil {
		return nil, nil, 0, err
	}
	type credit struct{ role, kind string }
	var ids []int64
	credits := map[int64]credit{}
	for rows.Next() {
		var itemID int64
		var c credit
		if err := rows.Scan(&itemID, &c.role, &c.kind); err != nil {
			rows.Close()
			return nil, nil, 0, err
		}
		ids = append(ids, itemID)
		credits[itemID] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	items, err := s.GetItemsByIDs(ctx, ids, userID)
	if err != nil {
		return nil, nil, 0, err
	}
	works := make([]PersonWork, 0, len(items))
	for _, it := range items {
		// Conditional URLs like the poster wall (no 404
		// links for art-less items) and no full paths:
		// person pages are ordinary-account reads.
		if it.PosterPath != "" || it.SeriesID > 0 {
			it.PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", it.ID)
		}
		if it.BackdropPath != "" || it.SeriesID > 0 {
			it.BackdropURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=780", it.ID)
		}
		it.Path = displayPath(it.Path)
		it.SourcePath = ""
		c := credits[it.ID]
		works = append(works, PersonWork{Item: it, Role: c.role, Kind: c.kind})
	}
	// GetItemsByIDs preserves the SQL order; keep it stable even if
	// a row vanished between the two queries.
	sort.SliceStable(works, func(i, j int) bool {
		if works[i].Year != works[j].Year {
			return works[i].Year > works[j].Year
		}
		return works[i].CommunityRating > works[j].CommunityRating
	})
	person := &Person{
		ID: p.ID, Name: p.Name, Overview: p.Overview, TmdbID: p.TmdbID,
	}
	if p.PosterPath != "" {
		person.PosterURL = fmt.Sprintf("/api/people/%d/poster?w=342", p.ID)
	}
	return person, works, total, nil
}

// SimilarItems returns local recommendations for one item: same
// type, scored by genre overlap (10 each), shared cast/crew
// (15 each), year proximity (up to 5) and rating (up to 2), so a
// single genre or person match always outranks unrelated filler.
// Seasons/episodes resolve to their series; results never contain
// seasons/episodes, the item itself, or another copy of the same
// TMDB title. One SQL pass over top-level items of the type
// (idx_items_top_type_rating + item_people person index); at
// production scale (~13k movies) this is a few thousand scored
// rows, well under the poster-wall budget.
func (s *Service) SimilarItems(ctx context.Context, id, userID int64, limit int) ([]Item, error) {
	target, err := s.GetItem(ctx, id, 0)
	if err != nil {
		return nil, err
	}
	if (target.Type == ItemSeason || target.Type == ItemEpisode) && target.SeriesID > 0 {
		target, err = s.GetItem(ctx, target.SeriesID, 0)
		if err != nil {
			return nil, err
		}
	}
	if target.Type != ItemMovie && target.Type != ItemSeries && target.Type != ItemVideo {
		return []Item{}, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	genres := target.Genres
	if genres == nil {
		genres = []string{}
	}
	cacheKey := [2]int64{target.ID, int64(limit)}
	similarCache.Lock()
	if e, ok := similarCache.entries[cacheKey]; ok && time.Now().Before(e.expires) {
		ids := e.ids
		similarCache.Unlock()
		return s.similarItemsByIDs(ctx, ids, userID)
	}
	similarCache.Unlock()
	rows, err := s.pool.Query(ctx, `
WITH target_people AS (
  SELECT person_id FROM item_people WHERE item_id = $1
), shared AS (
  SELECT l.item_id, COUNT(DISTINCT l.person_id) AS n
  FROM item_people l
  JOIN target_people tp ON tp.person_id = l.person_id
  WHERE l.item_id <> $1
  GROUP BY l.item_id
), ranked AS (
  SELECT i.id, i.community_rating, i.added_at,
    (SELECT COUNT(*) FROM unnest($3::text[]) g WHERE i.genres ? g) * 10
    + COALESCE(sh.n, 0) * 15
    + CASE WHEN $4 > 0 AND i.year > 0
        THEN GREATEST(0, 5 - ABS(i.year - $4)::double precision / 2)
        ELSE 0 END
    + LEAST(i.community_rating, 10) / 5 AS score
  FROM items i
  LEFT JOIN shared sh ON sh.item_id = i.id
  WHERE i.type = $2 AND i.parent_id IS NULL AND i.id <> $1 AND i.missing_rounds=0
    AND ($5 = 0 OR i.tmdb_id <> $5)
    AND `+canonicalSeriesPred("i")+`
)
SELECT id FROM ranked
ORDER BY score DESC, community_rating DESC, added_at DESC
LIMIT $6`, target.ID, target.Type, genres, target.Year, target.TmdbID, limit)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var itemID int64
		if err := rows.Scan(&itemID); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, itemID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	similarCache.Lock()
	if len(similarCache.entries) >= 256 {
		similarCache.entries = map[[2]int64]similarEntry{}
	}
	similarCache.entries[cacheKey] = similarEntry{ids, time.Now().Add(30 * time.Minute)}
	similarCache.Unlock()
	return s.similarItemsByIDs(ctx, ids, userID)
}

func (s *Service) similarItemsByIDs(ctx context.Context, ids []int64, userID int64) ([]Item, error) {
	items, err := s.GetItemsByIDs(ctx, ids, userID)
	if err != nil {
		return nil, err
	}
	FillImageURLs(items)
	for i := range items {
		items[i].Path = displayPath(items[i].Path)
		items[i].SourcePath = ""
	}
	if items == nil {
		items = []Item{}
	}
	return items, nil
}

// ServeItemPoster serves an item's primary image (music web
// album covers; same light row as the poster-wall route).
func (s *Service) ServeItemPoster(w http.ResponseWriter, r *http.Request, id int64) {
	it, err := s.imageItem(r.Context(), id)
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	if it.PosterPath == "" && s.serveCompilationMosaic(w, r, id) {
		return
	}
	s.serveImage(w, r, it, "Primary")
}

// serveCompilationMosaic renders a 2x2 SVG collage from track
// covers for a 合辑 album that has no cover of its own yet
// (Davide 2026-12-21 合辑海报拼图）. Returns false when the
// album is not a compilation or <2 track covers exist.
func (s *Service) serveCompilationMosaic(w http.ResponseWriter, r *http.Request, id int64) bool {
	var name, typ string
	if err := s.pool.QueryRow(r.Context(),
		`SELECT name,type FROM items WHERE id=$1`, id).Scan(&name, &typ); err != nil || typ != "album" {
		return false
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT DISTINCT ON (poster_path) poster_path FROM items
		WHERE parent_id=$1 AND type='audio' AND poster_path LIKE 'http%'
		ORDER BY poster_path, id LIMIT 4`, id)
	if err != nil {
		return false
	}
	var covers []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil && c != "" {
			covers = append(covers, c)
		}
	}
	rows.Close()
	var distinct int
	_ = s.pool.QueryRow(r.Context(), `SELECT count(DISTINCT split_part(name,' - ',1))
		FROM items WHERE parent_id=$1 AND type='audio' AND name LIKE '% - %'`, id).Scan(&distinct)
	if !IsCompilationAlbum(name, distinct) || len(covers) < 2 {
		return false
	}
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="600" height="600" viewBox="0 0 600 600">`)
	b.WriteString(`<rect width="600" height="600" fill="#1c2536"/>`)
	pos := [][2]int{{0, 0}, {300, 0}, {0, 300}, {300, 300}}
	for i, c := range covers {
		fmt.Fprintf(&b, `<image href="%s" x="%d" y="%d" width="300" height="300" preserveAspectRatio="xMidYMid slice"/>`,
			html.EscapeString(c), pos[i][0], pos[i][1])
	}
	b.WriteString(`</svg>`)
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(b.String()))
	return true
}
