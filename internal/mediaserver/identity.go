package mediaserver

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/titlesim"
)

// Identity invariant (0.10.63, 刮削误配根治): a work's identity is
// (tmdb_id, media type) — never its title. Title similarity may
// propose a candidate, but once an explicit {tmdb-…} hint or a
// confirmed scrape names the identity, no title check may veto
// it (完美世界 "Perfect World {tmdb-124003}" was rejected by
// cross-script similarity and re-matched to the 2000 British
// namesake tmdb-7120). Works without a TMDB id carry a local
// identity key (normalized title + year + type hash) and are
// never force-matched to TMDB on title alone.
//
// items.identity_key (schema v48) materializes the key:
//   - "tmdb:tv:<id>" / "tmdb:movie:<id>" once a hint or a
//     confirmed scrape names the work;
//   - "local:series:<md5>" / "local:movie:<md5>" of
//     normalized-title|year when no TMDB id is known (year
//     required — a yearless same-title pair is not identity
//     evidence);
//   - "" for rows that carry no identity (season/episode/audio
//     leaves, yearless unscraped shells).
//
// Shells stay per (root, path) rows — dual-root copies are
// physical — but identity resolution at ingest reuses the
// existing shell of the same identity in the library instead of
// minting a new one, scrape-time metadata merge keeps every
// shell of one identity presenting the canonical metadata, and
// presentation (merge.go) folds same-identity shells to the
// canonical one everywhere (hero/shelves/detail/Emby lists).
// Identity is scoped to a library for shell reuse/presentation:
// the same work deliberately shelved in two libraries stays two
// entries (Emby口径); the audit reports cross-library copies
// for a human/cloud move instead of silently merging shelves.

// tmdbIdentityKey is the identity key for a confirmed/hinted
// TMDB work. itemType is ItemSeries/ItemMovie.
func tmdbIdentityKey(itemType string, tmdbID int64) string {
	if tmdbID <= 0 {
		return ""
	}
	ns := "movie"
	if itemType == ItemSeries {
		ns = "tv"
	}
	return "tmdb:" + ns + ":" + strconv.FormatInt(tmdbID, 10)
}

// localIdentityKey is the identity key for a work with no TMDB
// id: hash of normalized title + year + type. Empty when the
// evidence is too thin (no year, generic/short title) — such
// shells never merge on title alone.
func localIdentityKey(itemType, title string, year int) string {
	if itemType != ItemSeries && itemType != ItemMovie {
		return ""
	}
	if year <= 0 {
		return ""
	}
	norm := titlesim.NormalizePlain(title)
	if len([]rune(norm)) < 2 {
		return ""
	}
	if _, generic := genericSeasonNo(title); generic {
		return ""
	}
	sum := md5.Sum([]byte(norm + "|" + strconv.Itoa(year)))
	return "local:" + itemType + ":" + hex.EncodeToString(sum[:])
}

// identityKeyFor derives the key an upsert should stamp: a
// {tmdb-…} hint outranks the local title key.
func identityKeyFor(itemType, title string, year int, tmdbHint int64) string {
	if k := tmdbIdentityKey(itemType, tmdbHint); k != "" {
		return k
	}
	return localIdentityKey(itemType, title, year)
}

// lockedCountExpr counts manually locked fields — the first
// canonical-ranking key (a human vouched for this shell).
func lockedCountExpr(alias string) string {
	return `jsonb_array_length(COALESCE(` + alias + `.locked_fields,'[]'::jsonb))`
}

// completenessExpr counts populated metadata fields — the last
// canonical-ranking key before the id tiebreak.
func completenessExpr(alias string) string {
	return `((` + alias + `.overview<>'')::int + (` + alias + `.poster_path<>'')::int
		+ (` + alias + `.backdrop_path<>'')::int + (` + alias + `.year>0)::int
		+ (` + alias + `.community_rating>0)::int
		+ (jsonb_array_length(COALESCE(` + alias + `.genres,'[]'::jsonb))>0)::int
		+ (jsonb_array_length(COALESCE(` + alias + `.countries,'[]'::jsonb))>0)::int)`
}

// canonicalRankTuple is THE canonical-shell ranking, shared by
// every presentation surface (merge.go predicates, detail
// resolution, identity reuse, audit): locked fields desc, then
// the type's substance key — own distinct episodes for a series,
// playable source + real media size for a movie (no episodes to
// count; an unprobed STRM sizes 0 via copySizeExpr, never its
// pointer-text length) — then metadata completeness desc, then
// lowest id. The CASEs keep each type's key inert for the other
// (series ranking is byte-for-byte the pre-movie order, and a
// series shell never pays the media_streams size probe).
// epAlias must be unique in the query. 遮天's 2-ep wrong-art
// shell can never outrank the 195-ep shell, a manually locked
// shell outranks both, and of two movie copies （真人快打2 on 115
// + 光鸭） the larger playable file fronts the shelf while the
// other stays reachable as a MediaSource version.
func canonicalRankTuple(alias, epAlias string) string {
	return `(` + lockedCountExpr(alias) + `, ` +
		`(CASE WHEN ` + alias + `.type='series' THEN ` +
		ownEpisodeCount(alias+".id", epAlias) + ` ELSE 0 END), ` +
		`(CASE WHEN ` + alias + `.type='movie' THEN ` +
		copyPlayableRank(alias) + ` ELSE 0 END), ` +
		`(CASE WHEN ` + alias + `.type='movie' THEN ` +
		copySizeExpr(alias) + ` ELSE 0 END), ` +
		completenessExpr(alias) + `, -` + alias + `.id)`
}

