package mediaserver

import (
	"context"
	"errors"
	"github.com/cpx8906115/Tesee/core/logx"
	"strconv"
	"sync"
	"time"
)

// MusicSettings is the 8360 音乐设置 page config (2026-12-22
// 用户: 音乐库设置界面 + 手动刮削 + 设置完善). All keys
// live in the shared settings table; defaults preserve
// pre-settings behaviour.
type MusicSettings struct {
	ScrapeEnabled     bool   `json:"scrape_enabled"`
	BatchPerMinute    int    `json:"batch_per_minute"`
	DomesticEnabled   bool   `json:"domestic_enabled"`
	ForeignEnabled    bool   `json:"foreign_enabled"`
	LyricsPrefetch    bool   `json:"lyrics_prefetch_enabled"`
	AvatarEnabled     bool   `json:"avatar_enabled"`
	SourcePriority    string `json:"source_priority"` // domestic_first|foreign_first
	LyricsSource      string `json:"lyrics_source"`   // domestic_first|lrclib_first|domestic_only|lrclib_only
	CompilationScrape bool   `json:"compilation_scrape_enabled"`
	NeteaseEnabled    bool   `json:"netease_enabled"`
	QQEnabled         bool   `json:"qq_enabled"`
	KugouEnabled      bool   `json:"kugou_enabled"`
	ItunesEnabled     bool   `json:"itunes_enabled"`
	DeezerEnabled     bool   `json:"deezer_enabled"`
	MusicBrainzOn     bool   `json:"musicbrainz_enabled"`
}

// DefaultMusicSettings is the all-on domestic-first config,
// used by package-level helpers without a Service.
func DefaultMusicSettings() MusicSettings {
	return MusicSettings{
		ScrapeEnabled: true, BatchPerMinute: 90,
		DomesticEnabled: true, ForeignEnabled: true,
		LyricsPrefetch: true, AvatarEnabled: true,
		SourcePriority: "domestic_first", LyricsSource: "domestic_first",
		CompilationScrape: true,
		NeteaseEnabled:    true, QQEnabled: true, KugouEnabled: true,
		ItunesEnabled: true, DeezerEnabled: true, MusicBrainzOn: true,
	}
}

func (s *Service) musicBool(ctx context.Context, key string) bool {
	v, _ := s.settings.Get(ctx, key, "1")
	return v != "0"
}

func (s *Service) MusicSettings(ctx context.Context) MusicSettings {
	cfg := DefaultMusicSettings()
	cfg.ScrapeEnabled = s.musicBool(ctx, "media_music_scrape_enabled")
	cfg.DomesticEnabled = s.musicBool(ctx, "music_scrape_domestic_enabled")
	cfg.ForeignEnabled = s.musicBool(ctx, "music_scrape_foreign_enabled")
	cfg.LyricsPrefetch = s.musicBool(ctx, "music_lyrics_prefetch_enabled")
	cfg.AvatarEnabled = s.musicBool(ctx, "music_avatar_enabled")
	cfg.CompilationScrape = s.musicBool(ctx, "music_compilation_scrape_enabled")
	cfg.NeteaseEnabled = s.musicBool(ctx, "music_src_netease_enabled")
	cfg.QQEnabled = s.musicBool(ctx, "music_src_qq_enabled")
	cfg.KugouEnabled = s.musicBool(ctx, "music_src_kugou_enabled")
	cfg.ItunesEnabled = s.musicBool(ctx, "music_src_itunes_enabled")
	cfg.DeezerEnabled = s.musicBool(ctx, "music_src_deezer_enabled")
	cfg.MusicBrainzOn = s.musicBool(ctx, "music_src_musicbrainz_enabled")
	if v, _ := s.settings.Get(ctx, "music_source_priority", ""); v == "foreign_first" {
		cfg.SourcePriority = v
	}
	if v, _ := s.settings.Get(ctx, "music_lyrics_source", ""); v != "" {
		switch v {
		case "domestic_first", "lrclib_first", "domestic_only", "lrclib_only":
			cfg.LyricsSource = v
		}
	}
	if v, _ := s.settings.Get(ctx, "music_scrape_batch", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.BatchPerMinute = min(max(n, 10), 200)
		}
	}
	return cfg
}

