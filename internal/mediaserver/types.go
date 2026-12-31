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
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/boolx"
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
	LibraryMusic      = "music"
	LibraryAudiobooks = "audiobooks"
)

// Item types.
const (
	// ItemBoxSet is not a stored item type: it marks the
	// collapsed collection shelf card ListItems synthesizes
	// (collapse.go). Stored rows never carry it.
	ItemBoxSet  = "boxset"
	ItemMovie   = "movie"
	ItemSeries  = "series"
	ItemSeason  = "season"
	ItemEpisode = "episode"
	ItemVideo   = "video"
	ItemFolder  = "folder"
	// Audio family: album/audiobook are directory-grouped
	// parents, audio is the playable track/chapter leaf.
	ItemAlbum     = "album"
	ItemAudiobook = "audiobook"
	ItemAudio     = "audio"
)

type Library struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ItemCount int       `json:"item_count"`
	// HomeHidden/SortOrder (schema v35): 8320 home-shelf
	// visibility and display order.
	HomeHidden bool   `json:"home_hidden"`
	SortOrder  int    `json:"sort_order"`
	Roots      []Root `json:"roots,omitempty"`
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
	// Countries is the TMDB origin-country ISO list (schema
	// v35); empty until scrape/backfill fills it.
	Countries []string `json:"countries,omitempty"`
	// Directors/Writers/VersionInfo are detail-page extras
	// filled by AttachDetailExtras (admin.go detail handler);
	// list DTOs leave them empty.
	Directors       []string     `json:"directors,omitempty"`
	Writers         []string     `json:"writers,omitempty"`
	VersionInfo     *VersionInfo `json:"version_info,omitempty"`
	PosterPath      string       `json:"poster_path,omitempty"`
	BackdropPath    string       `json:"backdrop_path,omitempty"`
	MatchConfidence *float64     `json:"match_confidence,omitempty"`
	LockedFields    []string     `json:"locked_fields,omitempty"`
	ScrapeStatus    string       `json:"scrape_status,omitempty"`
	MissingRounds   int          `json:"missing_rounds,omitempty"`
	ChildCount      int          `json:"child_count,omitempty"`
	// EpisodeCount/UnplayedCount drive the poster badge (series).
	EpisodeCount  int `json:"episode_count,omitempty"`
	UnplayedCount int `json:"unplayed_count,omitempty"`
	// QualityBadges: poster spec badges (4K/HDR/DD+…), filled
	// by AttachQualityBadges (quality_badges.go); coexists
	// with the episode-count badge above.
	QualityBadges []string  `json:"quality_badges,omitempty"`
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
	// CollectionID/CoverItemID mark a collapsed BoxSet shelf
	// card (Type "boxset", ID = -CollectionID so it can never
	// collide with a real item id): the card presents a
	// collection whose members folded into it (collapse.go).
	// PosterURL/BackdropURL preset to the cover member's art;
	// CoverItemID is that member (Emby image tag / DTO).
	CollectionID int64 `json:"collection_id,omitempty"`
	CoverItemID  int64 `json:"-"`
	// Compilation marks a 合辑 album (music web; filled by the
	// music handler, not persisted).
	Compilation bool `json:"compilation,omitempty"`
	// People/StreamInfo/Subtitles are batch-loaded for Emby DTOs
	// (schema v9) only when requested; never persisted on Item.
	People     []PersonCredit     `json:"people,omitempty"`
	StreamInfo *MediaStreamInfo   `json:"-"`
	Subtitles  []ExternalSubtitle `json:"-"`
	// versions holds every playable copy of a dual-root movie
	// (canonical first, self included), batch-loaded with the
	// streams for Emby MediaSources; nil for other types and
	// when streams were not requested.
	versions []Item
}

// VersionInfo is the detail page's 版本信息 block: resolution
// tier / video codec / audio codec / real size / container,
// derived from the probed media_streams row with filename-token
// fallback (same口径 as quality badges).
type VersionInfo struct {
	Resolution string `json:"resolution,omitempty"` // 4K/1440p/1080p/720p/480p
	Codec      string `json:"codec,omitempty"`      // video codec (hevc/h264/…)
	Audio      string `json:"audio,omitempty"`      // audio codec badge (DD+/DTS/…)
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	Container  string `json:"container,omitempty"`
}

func FillImageURLs(items []Item) {
	for i := range items {
		if items[i].Type == ItemBoxSet {
			// Cover art URLs are preset from the cover
			// member; the pseudo id (-collection) has no
			// poster endpoint of its own here.
			continue
		}
		if items[i].PosterPath != "" || items[i].SeriesID > 0 {
			items[i].PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", items[i].ID)
		}
		if items[i].BackdropPath != "" || items[i].SeriesID > 0 {
			items[i].BackdropURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=780", items[i].ID)
		}
	}
}

func (it *Item) Playable() bool {
	return it.Type == ItemMovie || it.Type == ItemEpisode ||
		it.Type == ItemVideo || it.Type == ItemAudio
}
func (it *Item) IsFolder() bool {
	return it.Type == ItemSeries || it.Type == ItemSeason ||
		it.Type == ItemFolder || it.Type == ItemAlbum ||
		it.Type == ItemAudiobook || it.Type == ItemBoxSet
}

// IsAudioFamily reports whether the item belongs to the
// music/audiobook tree (parent or leaf).
func (it *Item) IsAudioFamily() bool {
	return it.Type == ItemAlbum || it.Type == ItemAudiobook ||
		it.Type == ItemAudio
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
	// Chart refresh test seams (charts.go): douban endpoint /
	// HTTP client overrides, and disabling the background
	// auto-refresh the templates endpoint kicks.
	doubanBaseURL           string
	chartHTTP               *http.Client
	disableChartAutoRefresh bool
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
	// OnLoginSuccess, when set, fires after a successful
	// Emby AuthenticateByName (new-IP TG reminder, wired in
	// main). Must not block. Nil = no hook.
	OnLoginSuccess func(r *http.Request, u *store.User, surface string)
	loginMu        sync.Mutex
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
	// tplMu guards tplCache and doubles as the singleflight
	// gate for RuleTemplates (60s per-user hit-count cache;
	// the personal 高分未看 template makes counts per-user).
	// The loader holds the mutex across the parallel counts,
	// like libsMu/statsMu above.
	tplMu    sync.Mutex
	tplCache map[int64]tplCacheEntry
	// prefetchMu guards prefetchClaims (next-episode dedupe).
	prefetchMu     sync.Mutex
	prefetchClaims map[int64]time.Time
	// pbWarmMu guards pbWarmClaims (PlaybackInfo preheat
	// dedupe; separate from prefetchClaims so warming the
	// current item never suppresses its next-episode prefetch).
	pbWarmMu     sync.Mutex
	pbWarmClaims map[int64]time.Time
	// subMu guards subExists: external-subtitle path existence
	// cache for attachStreams (people.go). Detail/PlaybackInfo
	// attach subtitles on every play; without the cache each
	// attach stats every subtitle path, and most stored paths
	// point at cloud mounts that are not present locally.
	subMu     sync.Mutex
	subExists map[string]subExistEntry
	// coverMu guards coverCache (library mosaic picks, 45s
	// TTL like the stats cache) and doubles as its
	// singleflight gate; facetMu/facetCache do the same for
	// the Emby Genres/Years/Artists aggregations, whose
	// grouped scans over the whole library otherwise rerun
	// on every player library-screen open (B组 2026-12-25).
	coverMu    sync.Mutex
	coverCache map[int64]coverCacheEntry
	facetMu    sync.Mutex
	facetCache map[string]facetCacheEntry
	// artistMu guards artistCache, the shared music-artist
	// aggregation (artist_agg.go, D4) and doubles as its
	// singleflight gate.
	artistMu    sync.Mutex
	artistCache map[int64]artistAggEntry
}