// canonicalRankOrder is canonicalRankTuple as an ORDER BY list
// (best first) for candidate-shell queries.
func canonicalRankOrder(alias, epAlias string) string {
	return lockedCountExpr(alias) + ` DESC, ` +
		`(CASE WHEN ` + alias + `.type='series' THEN ` +
		ownEpisodeCount(alias+".id", epAlias) + ` ELSE 0 END) DESC, ` +
		`(CASE WHEN ` + alias + `.type='movie' THEN ` +
		copyPlayableRank(alias) + ` ELSE 0 END) DESC, ` +
		`(CASE WHEN ` + alias + `.type='movie' THEN ` +
		copySizeExpr(alias) + ` ELSE 0 END) DESC, ` +
		completenessExpr(alias) + ` DESC, ` + alias + `.id ASC`
}

// identityGroupMatch reports whether shell g belongs to the
// same identity group as reference shell ref, within one
// library: equal non-empty identity_key, full stop. The key
// is materialized at write time (v48 backfill, v49 normalize,
// scanner upsert, scrape/manual apply) — tmdb_id is metadata,
// never a second query-time identity. The pre-0.10.64 form
// OR-ed key equality with tmdb_id equality; neither branch
// could drive an index for the sibling probe, so the planner
// bitmap-scanned every same-library same-type shell per list
// row (8220 dashboard count: 15.3k shells x ~1.9k filtered
// rows, >110s under a tight CPU cap). Single-key equality
// probes idx_items_identity(library_id, identity_key) and
// returns the 1-2 siblings. The key namespaces by type
// (tmdb:tv:/tmdb:movie:/local:series:/local:movie:), so a
// movie and a series sharing a numeric tmdb id never fold.
// A shell with identity_key=” has no identity and never
// folds (callers OR in g.id=ref.id for self-group unions).
func identityGroupMatch(ref, g string) string {
	// g.identity_key<>'' is stated explicitly, not left to
	// implication from the equality: idx_items_identity is a
	// partial index (WHERE identity_key<>''), and the planner
	// cannot prove its predicate for g from ref's <>'' qual
	// (pulled out as a one-time filter), so without it the
	// probe falls back to scanning the library+type.
	return `(` + g + `.library_id=` + ref + `.library_id
		AND ` + ref + `.identity_key<>''
		AND ` + g + `.identity_key<>''
		AND ` + g + `.identity_key=` + ref + `.identity_key)`
}

// identityKeyExpr is a series/movie shell's identity for
// presentation counting: the stored key, nothing derived at
// query time (see identityGroupMatch). ” = no identity.
func identityKeyExpr(alias string) string {
	return alias + `.identity_key`
}

// shellRank is the Go mirror of canonicalRankTuple for audit /
// merge decisions over already-loaded shells.
type shellRank struct {
	locked       int
	episodes     int
	playable     int
	size         int64
	completeness int
	id           int64
}

// betterThan reports whether r outranks o canonically.
func (r shellRank) betterThan(o shellRank) bool {
	if r.locked != o.locked {
		return r.locked > o.locked
	}
	if r.episodes != o.episodes {
		return r.episodes > o.episodes
	}
	if r.playable != o.playable {
		return r.playable > o.playable
	}
	if r.size != o.size {
		return r.size > o.size
	}
	if r.completeness != o.completeness {
		return r.completeness > o.completeness
	}
	return r.id < o.id
}

// metadataCompleteness mirrors completenessExpr in Go.
func metadataCompleteness(it *Item) int {
	n := 0
	if it.Overview != "" {
		n++
	}
	if it.PosterPath != "" {
		n++
	}
	if it.BackdropPath != "" {
		n++
	}
	if it.Year > 0 {
		n++
	}
	if it.CommunityRating > 0 {
		n++
	}
	if len(it.Genres) > 0 {
		n++
	}
	if len(it.Countries) > 0 {
		n++
	}
	return n
}

