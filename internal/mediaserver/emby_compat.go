package mediaserver

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Emby client-compat facet/similar/configuration routes
// (2026-12-25 round). SenPlayer-class clients probe these on
// library/detail screens; unregistered they 404'd even with a
// valid token. Every list here aggregates rows that actually
// exist in items — nothing is invented:
//
//   - /Genres, /MusicGenres: items.genres (JSONB text array,
//     TMDB scrape) exploded and grouped.
//   - /Years: items.year grouped.
//   - /Artists: the "歌手 - 歌名" track-name prefix, the same
//    口径 the music web/Subsonic artist lists use (there is no
//     artist column; music_artists is only an avatar cache).
//   - /Studios: there is NO studio/production-company field
//     anywhere in the schema (TMDB scrape stores genres and
//     origin countries only), so this answers the honest empty
//     list shape instead of fabricating studios from countries
//     or people. A Studios/StudioIds filter on /Items likewise
//     matches nothing rather than being silently ignored.
//   - Similar: the existing SimilarItems scoring (same type,
//     genre overlap, shared people, year proximity, rating).
//
// Facet Id is the facet name itself ("动作", "2024", artist
// name): stable across restarts and round-trippable — clients
// that take the Id back into /Items as GenreIds/YearIds/
// ArtistIds get the same filter as the name forms
// (Genres/Years), which embyItems now parses too.
//
// Deliberately NOT implemented (no backing data; a fake empty
// shell would only hide that): /LiveTv/Channels (no tuner/EPG),
// /Sync/Items (no offline-sync engine or device state),
// /Items/{id}/ThemeMedia (no theme song/video assets stored).

// facetScope is the shared ParentId/IncludeItemTypes/SearchTerm
// narrowing for facet lists. ok=false means the request named a
// scope we cannot honour (unknown parent, unknown types only):
// answer empty, never the whole library (same rule as embyItems).
type facetScope struct {
	libraryID int64
	types     []string
	search    string
	limit     int
	offset    int
	ok        bool
}

func parseFacetScope(r *http.Request, defaultTypes []string) facetScope {
	limit, offset := pageParams(r, 1000)
	sc := facetScope{types: defaultTypes, limit: limit, offset: offset, ok: true,
		search: qget(r, "SearchTerm", "searchTerm")}
	if parent := qget(r, "ParentId", "parentId"); parent != "" {
		if libID, isLib := parseLibraryViewID(parent); isLib && libID > 0 {
			sc.libraryID = libID
		} else {
			sc.ok = false
		}
	}
	if types, _, present, typesOK := parseIncludeTypes(r); present {
		if !typesOK || len(types) == 0 {
			sc.ok = false
		} else {
			sc.types = types
		}
	}
	return sc
}

// facetResponse writes the Emby list shape shared by all facets.
func facetResponse(w http.ResponseWriter, items []any, total, start int) {
	if items == nil {
		items = []any{}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": items, "TotalRecordCount": total, "StartIndex": start,
	})
}

func facetDTO(sid, name, typ string, childCount int) map[string]any {
	return map[string]any{
		"Name": name, "ServerId": sid, "Id": name,
		"Type": typ, "IsFolder": true,
		"ChildCount": childCount,
		"ImageTags":  map[string]any{},
		"UserData":   emptyUserData(),
	}
}

// likePattern escapes a SearchTerm for ILIKE … ESCAPE '\'.
func likePattern(search string) string {
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search)
	return "%" + esc + "%"
}