// domesticOn reports whether any domestic source can run.
func (c MusicSettings) domesticOn() bool {
	return c.DomesticEnabled && (c.NeteaseEnabled || c.QQEnabled || c.KugouEnabled)
}

// foreignOn reports whether any foreign source can run.
func (c MusicSettings) foreignOn() bool {
	return c.ForeignEnabled && (c.ItunesEnabled || c.DeezerEnabled || c.MusicBrainzOn)
}

// RetryMusicCovers requeues terminal cover/duration misses
// (music_miss2) for one more multi-source pass.
func (s *Service) RetryMusicCovers(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE items i SET scrape_status='music_miss',updated_at=now()
		FROM libraries l
		WHERE l.id=i.library_id AND l.type='music'
		  AND i.scrape_status='music_miss2' AND i.missing_rounds=0`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// RetryMusicLyrics clears negative lyric cache rows so the
// prefetch/on-demand paths query sources again.
func (s *Service) RetryMusicLyrics(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM music_lyrics WHERE synced='' AND plain=''`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ClearMusicCache clears one cache class from 音乐设置:
// search (in-memory source results), lyrics_all,
// avatar_miss (negative avatar rows), avatar_all.
func (s *Service) ClearMusicCache(ctx context.Context, kind string) (int64, error) {
	switch kind {
	case "search":
		musicCacheMu.Lock()
		n := int64(len(musicCache))
		musicCache = map[string]*musicHit{}
		musicCacheMu.Unlock()
		return n, nil
	case "lyrics_all":
		tag, err := s.pool.Exec(ctx, `DELETE FROM music_lyrics`)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	case "avatar_miss":
		tag, err := s.pool.Exec(ctx,
			`DELETE FROM music_artists WHERE avatar_url=''`)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	case "avatar_all":
		tag, err := s.pool.Exec(ctx, `DELETE FROM music_artists`)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	return 0, errUnknownMusicCache
}

var errUnknownMusicCache = errors.New("未知缓存类型")

// --- manual scrape run state + recent-round log ---

// MusicScrapeLogEntry is one finished scrape round (auto
// background tick or manual trigger), newest last.
type MusicScrapeLogEntry struct {
	At         int64  `json:"at"`
	Trigger    string `json:"trigger"` // auto|manual
	Section    string `json:"section"` // all|covers|lyrics|avatars
	Batch      int    `json:"batch"`
	AlbumHits  int    `json:"album_hits"`
	TotalHits  int    `json:"total_hits"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

// MusicScrapeRun is the live manual-scrape progress shown on
// the settings page (polled while running).
type MusicScrapeRun struct {
	Running     bool   `json:"running"`
	Section     string `json:"section,omitempty"`
	RoundsTotal int    `json:"rounds_total,omitempty"`
	Round       int    `json:"round,omitempty"`
	AlbumHits   int    `json:"album_hits"`
	TotalHits   int    `json:"total_hits"`
	StartedAt   int64  `json:"started_at,omitempty"`
	FinishedAt  int64  `json:"finished_at,omitempty"`
	Error       string `json:"error,omitempty"`
}

var (
	musicRunMu     sync.Mutex
	musicRunState  MusicScrapeRun
	musicRunCancel context.CancelFunc
	musicLogRing   []MusicScrapeLogEntry
	// musicScrapeSem serializes scrape rounds so a manual run
	// and the per-minute background tick never scrape the
	// same rows twice at once.
	musicScrapeSem = make(chan struct{}, 1)
)

func recordMusicScrapeLog(e MusicScrapeLogEntry) {
	musicRunMu.Lock()
	musicLogRing = append(musicLogRing, e)
	if len(musicLogRing) > 30 {
		musicLogRing = musicLogRing[len(musicLogRing)-30:]
	}
	musicRunMu.Unlock()
}

// MusicScrapeStatus returns the manual run state and the
// recent round log (newest first).
func MusicScrapeStatus() (MusicScrapeRun, []MusicScrapeLogEntry) {
	musicRunMu.Lock()
	defer musicRunMu.Unlock()
	log := make([]MusicScrapeLogEntry, len(musicLogRing))
	for i, e := range musicLogRing {
		log[len(musicLogRing)-1-i] = e
	}
	return musicRunState, log
}

// StartMusicScrape kicks a manual scrape of section
// (all|covers|lyrics|avatars) for rounds batches at the
// configured batch size. Returns (state, started); started
// is false when a manual run is already going.
func (s *Service) StartMusicScrape(section string, rounds int) (MusicScrapeRun, bool) {
	switch section {
	case "all", "covers", "lyrics", "avatars":
	default:
		section = "all"
	}
	rounds = min(max(rounds, 1), 20)
	musicRunMu.Lock()
	if musicRunState.Running {
		st := musicRunState
		musicRunMu.Unlock()
		return st, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	musicRunCancel = cancel
	musicRunState = MusicScrapeRun{
		Running: true, Section: section, RoundsTotal: rounds,
		StartedAt: time.Now().Unix(),
	}
	st := musicRunState
	musicRunMu.Unlock()
	logx.Go(s.log, "music-scrape-manual", func() { s.runManualMusicScrape(ctx, section, rounds) })
	return st, true
}

// StopMusicScrape cancels the running manual scrape.
func StopMusicScrape() MusicScrapeRun {
	musicRunMu.Lock()
	if musicRunCancel != nil {
		musicRunCancel()
	}
	st := musicRunState
	musicRunMu.Unlock()
	return st
}

func (s *Service) runManualMusicScrape(ctx context.Context, section string, rounds int) {
	defer func() {
		musicRunMu.Lock()
		musicRunState.Running = false
		musicRunState.FinishedAt = time.Now().Unix()
		musicRunCancel = nil
		musicRunMu.Unlock()
	}()
	for round := 1; round <= rounds; round++ {
		if ctx.Err() != nil {
			musicRunMu.Lock()
			musicRunState.Error = "已停止"
			musicRunMu.Unlock()
			return
		}
		cfg := s.MusicSettings(ctx)
		batch := cfg.BatchPerMinute
		start := time.Now()
		albumHits, totalHits, err := s.musicScrapeSection(ctx, section, batch, cfg)
		entry := MusicScrapeLogEntry{
			At: time.Now().Unix(), Trigger: "manual", Section: section,
			Batch: batch, AlbumHits: albumHits, TotalHits: totalHits,
			DurationMs: time.Since(start).Milliseconds(),
		}
		if err != nil && ctx.Err() == nil {
			entry.Error = err.Error()
		}
		recordMusicScrapeLog(entry)
		musicRunMu.Lock()
		musicRunState.Round = round
		musicRunState.AlbumHits += albumHits
		musicRunState.TotalHits += totalHits
		if entry.Error != "" {
			musicRunState.Error = entry.Error
		}
		musicRunMu.Unlock()
		if s.log != nil {
			s.log.Info("music scrape manual", "section", section,
				"round", round, "album_hit", albumHits, "hit", totalHits)
		}
	}
}

// musicScrapeSection runs one batch of one section under the
// scrape semaphore. Manual sections run even when their
// background toggle is off (explicit admin action), but
// source switches still apply.
func (s *Service) musicScrapeSection(ctx context.Context, section string, limit int, cfg MusicSettings) (int, int, error) {
	ctx = s.withMusicVersion(ctx)
	select {
	case musicScrapeSem <- struct{}{}:
		defer func() { <-musicScrapeSem }()
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
	switch section {
	case "covers":
		var wg sync.WaitGroup
		hits := make([]int, 2)
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer logx.Recover(s.log, "music-scrape-albums")
			defer wg.Done()
			hits[0], errs[0] = s.scrapeAlbums(ctx, limit, cfg)
		}()
		go func() {
			defer logx.Recover(s.log, "music-scrape-tracks")
			defer wg.Done()
			hits[1], errs[1] = s.scrapeTracks(ctx, limit, cfg)
		}()
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return hits[0], hits[0] + hits[1], err
			}
		}
		return hits[0], hits[0] + hits[1], nil
	case "lyrics":
		n := s.prefetchLyrics(ctx, limit, cfg)
		return 0, n, nil
	case "avatars":
		n := s.scrapeArtistAvatars(ctx, limit, cfg)
		return 0, n, nil
	default: // all
		return s.musicScrapeBatchLocked(ctx, limit, cfg)
	}
}

// MusicLibraryStats is the 库统计 block on the settings page.
type MusicLibraryStats struct {
	Albums        int     `json:"albums"`
	Tracks        int     `json:"tracks"`
	Artists       int     `json:"artists"`
	Compilations  int     `json:"compilations"`
	MissingAlbums int     `json:"missing_albums"`
	MissingTracks int     `json:"missing_tracks"`
	Favorites     int     `json:"favorites"`
	DurationHours float64 `json:"duration_hours"`
	YearCovered   int     `json:"year_covered"`
	TrackCovered  int     `json:"track_covered"`
	CoverPending  int     `json:"cover_pending"`
	CoverMiss     int     `json:"cover_miss"`
	CoverMiss2    int     `json:"cover_miss2"`
	LyricsCached  int     `json:"lyrics_cached"`
	LyricsHit     int     `json:"lyrics_hit"`
	LyricsMiss    int     `json:"lyrics_miss"`
	AvatarHit     int     `json:"avatar_hit"`
	AvatarMiss    int     `json:"avatar_miss"`
	SearchCache   int     `json:"search_cache"`
}

func (s *Service) MusicLibraryStats(ctx context.Context) MusicLibraryStats {
	var st MusicLibraryStats
	var ticks int64
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE i.type='album' AND i.missing_rounds=0),
		       count(*) FILTER (WHERE i.type='audio' AND i.missing_rounds=0),
		       count(*) FILTER (WHERE i.type='album' AND i.missing_rounds>0),
		       count(*) FILTER (WHERE i.type='audio' AND i.missing_rounds>0),
		       count(*) FILTER (WHERE i.type='album' AND i.missing_rounds=0
		         AND i.poster_path='' AND i.scrape_status NOT IN ('music_miss','music_miss2','music_done')),
		       count(*) FILTER (WHERE i.type='album' AND i.missing_rounds=0
		         AND i.poster_path='' AND i.scrape_status='music_miss'),
		       count(*) FILTER (WHERE i.type='album' AND i.missing_rounds=0
		         AND i.poster_path='' AND i.scrape_status='music_miss2'),
		       count(*) FILTER (WHERE i.type='album' AND i.missing_rounds=0 AND i.year>0),
		       count(*) FILTER (WHERE i.type='audio' AND i.missing_rounds=0
		         AND i.poster_path<>''),
		       coalesce(sum(i.runtime_ticks) FILTER
		         (WHERE i.type='audio' AND i.missing_rounds=0),0)
		FROM items i JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music'`).Scan(
		&st.Albums, &st.Tracks, &st.MissingAlbums, &st.MissingTracks,
		&st.CoverPending, &st.CoverMiss, &st.CoverMiss2,
		&st.YearCovered, &st.TrackCovered, &ticks)
	st.DurationHours = float64(ticks) / 3.6e10 // 100ns ticks -> hours
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*) FROM items i JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND i.type='album' AND i.missing_rounds=0
		  AND `+CompilationSQL()).Scan(&st.Compilations)
	_ = s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT split_part(i.name,' - ',1))
		FROM items i JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND i.type='audio' AND i.missing_rounds=0
		  AND i.name LIKE '% - %'
		  AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')`).Scan(&st.Artists)
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*) FROM play_states ps
		JOIN items i ON i.id=ps.item_id
		JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND ps.favorite`).Scan(&st.Favorites)
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*),count(*) FILTER (WHERE synced<>'' OR plain<>''),
		       count(*) FILTER (WHERE synced='' AND plain='')
		FROM music_lyrics`).Scan(&st.LyricsCached, &st.LyricsHit, &st.LyricsMiss)
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE avatar_url<>''),
		       count(*) FILTER (WHERE avatar_url='')
		FROM music_artists`).Scan(&st.AvatarHit, &st.AvatarMiss)
	musicCacheMu.Lock()
	st.SearchCache = len(musicCache)
	musicCacheMu.Unlock()
	return st
}
