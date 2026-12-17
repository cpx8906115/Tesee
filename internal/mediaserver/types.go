// Package mediaserver is Tesea's media core: libraries and
// roots, incremental local/STRM scanning with file-index snapshots,
// TMDB scraping, the poster-wall API, an Emby-compatible API subset
// for SenPlayer/Infuse-class clients, 302 direct playback (local
// Range / STRM redirect — media bytes are never proxied), and play
// states/records.
//
// Cloud-drive direct-link resolution for stock STRMs
// (/CloudNAS/... mount paths) lives in core/playback and is
// hooked into serveStream. Deliberately not here:
// transcoding (never — no GPU).
package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/loginlimit"

	"github.com/cpx8906115/Tesee/core/playback"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Library types (Emby CollectionType names).
const (
	LibraryMovies     = "movies"
	LibraryTVShows    = "tvshows"
	LibraryHomeVideos = "homevideos"
	LibraryMixed      = "mixed"
)

// Item types.
const (
	ItemMovie   = "movie"
	ItemSeries  = "series"
	ItemSeason  = "season"
	ItemEpisode = "episode"
	ItemVideo   = "video"
	ItemFolder  = "folder"
)

type Library struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ItemCount int       `json:"item_count"`
	Roots     []Root    `json:"roots,omitempty"`
}

type Root struct {
	ID         int64           `json:"id"`
	LibraryID  int64           `json:"library_id"`
	Path       string          `json:"path"`
	Enabled    bool            `json:"enabled"`
	Snapshot   json.RawMessage `json:"snapshot,omitempty"`
	LastScanAt *time.Time      `json:"last_scan_at,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

type Item struct {
	ID              int64    `json:"id"`
	LibraryID       int64    `json:"library_id"`
	RootID          int64    `json:"root_id,omitempty"`
	ParentID        int64    `json:"parent_id,omitempty"`
	SeriesID        int64    `json:"series_id,omitempty"`
	Type            string   `json:"type"`
	Name            string   `json:"name"`
	SortName        string   `json:"sort_name,omitempty"`
	Overview        string   `json:"overview,omitempty"`
	Year            int      `json:"year,omitempty"`
	TmdbID          int64    `json:"tmdb_id,omitempty"`
	TmdbHint        int64    `json:"tmdb_hint,omitempty"`
	SeasonNo        int      `json:"season_no,omitempty"`
	EpisodeNo       int      `json:"episode_no,omitempty"`
	Path            string   `json:"path"`
	SourcePath      string   `json:"source_path,omitempty"`
	IsStrm          bool     `json:"is_strm"`
	FileSize        int64    `json:"file_size,omitempty"`
	RuntimeTicks    int64    `json:"runtime_ticks,omitempty"`
	CommunityRating float64  `json:"community_rating,omitempty"`
	Genres          []string `json:"genres,omitempty"`
	PosterPath      string   `json:"poster_path,omitempty"`
	BackdropPath    string   `json:"backdrop_path,omitempty"`
	MatchConfidence *float64 `json:"match_confidence,omitempty"`
	LockedFields    []string `json:"locked_fields,omitempty"`
	ScrapeStatus    string   `json:"scrape_status,omitempty"`
	MissingRounds   int      `json:"missing_rounds,omitempty"`
	ChildCount      int      `json:"child_count,omitempty"`
	// EpisodeCount/UnplayedCount drive the poster badge (series).
	EpisodeCount  int       `json:"episode_count,omitempty"`
	UnplayedCount int       `json:"unplayed_count,omitempty"`
	AddedAt       time.Time `json:"added_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// Play state for the requesting user (zero when none/anonymous).
	PositionTicks int64      `json:"position_ticks,omitempty"`
	Played        bool       `json:"played,omitempty"`
	PlayCount     int        `json:"play_count,omitempty"`
	Favorite      bool       `json:"favorite,omitempty"`
	LastPlayedAt  *time.Time `json:"last_played_at,omitempty"`
	// SeriesName is denormalized for episode DTOs.
	SeriesName string `json:"series_name,omitempty"`
	// PosterURL is filled by the admin API for the poster wall.
	PosterURL          string `json:"poster_url,omitempty"`
	BackdropURL        string `json:"backdrop_url,omitempty"`
	TmdbCollectionID   int64  `json:"tmdb_collection_id,omitempty"`
	TmdbCollectionName string `json:"tmdb_collection_name,omitempty"`
	// People/StreamInfo/Subtitles are batch-loaded for Emby DTOs
	// (schema v9) only when requested; never persisted on Item.
	People     []PersonCredit     `json:"people,omitempty"`
	StreamInfo *MediaStreamInfo   `json:"-"`
	Subtitles  []ExternalSubtitle `json:"-"`
}

func FillImageURLs(items []Item) {
	for i := range items {
		if items[i].PosterPath != "" || items[i].SeriesID > 0 {
			items[i].PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", items[i].ID)
		}
		if items[i].BackdropPath != "" || items[i].SeriesID > 0 {
			items[i].BackdropURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=780", items[i].ID)
		}
	}
}

func (it *Item) Playable() bool {
	return it.Type == ItemMovie || it.Type == ItemEpisode || it.Type == ItemVideo
}
func (it *Item) IsFolder() bool {
	return it.Type == ItemSeries || it.Type == ItemSeason || it.Type == ItemFolder
}