type subExistEntry struct {
	exists  bool
	expires time.Time
}

const libStatsCacheTTL = 45 * time.Second

func (s *Service) invalidateLibStats() {
	s.libsMu.Lock()
	s.libsCache, s.libsCacheAt = nil, time.Time{}
	s.libsMu.Unlock()
	s.statsMu.Lock()
	s.statsCache, s.statsCacheAt = nil, time.Time{}
	s.statsMu.Unlock()
	// Scan finish also refreshes the artist aggregation (D4).
	s.InvalidateMusicArtists()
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
	case LibraryMovies, LibraryTVShows, LibraryHomeVideos, LibraryMixed,
		LibraryMusic, LibraryAudiobooks:
		return true
	}
	return false
}

// ErrLibraryNameExists: a library with the same (trimmed)
// name already exists. The admin API maps it to 409. There is
// deliberately no UNIQUE index on libraries.name: stock
// databases may already hold duplicate names (nothing ever
// prevented them, and the legacy import upserts by id), so a
// unique-index migration could fail and keep production from
// starting. The application check below, serialized by a
// per-name advisory lock, is the guard instead.
var ErrLibraryNameExists = errors.New("媒体库名称已存在，请换一个名称")

// rowQuerier is satisfied by both *pgxpool.Pool and pgx.Tx.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// lockLibraryName serializes create/rename for one library
// name inside tx, so the duplicate check-then-write cannot
// race a concurrent create of the same name (same pattern as
// RecordPlayStart's per-(user,item) lock).
func lockLibraryName(ctx context.Context, tx pgx.Tx, name string) error {
	_, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"library-name:"+name)
	return err
}

// libraryNameTaken reports whether another library already
// carries name (compared trimmed, so legacy rows stored with
// stray spaces still count). excludeID=0 checks all rows.
func libraryNameTaken(ctx context.Context, q rowQuerier, name string, excludeID int64) (bool, error) {
	var taken bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM libraries
		 WHERE btrim(name)=$1 AND id<>$2)`, name, excludeID).Scan(&taken)
	return taken, err
}

func (s *Service) CreateLibrary(ctx context.Context, name, typ string) (*Library, error) {
	return s.CreateLibraryWithRoot(ctx, name, typ, "")
}

// CreateLibraryWithRoot creates a library and, when root is
// non-empty, its first root in ONE transaction: a bad root or
// a duplicate name leaves no half-created empty library
// behind (the admin handler previously created the library,
// then added the root, and kept the library on root failure).
func (s *Service) CreateLibraryWithRoot(ctx context.Context, name, typ, root string) (*Library, error) {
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
	rootPath := ""
	if root != "" {
		var err error
		if rootPath, err = cleanRootPath(root); err != nil {
			return nil, err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockLibraryName(ctx, tx, name); err != nil {
		return nil, err
	}
	taken, err := libraryNameTaken(ctx, tx, name, 0)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, ErrLibraryNameExists
	}
	var lib Library
	if err := tx.QueryRow(ctx,
		`INSERT INTO libraries(name,type) VALUES($1,$2)
		 RETURNING id,name,type,created_at,updated_at`, name, typ).
		Scan(&lib.ID, &lib.Name, &lib.Type, &lib.CreatedAt, &lib.UpdatedAt); err != nil {
		return nil, err
	}
	if rootPath != "" {
		r, err := insertRoot(ctx, tx, lib.ID, rootPath)
		if err != nil {
			return nil, err
		}
		lib.Roots = []Root{*r}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.invalidateLibStats()
	return &lib, nil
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
       l.home_hidden,l.sort_order,
       COALESCE(c.n,0)
FROM libraries l
LEFT JOIN (SELECT library_id, SUM(n) AS n FROM (
             SELECT d.library_id, COUNT(*) AS n FROM (
               SELECT DISTINCT library_id, identity_key AS ikey
                FROM items
                WHERE type='movie' AND missing_rounds=0
                  AND identity_key<>'') d
              GROUP BY d.library_id
             UNION ALL
             SELECT library_id, COUNT(*) FROM items
              WHERE type='movie' AND identity_key=''
                AND missing_rounds=0 GROUP BY library_id
             UNION ALL
             SELECT library_id, COUNT(*) FROM items
              WHERE type='video' AND missing_rounds=0 GROUP BY library_id
             UNION ALL
             SELECT p.library_id, COUNT(*) FROM items p
              WHERE p.type IN ('album','audiobook') AND p.missing_rounds=0
                AND EXISTS (SELECT 1 FROM items c
                  WHERE c.parent_id=p.id AND c.type='audio'
                    AND c.missing_rounds=0)
              GROUP BY p.library_id
             UNION ALL
             SELECT library_id, COUNT(*) FROM items
              WHERE type='audio' AND parent_id IS NULL
                AND missing_rounds=0 GROUP BY library_id
             UNION ALL
             SELECT d.library_id, COUNT(*) FROM (
               SELECT DISTINCT library_id, identity_key AS ikey
                FROM items
                WHERE type='series' AND missing_rounds=0
                  AND identity_key<>'') d
              WHERE EXISTS (SELECT 1 FROM items e
                JOIN items g ON g.id=e.series_id
                WHERE e.type='episode' AND e.missing_rounds=0 AND g.type='series'
                  AND g.library_id=d.library_id
                  AND g.identity_key=d.ikey)
              GROUP BY d.library_id
             UNION ALL
             SELECT s.library_id, COUNT(*) FROM items s
              WHERE s.type='series' AND s.identity_key=''
                AND s.missing_rounds=0
                AND EXISTS (SELECT 1 FROM items e
                  WHERE e.series_id=s.id AND e.type='episode' AND e.missing_rounds=0)
              GROUP BY s.library_id
           ) x GROUP BY library_id) c ON c.library_id=l.id
ORDER BY l.sort_order, l.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var libs []Library
	for rows.Next() {
		var lib Library
		if err := rows.Scan(&lib.ID, &lib.Name, &lib.Type,
			&lib.CreatedAt, &lib.UpdatedAt, &lib.HomeHidden,
			&lib.SortOrder, &lib.ItemCount); err != nil {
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
		`SELECT id,name,type,created_at,updated_at,home_hidden,sort_order FROM libraries WHERE id=$1`, id).
		Scan(&lib.ID, &lib.Name, &lib.Type, &lib.CreatedAt, &lib.UpdatedAt,
			&lib.HomeHidden, &lib.SortOrder)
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

// cleanRootPath canonicalises a root path (trailing slash,
// //, ./) so root-prefix comparisons in the scanner cannot
// miss, and rejects empty/relative-dot paths.
func cleanRootPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path != "" {
		path = filepath.Clean(path)
	}
	if path == "" || path == "." {
		return "", fmt.Errorf("root path required")
	}
	return path, nil
}

// insertRoot inserts (or re-enables) one root row on q, which
// may be the pool or the create-library transaction.
func insertRoot(ctx context.Context, q rowQuerier, libraryID int64, path string) (*Root, error) {
	var root Root
	err := q.QueryRow(ctx,
		`INSERT INTO library_roots(library_id,path) VALUES($1,$2)
		 ON CONFLICT(library_id,path) DO UPDATE SET enabled=TRUE
		 RETURNING id,library_id,path,enabled,snapshot,last_scan_at,created_at`,
		libraryID, path).
		Scan(&root.ID, &root.LibraryID, &root.Path, &root.Enabled,
			&root.Snapshot, &root.LastScanAt, &root.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &root, nil
}

func (s *Service) AddRoot(ctx context.Context, libraryID int64, path string) (*Root, error) {
	path, err := cleanRootPath(path)
	if err != nil {
		return nil, err
	}
	root, err := insertRoot(ctx, s.pool, libraryID, path)
	if err == nil {
		s.invalidateLibStats()
	}
	return root, err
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
i.is_strm,i.file_size,i.runtime_ticks,i.community_rating,i.genres,i.countries,
` + artFallback("poster_path") + `,
` + artFallback("backdrop_path") + `,
i.match_confidence,i.locked_fields,
i.scrape_status,i.missing_rounds,i.added_at,i.updated_at,
cnt.child_count,cnt.episode_count,cnt.unplayed_count,
(CASE WHEN i.type='movie' AND i.identity_key<>''
  THEN COALESCE(gst.position_ticks,0) ELSE COALESCE(ps.position_ticks,0) END),
(CASE WHEN i.type='movie' AND i.identity_key<>''
  THEN COALESCE(gst.played,FALSE) ELSE COALESCE(ps.played,FALSE) END),
(CASE WHEN i.type='movie' AND i.identity_key<>''
  THEN COALESCE(gst.play_count,0) ELSE COALESCE(ps.play_count,0) END),
` + groupFavorite() + `,
(CASE WHEN i.type='movie' AND i.identity_key<>''
  THEN gst.last_played_at ELSE ps.last_played_at END),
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
LEFT JOIN items sr ON sr.id=i.series_id` + itemCountsLateral() + groupPlayStateLateral()
}