// embyGenres serves GET /Genres (and /MusicGenres with
// music=true): real genre aggregation over items.genres.
// Default scope is top-level film/TV (movie/series/video) for
// /Genres and the audio family for /MusicGenres;
// IncludeItemTypes/ParentId/SearchTerm narrow it, Limit/
// StartIndex page it (Limit=0 = empty page, real total).
// Duplicate series shells are folded by canonicalSeriesPred so
// ChildCount matches what the player lists.
func (s *Service) embyGenres(music bool) embyHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) {
		defaultTypes := []string{ItemMovie, ItemSeries, ItemVideo}
		typ := "Genre"
		if music {
			defaultTypes = []string{ItemAlbum, ItemAudiobook, ItemAudio}
			typ = "MusicGenre"
		}
		sc := parseFacetScope(r, defaultTypes)
		if !sc.ok {
			facetResponse(w, nil, 0, sc.offset)
			return
		}
		// $1 types, $2 library (0 = all), $3 search pattern
		// ('' = all). The grouped subquery is shared by the
		// count and the page so TotalRecordCount is the full
		// facet count, not the page size.
		grouped := `
SELECT g AS name, count(*) AS cnt
FROM items i, jsonb_array_elements_text(i.genres) AS g
WHERE i.missing_rounds=0 AND i.type = ANY($1)
  AND jsonb_typeof(i.genres)='array' AND btrim(g) <> ''
  AND ($2 = 0 OR i.library_id = $2)
  AND ($3 = '' OR g ILIKE $3 ESCAPE '\')
  AND ` + canonicalSeriesPred("i") + `
GROUP BY g`
		args := []any{sc.types, sc.libraryID, ""}
		if sc.search != "" {
			args[2] = likePattern(sc.search)
		}
		var total int
		if err := s.pool.QueryRow(r.Context(),
			`SELECT count(*) FROM (`+grouped+`) facets`, args...).Scan(&total); err != nil {
			s.log.Warn("emby genres count failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		order := "lower(name) ASC, name ASC"
		if strings.EqualFold(qget(r, "SortOrder"), "Descending") {
			order = "lower(name) DESC, name DESC"
		}
		rows, err := s.pool.Query(r.Context(),
			`SELECT name, cnt FROM (`+grouped+`) facets ORDER BY `+order+`
			 LIMIT $4 OFFSET $5`,
			append(args, sc.limit, sc.offset)...)
		if err != nil {
			s.log.Warn("emby genres failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		defer s.logRowsClose("emby genres", rows)
		sid := s.ServerID(r.Context())
		out := []any{}
		for rows.Next() {
			var name string
			var cnt int
			if err := rows.Scan(&name, &cnt); err != nil {
				s.log.Warn("emby genres scan failed", "err", err)
				break
			}
			out = append(out, facetDTO(sid, name, typ, cnt))
		}
		if err := rows.Err(); err != nil {
			s.log.Warn("emby genres rows failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		facetResponse(w, out, total, sc.offset)
	}
}

// embyYears serves GET /Years: real production-year aggregation
// over items.year (year=0 = unknown, excluded). Newest first
// unless SortOrder=Ascending. Id/Name are the year string, so
// /Items?Years=2024 (or YearIds=2024) round-trips.
func (s *Service) embyYears(w http.ResponseWriter, r *http.Request, u *store.User) {
	sc := parseFacetScope(r, []string{ItemMovie, ItemSeries, ItemVideo})
	if !sc.ok {
		facetResponse(w, nil, 0, sc.offset)
		return
	}
	grouped := `
SELECT i.year AS yr, count(*) AS cnt
FROM items i
WHERE i.missing_rounds=0 AND i.type = ANY($1) AND i.year > 0
  AND ($2 = 0 OR i.library_id = $2)
  AND ($3 = '' OR i.year::text ILIKE $3 ESCAPE '\')
  AND ` + canonicalSeriesPred("i") + `
GROUP BY i.year`
	args := []any{sc.types, sc.libraryID, ""}
	if sc.search != "" {
		args[2] = likePattern(sc.search)
	}
	var total int
	if err := s.pool.QueryRow(r.Context(),
		`SELECT count(*) FROM (`+grouped+`) facets`, args...).Scan(&total); err != nil {
		s.log.Warn("emby years count failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	order := "yr DESC"
	if strings.EqualFold(qget(r, "SortOrder"), "Ascending") {
		order = "yr ASC"
	}
	rows, err := s.pool.Query(r.Context(),
		`SELECT yr, cnt FROM (`+grouped+`) facets ORDER BY `+order+`
		 LIMIT $4 OFFSET $5`,
		append(args, sc.limit, sc.offset)...)
	if err != nil {
		s.log.Warn("emby years failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer s.logRowsClose("emby years", rows)
	sid := s.ServerID(r.Context())
	out := []any{}
	for rows.Next() {
		var yr, cnt int
		if err := rows.Scan(&yr, &cnt); err != nil {
			s.log.Warn("emby years scan failed", "err", err)
			break
		}
		dto := facetDTO(sid, strconv.Itoa(yr), "Year", cnt)
		dto["ProductionYear"] = yr
		out = append(out, dto)
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("emby years rows failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	facetResponse(w, out, total, sc.offset)
}

// embyStudios serves GET /Studios. The schema stores no
// studio/production-company data at all (see file header), so
// the truthful answer is the empty list shape — clients render
// an empty studio filter instead of erroring on 404. If a
// studio column is ever scraped, aggregate it here.
func (s *Service) embyStudios(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, offset := pageParams(r, 1000)
	facetResponse(w, nil, 0, offset)
}

// embyArtists serves GET /Artists: real artists derived from
// the "歌手 - 歌名" audio track-name prefix (the music web /
// Subsonic口径), compilation pseudo-artists excluded.
// ChildCount is the album count; SongCount rides along.
// /Items?ArtistIds=<name> filters albums/tracks by the same
// prefix (ItemFilter.Artists).
func (s *Service) embyArtists(w http.ResponseWriter, r *http.Request, u *store.User) {
	sc := parseFacetScope(r, []string{ItemAudio})
	if !sc.ok {
		facetResponse(w, nil, 0, sc.offset)
		return
	}
	// IncludeItemTypes naming non-audio types (e.g. Movie)
	// means no artists in that scope, not every artist.
	hasAudio := false
	for _, t := range sc.types {
		if t == ItemAudio || t == ItemAlbum || t == ItemAudiobook {
			hasAudio = true
		}
	}
	if !hasAudio {
		facetResponse(w, nil, 0, sc.offset)
		return
	}
	grouped := `
SELECT split_part(i.name, ' - ', 1) AS name,
       count(DISTINCT i.parent_id) AS albums, count(*) AS songs
FROM items i
WHERE i.type='audio' AND i.missing_rounds=0 AND i.name LIKE '% - %'
  AND btrim(split_part(i.name, ' - ', 1)) <> ''
  AND split_part(i.name, ' - ', 1) NOT IN ('群星','合辑','合集','Various Artists')
  AND ($1 = 0 OR i.library_id = $1)
  AND ($2 = '' OR split_part(i.name, ' - ', 1) ILIKE $2 ESCAPE '\')
GROUP BY split_part(i.name, ' - ', 1)`
	args := []any{sc.libraryID, ""}
	if sc.search != "" {
		args[1] = likePattern(sc.search)
	}
	var total int
	if err := s.pool.QueryRow(r.Context(),
		`SELECT count(*) FROM (`+grouped+`) facets`, args...).Scan(&total); err != nil {
		s.log.Warn("emby artists count failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	order := "lower(name) ASC, name ASC"
	if strings.EqualFold(qget(r, "SortOrder"), "Descending") {
		order = "lower(name) DESC, name DESC"
	}
	rows, err := s.pool.Query(r.Context(),
		`SELECT name, albums, songs FROM (`+grouped+`) facets ORDER BY `+order+`
		 LIMIT $3 OFFSET $4`,
		append(args, sc.limit, sc.offset)...)
	if err != nil {
		s.log.Warn("emby artists failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer s.logRowsClose("emby artists", rows)
	sid := s.ServerID(r.Context())
	out := []any{}
	for rows.Next() {
		var name string
		var albums, songs int
		if err := rows.Scan(&name, &albums, &songs); err != nil {
			s.log.Warn("emby artists scan failed", "err", err)
			break
		}
		dto := facetDTO(sid, name, "MusicArtist", albums)
		dto["AlbumCount"] = albums
		dto["SongCount"] = songs
		out = append(out, dto)
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("emby artists rows failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	facetResponse(w, out, total, sc.offset)
}

// embySimilar serves GET /Items/{itemId}/Similar and
// /Users/{userId}/Items/{itemId}/Similar from the existing
// SimilarItems scoring: same type, genre overlap and shared
// people ranked first, the item itself (and other copies of
// the same TMDB title) excluded, seasons/episodes resolving to
// their series. Limit defaults to 20; SimilarItems caps the
// ranked window at 50, so StartIndex pages within that window
// and TotalRecordCount is the window size actually ranked.
// Unknown/non-item ids 404 like the detail route.
func (s *Service) embySimilar(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, err := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	limit, start := pageParams(r, 20)
	if limit == 0 {
		// Explicit empty page; still verify the item exists so
		// a bogus id 404s instead of looking like "no similar".
		if _, err := s.GetItem(r.Context(), id, u.ID); err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		s.itemsResponse(w, r, []Item{}, 0, start)
		return
	}
	fetch := limit + start
	if fetch > 50 {
		fetch = 50
	}
	items, err := s.SimilarItems(r.Context(), id, u.ID, fetch)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		s.log.Warn("emby similar failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	total := len(items)
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	s.itemsResponse(w, r, items[start:end], total, start)
}

// userConfiguration is the single source for the Emby
// UserConfiguration object: userDTO embeds it and
// GET /Users/{userId}/Configuration returns it standalone, so
// the two can never drift. There are no per-user playback
// settings stored to map from (user_prefs holds only the 8320
// home/theme/searches), so these are the same defaults the
// login response has always advertised.
func userConfiguration() map[string]any {
	return map[string]any{
		"PlayDefaultAudioTrack":      true,
		"AudioLanguagePreference":    "",
		"SubtitleLanguagePreference": "",
		"SubtitleMode":               "Default",
		"DisplayMissingEpisodes":     false,
		"GroupedFolders":             []any{},
		"OrderedViews":               []any{},
		"LatestItemsExcludes":        []any{},
		"MyMediaExcludes":            []any{},
		"DisplayCollectionsView":     false,
		"EnableLocalPassword":        false,
		"HidePlayedInLatest":         true,
		"RememberAudioSelections":    true,
		"RememberSubtitleSelections": true,
		"EnableNextEpisodeAutoPlay":  true,
	}
}

// embyUserConfiguration serves GET /Users/{userId}/Configuration
// for the token's user (same口径 as embyUserDetail, which also
// answers for the authenticated user regardless of path id).
// No POST: accepting a configuration we cannot persist would
// be a fake write.
func (s *Service) embyUserConfiguration(w http.ResponseWriter, r *http.Request, u *store.User) {
	httpx.WriteJSON(w, 200, userConfiguration())
}

// parseFacetFilterNames collects a comma-separated name filter
// (GenreIds/ArtistIds/…) — facet Ids are names, see header.
func parseFacetFilterNames(r *http.Request, names ...string) []string {
	var out []string
	for _, name := range names {
		for _, part := range strings.Split(qget(r, name), ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}