type ScanRun struct {
	ID         int64      `json:"id"`
	LibraryID  int64      `json:"library_id"`
	RootID     int64      `json:"root_id,omitempty"`
	Status     string     `json:"status"`
	Seen       int        `json:"seen"`
	Added      int        `json:"added"`
	Updated    int        `json:"updated"`
	Unchanged  int        `json:"unchanged"`
	Removed    int        `json:"removed"`
	Missing    int        `json:"missing"`
	Scraped    int        `json:"scraped"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// execLog runs a best-effort write whose failure must not fail
// the caller (play records, scrape status, guard state...) but
// must not vanish either: failures log at Warn with the
// statement's first words. Replaces the scattered
// `s.execLog(...)` swallow pattern.
func (s *Service) execLog(ctx context.Context, sql string, args ...any) {
	s.execLogOn(ctx, s.pool, sql, args...)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (s *Service) execLogOn(ctx context.Context, ex execer, sql string, args ...any) {
	if _, err := ex.Exec(ctx, sql, args...); err != nil {
		stmt := strings.Join(strings.Fields(sql), " ")
		if len(stmt) > 80 {
			stmt = stmt[:80]
		}
		s.log.Warn("best-effort db exec failed", "stmt", stmt, "err", err)
	}
}

// logRowsClose closes rows and logs a mid-iteration error
// (rows.Err) that the old `defer rows.Close()` pattern hid:
// truncated result sets looked like complete ones.
func (s *Service) logRowsClose(what string, rows pgx.Rows) {
	rows.Close()
	if err := rows.Err(); err != nil {
		s.log.Warn("rows iteration incomplete", "what", what, "err", err)
	}
}

// Service bundles the media core dependencies.
type Service struct {
	pool     *pgxpool.Pool
	store    *store.Store
	settings *store.Settings
	log      *slog.Logger
	// tmdbOverride lets tests inject a fake TMDB endpoint.
	tmdbOverride *TMDBClient
	// playback resolves stock cloud STRMs (/CloudNAS/...) to signed
	// 115/光鸭 direct URLs for 302 playback. Settings-backed; login
	// state is read from secrets at resolve time, read-only.
	playback *playback.Resolver
	// Version is stamped into Emby System/Info.
	Version string
	// LoginLimiter is the shared failed-login limiter (same
	// instance as web login, wired in main). Nil lazily creates
	// a private one (tests / unwired embeddings).
	LoginLimiter *loginlimit.Limiter
	loginMu      sync.Mutex
	// scanMu serializes scans per root: concurrent passes over the
	// same root would corrupt missing accounting. Each root lock is
	// a 1-slot channel so a waiter can abandon on context cancel
	// (post-archive scans queue behind a running daily scan).
	scanMu    sync.Mutex
	scanLocks map[int64]chan struct{}
	// warmWG tracks background scan-time Guangya cache warming
	// (WaitScanWarm for shutdown/tests).
	warmWG sync.WaitGroup
	// progressMu guards progressWrites: last play_states write per
	// (user,item) for 'progress' throttling (see UpdateProgress).
	progressMu     sync.Mutex
	progressWrites map[[2]int64]time.Time
	// libsMu/statsMu double as singleflight gates for the
	// 45s ListLibraries/Stats caches: the loader holds the
	// mutex across the query, concurrent callers wait and
	// then hit the fresh cache instead of stampeding PG on
	// every home-page load. Mutations invalidate explicitly;
	// scan-driven count changes may lag up to the TTL.
	libsMu       sync.Mutex
	libsCache    []Library
	libsCacheAt  time.Time
	statsMu      sync.Mutex
	statsCache   map[string]int
	statsCacheAt time.Time
	// prefetchMu guards prefetchClaims (next-episode dedupe).
	prefetchMu     sync.Mutex
	prefetchClaims map[int64]time.Time
	// pbWarmMu guards pbWarmClaims (PlaybackInfo preheat
	// dedupe; separate from prefetchClaims so warming the
	// current item never suppresses its next-episode prefetch).
	pbWarmMu     sync.Mutex
	pbWarmClaims map[int64]time.Time
}

const libStatsCacheTTL = 45 * time.Second

func (s *Service) invalidateLibStats() {
	s.libsMu.Lock()
	s.libsCache, s.libsCacheAt = nil, time.Time{}
	s.libsMu.Unlock()
	s.statsMu.Lock()
	s.statsCache, s.statsCacheAt = nil, time.Time{}
	s.statsMu.Unlock()
}

// acquireRootLock takes the per-root scan lock. With wait=false it
// fails fast when another pass holds it; with wait=true it blocks
// until the lock frees or ctx ends.
// ErrRootScanning: fail-fast scan found the root busy — a skip,
// not a scan failure.
var ErrRootScanning = errors.New("root already scanning")

func (s *Service) acquireRootLock(ctx context.Context, rootID int64, wait bool) (func(), error) {
	s.scanMu.Lock()
	if s.scanLocks == nil {
		s.scanLocks = map[int64]chan struct{}{}
	}
	ch, ok := s.scanLocks[rootID]
	if !ok {
		ch = make(chan struct{}, 1)
		s.scanLocks[rootID] = ch
	}
	s.scanMu.Unlock()
	if wait {
		select {
		case ch <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		select {
		case ch <- struct{}{}:
		default:
			return nil, fmt.Errorf("root %d is already scanning: %w", rootID, ErrRootScanning)
		}
	}
	return func() { <-ch }, nil
}

func New(st *store.Store, settings *store.Settings, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	s := &Service{pool: st.Pool(), store: st, settings: settings, log: log}
	if settings != nil {
		// Pool enables the persistent Guangya path cache so a
		// restart's first play does not re-walk huge directories.
		s.playback = playback.NewWithOptions(playback.Options{
			Settings: settings, Logger: log, Pool: st.Pool(),
		})
	}
	return s
}

// SetPlaybackResolver overrides the direct-link resolver (tests
// inject mock drives; nil disables cloud STRM resolution, leaving
// local-file serving only).
func (s *Service) SetPlaybackResolver(r *playback.Resolver) { s.playback = r }

// PlaybackResolver exposes the resolver for diagnostics.
func (s *Service) PlaybackResolver() *playback.Resolver { return s.playback }

var ErrNotFound = errors.New("not found")

// --- libraries & roots ---------------------------------------------------

func validLibraryType(t string) bool {
	switch t {
	case LibraryMovies, LibraryTVShows, LibraryHomeVideos, LibraryMixed:
		return true
	}
	return false
}

func (s *Service) CreateLibrary(ctx context.Context, name, typ string) (*Library, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("library name required")
	}
	if typ == "" {
		typ = LibraryMovies
	}
	if !validLibraryType(typ) {
		return nil, fmt.Errorf("invalid library type %q", typ)
	}
	var lib Library
	err := s.pool.QueryRow(ctx,
		`INSERT INTO libraries(name,type) VALUES($1,$2)
		 RETURNING id,name,type,created_at,updated_at`, name, typ).
		Scan(&lib.ID, &lib.Name, &lib.Type, &lib.CreatedAt, &lib.UpdatedAt)
	if err == nil {
		s.invalidateLibStats()
	}
	return &lib, err
}

// ListLibraries serves the 45s singleflight cache (home page
// + every Emby Views call); callers get a deep-enough copy
// (admin handler nils Roots for non-admins).
func (s *Service) ListLibraries(ctx context.Context) ([]Library, error) {
	s.libsMu.Lock()
	defer s.libsMu.Unlock()
	if s.libsCache != nil && time.Since(s.libsCacheAt) < libStatsCacheTTL {
		return cloneLibraries(s.libsCache), nil
	}
	libs, err := s.listLibraries(ctx)
	if err != nil {
		return nil, err
	}
	s.libsCache, s.libsCacheAt = libs, time.Now()
	return cloneLibraries(libs), nil
}

func cloneLibraries(libs []Library) []Library {
	out := make([]Library, len(libs))
	for i, l := range libs {
		out[i] = l
		if l.Roots != nil {
			out[i].Roots = append([]Root{}, l.Roots...)
		}
	}
	return out
}

func (s *Service) listLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.pool.Query(ctx, `
SELECT l.id,l.name,l.type,l.created_at,l.updated_at,
       COALESCE(c.n,0)
FROM libraries l
LEFT JOIN (SELECT library_id, SUM(n) AS n FROM (
             SELECT library_id, COUNT(*) AS n FROM items
              WHERE type IN ('movie','video') AND missing_rounds=0 GROUP BY library_id
             UNION ALL
             SELECT d.library_id, COUNT(*) FROM (
               SELECT DISTINCT library_id, tmdb_id FROM items
                WHERE type='series' AND tmdb_id>0 AND missing_rounds=0) d
              WHERE EXISTS (SELECT 1 FROM items e
                JOIN items g ON g.id=e.series_id
                WHERE e.type='episode' AND e.missing_rounds=0 AND g.type='series'
                  AND g.library_id=d.library_id AND g.tmdb_id=d.tmdb_id)
              GROUP BY d.library_id
             UNION ALL
             SELECT s.library_id, COUNT(*) FROM items s
              WHERE s.type='series' AND s.tmdb_id=0 AND s.missing_rounds=0
                AND EXISTS (SELECT 1 FROM items e
                  WHERE e.series_id=s.id AND e.type='episode' AND e.missing_rounds=0)
              GROUP BY s.library_id
           ) x GROUP BY library_id) c ON c.library_id=l.id
ORDER BY l.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var libs []Library
	for rows.Next() {
		var lib Library
		if err := rows.Scan(&lib.ID, &lib.Name, &lib.Type,
			&lib.CreatedAt, &lib.UpdatedAt, &lib.ItemCount); err != nil {
			return nil, err
		}
		libs = append(libs, lib)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// All roots in one query (was one ListRoots per library).
	if len(libs) > 0 {
		byID := map[int64]int{}
		for i := range libs {
			byID[libs[i].ID] = i
			libs[i].Roots = []Root{}
		}
		rrows, err := s.pool.Query(ctx, `
SELECT id, library_id, path, enabled, last_scan_at, created_at
FROM library_roots ORDER BY library_id, id`)
		if err != nil {
			return nil, err
		}
		defer rrows.Close()
		for rrows.Next() {
			var root Root
			if err := rrows.Scan(&root.ID, &root.LibraryID, &root.Path,
				&root.Enabled, &root.LastScanAt, &root.CreatedAt); err != nil {
				return nil, err
			}
			if i, ok := byID[root.LibraryID]; ok {
				libs[i].Roots = append(libs[i].Roots, root)
			}
		}
		if err := rrows.Err(); err != nil {
			return nil, err
		}
	}
	if libs == nil {
		libs = []Library{}
	}
	return libs, nil
}

func (s *Service) GetLibrary(ctx context.Context, id int64) (*Library, error) {
	var lib Library
	err := s.pool.QueryRow(ctx,
		`SELECT id,name,type,created_at,updated_at FROM libraries WHERE id=$1`, id).
		Scan(&lib.ID, &lib.Name, &lib.Type, &lib.CreatedAt, &lib.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	lib.Roots, err = s.ListRoots(ctx, id)
	return &lib, err
}

func (s *Service) DeleteLibrary(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM libraries WHERE id=$1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err == nil {
		s.invalidateLibStats()
	}
	return err
}

func (s *Service) AddRoot(ctx context.Context, libraryID int64, path string) (*Root, error) {
	path = strings.TrimSpace(path)
	if path != "" {
		// Canonicalise (trailing slash, //, ./) so root-prefix
		// comparisons in the scanner cannot miss.
		path = filepath.Clean(path)
	}
	if path == "" || path == "." {
		return nil, fmt.Errorf("root path required")
	}
	var root Root
	err := s.pool.QueryRow(ctx,
		`INSERT INTO library_roots(library_id,path) VALUES($1,$2)
		 ON CONFLICT(library_id,path) DO UPDATE SET enabled=TRUE
		 RETURNING id,library_id,path,enabled,snapshot,last_scan_at,created_at`,
		libraryID, path).
		Scan(&root.ID, &root.LibraryID, &root.Path, &root.Enabled,
			&root.Snapshot, &root.LastScanAt, &root.CreatedAt)
	if err == nil {
		s.invalidateLibStats()
	}
	return &root, err
}

func (s *Service) ListRoots(ctx context.Context, libraryID int64) ([]Root, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id,library_id,path,enabled,snapshot,last_scan_at,created_at
		 FROM library_roots WHERE library_id=$1 ORDER BY id`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roots := []Root{}
	for rows.Next() {
		var r Root
		if err := rows.Scan(&r.ID, &r.LibraryID, &r.Path, &r.Enabled,
			&r.Snapshot, &r.LastScanAt, &r.CreatedAt); err != nil {
			return nil, err
		}
		roots = append(roots, r)
	}
	return roots, rows.Err()
}

// --- items ---------------------------------------------------------------

// Unplayed count is episode_count - played_count (one aggregate
// join per series row). The previous NOT EXISTS form seq-scanned
// the tiny play_states table once per episode — ~30k seq scans in
// two hours of poster-wall browsing (pg_stat_user_tables).
// Counts/flags are merge-group aware (see merge.go): episode
// and unplayed counts run over the distinct union across
// duplicate shells, favorite ORs across the group, and a
// poster-less canonical shell borrows sibling art.
var itemColsBase = `
i.id,i.library_id,COALESCE(i.root_id,0),COALESCE(i.parent_id,0),
COALESCE(i.series_id,0),i.type,i.name,i.sort_name,i.overview,i.year,
i.tmdb_id,i.tmdb_hint,i.season_no,i.episode_no,i.path,i.source_path,
i.is_strm,i.file_size,i.runtime_ticks,i.community_rating,i.genres,
` + artFallback("poster_path") + `,
` + artFallback("backdrop_path") + `,
i.match_confidence,i.locked_fields,
i.scrape_status,i.missing_rounds,i.added_at,i.updated_at,
cnt.child_count,cnt.episode_count,cnt.unplayed_count,
COALESCE(ps.position_ticks,0),COALESCE(ps.played,FALSE),
COALESCE(ps.play_count,0),` + groupFavorite() + `,ps.last_played_at,
COALESCE(sr.name,''),i.tmdb_collection_id,i.tmdb_collection_name`

// itemCols returns the select list; skipEpisodeCounts zeroes
// the three lateral counts (pair with itemJoins(), which
// drops the lateral entirely).
func itemCols() string { return itemColsBase }

// itemJoins is the FROM tail for itemCols selects. $USER is
// replaced by the caller with the play-state user parameter.
func itemJoins() string {
	return `
FROM items i
LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$USER
LEFT JOIN items sr ON sr.id=i.series_id` + itemCountsLateral()
}

func scanItem(rows pgx.Rows) (*Item, error) {
	var it Item
	var genres, locked []byte
	err := rows.Scan(&it.ID, &it.LibraryID, &it.RootID, &it.ParentID,
		&it.SeriesID, &it.Type, &it.Name, &it.SortName, &it.Overview,
		&it.Year, &it.TmdbID, &it.TmdbHint, &it.SeasonNo, &it.EpisodeNo,
		&it.Path, &it.SourcePath, &it.IsStrm, &it.FileSize,
		&it.RuntimeTicks, &it.CommunityRating, &genres, &it.PosterPath,
		&it.BackdropPath, &it.MatchConfidence, &locked, &it.ScrapeStatus,
		&it.MissingRounds, &it.AddedAt, &it.UpdatedAt, &it.ChildCount,
		&it.EpisodeCount, &it.UnplayedCount,
		&it.PositionTicks, &it.Played, &it.PlayCount, &it.Favorite,
		&it.LastPlayedAt, &it.SeriesName, &it.TmdbCollectionID, &it.TmdbCollectionName)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(genres, &it.Genres)
	_ = json.Unmarshal(locked, &it.LockedFields)
	return &it, nil
}

// ItemFilter drives list queries (poster wall + Emby Items).
type ItemFilter struct {
	LibraryID int64
	ParentID  *int64 // nil = any; 0 = top level of the library
	SeriesID  int64
	// Recursive: ParentID names a series and episodes of the
	// whole merge group match too (not just direct children).
	Recursive bool
	// SeasonNo filters episodes by season when SeasonSet
	// (season 0 = specials is a real filter, distinct from
	// unset). Pushed into SQL so Emby Episodes?Season=N
	// pages/counts the filtered set instead of post-filtering
	// a bounded fetch in memory.
	SeasonNo  int
	SeasonSet bool
	Types     []string
	Search    string
	UserID    int64
	Sort      string // added_desc|added_asc|name|year_desc|rating_desc|played_desc|episode
	Limit     int
	Offset    int
	// Cursor, when set, keyset-pages strictly after the cursor
	// row (see cursor.go) and Offset is ignored. Total still
	// counts the whole filtered set.
	Cursor   string
	Resume   bool // in progress, not played
	Played   *bool
	Favorite bool
	Genre    string
	// SkipTotal skips the COUNT(*) (Latest/cover/search callers
	// discard total); returned total is then len(items).
	SkipTotal bool
}

// listOrder maps a sort name to its ORDER BY. Every order ends in
// a unique tiebreaker (i.id, direction matching the primary key
// where the backing index carries it) so OFFSET pages are
// deterministic: without it, rows tied on year/rating/last-played
// could repeat or vanish between pages, and the deferred-join
// outer re-sort could disagree with the inner page selection.
func listOrder(sort string) string {
	switch sort {
	case "added_asc":
		return "i.added_at ASC, i.id ASC"
	case "name":
		return "lower(i.name) ASC, i.id ASC"
	case "year_desc":
		return "i.year DESC, lower(i.name) ASC, i.id ASC"
	case "rating_desc":
		return "i.community_rating DESC, i.added_at DESC, i.id DESC"
	case "played_desc":
		return "ps.last_played_at DESC NULLS LAST, i.added_at DESC, i.id DESC"
	case "episode":
		return "i.season_no ASC, i.episode_no ASC, i.id ASC"
	case "latest_desc":
		// Latest = newest activity: a series whose new episode
		// just landed (scanner touches updated_at) outranks a
		// series created later but untouched since.
		return "GREATEST(i.added_at, i.updated_at) DESC, i.id DESC"
	default: // added_desc
		return "i.added_at DESC, i.id DESC"
	}
}

// buildListQueries renders the COUNT and page queries for f plus
// their arguments: countArgs is the shared filter prefix,
// pageArgs adds keyset-cursor args (if any) and LIMIT/OFFSET.
// Split out of ListItems so the pagination structure is unit
// testable without a database.
//
// Pagination is a deferred join (late materialization): the inner
// query selects only i.id under WHERE/ORDER BY/LIMIT/OFFSET, so
// deep OFFSET pages discard narrow index entries instead of wide
// rows, and the correlated child/episode/unplayed-count
// subqueries plus the play-state and series-name joins run only
// for the <=1000 rows on the returned page. The outer query
// re-sorts that page by the same ORDER BY (cheap, and exact
// because every order ends in the unique i.id tiebreaker).
// StartIndex/OFFSET semantics are unchanged for Emby callers;
// web sequential paging may pass ItemFilter.Cursor for keyset
// seeking instead of deep OFFSET (see cursor.go).
func buildListQueries(f ItemFilter) (countSQL, pageSQL string, countArgs, pageArgs []any, err error) {
	// Empty series shells (dual-root duplicates whose episodes
	// hang under the sibling series) never surface in lists.
	where := []string{"i.missing_rounds=0",
		"(i.type <> 'series' OR EXISTS (SELECT 1 FROM items e WHERE e.series_id=i.id AND e.type='episode' AND e.missing_rounds=0))",
		// Parent-less empty season shells (4 in 国漫） belong
		// to no series; recursive season queries surfaced
		// them as stray 第 1 季 cards with a 0 badge.
		// Orphan seasons WITH episodes still present via
		// the ParentId union branch below.
		"(i.type <> 'season' OR i.parent_id IS NOT NULL OR EXISTS (SELECT 1 FROM items e WHERE e.parent_id=i.id AND e.type='episode' AND e.missing_rounds=0))"}
	// countParts mirrors where minus the merge dedupe
	// predicates: the no-ParentId count folds duplicate copies
	// by presentation key (DISTINCT) instead of ranking them
	// (see the count query below). Every filter after the
	// dedupe predicates goes through both() so the two stay in
	// lockstep; placeholder numbering is shared.
	countParts := append([]string{}, where...)
	both := func(cond string) {
		where = append(where, cond)
		countParts = append(countParts, cond)
	}
	// Merge presentation (merge.go): only pay for the dedupe
	// predicate of row types this query can return.
	mayType := func(t string) bool {
		if len(f.Types) == 0 {
			return true
		}
		for _, x := range f.Types {
			if x == t {
				return true
			}
		}
		return false
	}
	if mayType(ItemSeries) {
		where = append(where, canonicalSeriesPred("i"))
	}
	if mayType(ItemSeason) {
		where = append(where, seasonDedupePred("i"))
	}
	if mayType(ItemEpisode) {
		where = append(where, episodeDedupePred("i", "$1"))
	}
	args := []any{f.UserID} // $1 is the play-state user
	add := func(cond string, v any) {
		args = append(args, v)
		both(fmt.Sprintf(cond, len(args)))
	}
	if f.LibraryID > 0 {
		add("i.library_id=$%d", f.LibraryID)
	}
	if f.ParentID != nil {
		if *f.ParentID == 0 {
			both("i.parent_id IS NULL")
		} else {
			// Children of any shell are the merged union:
			// seasons of a series shell come from the whole
			// group, episodes of a season from every shell's
			// same season number (dedupe predicates above
			// collapse the copies). IN form keeps the planner
			// on the parent/series indexes (the OR form
			// seq-scanned items).
			args = append(args, *f.ParentID, f.Recursive)
			n := len(args) - 1
			both(fmt.Sprintf(`(i.parent_id IN (
					SELECT g.id FROM items g JOIN items p ON p.id=$%d
					WHERE p.type='series' AND p.tmdb_id>0 AND g.type='series'
					AND g.library_id=p.library_id AND g.tmdb_id=p.tmdb_id
					UNION SELECT $%d)
				OR (i.type='season' AND EXISTS (
					-- Orphan season row: its parent is an old
					-- season/folder row, not a series shell
					-- (猎魔人 S3 / 塔尔萨之王 S2,S3: season
					-- pack folder imported as a season, the
					-- real Season N row nested under it), but
					-- it parents episodes of this series
					-- group. Without this branch the season
					-- list dropped it while EpisodeCount
					-- included its episodes (32集 badge vs
					-- 24集 in the season list).
					SELECT 1 FROM items e
					WHERE e.parent_id=i.id AND e.type='episode'
					AND e.missing_rounds=0
					AND e.series_id IN (
						SELECT g.id FROM items g JOIN items p ON p.id=$%d
						WHERE p.type='series' AND p.tmdb_id>0 AND g.type='series'
						AND g.library_id=p.library_id AND g.tmdb_id=p.tmdb_id
						UNION SELECT $%d)))
				OR (i.type='episode'
					AND i.season_no = (SELECT season_no FROM items WHERE id=$%d AND type='season')
					AND i.series_id IN (
						SELECT g.id FROM items g
						JOIN items p ON p.id=$%d
						JOIN items ps ON ps.id=p.parent_id
						WHERE p.type='season' AND ps.tmdb_id>0 AND g.type='series'
						AND g.library_id=ps.library_id AND g.tmdb_id=ps.tmdb_id))
				OR ($%d AND i.type='episode' AND i.series_id IN (
					SELECT g.id FROM items g JOIN items p ON p.id=$%d
					WHERE p.type='series' AND p.tmdb_id>0 AND g.type='series'
					AND g.library_id=p.library_id AND g.tmdb_id=p.tmdb_id
					UNION SELECT $%d)))`, n, n, n, n, n, n, n+1, n, n))
		}
	}
	if f.SeriesID > 0 {
		// Episodes of any shell = union across the group.
		args = append(args, f.SeriesID)
		n := len(args)
		both(fmt.Sprintf(`i.series_id IN (
			SELECT g.id FROM items g JOIN items p ON p.id=$%d
			WHERE p.type='series' AND p.tmdb_id>0 AND g.type='series'
			AND g.library_id=p.library_id AND g.tmdb_id=p.tmdb_id
			UNION SELECT $%d)`, n, n))
	}
	if f.SeasonSet {
		add("i.season_no=$%d", f.SeasonNo)
	}
	if len(f.Types) > 0 {
		add("i.type = ANY($%d)", f.Types)
	}
	if f.Search != "" {
		// Escape LIKE wildcards so %/_ in titles search literally;
		// match sort_name too (pinyin/alias titles).
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(f.Search)
		args = append(args, esc)
		both(fmt.Sprintf(
			"(i.name ILIKE '%%' || $%d || '%%' ESCAPE '\\' OR i.sort_name ILIKE '%%' || $%d || '%%' ESCAPE '\\')",
			len(args), len(args)))
		// Non-ASCII (CJK) terms: trigram index cannot help below 3
		// chars; pre-filter by per-character GIN containment.
		if chars, ok := cjkChars(f.Search); ok {
			add("i.name_chars @> string_to_array($%d, ',')",
				strings.Join(chars, ","))
		}
	}
	if f.Genre != "" {
		add("i.genres @> to_jsonb($%d::text)", f.Genre)
	}
	// Play-state filters as EXISTS so the partial indexes
	// (favorite/played/resume) drive the plan; COALESCE(ps.x)
	// over a LEFT JOIN scanned every item (74-102ms on FNAS).
	if f.Resume {
		both("EXISTS (SELECT 1 FROM play_states psf WHERE psf.item_id=i.id" +
			" AND psf.user_id=$1 AND psf.position_ticks > 0 AND NOT psf.played)")
	}
	// Series-shell state filters are group-aware: a favorite /
	// played mark on any shell applies to the canonical one.
	groupState := func(col string) string {
		return "(EXISTS (SELECT 1 FROM play_states psf WHERE psf.item_id=i.id" +
			" AND psf.user_id=$1 AND psf." + col + ")" +
			" OR (i.type='series' AND i.tmdb_id>0 AND EXISTS (" +
			"SELECT 1 FROM items g JOIN play_states psf ON psf.item_id=g.id" +
			" AND psf.user_id=$1 AND psf." + col +
			" WHERE g.type='series' AND g.library_id=i.library_id" +
			" AND g.tmdb_id=i.tmdb_id)))"
	}
	if f.Played != nil {
		if *f.Played {
			both(groupState("played"))
		} else {
			both("NOT " + groupState("played"))
		}
	}
	if f.Favorite {
		both(groupState("favorite"))
	}
	whereSQL := strings.Join(where, " AND ")
	order := listOrder(f.Sort)
	countArgs = append([]any{}, args...)

	// The keyset predicate is page-only: total counts the
	// whole filtered set either way.
	//
	// No-ParentId lists (Emby recursive / library-wide /
	// type-only queries — the whole-library shapes) count by
	// presentation key: SELECT COUNT over SELECT DISTINCT
	// key (presentationKeyExpr, merge.go) with the dedupe
	// predicates dropped. The predicate form ranked every
	// candidate copy pair in the library (own-episode counts
	// per shell/season) just to produce a total; the distinct
	// form is one pass over the filtered rows plus the two
	// PK joins the key needs. Eligibility is deliberately
	// narrow — the key fold is exact only when every filter
	// is copy-invariant:
	//   - ParentID set: children-of-shell unions keep the
	//     predicate count (small, index-bounded sets);
	//   - Search/Genre: a non-canonical copy can match while
	//     the presented copy does not (names/genres differ
	//     per shell), so any-copy counting would overcount;
	//   - Resume/Played/Favorite: state lives on copies, and
	//     dedupe rank (in-progress > played) means any-copy
	//     state does not decide the presented row's state.
	// Library/Series/Season/Type filters are copy-invariant
	// (merge groups share library, season and episode
	// numbers) and stay eligible.
	distinctCount := f.ParentID == nil && f.Search == "" &&
		f.Genre == "" && !f.Resume && f.Played == nil && !f.Favorite
	if distinctCount {
		// $1 (user id) is unreferenced without the dedupe /
		// state predicates; PG cannot infer its type from the
		// remaining parameters.
		countSQL = "SELECT COUNT(*) FROM (SELECT DISTINCT " +
			presentationKeyExpr() + " AS k FROM items i" +
			" LEFT JOIN items par ON par.id=i.parent_id" +
			" LEFT JOIN items sr ON sr.id=i.series_id WHERE " +
			strings.Join(countParts, " AND ") +
			" AND $1::bigint >= 0) d"
	} else {
		// Count without any join: the play-state/series joins
		// cannot change cardinality but cost a probe per row.
		countWhere := whereSQL
		if !f.Resume && f.Played == nil && !f.Favorite {
			countWhere += " AND $1::bigint >= 0"
		}
		countSQL = "SELECT COUNT(*) FROM items i WHERE " + countWhere
	}

	pageWhere := whereSQL
	offset := f.Offset
	if f.Cursor != "" {
		cur, cerr := decodeCursor(f.Cursor, f.Sort)
		if cerr != nil {
			return "", "", nil, nil, cerr
		}
		addArg := func(v any) string {
			args = append(args, v)
			return fmt.Sprintf("$%d", len(args))
		}
		pageWhere += " AND " + cur.keysetCond(f.Sort, addArg)
		offset = 0
	}

	// Inner page selection joins play_states only when the order
	// needs it (played_desc); every other sort pages over items
	// alone, index-only where a covering index matches.
	innerJoin := ""
	if normalizeSort(f.Sort) == "played_desc" {
		innerJoin = " LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$1"
	}
	args = append(args, f.Limit, offset)
	outerJoins := strings.ReplaceAll(
		strings.TrimPrefix(itemJoins(), "\nFROM items i"),
		"$USER", "$1")
	pageSQL = fmt.Sprintf(
		"SELECT %s FROM (SELECT i.id FROM items i%s WHERE %s ORDER BY %s LIMIT $%d OFFSET $%d) pg"+
			" JOIN items i ON i.id=pg.id%s"+
			" ORDER BY %s",
		strings.ReplaceAll(itemCols(), "$USER", "$1"),
		innerJoin, pageWhere, order, len(args)-1, len(args),
		outerJoins, order)
	return countSQL, pageSQL, countArgs, args, nil
}

func (s *Service) ListItems(ctx context.Context, f ItemFilter) ([]Item, int, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	if f.Limit > 1000 {
		f.Limit = 1000
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	countSQL, pageSQL, countArgs, pageArgs, err := buildListQueries(f)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if !f.SkipTotal {
		if err := s.pool.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	rows, err := s.pool.Query(ctx, pageSQL, pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if f.SkipTotal {
		total = len(items)
	}
	s.canonicalizePresentation(ctx, items)
	return items, total, nil
}

// GetItemsByIDs fetches many items in one query, preserving input
// order and skipping missing ids (Emby Ids / NextUp batches).
func (s *Service) GetItemsByIDs(ctx context.Context, ids []int64, userID int64) ([]Item, error) {
	if len(ids) == 0 {
		return []Item{}, nil
	}
	if len(ids) > 1000 {
		ids = ids[:1000]
	}
	joins := strings.ReplaceAll(itemJoins(), "$USER", "$2")
	rows, err := s.pool.Query(ctx,
		"SELECT "+strings.ReplaceAll(itemCols(), "$USER", "$2")+" "+joins+
			" WHERE i.id = ANY($1) AND i.missing_rounds=0", ids, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		byID[it.ID] = *it
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	s.canonicalizePresentation(ctx, out)
	return out, nil
}

// cjkChars returns the distinct non-ASCII runes of a search term,
// or ok=false when the term is pure ASCII (trigram index covers it)
// or mixed (character containment would be case-sensitive).
func cjkChars(search string) ([]string, bool) {
	seen := map[rune]bool{}
	var chars []string
	for _, r := range search {
		if r < 128 {
			return nil, false
		}
		if !seen[r] {
			seen[r] = true
			chars = append(chars, string(r))
		}
	}
	return chars, len(chars) > 0
}

// GetItem returns a live item; a missing item (file gone,
// awaiting deletion rounds) is not directly reachable — lists
// already hide it, and detail/stream must not resurrect it.
func (s *Service) GetItem(ctx context.Context, id, userID int64) (*Item, error) {
	return s.getItem(ctx, id, userID, false)
}

// getItemAny is the internal variant for scrape/metadata repair,
// which may legitimately touch a missing row.
func (s *Service) getItemAny(ctx context.Context, id, userID int64) (*Item, error) {
	return s.getItem(ctx, id, userID, true)
}

func (s *Service) getItem(ctx context.Context, id, userID int64, includeMissing bool) (*Item, error) {
	joins := strings.ReplaceAll(itemJoins(), "$USER", "$2")
	where := " WHERE i.id=$1"
	if !includeMissing {
		where += " AND i.missing_rounds=0"
	}
	rows, err := s.pool.Query(ctx,
		"SELECT "+strings.ReplaceAll(itemCols(), "$USER", "$2")+" "+joins+where, id, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	return scanItem(rows)
}

// Stats returns item counts by type, served from the 45s
// singleflight cache (dashboard + Emby Counts poll it).
func (s *Service) Stats(ctx context.Context) (map[string]int, error) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if s.statsCache != nil && time.Since(s.statsCacheAt) < libStatsCacheTTL {
		out := make(map[string]int, len(s.statsCache))
		for k, v := range s.statsCache {
			out[k] = v
		}
		return out, nil
	}
	out, err := s.stats(ctx)
	if err != nil {
		return nil, err
	}
	s.statsCache, s.statsCacheAt = out, time.Now()
	cp := make(map[string]int, len(out))
	for k, v := range out {
		cp[k] = v
	}
	return cp, nil
}

func (s *Service) stats(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	// Positive type list (was NOT IN series/season/episode):
	// lets the planner use the type-leading indexes instead
	// of scanning everything and filtering.
	rows, err := s.pool.Query(ctx,
		`SELECT type, COUNT(*) FROM items
		 WHERE type IN ('movie','video','folder')
		   AND missing_rounds=0 GROUP BY type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		var n int
		if err := rows.Scan(&t, &n); err != nil {
			return nil, err
		}
		out[t] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Series/season/episode totals over the merged presentation
	// (merge.go): distinct-key counting instead of the dedupe
	// predicates — those rank every candidate pair and cost
	// seconds here. Series: distinct (library, tmdb) groups
	// holding at least one live episode, plus tmdb-less shells
	// with episodes (empty shells never surface, matching
	// list presentation).
	var n int
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM (
	SELECT DISTINCT s.library_id, s.tmdb_id
	FROM items s
	WHERE s.type='series' AND s.tmdb_id>0 AND s.missing_rounds=0
	  AND EXISTS (SELECT 1 FROM items e
	    JOIN items g ON g.id=e.series_id
	    WHERE e.type='episode' AND e.missing_rounds=0
	      AND g.type='series' AND g.tmdb_id>0
	      AND g.library_id=s.library_id AND g.tmdb_id=s.tmdb_id)
	UNION ALL
	SELECT DISTINCT 0, s.id
	FROM items s
	WHERE s.type='series' AND s.tmdb_id=0 AND s.missing_rounds=0 AND s.missing_rounds=0
	  AND EXISTS (SELECT 1 FROM items e
	    WHERE e.series_id=s.id AND e.type='episode'
	      AND e.missing_rounds=0)) d`).Scan(&n); err == nil {
		out[ItemSeries] = n
	}
	// Season total = distinct presentation keys, exactly what
	// the season list presents (orphan seasons key by their
	// episodes' series group, tmdb=0 included).
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM (SELECT DISTINCT `+presentationKeyExpr()+` AS k
FROM items i
LEFT JOIN items par ON par.id=i.parent_id
LEFT JOIN items sr ON sr.id=i.series_id
WHERE i.type='season' AND i.missing_rounds=0) d`).Scan(&n); err == nil {
		out[ItemSeason] = n
	}
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM (
	SELECT DISTINCT
		CASE WHEN COALESCE(s.tmdb_id,0)>0 THEN s.library_id ELSE 0 END,
		CASE WHEN COALESCE(s.tmdb_id,0)>0 THEN s.tmdb_id
			ELSE COALESCE(e.series_id,-e.id) END,
		e.season_no, e.episode_no,
		CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
	FROM items e LEFT JOIN items s ON s.id=e.series_id
	WHERE e.type='episode' AND e.missing_rounds=0) d`).Scan(&n); err == nil {
		out[ItemEpisode] = n
	}
	return out, nil
}

// ServerID is the stable Emby server identity, persisted in settings.
func (s *Service) ServerID(ctx context.Context) string {
	id, err := s.settings.Get(ctx, "server_id", "")
	if err == nil && id != "" {
		return id
	}
	id = fmt.Sprintf("tesea-%d", time.Now().UnixNano())
	_ = s.settings.Set(ctx, "server_id", id)
	return id
}

func (s *Service) DeleteRoot(ctx context.Context, rootID int64) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM library_roots WHERE id=$1`, rootID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err == nil {
		s.invalidateLibStats()
	}
	return err
}

func (s *Service) UpdateLibrary(ctx context.Context, id int64, name, typ *string) (*Library, error) {
	lib, err := s.GetLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return nil, fmt.Errorf("library name required")
		}
		lib.Name = trimmed
	}
	if typ != nil {
		if !validLibraryType(*typ) {
			return nil, fmt.Errorf("invalid library type %q", *typ)
		}
		lib.Type = *typ
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE libraries SET name=$2, type=$3, updated_at=now() WHERE id=$1`,
		id, lib.Name, lib.Type); err != nil {
		return nil, err
	}
	s.invalidateLibStats()
	return s.GetLibrary(ctx, id)
}