func scanItem(rows pgx.Rows) (*Item, error) {
	var it Item
	var genres, countries, locked []byte
	err := rows.Scan(&it.ID, &it.LibraryID, &it.RootID, &it.ParentID,
		&it.SeriesID, &it.Type, &it.Name, &it.SortName, &it.Overview,
		&it.Year, &it.TmdbID, &it.TmdbHint, &it.SeasonNo, &it.EpisodeNo,
		&it.Path, &it.SourcePath, &it.IsStrm, &it.FileSize,
		&it.RuntimeTicks, &it.CommunityRating, &genres, &countries, &it.PosterPath,
		&it.BackdropPath, &it.MatchConfidence, &locked, &it.ScrapeStatus,
		&it.MissingRounds, &it.AddedAt, &it.UpdatedAt, &it.ChildCount,
		&it.EpisodeCount, &it.UnplayedCount,
		&it.PositionTicks, &it.Played, &it.PlayCount, &it.Favorite,
		&it.LastPlayedAt, &it.SeriesName, &it.TmdbCollectionID, &it.TmdbCollectionName)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(genres, &it.Genres)
	_ = json.Unmarshal(countries, &it.Countries)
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
	// ExcludeTypes / ExcludeLibraryTypes drop item types /
	// owning-library types (8320 favorites hide the music
	// family, same口径 as watch history; 8360 unaffected).
	ExcludeTypes        []string
	ExcludeLibraryTypes []string
	Search              string
	// SearchTokenized （通用配置「启用分词搜索」): split Search
	// on whitespace; every token must match name/sort_name.
	// ListItems fills it from the search_tokenized setting.
	SearchTokenized bool
	UserID          int64
	Sort            string // added_desc|added_asc|name|year_desc|rating_desc|played_desc|episode
	Limit           int
	Offset          int
	// Cursor, when set, keyset-pages strictly after the cursor
	// row (see cursor.go) and Offset is ignored. Total still
	// counts the whole filtered set.
	Cursor string
	Resume bool // in progress, not played
	// IDs, when non-empty, restricts to these item ids.
	// ListItems fills it for Resume from play_states so the
	// list query drives off the handful of in-progress rows
	// instead of ranking the whole library (Resume 500s at
	// the client's 30s timeout, 2026-12-27 SenPlayer).
	IDs []int64
	// ExcludeResume drops in-progress items (IsResumable=false).
	ExcludeResume bool
	Played        *bool
	Favorite      bool
	// FavoriteFilter, when non-nil, overrides Favorite so
	// IsFavorite=false can ask for non-favorites (the bool
	// alone can only ask for favorites).
	FavoriteFilter *bool
	Genre          string
	// Genres matches any of the listed genres (Emby Genre/
	// Genres); Genre is the single-genre web form.
	Genres []string
	// Years matches any listed production year (Emby Years).
	Years []int
	// YearMin/YearMax bound the production year (8320 library
	// filter; year=0 unknown never passes a YearMax ceiling).
	YearMin int
	YearMax int
	// CountriesAny matches items.countries (ISO codes).
	CountriesAny []string
	// UnplayedOnly keeps titles with no played mark for
	// UserID (series-shell group aware, like Played=false but
	// composable with the other filters).
	UnplayedOnly bool
	// Artists matches audio tracks whose "歌手 - 歌名" name
	// prefix is any listed artist, and albums/audiobooks
	// containing such a track (Emby ArtistIds; facet Ids are
	// artist names, see emby_compat.go).
	Artists []string
	// PersonIDs matches items credited to any listed person,
	// including credits held by a merge-group sibling shell or
	// the series row of a season/episode (Emby PersonIds).
	PersonIDs []int64
	// SkipTotal skips the COUNT(*) (Latest/cover/search callers
	// discard total); returned total is then len(items).
	SkipTotal bool
	// Rule, when set, ANDs a rule-library spec (rule_libraries.go)
	// into the filter: rule types intersect with Types (both
	// i.type=ANY predicates apply), plus year/rating/genre/
	// path-keyword/library-id conditions. Rule conditions are
	// not copy-invariant (path/rating/year/genres differ per
	// merge copy), so a Rule disables the distinct-key count.
	Rule *RuleSpec
	// Compilation, when non-nil, filters music albums to
	// 合辑 (true) or non-合辑 (false); see CompilationSQL.
	Compilation *bool
	// SamplePct, when in (0,100) and Sort="random", renders a
	// TABLESAMPLE SYSTEM clause on the inner page query so a
	// shuffle pick does not ORDER BY random() over the whole
	// filtered set (B组 2026-12-25; same口径 as the music
	// TABLESAMPLE picks). ListItems sets and widens it; other
	// callers leave it 0.
	SamplePct float64
	// BoxSet shelf collapse (collapse.go): ExcludeBoxSetMembers
	// hides members of collapse collections from the item
	// sequence; InjectBoxSets merges one BoxSet card per
	// matching collection into the sequence (count and paging
	// cover the merged sequence). Shelf surfaces set both to
	// CollapseMarked (only collections.collapse_shelf sets
	// fold — the 上/下 two-part works); an Emby client asking
	// CollapseBoxSetItems=true, or explicitly listing BoxSet
	// among IncludeItemTypes, raises the respective side to
	// CollapseAll. Children/resume/explicit-id listings leave
	// both at CollapseNone so members stay reachable.
	ExcludeBoxSetMembers CollapseMode
	InjectBoxSets        CollapseMode
}