// resolveExistingSeriesShell finds the canonical existing shell
// for an incoming series identity in this library, so ingest
// reuses it instead of minting a duplicate shell on a second
// root / renamed folder. Identity evidence, strongest first:
// {tmdb-…} hint (identity_key / tmdb_id / tmdb_hint), else the
// local title+year key. Returns (0,false,false) when no shell
// exists yet. needsScrape reports a reused shell that still has
// no confirmed tmdb_id while a hint is now known.
func (s *Service) resolveExistingSeriesShell(ctx context.Context, libraryID int64,
	name string, year int, tmdbHint int64) (id int64, needsScrape bool, found bool) {
	key := identityKeyFor(ItemSeries, name, year, tmdbHint)
	if key == "" && tmdbHint <= 0 {
		return 0, false, false
	}
	var tmdbID int64
	err := s.pool.QueryRow(ctx, `
SELECT i.id, i.tmdb_id FROM items i
WHERE i.type='series' AND i.library_id=$1 AND i.missing_rounds=0
  AND (($2<>'' AND i.identity_key=$2)
    OR ($3>0 AND (i.tmdb_id=$3 OR i.tmdb_hint=$3)))
ORDER BY `+canonicalRankOrder("i", "re")+`
LIMIT 1`, libraryID, key, tmdbHint).Scan(&id, &tmdbID)
	if err != nil {
		return 0, false, false
	}
	return id, tmdbHint > 0 && tmdbID == 0, true
}

// canonicalShellID resolves any series/movie shell id to its
// identity group's canonical shell (itself when alone /
// identity-less). Detail surfaces use it so opening a small
// wrong-art series shell — or the non-canonical copy of a
// dual-root movie — shows the canonical shell instead (its
// MediaSources still carry every copy, see emby.go).
func (s *Service) canonicalShellID(ctx context.Context, id int64) int64 {
	var canon int64
	err := s.pool.QueryRow(ctx, `
SELECT g.id FROM items ref
JOIN items g ON g.type=ref.type AND g.missing_rounds=0
  AND `+identityGroupMatch("ref", "g")+`
WHERE ref.id=$1 AND ref.type IN ('series','movie')
  AND ref.identity_key<>''
ORDER BY `+canonicalRankOrder("g", "ce")+`
LIMIT 1`, id).Scan(&canon)
	if err != nil || canon <= 0 {
		return id
	}
	return canon
}

