package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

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

// facetEntry is one aggregated facet row: name + primary count
// (ChildCount) + extra (Artists SongCount / Years year value).
type facetEntry struct {
	name  string
	cnt   int
	extra int
}

type facetCacheEntry struct {
	rows  []facetEntry
	total int
	at    time.Time
}

// facetQuery runs one grouped facet aggregation in a single
// pass (count(*) OVER() carries the full facet total on the
// page rows; the old shape ran the whole grouping twice, once
// for the count and once for the page — MusicGenres exploded
// ~150k JSONB rows twice per request, B组 2026-12-25) and
// caches the page for the stats TTL (45s), since players
// re-ask on every library-screen open and facet counts only
// move when a scan lands. grouped must select
// (name, cnt, extra). Limit=0 and an offset past the end
// return no page rows for OVER() to ride on, so those fall
// back to a plain count of the grouped set.
// The aggregation runs with a session-level work_mem bump:
// the grouped hash aggregate over the music library spilled
// to temp files at the 4MB default (temp files 1805/4.4GB
// cumulative); 16MB on the one connection serving a facet
// request is bounded and reset before the conn returns.
func (s *Service) facetQuery(ctx context.Context, cacheKey, grouped string,
	args []any, order string, limit, offset int) ([]facetEntry, int, error) {
	s.facetMu.Lock()
	if e, ok := s.facetCache[cacheKey]; ok &&
		time.Since(e.at) < libStatsCacheTTL {
		rows := append([]facetEntry(nil), e.rows...)
		total := e.total
		s.facetMu.Unlock()
		return rows, total, nil
	}
	s.facetMu.Unlock()

	rows, total, err := s.facetQueryFresh(ctx, grouped, args, order, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	s.facetMu.Lock()
	if s.facetCache == nil || len(s.facetCache) >= 64 {
		// Bounded: search terms make keys unbounded; a full
		// reset beats an ever-growing map (45s TTL anyway).
		s.facetCache = map[string]facetCacheEntry{}
	}
	s.facetCache[cacheKey] = facetCacheEntry{
		rows: append([]facetEntry(nil), rows...), total: total, at: time.Now()}
	s.facetMu.Unlock()
	return rows, total, nil
}

func (s *Service) facetQueryFresh(ctx context.Context, grouped string,
	args []any, order string, limit, offset int) ([]facetEntry, int, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SET work_mem = '16MB'`); err != nil {
		return nil, 0, err
	}
	defer conn.Exec(context.Background(), `RESET work_mem`)

	countOnly := func() (int, error) {
		var total int
		err := conn.QueryRow(ctx,
			`SELECT count(*) FROM (`+grouped+`) facets`, args...).Scan(&total)
		return total, err
	}
	if limit == 0 {
		total, err := countOnly()
		return []facetEntry{}, total, err
	}
	rows, err := conn.Query(ctx,
		`SELECT name, cnt, extra, count(*) OVER() AS total FROM (`+grouped+`) facets
		 ORDER BY `+order+fmt.Sprintf(` LIMIT $%d OFFSET $%d`,
			len(args)+1, len(args)+2),
		append(append([]any{}, args...), limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []facetEntry{}
	total := -1
	for rows.Next() {
		var e facetEntry
		if err := rows.Scan(&e.name, &e.cnt, &e.extra, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if total < 0 {
		// Empty page (offset past the end): no OVER() row.
		total, err = countOnly()
		if err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// facetCacheKey scopes a cached facet page to everything that
// changes its rows.
func facetCacheKey(kind string, sc facetScope, sortOrder string) string {
	return fmt.Sprintf("%s|%s|%d|%s|%s|%d|%d", kind,
		strings.Join(sc.types, ","), sc.libraryID, sc.search,
		sortOrder, sc.limit, sc.offset)
}

// embyGenres serves GET /Genres (and /MusicGenres with
// music=true): real genre aggregation over items.genres.
// Default scope is top-level film/TV (movie/series/video) for
// /Genres and the audio family for /MusicGenres;
// IncludeItemTypes/ParentId/SearchTerm narrow it, Limit/
// StartIndex page it (Limit=0 = empty page, real total).
// Duplicate series/movie shells are folded by canonicalShellPred so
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
		// ('' = all). One grouped pass carries the total
		// (facetQuery), cached 45s.
		grouped := `
SELECT g AS name, count(*) AS cnt, 0 AS extra
FROM items i, jsonb_array_elements_text(i.genres) AS g
WHERE i.missing_rounds=0 AND i.type = ANY($1)
  AND jsonb_typeof(i.genres)='array' AND btrim(g) <> ''
  AND ($2 = 0 OR i.library_id = $2)
  AND ($3 = '' OR g ILIKE $3 ESCAPE '\')
  AND ` + canonicalShellPred("i") + `
GROUP BY g`
		args := []any{sc.types, sc.libraryID, ""}
		if sc.search != "" {
			args[2] = likePattern(sc.search)
		}
		order := "lower(name) ASC, name ASC"
		if strings.EqualFold(qget(r, "SortOrder"), "Descending") {
			order = "lower(name) DESC, name DESC"
		}
		entries, total, err := s.facetQuery(r.Context(),
			facetCacheKey(typ, sc, order), grouped, args, order, sc.limit, sc.offset)
		if err != nil {
			s.log.Warn("emby genres failed", "err", err)
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		sid := s.ServerID(r.Context())
		out := []any{}
		for _, e := range entries {
			out = append(out, facetDTO(sid, e.name, typ, e.cnt))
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
SELECT i.year::text AS name, count(*) AS cnt, i.year AS extra
FROM items i
WHERE i.missing_rounds=0 AND i.type = ANY($1) AND i.year > 0
  AND ($2 = 0 OR i.library_id = $2)
  AND ($3 = '' OR i.year::text ILIKE $3 ESCAPE '\')
  AND ` + canonicalShellPred("i") + `
GROUP BY i.year`
	args := []any{sc.types, sc.libraryID, ""}
	if sc.search != "" {
		args[2] = likePattern(sc.search)
	}
	order := "extra DESC"
	if strings.EqualFold(qget(r, "SortOrder"), "Ascending") {
		order = "extra ASC"
	}
	entries, total, err := s.facetQuery(r.Context(),
		facetCacheKey("Year", sc, order), grouped, args, order, sc.limit, sc.offset)
	if err != nil {
		s.log.Warn("emby years failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	sid := s.ServerID(r.Context())
	out := []any{}
	for _, e := range entries {
		dto := facetDTO(sid, e.name, "Year", e.cnt)
		dto["ProductionYear"] = e.extra
		out = append(out, dto)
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
       count(DISTINCT i.parent_id) AS cnt, count(*) AS extra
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
	order := "lower(name) ASC, name ASC"
	if strings.EqualFold(qget(r, "SortOrder"), "Descending") {
		order = "lower(name) DESC, name DESC"
	}
	entries, total, err := s.facetQuery(r.Context(),
		facetCacheKey("MusicArtist", sc, order), grouped, args, order, sc.limit, sc.offset)
	if err != nil {
		s.log.Warn("emby artists failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	sid := s.ServerID(r.Context())
	out := []any{}
	for _, e := range entries {
		dto := facetDTO(sid, e.name, "MusicArtist", e.cnt)
		dto["AlbumCount"] = e.cnt
		dto["SongCount"] = e.extra
		out = append(out, dto)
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

// embyUpdateUserData serves POST
// /Users/{userId}/Items/{itemId}/UserData: the watched /
// favorite / resume sync endpoint clients push local state
// to (B7, 2026-12-25; previously 404). Absent fields leave
// state untouched; the response is the item's fresh
// UserData, matching the PlayedItems/FavoriteItems shape.
// The token's user is authoritative (same口径 as the other
// /Users/{userId} routes).
func (s *Service) embyUpdateUserData(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, err := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	var body struct {
		Played                *bool   `json:"Played"`
		IsFavorite            *bool   `json:"IsFavorite"`
		PlaybackPositionTicks *int64  `json:"PlaybackPositionTicks"`
		PlayCount             *int    `json:"PlayCount"`
		LastPlayedDate        *string `json:"LastPlayedDate"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).
		Decode(&body); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "invalid json"})
		return
	}
	upd := UserDataUpdate{
		Played: body.Played, Favorite: body.IsFavorite,
		PositionTicks: body.PlaybackPositionTicks,
		PlayCount:     body.PlayCount,
	}
	if body.LastPlayedDate != nil && *body.LastPlayedDate != "" {
		t, err := time.Parse(time.RFC3339, *body.LastPlayedDate)
		if err != nil {
			httpx.WriteJSON(w, 400,
				map[string]string{"error": "invalid LastPlayedDate"})
			return
		}
		upd.LastPlayedDate = &t
	}
	if err := s.ApplyUserData(r.Context(), u.ID, id, upd); err != nil {
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		s.log.Warn("emby user data update failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	it, err := s.GetItem(r.Context(), id, u.ID)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	httpx.WriteJSON(w, 200, userDataDTO(it))
}