// CollapseMode selects which collections fold on a shelf list.
type CollapseMode int

const (
	CollapseNone CollapseMode = iota
	// CollapseMarked folds only collapse_shelf collections.
	CollapseMarked
	// CollapseAll folds every collection with at least two
	// live members (Emby CollapseBoxSetItems=true semantics).
	CollapseAll
)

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
	case "name_desc":
		return "lower(i.name) DESC, i.id DESC"
	case "year_desc":
		return "i.year DESC, lower(i.name) ASC, i.id ASC"
	case "year_asc":
		return "i.year ASC, lower(i.name) ASC, i.id ASC"
	case "rating_desc":
		return "i.community_rating DESC, i.added_at DESC, i.id DESC"
	case "rating_asc":
		return "i.community_rating ASC, i.added_at ASC, i.id ASC"
	case "played_desc":
		return "ps.last_played_at DESC NULLS LAST, i.added_at DESC, i.id DESC"
	case "played_asc":
		return "ps.last_played_at ASC NULLS LAST, i.added_at ASC, i.id ASC"
	case "playcount_desc":
		return "COALESCE(ps.play_count,0) DESC, i.added_at DESC, i.id DESC"
	case "playcount_asc":
		return "COALESCE(ps.play_count,0) ASC, i.added_at ASC, i.id ASC"
	case "runtime_desc":
		return "i.runtime_ticks DESC, i.id DESC"
	case "runtime_asc":
		return "i.runtime_ticks ASC, i.id ASC"
	case "episode":
		return "i.season_no ASC, i.episode_no ASC, i.id ASC"
	case "latest_desc":
		// Latest = newest activity: a series whose new episode
		// just landed (scanner touches updated_at) outranks a
		// series created later but untouched since.
		return "GREATEST(i.added_at, i.updated_at) DESC, i.id DESC"
	case "latest_asc":
		return "GREATEST(i.added_at, i.updated_at) ASC, i.id ASC"
	case "random":
		// Emby SortBy=Random reshuffles per request; pages of
		// one shuffle are not stable, matching Emby itself.
		return "random(), i.id"
	default: // added_desc
		return "i.added_at DESC, i.id DESC"
	}
}