// CanonicalShellIDs maps series/movie shell ids to their
// identity group's canonical shell and dedupes, preserving
// first-occurrence order; other ids pass through. Id-list
// surfaces that bypass ListItems (Emby Ids=, collection
// members, 8320 history) use it so a folded copy never
// surfaces as its own card there either. On error the input
// is returned deduped but unmapped (still playable rows).
func (s *Service) CanonicalShellIDs(ctx context.Context, ids []int64) []int64 {
	if len(ids) == 0 {
		return ids
	}
	mapped := s.canonicalShellIDMap(ctx, ids)
	seen := map[int64]bool{}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if canon, ok := mapped[id]; ok {
			id = canon
		}
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// canonicalShellIDMap is CanonicalShellIDs' mapping half
// (shell id -> canonical id, only for identity shells).
func (s *Service) canonicalShellIDMap(ctx context.Context, ids []int64) map[int64]int64 {
	mapped := map[int64]int64{}
	rows, err := s.pool.Query(ctx, `
SELECT ref.id, (SELECT g.id FROM items g
	WHERE g.type=ref.type AND g.missing_rounds=0
	  AND `+identityGroupMatch("ref", "g")+`
	ORDER BY `+canonicalRankOrder("g", "ce")+` LIMIT 1)
FROM items ref
WHERE ref.id = ANY($1) AND ref.type IN ('series','movie')
  AND ref.identity_key<>''`, ids)
	if err == nil {
		for rows.Next() {
			var from int64
			var to *int64
			if err := rows.Scan(&from, &to); err == nil && to != nil && *to > 0 {
				mapped[from] = *to
			}
		}
		rows.Close()
		if rows.Err() != nil {
			return map[int64]int64{}
		}
	}
	return mapped
}

// identityShell is one series/movie shell row for metadata
// merge and audit.
type identityShell struct {
	ID           int64    `json:"id"`
	LibraryID    int64    `json:"library_id"`
	Library      string   `json:"library,omitempty"`
	Type         string   `json:"type"`
	Name         string   `json:"name"`
	Year         int      `json:"year,omitempty"`
	TmdbID       int64    `json:"tmdb_id,omitempty"`
	TmdbHint     int64    `json:"tmdb_hint,omitempty"`
	IdentityKey  string   `json:"identity_key,omitempty"`
	Path         string   `json:"path"`
	PosterPath   string   `json:"poster_path,omitempty"`
	BackdropPath string   `json:"backdrop_path,omitempty"`
	Episodes     int      `json:"episodes,omitempty"`
	LockedFields []string `json:"locked_fields,omitempty"`
	Completeness int      `json:"completeness"`
	Canonical    bool     `json:"canonical,omitempty"`

	playable  int
	size      int64
	overview  string
	rating    float64
	genres    []string
	countries []string
	runtime   int64
	collID    int64
	collName  string
}

func (sh *identityShell) rank() shellRank {
	return shellRank{locked: len(sh.LockedFields), episodes: sh.Episodes,
		playable: sh.playable, size: sh.size,
		completeness: sh.Completeness, id: sh.ID}
}

var identityShellCols = `i.id,i.library_id,i.type,i.name,i.year,i.tmdb_id,
	i.tmdb_hint,i.identity_key,i.path,i.poster_path,i.backdrop_path,
	i.overview,i.community_rating,i.genres,i.countries,i.runtime_ticks,
	i.tmdb_collection_id,i.tmdb_collection_name,i.locked_fields,
	` + `(SELECT COUNT(*) FROM (SELECT DISTINCT e.season_no,e.episode_no,
		CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
		FROM items e WHERE e.type='episode' AND e.missing_rounds=0
		AND e.series_id=i.id) d),
	(CASE WHEN i.type='movie' THEN ` + copyPlayableRank("i") + ` ELSE 0 END),
	(CASE WHEN i.type='movie' THEN ` + copySizeExpr("i") + ` ELSE 0 END)`

func scanIdentityShell(scan func(...any) error) (*identityShell, error) {
	sh := &identityShell{}
	var genres, countries, locked []byte
	err := scan(&sh.ID, &sh.LibraryID, &sh.Type, &sh.Name, &sh.Year,
		&sh.TmdbID, &sh.TmdbHint, &sh.IdentityKey, &sh.Path,
		&sh.PosterPath, &sh.BackdropPath, &sh.overview, &sh.rating,
		&genres, &countries, &sh.runtime, &sh.collID, &sh.collName,
		&locked, &sh.Episodes, &sh.playable, &sh.size)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(genres, &sh.genres)
	_ = json.Unmarshal(countries, &sh.countries)
	_ = json.Unmarshal(locked, &sh.LockedFields)
	it := &Item{Overview: sh.overview, PosterPath: sh.PosterPath,
		BackdropPath: sh.BackdropPath, Year: sh.Year,
		CommunityRating: sh.rating, Genres: sh.genres, Countries: sh.countries}
	sh.Completeness = metadataCompleteness(it)
	return sh, nil
}

// loadIdentityGroup loads every live shell of one identity in
// one library (identity_key or confirmed tmdb match).
func (s *Service) loadIdentityGroup(ctx context.Context, libraryID int64,
	identityKey string, tmdbID int64, itemType string) ([]*identityShell, error) {
	rows, err := s.pool.Query(ctx, `
SELECT `+identityShellCols+` FROM items i
WHERE i.library_id=$1 AND i.type=$2 AND i.missing_rounds=0
  AND (($3<>'' AND i.identity_key=$3) OR ($4>0 AND i.tmdb_id=$4))
ORDER BY i.id`, libraryID, itemType, identityKey, tmdbID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*identityShell
	for rows.Next() {
		sh, err := scanIdentityShell(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// pickCanonical returns the canonical shell of a group (nil on
// empty) and marks it.
func pickCanonical(shells []*identityShell) *identityShell {
	var best *identityShell
	for _, sh := range shells {
		sh.Canonical = false
		if best == nil || sh.rank().betterThan(best.rank()) {
			best = sh
		}
	}
	if best != nil {
		best.Canonical = true
	}
	return best
}

// mergeIdentityMetadataForItem reconciles metadata across every
// shell of the item's identity after a scrape lands: the
// canonical shell is filled from donors (never overwritten),
// donor shells are aligned to the canonical metadata (wrong
// art/name on a small shell is replaced; its locked fields are
// preserved), and locked fields union into the canonical
// shell. Pure metadata — no file/cloud moves. Best-effort:
// failures log and leave presentation merge as the backstop.
func (s *Service) mergeIdentityMetadataForItem(ctx context.Context, itemID int64) {
	var libraryID, tmdbID int64
	var identityKey, itemType string
	err := s.pool.QueryRow(ctx, `
SELECT library_id, identity_key, tmdb_id, type FROM items WHERE id=$1`,
		itemID).Scan(&libraryID, &identityKey, &tmdbID, &itemType)
	if err != nil || (identityKey == "" && tmdbID == 0) {
		return
	}
	if _, err := s.MergeIdentityGroup(ctx, libraryID, itemType, identityKey, tmdbID); err != nil {
		s.log.Warn("identity metadata merge failed", "item", itemID, "err", err)
	}
}

// MergeIdentityGroup executes the pure-metadata merge for one
// identity group and returns how many shells were updated.
// Exported for the identity audit tool's -merge mode.
func (s *Service) MergeIdentityGroup(ctx context.Context, libraryID int64,
	itemType, identityKey string, tmdbID int64) (int, error) {
	shells, err := s.loadIdentityGroup(ctx, libraryID, identityKey, tmdbID, itemType)
	if err != nil || len(shells) < 2 {
		return 0, err
	}
	canon := pickCanonical(shells)
	// Fill canonical empties from donors, best donor first; a
	// donor's locked value that fills a canonical empty carries
	// its lock over.
	donors := append([]*identityShell(nil), shells...)
	sort.Slice(donors, func(i, j int) bool {
		return donors[i].rank().betterThan(donors[j].rank())
	})
	locked := map[string]bool{}
	for _, f := range canon.LockedFields {
		locked[f] = true
	}
	fill := func(field string, empty bool, apply func(*identityShell) bool) {
		if !empty {
			return
		}
		for _, d := range donors {
			if d.ID == canon.ID {
				continue
			}
			if apply(d) {
				for _, f := range d.LockedFields {
					if f == field {
						locked[field] = true
					}
				}
				return
			}
		}
	}
	fill("overview", canon.overview == "", func(d *identityShell) bool {
		if d.overview == "" {
			return false
		}
		canon.overview = d.overview
		return true
	})
	fill("poster_path", canon.PosterPath == "", func(d *identityShell) bool {
		if d.PosterPath == "" {
			return false
		}
		canon.PosterPath = d.PosterPath
		return true
	})
	fill("backdrop_path", canon.BackdropPath == "", func(d *identityShell) bool {
		if d.BackdropPath == "" {
			return false
		}
		canon.BackdropPath = d.BackdropPath
		return true
	})
	fill("year", canon.Year == 0, func(d *identityShell) bool {
		if d.Year == 0 {
			return false
		}
		canon.Year = d.Year
		return true
	})
	fill("community_rating", canon.rating == 0, func(d *identityShell) bool {
		if d.rating == 0 {
			return false
		}
		canon.rating = d.rating
		return true
	})
	fill("genres", len(canon.genres) == 0, func(d *identityShell) bool {
		if len(d.genres) == 0 {
			return false
		}
		canon.genres = d.genres
		return true
	})
	fill("countries", len(canon.countries) == 0, func(d *identityShell) bool {
		if len(d.countries) == 0 {
			return false
		}
		canon.countries = d.countries
		return true
	})
	if canon.runtime == 0 {
		for _, d := range donors {
			if d.runtime > 0 {
				canon.runtime = d.runtime
				break
			}
		}
	}
	if canon.collID == 0 {
		for _, d := range donors {
			if d.collID > 0 {
				canon.collID, canon.collName = d.collID, d.collName
				break
			}
		}
	}
	// Any donor lock on a field the canonical shell already
	// holds the same value for also unions in.
	for _, d := range donors {
		for _, f := range d.LockedFields {
			locked[f] = locked[f] || shellFieldEquals(canon, d, f)
		}
	}
	canon.LockedFields = canon.LockedFields[:0]
	for f, on := range locked {
		if on {
			canon.LockedFields = append(canon.LockedFields, f)
		}
	}
	sort.Strings(canon.LockedFields)

	updated := 0
	for _, sh := range shells {
		if sh.ID == canon.ID {
			if err := s.writeShellMetadata(ctx, canon, canon); err != nil {
				return updated, err
			}
			updated++
			continue
		}
		if err := s.writeShellMetadata(ctx, sh, canon); err != nil {
			return updated, err
		}
		updated++
	}
	s.log.Info("identity metadata merged", "library", libraryID,
		"type", itemType, "identity", identityKey, "tmdb", tmdbID,
		"canonical", canon.ID, "shells", len(shells))
	return updated, nil
}

// shellFieldEquals compares one metadata field across shells
// (for locked-field union).
func shellFieldEquals(a, b *identityShell, field string) bool {
	switch field {
	case "name":
		return a.Name == b.Name && a.Name != ""
	case "overview":
		return a.overview == b.overview && a.overview != ""
	case "poster_path":
		return a.PosterPath == b.PosterPath && a.PosterPath != ""
	case "backdrop_path":
		return a.BackdropPath == b.BackdropPath && a.BackdropPath != ""
	case "year":
		return a.Year == b.Year && a.Year > 0
	case "community_rating":
		return a.rating == b.rating && a.rating > 0
	case "genres":
		return len(a.genres) > 0 && strings.Join(a.genres, ",") == strings.Join(b.genres, ",")
	case "countries":
		return len(a.countries) > 0 && strings.Join(a.countries, ",") == strings.Join(b.countries, ",")
	}
	return false
}

// writeShellMetadata writes src's metadata onto shell dst,
// preserving dst's locked fields (src==dst writes the merged
// canonical row itself). Identity key/tmdb are aligned to the
// canonical identity when src carries one.
func (s *Service) writeShellMetadata(ctx context.Context, dst, src *identityShell) error {
	locked := map[string]bool{}
	for _, f := range dst.LockedFields {
		locked[f] = true
	}
	pickS := func(field, srcVal, dstVal string) string {
		if locked[field] || srcVal == "" {
			return dstVal
		}
		return srcVal
	}
	name := pickS("name", src.Name, dst.Name)
	overview := pickS("overview", src.overview, dst.overview)
	poster := pickS("poster_path", src.PosterPath, dst.PosterPath)
	backdrop := pickS("backdrop_path", src.BackdropPath, dst.BackdropPath)
	year := dst.Year
	if !locked["year"] && src.Year > 0 {
		year = src.Year
	}
	rating := dst.rating
	if !locked["community_rating"] && src.rating > 0 {
		rating = src.rating
	}
	genres := dst.genres
	if !locked["genres"] && len(src.genres) > 0 {
		genres = src.genres
	}
	countries := dst.countries
	if len(src.countries) > 0 {
		countries = src.countries
	}
	runtime := dst.runtime
	if runtime == 0 {
		runtime = src.runtime
	}
	genresJSON, _ := json.Marshal(nonNilStrings(genres))
	countriesJSON, _ := json.Marshal(nonNilStrings(countries))
	lockedJSON, _ := json.Marshal(nonNilStrings(dst.LockedFields))
	identityKey := dst.IdentityKey
	if src.IdentityKey != "" {
		identityKey = src.IdentityKey
	}
	tmdbID := dst.TmdbID
	if src.TmdbID > 0 {
		tmdbID = src.TmdbID
	}
	// Single-key invariant: a confirmed tmdb_id always
	// materializes its tmdb key at write time, even when the
	// donor shell carried the id without a key (direct import).
	if tmdbID > 0 {
		identityKey = tmdbIdentityKey(dst.Type, tmdbID)
	}
	_, err := s.pool.Exec(ctx, `
UPDATE items SET name=$2,sort_name=$2,overview=$3,year=$4,
  poster_path=$5,backdrop_path=$6,community_rating=$7,genres=$8,
  countries=$9,runtime_ticks=$10,locked_fields=$11,
  identity_key=$12,tmdb_id=$13,
  tmdb_collection_id=CASE WHEN $14>0 THEN $14 ELSE tmdb_collection_id END,
  tmdb_collection_name=CASE WHEN $14>0 THEN $15 ELSE tmdb_collection_name END,
  updated_at=now()
WHERE id=$1`, dst.ID, name, overview, year, poster, backdrop, rating,
		genresJSON, countriesJSON, runtime, lockedJSON, identityKey, tmdbID,
		src.collID, src.collName)
	return err
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// --- Stock audit -------------------------------------------------

// IdentityAuditGroup is one audit finding group. Action is
// "auto_merge_metadata" (pure metadata, executable) or
// "manual" (cloud move/delete or human judgement — listed
// only, never executed by the tool).
type IdentityAuditGroup struct {
	Kind        string           `json:"kind"`
	Action      string           `json:"action"`
	IdentityKey string           `json:"identity_key,omitempty"`
	Type        string           `json:"type"`
	Name        string           `json:"name"`
	CanonicalID int64            `json:"canonical_id,omitempty"`
	Detail      string           `json:"detail,omitempty"`
	Shells      []*identityShell `json:"shells"`
}

// IdentityAudit is the full stock-audit report.
type IdentityAudit struct {
	SameTmdbMultiShell []IdentityAuditGroup `json:"same_tmdb_multi_shell"`
	SameNameDiffTmdb   []IdentityAuditGroup `json:"same_name_diff_tmdb"`
	TinyShells         []IdentityAuditGroup `json:"tiny_shells"`
	PosterSuspects     []IdentityAuditGroup `json:"poster_suspects"`
	AutoMergeGroups    int                  `json:"auto_merge_groups"`
	ManualGroups       int                  `json:"manual_groups"`
}

// AuditIdentity scans live series/movie shells for identity
// anomalies: same (type,tmdb) on multiple shells, same title
// carrying different tmdb ids, abnormal tiny shells next to a
// >=10x same-title shell, and poster suspects obtainable from
// stored paths (poster==backdrop, one poster shared across
// different tmdb identities, backdrop without poster). Read
// only; MergeIdentityGroup executes the auto class.
func (s *Service) AuditIdentity(ctx context.Context) (*IdentityAudit, error) {
	rows, err := s.pool.Query(ctx, `
SELECT `+identityShellCols+`, COALESCE(l.name,'')
FROM items i LEFT JOIN libraries l ON l.id=i.library_id
WHERE i.type IN ('series','movie') AND i.missing_rounds=0
ORDER BY i.type, i.name, i.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var shells []*identityShell
	for rows.Next() {
		var libName string
		// scanIdentityShell consumes the shell columns; the
		// library name rides last.
		sh, err := scanIdentityShellWithLib(rows.Scan, &libName)
		if err != nil {
			return nil, err
		}
		sh.Library = libName
		shells = append(shells, sh)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return auditShells(shells), nil
}

func scanIdentityShellWithLib(scan func(...any) error, libName *string) (*identityShell, error) {
	sh := &identityShell{}
	var genres, countries, locked []byte
	err := scan(&sh.ID, &sh.LibraryID, &sh.Type, &sh.Name, &sh.Year,
		&sh.TmdbID, &sh.TmdbHint, &sh.IdentityKey, &sh.Path,
		&sh.PosterPath, &sh.BackdropPath, &sh.overview, &sh.rating,
		&genres, &countries, &sh.runtime, &sh.collID, &sh.collName,
		&locked, &sh.Episodes, &sh.playable, &sh.size, libName)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(genres, &sh.genres)
	_ = json.Unmarshal(countries, &sh.countries)
	_ = json.Unmarshal(locked, &sh.LockedFields)
	it := &Item{Overview: sh.overview, PosterPath: sh.PosterPath,
		BackdropPath: sh.BackdropPath, Year: sh.Year,
		CommunityRating: sh.rating, Genres: sh.genres, Countries: sh.countries}
	sh.Completeness = metadataCompleteness(it)
	return sh, nil
}

// auditShells is the pure grouping core of AuditIdentity
// (unit-testable without a database).
func auditShells(shells []*identityShell) *IdentityAudit {
	out := &IdentityAudit{
		SameTmdbMultiShell: []IdentityAuditGroup{},
		SameNameDiffTmdb:   []IdentityAuditGroup{},
		TinyShells:         []IdentityAuditGroup{},
		PosterSuspects:     []IdentityAuditGroup{},
	}
	byTmdb := map[string][]*identityShell{}
	byName := map[string][]*identityShell{}
	byPoster := map[string][]*identityShell{}
	for _, sh := range shells {
		if sh.TmdbID > 0 {
			k := sh.Type + "/" + strconv.FormatInt(sh.TmdbID, 10)
			byTmdb[k] = append(byTmdb[k], sh)
		}
		nk := sh.Type + "/" + titlesim.NormalizePlain(sh.Name)
		if titlesim.NormalizePlain(sh.Name) != "" {
			byName[nk] = append(byName[nk], sh)
		}
		if sh.PosterPath != "" {
			byPoster[sh.PosterPath] = append(byPoster[sh.PosterPath], sh)
		}
	}
	groupOf := func(kind, action string, members []*identityShell, detail string) IdentityAuditGroup {
		// Copy: one shell can appear in several groups and the
		// Canonical mark is per-group.
		copied := make([]*identityShell, len(members))
		for i, m := range members {
			c := *m
			copied[i] = &c
		}
		members = copied
		canon := pickCanonical(members)
		g := IdentityAuditGroup{Kind: kind, Action: action, Detail: detail,
			Shells: members}
		if canon != nil {
			g.CanonicalID = canon.ID
			g.Type = canon.Type
			g.Name = canon.Name
			g.IdentityKey = canon.IdentityKey
		}
		if action == "auto_merge_metadata" {
			out.AutoMergeGroups++
		} else {
			out.ManualGroups++
		}
		return g
	}
	// Same identity, multiple shells. Same-library groups are
	// pure-metadata auto-mergeable; cross-library copies need a
	// human/cloud move (shelf choice), listed only.
	for _, k := range sortedKeys(byTmdb) {
		members := byTmdb[k]
		if len(members) < 2 {
			continue
		}
		libs := map[int64]bool{}
		for _, m := range members {
			libs[m.LibraryID] = true
		}
		if len(libs) == 1 {
			out.SameTmdbMultiShell = append(out.SameTmdbMultiShell,
				groupOf("same_tmdb_multi_shell", "auto_merge_metadata", members,
					"同库同身份多壳：可自动合并元数据"))
		} else {
			out.SameTmdbMultiShell = append(out.SameTmdbMultiShell,
				groupOf("same_tmdb_multi_shell", "manual", members,
					fmt.Sprintf("跨 %d 个库同身份：需人工定库/云端移动，仅列出", len(libs))))
		}
	}
	// Same title, different tmdb identities: at most one is the
	// work the files are; never auto-decided.
	for _, k := range sortedKeys(byName) {
		members := byName[k]
		ids := map[int64]bool{}
		for _, m := range members {
			if m.TmdbID > 0 {
				ids[m.TmdbID] = true
			}
		}
		if len(ids) < 2 {
			continue
		}
		out.SameNameDiffTmdb = append(out.SameNameDiffTmdb,
			groupOf("same_name_diff_tmdb", "manual", members,
				fmt.Sprintf("同名 %d 个不同 tmdb 身份：需人工判定/云端移动，仅列出", len(ids))))
		// Tiny shell next to a >=10x same-title shell （遮天 2集
		// 错壳 vs 195集正壳）.
		var biggest *identityShell
		for _, m := range members {
			if m.Type == ItemSeries && (biggest == nil || m.Episodes > biggest.Episodes) {
				biggest = m
			}
		}
		if biggest != nil && biggest.Episodes >= 10 {
			var tiny []*identityShell
			for _, m := range members {
				if m.Type == ItemSeries && m.ID != biggest.ID &&
					m.Episodes > 0 && biggest.Episodes >= 10*m.Episodes {
					tiny = append(tiny, m)
				}
			}
			if len(tiny) > 0 {
				members2 := append([]*identityShell{biggest}, tiny...)
				out.TinyShells = append(out.TinyShells,
					groupOf("tiny_shell", "manual", members2,
						fmt.Sprintf("异常小壳：正壳 %d 集，小壳集数不足其 1/10", biggest.Episodes)))
			}
		}
	}
	// Poster suspects from stored paths only (no image decode):
	// poster==backdrop, one poster shared across different tmdb
	// identities, backdrop present but poster missing.
	for _, sh := range shells {
		switch {
		case sh.PosterPath != "" && sh.PosterPath == sh.BackdropPath:
			out.PosterSuspects = append(out.PosterSuspects,
				groupOf("poster_equals_backdrop", "manual", []*identityShell{sh},
					"海报与背景图同路径，疑似类型不符"))
		case sh.PosterPath == "" && sh.BackdropPath != "" && sh.TmdbID > 0:
			out.PosterSuspects = append(out.PosterSuspects,
				groupOf("backdrop_without_poster", "manual", []*identityShell{sh},
					"有背景图无海报，疑似刮削不完整"))
		}
	}
	for _, k := range sortedKeys(byPoster) {
		members := byPoster[k]
		ids := map[string]bool{}
		for _, m := range members {
			if m.TmdbID > 0 {
				ids[m.Type+"/"+strconv.FormatInt(m.TmdbID, 10)] = true
			}
		}
		if len(ids) >= 2 {
			out.PosterSuspects = append(out.PosterSuspects,
				groupOf("poster_shared_diff_tmdb", "manual", members,
					"同一海报路径挂在不同 tmdb 身份下，疑似错图"))
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// MergeAllIdentityGroups executes the auto-merge class of an
// audit report (same-library same-identity groups) and returns
// groups merged / shells updated. Manual groups are untouched.
func (s *Service) MergeAllIdentityGroups(ctx context.Context, audit *IdentityAudit) (groups, shells int, err error) {
	for _, g := range audit.SameTmdbMultiShell {
		if g.Action != "auto_merge_metadata" || len(g.Shells) == 0 {
			continue
		}
		first := g.Shells[0]
		n, err := s.MergeIdentityGroup(ctx, first.LibraryID, g.Type,
			g.IdentityKey, first.TmdbID)
		if err != nil {
			return groups, shells, err
		}
		if n > 0 {
			groups++
			shells += n
		}
	}
	return groups, shells, nil
}

// DedupeIdentityCards folds a cross-library card list (8320
// home hero/recent) to one card per TMDB identity: when the
// same identity appears from two libraries, the canonical
// shell by the shared ranking wins — substituting the winner
// row even when it was not itself in the list — so a small
// wrong-art shell never fronts the home page. Order follows
// first occurrence; identity-less cards pass through.
func (s *Service) DedupeIdentityCards(ctx context.Context, items []Item) []Item {
	seen := map[string]int{} // identity -> index in out
	var out []Item
	for _, it := range items {
		if (it.Type != ItemSeries && it.Type != ItemMovie) || it.TmdbID <= 0 {
			out = append(out, it)
			continue
		}
		key := it.Type + "/" + strconv.FormatInt(it.TmdbID, 10)
		if idx, dup := seen[key]; dup {
			// Resolve the cross-library canonical winner once
			// per duplicate identity and put its card in the
			// first occurrence's slot.
			if winner := s.crossLibraryCanonical(ctx, it.Type, it.TmdbID); winner > 0 &&
				winner != out[idx].ID {
				if wit, err := s.getItem(ctx, winner, 0, false); err == nil {
					out[idx] = *wit
				}
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, it)
	}
	return out
}

// crossLibraryCanonical picks the canonical shell of one TMDB
// identity across all libraries (hero口径; presentation inside
// a library stays library-scoped).
func (s *Service) crossLibraryCanonical(ctx context.Context, itemType string, tmdbID int64) int64 {
	rows, err := s.pool.Query(ctx, `
SELECT `+identityShellCols+` FROM items i
WHERE i.type=$1 AND i.tmdb_id=$2 AND i.missing_rounds=0`, itemType, tmdbID)
	if err != nil {
		return 0
	}
	defer rows.Close()
	var shells []*identityShell
	for rows.Next() {
		sh, err := scanIdentityShell(rows.Scan)
		if err != nil {
			return 0
		}
		shells = append(shells, sh)
	}
	if err := rows.Err(); err != nil || len(shells) == 0 {
		return 0
	}
	return pickCanonical(shells).ID
}