// sortNeedsPlayState reports whether the ORDER BY references
// the ps (play_states) join, so the inner page selection must
// join it too.
func sortNeedsPlayState(sort string) bool {
	switch sort {
	case "played_desc", "played_asc", "playcount_desc", "playcount_asc":
		return true
	}
	return false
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
// listQueryParts is buildListQueries plus the pieces the
// BoxSet-collapse merge reuses: the pre-cursor WHERE (boxset
// scope matching) and the page WHERE/order with its argument
// prefix (narrow sort-key fetch, collapse.go).
type listQueryParts struct {
	countSQL, pageSQL string
	countArgs         []any
	pageArgs          []any
	whereSQL          string // pre-cursor WHERE, args = countArgs
	pageWhere         string // WHERE + keyset cursor predicate
	pageWhereArgs     []any  // pageArgs minus LIMIT/OFFSET
	order             string
}

func buildListQueries(f ItemFilter) (countSQL, pageSQL string, countArgs, pageArgs []any, err error) {
	parts, err := buildListQueryParts(f)
	if err != nil {
		return "", "", nil, nil, err
	}
	return parts.countSQL, parts.pageSQL, parts.countArgs, parts.pageArgs, nil
}

func buildListQueryParts(f ItemFilter) (listQueryParts, error) {
	var countSQL, pageSQL string
	var countArgs []any
	// Empty series shells (dual-root duplicates whose episodes
	// hang under the sibling series) never surface in lists.
	where := []string{"i.missing_rounds=0",
		"(i.type <> 'series' OR EXISTS (SELECT 1 FROM items e WHERE e.series_id=i.id AND e.type='episode' AND e.missing_rounds=0))",
		// Parent-less empty season shells (4 in 国漫） belong
		// to no series; recursive season queries surfaced
		// them as stray 第 1 季 cards with a 0 badge.
		// Orphan seasons WITH episodes still present via
		// the ParentId union branch below.
		"(i.type <> 'season' OR i.parent_id IS NOT NULL OR EXISTS (SELECT 1 FROM items e WHERE e.parent_id=i.id AND e.type='episode' AND e.missing_rounds=0))",
		// Album/audiobook parents whose tracks all went
		// missing never surface as empty cards (same rule
		// as empty series shells above).
		"(i.type NOT IN ('album','audiobook') OR EXISTS (SELECT 1 FROM items c WHERE c.parent_id=i.id AND c.type='audio' AND c.missing_rounds=0))"}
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
	// predicate of row types this query can return. A rule
	// narrows the returnable types just like Types does (the
	// two intersect in SQL below).
	mayType := func(t string) bool {
		if len(f.Types) > 0 && !containsString(f.Types, t) {
			return false
		}
		if containsString(f.ExcludeTypes, t) {
			return false
		}
		if f.Rule != nil && !containsString(f.Rule.effectiveTypes(), t) {
			return false
		}
		return true
	}
	if mayType(ItemSeries) || mayType(ItemMovie) {
		where = append(where, canonicalShellPred("i"))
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
	// Shell state filters are group-aware: a favorite / played
	// mark on any series/movie shell applies to the canonical
	// one (the played copy may be the folded sibling).
	groupState := func(col string) string {
		return "(EXISTS (SELECT 1 FROM play_states psf WHERE psf.item_id=i.id" +
			" AND psf.user_id=$1 AND psf." + col + ")" +
			" OR (i.type IN ('series','movie') AND i.identity_key<>'' AND EXISTS (" +
			"SELECT 1 FROM items g JOIN play_states psf ON psf.item_id=g.id" +
			" AND psf.user_id=$1 AND psf." + col +
			" WHERE g.type=i.type AND " + identityGroupMatch("i", "g") + ")))"
	}
	if f.ExcludeBoxSetMembers != CollapseNone {
		// Shelf collapse: members of a folding collection
		// leave the item sequence; ListItems merges the
		// BoxSet card back in (collapse.go). Count and page
		// share the predicate via both().
		both(collapseMemberExclusionSQL(f.ExcludeBoxSetMembers))
	}
	if len(f.IDs) > 0 {
		add("i.id = ANY($%d)", f.IDs)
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
					WHERE p.type='series' AND g.type='series'
					AND `+identityGroupMatch("p", "g")+`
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
						WHERE p.type='series' AND g.type='series'
						AND `+identityGroupMatch("p", "g")+`
						UNION SELECT $%d)))
				OR (i.type='episode'
					AND i.season_no = (SELECT season_no FROM items WHERE id=$%d AND type='season')
					AND i.series_id IN (
						SELECT g.id FROM items g
						JOIN items p ON p.id=$%d
						JOIN items ps ON ps.id=p.parent_id
						WHERE p.type='season' AND g.type='series'
						AND `+identityGroupMatch("ps", "g")+`))
				OR ($%d AND i.type='episode' AND i.series_id IN (
					SELECT g.id FROM items g JOIN items p ON p.id=$%d
					WHERE p.type='series' AND g.type='series'
					AND `+identityGroupMatch("p", "g")+`
					UNION SELECT $%d)))`, n, n, n, n, n, n, n+1, n, n))
		}
	}
	if f.SeriesID > 0 {
		// Episodes of any shell = union across the group.
		args = append(args, f.SeriesID)
		n := len(args)
		both(fmt.Sprintf(`i.series_id IN (
			SELECT g.id FROM items g JOIN items p ON p.id=$%d
			WHERE p.type='series' AND g.type='series'
			AND `+identityGroupMatch("p", "g")+`
			UNION SELECT $%d)`, n, n))
	}
	if f.SeasonSet {
		add("i.season_no=$%d", f.SeasonNo)
	}
	if len(f.Types) > 0 {
		add("i.type = ANY($%d)", f.Types)
	}
	if len(f.ExcludeTypes) > 0 {
		add("i.type <> ALL($%d)", f.ExcludeTypes)
	}
	if len(f.ExcludeLibraryTypes) > 0 {
		add("i.library_id NOT IN (SELECT id FROM libraries"+
			" WHERE type = ANY($%d))", f.ExcludeLibraryTypes)
	}
	if f.Search != "" {
		// Escape LIKE wildcards so %/_ in titles search literally;
		// match sort_name too (pinyin/alias titles). Tokenized
		// search （启用分词搜索） ANDs one such predicate per
		// whitespace-separated token.
		terms := []string{f.Search}
		if f.SearchTokenized {
			if toks := strings.Fields(f.Search); len(toks) > 1 {
				terms = toks
			}
		}
		escaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		for _, term := range terms {
			args = append(args, escaper.Replace(term))
			both(fmt.Sprintf(
				"(i.name ILIKE '%%' || $%d || '%%' ESCAPE '\\' OR i.sort_name ILIKE '%%' || $%d || '%%' ESCAPE '\\')",
				len(args), len(args)))
		}
		// Non-ASCII (CJK) terms: trigram index cannot help below 3
		// chars; pre-filter by per-character GIN containment.
		if chars, ok := cjkChars(f.Search); ok {
			add("i.name_chars @> string_to_array($%d, ',')",
				strings.Join(chars, ","))
		}
	}
	genres := f.Genres
	if len(genres) == 0 && f.Genre != "" {
		genres = []string{f.Genre}
	}
	if len(genres) > 0 {
		// jsonb ?| is exists-any: Emby Genre=a,b means either.
		add("i.genres ?| $%d::text[]", genres)
	}
	if len(f.Years) > 0 {
		add("i.year = ANY($%d)", f.Years)
	}
	if len(f.Artists) > 0 {
		// Track rows match on their own name prefix; album
		// rows match when any contained track does.
		add(`((i.type='audio' AND split_part(i.name,' - ',1) = ANY($%[1]d::text[]))
			OR EXISTS (SELECT 1 FROM items t WHERE t.parent_id=i.id
			  AND t.type='audio' AND t.missing_rounds=0
			  AND split_part(t.name,' - ',1) = ANY($%[1]d::text[])))`, f.Artists)
	}
	if f.YearMin > 0 {
		add("i.year >= $%d", f.YearMin)
	}
	if f.YearMax > 0 {
		add("(i.year > 0 AND i.year <= $%d)", f.YearMax)
	}
	if len(f.CountriesAny) > 0 {
		// "OTHER" is the library-page 地区「其他」 pseudo-code:
		// a known country outside the listed chips. It is a
		// filter-only value, never a stored rule code.
		var codes []string
		other := false
		for _, c := range f.CountriesAny {
			if c == "OTHER" {
				other = true
			} else {
				codes = append(codes, c)
			}
		}
		switch {
		case other && len(codes) == 0:
			both("(jsonb_array_length(i.countries) > 0 AND NOT (i.countries ?| ARRAY['CN','HK','TW','US','JP','KR']))")
		case other:
			add("(i.countries ?| $%d::text[] OR (jsonb_array_length(i.countries) > 0 AND NOT (i.countries ?| ARRAY['CN','HK','TW','US','JP','KR'])))", codes)
		default:
			add("i.countries ?| $%d::text[]", codes)
		}
	}
	if f.UnplayedOnly {
		both("NOT " + groupState("played"))
	}
	if f.Compilation != nil {
		if *f.Compilation {
			both(CompilationSQL())
		} else {
			both("NOT " + CompilationSQL())
		}
	}
	if f.Rule != nil {
		// Rule-library spec (rule_libraries.go). The rule type
		// predicate ANDs with f.Types above, which is exactly
		// the intersection semantics Emby ParentId=rule-{id} +
		// IncludeItemTypes needs (empty intersection -> no rows,
		// never an unfiltered list). Empty rule Types means all
		// eligible top-level types (effectiveTypes), so a
		// year/rating-only rule cannot surface episodes/tracks.
		r := f.Rule
		add("i.type = ANY($%d)", r.effectiveTypes())
		if r.YearMin > 0 {
			add("i.year >= $%d", r.YearMin)
		}
		if r.YearMax > 0 {
			// year=0 is "unknown", not year zero: it must not
			// slip under a year_max ceiling.
			add("(i.year > 0 AND i.year <= $%d)", r.YearMax)
		}
		if r.RatingMin > 0 {
			add("i.community_rating >= $%d", r.RatingMin)
		}
		if len(r.GenresAny) > 0 {
			add("i.genres ?| $%d::text[]", r.GenresAny)
		}
		if len(r.GenresExcludeAny) > 0 {
			add("NOT (i.genres ?| $%d::text[])", r.GenresExcludeAny)
		}
		if len(r.LibraryIDs) > 0 {
			add("i.library_id = ANY($%d)", r.LibraryIDs)
		}
		if len(r.CountriesAny) > 0 {
			add("i.countries ?| $%d::text[]", r.CountriesAny)
		}
		if r.ResolutionMin > 0 {
			both(resolutionCond(r.ResolutionMin))
		}
		if r.HDROnly {
			both(hdrCond())
		}
		if r.UnplayedOnly {
			both("NOT " + groupState("played"))
		}
		if r.Chart != "" {
			add("EXISTS (SELECT 1 FROM chart_memberships cm "+
				"WHERE cm.item_id=i.id AND cm.chart=$%d)", r.Chart)
		}
		// Path keywords: substring match on the library path
		// or the cloud source path (items have no origin
		// field; 「国产剧」-style rules key off folder names).
		// LIKE wildcards in the keyword match literally.
		escaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		pathCond := func(term string) string {
			args = append(args, escaper.Replace(term))
			n := len(args)
			return fmt.Sprintf(
				"(i.path ILIKE '%%' || $%d || '%%' ESCAPE '\\'"+
					" OR i.source_path ILIKE '%%' || $%d || '%%' ESCAPE '\\')",
				n, n)
		}
		if len(r.PathContainsAny) > 0 {
			conds := make([]string, 0, len(r.PathContainsAny))
			for _, term := range r.PathContainsAny {
				conds = append(conds, pathCond(term))
			}
			both("(" + strings.Join(conds, " OR ") + ")")
		}
		for _, term := range r.PathContainsAll {
			both(pathCond(term))
		}
		if len(r.PathExcludesAny) > 0 {
			conds := make([]string, 0, len(r.PathExcludesAny))
			for _, term := range r.PathExcludesAny {
				conds = append(conds, pathCond(term))
			}
			both("NOT (" + strings.Join(conds, " OR ") + ")")
		}
	}
	if len(f.PersonIDs) > 0 {
		// Credit may sit on the item itself, its season/series
		// row, or a merge-group sibling shell (canonical
		// presentation must still match PersonIds).
		args = append(args, f.PersonIDs)
		n := len(args)
		both(fmt.Sprintf(`EXISTS (SELECT 1 FROM item_people l
			JOIN items o ON o.id=l.item_id
			WHERE l.person_id = ANY($%d) AND (
				o.id=i.id OR o.id=i.parent_id OR o.id=i.series_id
				OR (o.type IN ('series','movie')
					AND o.identity_key<>''
					AND o.library_id=i.library_id AND (
						(i.type=o.type AND i.identity_key=o.identity_key)
						OR EXISTS (SELECT 1 FROM items sr
							WHERE sr.id=i.series_id AND sr.type='series'
							AND o.type='series'
							AND `+identityGroupMatch("sr", "o")+`)))))`, n))
	}
	// Play-state filters as EXISTS so the partial indexes
	// (favorite/played/resume) drive the plan; COALESCE(ps.x)
	// over a LEFT JOIN scanned every item (74-102ms on NAS).
	// Resume is group-aware for movies: the in-progress copy
	// may be the folded sibling, and the canonical card (with
	// the aggregated position, groupPlayStateLateral) is the
	// one continue-watching must show.
	resumeCond := "EXISTS (SELECT 1 FROM play_states psf" +
		" JOIN items g ON g.id=psf.item_id" +
		" WHERE psf.user_id=$1 AND psf.position_ticks > 0 AND NOT psf.played" +
		" AND (g.id=i.id OR (i.type='movie'" +
		" AND i.identity_key<>'' AND g.type='movie' AND " +
		identityGroupMatch("i", "g") + ")))"
	if f.Resume {
		both(resumeCond)
	}
	if f.ExcludeResume {
		both("NOT " + resumeCond)
	}
	if f.Played != nil {
		if *f.Played {
			both(groupState("played"))
		} else {
			both("NOT " + groupState("played"))
		}
	}
	if f.FavoriteFilter != nil {
		if *f.FavoriteFilter {
			both(groupState("favorite"))
		} else {
			both("NOT " + groupState("favorite"))
		}
	} else if f.Favorite {
		both(groupState("favorite"))
	}
	whereSQL := strings.Join(where, " AND ")
	order := listOrder(f.Sort)
	if f.Resume && f.Sort == "played_desc" && f.Cursor == "" {
		// Sort by the in-progress copy's last-played, not the
		// presented copy's: a canonical movie card whose
		// sibling holds the position sorted NULLS LAST.
		order = `(SELECT MAX(pso.last_played_at) FROM play_states pso
			JOIN items g ON g.id=pso.item_id
			WHERE pso.user_id=$1 AND pso.position_ticks>0 AND NOT pso.played
			AND (g.id=i.id OR (i.type='movie' AND i.identity_key<>''
				AND g.type='movie' AND ` + identityGroupMatch("i", "g") + `)))
			DESC NULLS LAST, i.added_at DESC, i.id DESC`
	}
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
	//   - Search/Genre/Years/PersonIDs: a non-canonical copy
	//     can match while the presented copy does not (names,
	//     genres, years and credits differ per shell), so
	//     any-copy counting would overcount;
	//   - Resume/Played/Favorite: state lives on copies, and
	//     dedupe rank (in-progress > played) means any-copy
	//     state does not decide the presented row's state.
	// Library/Series/Season/Type filters are copy-invariant
	// (merge groups share library, season and episode
	// numbers) and stay eligible.
	//   - Rule: path keywords, rating, year and genres all
	//     differ per copy, so a non-canonical copy can match
	//     the rule while the presented copy does not; rule
	//     lists keep the predicate count.
	distinctCount := f.ParentID == nil && f.Search == "" &&
		f.Genre == "" && len(f.Genres) == 0 && len(f.Years) == 0 &&
		f.YearMin == 0 && f.YearMax == 0 && len(f.CountriesAny) == 0 &&
		!f.UnplayedOnly &&
		len(f.PersonIDs) == 0 && !f.Resume && !f.ExcludeResume && f.Played == nil &&
		!f.Favorite && f.FavoriteFilter == nil && f.Rule == nil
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
		if !f.Resume && !f.ExcludeResume && f.Played == nil && !f.Favorite &&
			f.FavoriteFilter == nil && !f.UnplayedOnly &&
			(f.Rule == nil || !f.Rule.UnplayedOnly) {
			countWhere += " AND $1::bigint >= 0"
		}
		countSQL = "SELECT COUNT(*) FROM items i WHERE " + countWhere
	}

	pageWhere := whereSQL
	offset := f.Offset
	if f.Cursor != "" {
		if !cursorSortSupported(f.Sort) {
			return listQueryParts{},
				fmt.Errorf("cursor not supported for sort %q", f.Sort)
		}
		cur, cerr := decodeCursor(f.Cursor, f.Sort)
		if cerr != nil {
			return listQueryParts{}, cerr
		}
		addArg := func(v any) string {
			args = append(args, v)
			return fmt.Sprintf("$%d", len(args))
		}
		pageWhere += " AND " + cur.keysetCond(f.Sort, addArg)
		offset = 0
	}

	// Inner page selection joins play_states only when the order
	// needs it (played/playcount sorts); every other sort pages
	// over items alone, index-only where a covering index matches.
	innerJoin := ""
	if sortNeedsPlayState(f.Sort) {
		innerJoin = " LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$1"
	}
	args = append(args, f.Limit, offset)
	outerJoins := strings.ReplaceAll(
		strings.TrimPrefix(itemJoins(), "\nFROM items i"),
		"$USER", "$1")
	sample := ""
	if f.Sort == "random" && f.SamplePct > 0 && f.SamplePct < 100 {
		// Server-computed float, never user input.
		sample = fmt.Sprintf(" TABLESAMPLE SYSTEM (%.4f)", f.SamplePct)
	}
	pageSQL = fmt.Sprintf(
		"SELECT %s FROM (SELECT i.id FROM items i%s%s WHERE %s ORDER BY %s LIMIT $%d OFFSET $%d) pg"+
			" JOIN items i ON i.id=pg.id%s"+
			" ORDER BY %s",
		strings.ReplaceAll(itemCols(), "$USER", "$1"),
		sample, innerJoin, pageWhere, order, len(args)-1, len(args),
		outerJoins, order)
	return listQueryParts{
		countSQL: countSQL, pageSQL: pageSQL,
		countArgs: countArgs, pageArgs: args,
		whereSQL: whereSQL, pageWhere: pageWhere,
		pageWhereArgs: args[:len(args)-2], order: order,
	}, nil
}

func (s *Service) ListItems(ctx context.Context, f ItemFilter) ([]Item, int, error) {
	if f.Search != "" && !f.SearchTokenized && s.settings != nil {
		if v, err := s.settings.Get(ctx, "search_tokenized", "0"); err == nil {
			f.SearchTokenized = boolx.Parse(v, false)
		}
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	if f.Limit > 1000 {
		f.Limit = 1000
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	if f.Resume && len(f.IDs) == 0 {
		// Drive Resume off play_states (tens of rows): the
		// in-progress items plus their movie merge-group
		// siblings (the canonical card may be the sibling,
		// resumeCond). Without this the dedupe predicates
		// ranked every episode/movie in the library and
		// SenPlayer's continue-watching timed out at 30s
		// into a 500 (2026-12-27).
		ids, err := s.resumeCandidateIDs(ctx, f.UserID)
		if err != nil {
			return nil, 0, err
		}
		if len(ids) == 0 {
			return []Item{}, 0, nil
		}
		f.IDs = ids
	}
	if f.InjectBoxSets != CollapseNone || f.ExcludeBoxSetMembers != CollapseNone {
		if !collapseEligible(f) {
			// Children/resume/type-restricted listings keep
			// members individually reachable; hiding them
			// without a BoxSet card would lose the works.
			f.InjectBoxSets = CollapseNone
			f.ExcludeBoxSetMembers = CollapseNone
		} else if f.InjectBoxSets != CollapseNone {
			return s.listItemsCollapsed(ctx, f)
		}
	}
	countSQL, _, countArgs, _, err := buildListQueries(f)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if !f.SkipTotal {
		if err := s.pool.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	// Random picks sample pages instead of sorting the whole
	// filtered set by random() (B组 2026-12-25): the sample
	// percentage targets ~30x the wanted rows after filtering
	// (page sampling clusters by library/scan order, so
	// over-sample), widening x4 and finally falling back to
	// the full shuffle when a sample cannot fill the page.
	// Only for a first page of a large set; deep OFFSET pages
	// of a shuffle are meaningless anyway and keep the old
	// full-sort path, as do small sets.
	want := f.Limit + f.Offset
	samplePct := 100.0
	if f.Sort == "random" && f.Cursor == "" && f.Offset == 0 &&
		!f.SkipTotal && total > 5000 && want*10 < total {
		samplePct = randomSamplePct(total, want)
	}
	var items []Item
	for {
		f.SamplePct = samplePct
		_, pageSQL, _, pageArgs, err := buildListQueries(f)
		if err != nil {
			return nil, 0, err
		}
		items, err = s.queryItems(ctx, pageSQL, pageArgs)
		if err != nil {
			return nil, 0, err
		}
		if samplePct >= 100 || len(items) >= min(f.Limit, total) {
			break
		}
		samplePct = min(samplePct*4, 100)
	}
	if f.SkipTotal {
		total = len(items)
	}
	s.canonicalizePresentation(ctx, items)
	return items, total, nil
}

// resumeCandidateIDs returns the item ids a Resume list can
// possibly present: in-progress rows for the user, plus movie
// merge-group siblings of in-progress movies.
func (s *Service) resumeCandidateIDs(ctx context.Context, userID int64) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `
SELECT ps.item_id FROM play_states ps
WHERE ps.user_id=$1 AND ps.position_ticks>0 AND NOT ps.played
UNION
SELECT g.id FROM play_states ps
JOIN items m ON m.id=ps.item_id AND m.type='movie'
  AND m.identity_key<>'' AND m.missing_rounds=0
JOIN items g ON g.type='movie' AND g.missing_rounds=0
  AND `+identityGroupMatch("m", "g")+`
WHERE ps.user_id=$1 AND ps.position_ticks>0 AND NOT ps.played`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// randomSamplePct picks a TABLESAMPLE SYSTEM percentage
// expected to yield ~30x the wanted rows after filtering,
// clamped to [0.05, 100] (same口径 as mediaweb.samplePct).
func randomSamplePct(count, want int) float64 {
	if count <= 0 || want <= 0 {
		return 100
	}
	pct := float64(want*30) / float64(count) * 100
	if pct < 0.05 {
		pct = 0.05
	}
	if pct > 100 {
		pct = 100
	}
	return pct
}

// queryItems runs one page query and scans every row.
func (s *Service) queryItems(ctx context.Context, pageSQL string, pageArgs []any) ([]Item, error) {
	rows, err := s.pool.Query(ctx, pageSQL, pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// CountItems runs only the COUNT half of ListItems. Callers
// that need just the total (rule-library / template hit
// counts) must not pay for the discarded Limit-1 page query:
// its added_at-ordered index scan tests the full predicate
// per candidate until the first match, which for a sparse
// rule (国内最新热映： 1 hit in the whole library) walks
// nearly every item, and for quality rules re-runs the
// stream/regex probes the count already paid for.
func (s *Service) CountItems(ctx context.Context, f ItemFilter) (int, error) {
	if (f.InjectBoxSets != CollapseNone ||
		f.ExcludeBoxSetMembers != CollapseNone) && !collapseEligible(f) {
		f.InjectBoxSets = CollapseNone
		f.ExcludeBoxSetMembers = CollapseNone
	}
	countSQL, _, countArgs, _, err := buildListQueries(f)
	if err != nil {
		return 0, err
	}
	var total int
	if err := s.pool.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return 0, err
	}
	if f.InjectBoxSets != CollapseNone {
		boxes, err := s.collapsedBoxSets(ctx, f, f.InjectBoxSets)
		if err != nil {
			return 0, err
		}
		total += len(boxes)
	}
	return total, nil
}

// TopLevelSearchIDs returns every top-level name/sort_name match
// id for q in list order (8320 search dedupes pinyin matches
// against the FULL name set, not just the current page, so
// totals and pages never double-count). Shelf collapse applies:
// a marked set's parts fold into its negative pseudo id, so the
// count is the merged shelf count the search page presents.
func (s *Service) TopLevelSearchIDs(ctx context.Context, q string, userID int64) ([]int64, error) {
	zero := int64(0)
	f := ItemFilter{ParentID: &zero, Search: q, Sort: "added_desc",
		Limit: 100000, UserID: userID,
		Types: []string{ItemMovie, ItemSeries, ItemVideo,
			ItemAlbum, ItemAudiobook, ItemAudio},
		ExcludeBoxSetMembers: CollapseMarked,
		InjectBoxSets:        CollapseMarked}
	if f.Search != "" && s.settings != nil {
		if v, err := s.settings.Get(ctx, "search_tokenized", "0"); err == nil {
			f.SearchTokenized = boolx.Parse(v, false)
		}
	}
	merged, _, err := s.mergedShelfKeys(ctx, f)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(merged))
	for _, k := range merged {
		ids = append(ids, k.id)
	}
	return ids, nil
}

// GetItemsByIDs fetches many items in one query, preserving input
// order and skipping missing ids (Emby Ids / NextUp batches).
// Duplicate ids collapse to their first occurrence: Ids=5,5,5
// used to return the same DTO three times.
func (s *Service) GetItemsByIDs(ctx context.Context, ids []int64, userID int64) ([]Item, error) {
	seen := make(map[int64]bool, len(ids))
	uniq := ids[:0:0]
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	ids = uniq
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
	// Detail canonicalization (identity invariant): opening a
	// small same-identity shell （遮天 2集错壳） presents the
	// canonical shell — same metadata/art/counts as hero and
	// shelves — instead of the small shell's own wrong art.
	// Episodes resolve to themselves; a folded movie copy
	// resolves to the canonical shell (its detail MediaSources
	// still offer every copy). Internal scrape paths use
	// getItemAny and are unaffected.
	if canon := s.canonicalShellID(ctx, id); canon != id {
		if it, err := s.getItem(ctx, canon, userID, false); err == nil {
			return it, nil
		}
	}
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
		// A5: never cache a partial result (a failed
		// sub-count used to read as a silent 0 on the
		// dashboard for the whole TTL). Serve the last
		// good cache when one exists; otherwise surface
		// the error so callers can say "unavailable".
		s.log.Warn("stats query failed", "err", err)
		if s.statsCache != nil {
			cp := make(map[string]int, len(s.statsCache))
			for k, v := range s.statsCache {
				cp[k] = v
			}
			return cp, nil
		}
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
		 WHERE type IN ('video','folder','album','audiobook','audio')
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
	// Movie/series/season/episode totals over the merged
	// presentation (merge.go): distinct-key counting instead
	// of the dedupe predicates — those rank every candidate
	// pair and cost seconds here.
	// Movie total: distinct
	// (library, identity) groups plus identity-less copies —
	// the same口径 the shelf/list presents, so /Items/Counts
	// MovieCount matches what the player can actually open.
	var n int
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM (
	SELECT DISTINCT m.library_id, `+identityKeyExpr("m")+` AS ikey
	FROM items m
	WHERE m.type='movie' AND m.missing_rounds=0
	  AND m.identity_key<>''
	UNION ALL
	SELECT DISTINCT 0, m.id::text
	FROM items m
	WHERE m.type='movie' AND m.identity_key=''
	  AND m.missing_rounds=0) d`).Scan(&n); err != nil {
		return nil, err
	} else {
		out[ItemMovie] = n
	}
	// Series: distinct (library, identity) groups holding at
	// least one live episode, plus identity-less shells with
	// episodes (empty shells never surface, matching list
	// presentation).
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM (
	SELECT DISTINCT s.library_id, `+identityKeyExpr("s")+` AS ikey
	FROM items s
	WHERE s.type='series' AND s.missing_rounds=0
	  AND s.identity_key<>''
	  AND EXISTS (SELECT 1 FROM items e
	    JOIN items g ON g.id=e.series_id
	    WHERE e.type='episode' AND e.missing_rounds=0
	      AND g.type='series'
	      AND `+identityGroupMatch("s", "g")+`)
	UNION ALL
	SELECT DISTINCT 0, s.id::text
	FROM items s
	WHERE s.type='series' AND s.identity_key=''
	  AND s.missing_rounds=0
	  AND EXISTS (SELECT 1 FROM items e
	    WHERE e.series_id=s.id AND e.type='episode'
	      AND e.missing_rounds=0)) d`).Scan(&n); err != nil {
		return nil, err
	} else {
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
WHERE i.type='season' AND i.missing_rounds=0
  AND (par.type='series' OR EXISTS (SELECT 1 FROM items e
       WHERE e.parent_id=i.id AND e.type='episode'
         AND e.missing_rounds=0))) d`).Scan(&n); err != nil {
		return nil, err
	} else {
		out[ItemSeason] = n
	}
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM (
	SELECT DISTINCT
		CASE WHEN `+identityKeyExpr("s")+` <> '' THEN s.library_id ELSE 0 END,
		CASE WHEN `+identityKeyExpr("s")+` <> '' THEN `+identityKeyExpr("s")+`
			ELSE COALESCE(e.series_id,-e.id)::text END,
		e.season_no, e.episode_no,
		CASE WHEN e.episode_no>0 THEN 0 ELSE e.id END
	FROM items e LEFT JOIN items s ON s.id=e.series_id
	WHERE e.type='episode' AND e.missing_rounds=0) d`).Scan(&n); err == nil {
		out[ItemEpisode] = n
	} else {
		// Never advertise EpisodeCount=0 (SenPlayer home
		// stats) on a distinct-count failure: log + raw count.
		// If the raw count also fails, propagate (A5) instead
		// of caching a missing episode total as 0.
		s.log.Warn("episode distinct count failed", "err", err)
		if err := s.pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM items WHERE type='episode' AND missing_rounds=0`).Scan(&n); err != nil {
			return nil, err
		}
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

// DeleteRoot removes one root of the given library. The library
// id is part of the predicate: a root id belonging to another
// library must not be deletable through this library's path.
func (s *Service) DeleteRoot(ctx context.Context, libraryID, rootID int64) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM library_roots WHERE id=$1 AND library_id=$2`,
		rootID, libraryID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err == nil {
		s.invalidateLibStats()
	}
	return err
}

// LibraryUpdate is the PUT /api/libraries/{id} payload: nil
// fields keep their current values.
type LibraryUpdate struct {
	Name       *string
	Type       *string
	HomeHidden *bool
	SortOrder  *int
}

func (s *Service) UpdateLibrary(ctx context.Context, id int64, name, typ *string) (*Library, error) {
	return s.UpdateLibraryFields(ctx, id, LibraryUpdate{Name: name, Type: typ})
}

func (s *Service) UpdateLibraryFields(ctx context.Context, id int64, upd LibraryUpdate) (*Library, error) {
	name, typ := upd.Name, upd.Type
	lib, err := s.GetLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	renamed := false
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return nil, fmt.Errorf("library name required")
		}
		// Only an actual rename is duplicate-checked: a stock
		// database may already hold two libraries with this
		// name, and re-saving one of them (or changing only
		// its type) must not start failing.
		renamed = trimmed != lib.Name
		lib.Name = trimmed
	}
	if typ != nil {
		if !validLibraryType(*typ) {
			return nil, fmt.Errorf("invalid library type %q", *typ)
		}
		lib.Type = *typ
	}
	if upd.HomeHidden != nil {
		lib.HomeHidden = *upd.HomeHidden
	}
	if upd.SortOrder != nil {
		if *upd.SortOrder < -10000 || *upd.SortOrder > 10000 {
			return nil, fmt.Errorf("sort_order 需在 ±10000 之间")
		}
		lib.SortOrder = *upd.SortOrder
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if renamed {
		// Same per-name lock as CreateLibraryWithRoot, so a
		// rename cannot race a create of the target name.
		if err := lockLibraryName(ctx, tx, lib.Name); err != nil {
			return nil, err
		}
		taken, err := libraryNameTaken(ctx, tx, lib.Name, id)
		if err != nil {
			return nil, err
		}
		if taken {
			return nil, ErrLibraryNameExists
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE libraries SET name=$2, type=$3, home_hidden=$4,
		   sort_order=$5, updated_at=now() WHERE id=$1`,
		id, lib.Name, lib.Type, lib.HomeHidden, lib.SortOrder); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.invalidateLibStats()
	return s.GetLibrary(ctx, id)
}
