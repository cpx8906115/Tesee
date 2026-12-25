package mediaserver

// Music scrape backfill (2026-12-21 用户: 音乐加上刮削 /
// 海报歌词 / 合辑）: albums/tracks in the music library get
// cover/year/duration from public sources, paced well under
// their rate limits, cached in items columns (poster_path
// artwork URL, year, runtime_ticks). Sources in order:
// iTunes Search TW -> HK -> US (华语曲库 TW/HK 互补，单区
// miss 很多）, Deezer, MusicBrainz + Cover Art Archive.
// First-pass misses (music_miss) get one multi-source retry
// pass, then music_miss2 (terminal, filename display kept).
// Compilation albums （合辑：群星/合集/串烧/DJ/打包季数/
// 多歌手曲目） never hard-match a single-artist album: they
// search the compilation title, fall back to a track cover,
// and finally to a mosaic served by ServeItemPoster.
// Lyrics are pre-fetched from LRCLIB (favorites/played/recent
// first, negative cache in music_lyrics) and artist avatars
// from Deezer/Wikipedia into music_artists. Local sidecar
// covers still win at serve time (folder.jpg/cover.jpg).
import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CompilationNameRegex matches compilation-pack album names.
// Format tags （无损/DTS/5.1/FLAC) and single-artist 精选 are
// deliberately absent: those are usually one artist's album.
const CompilationNameRegex = `群星|合辑|合集|串烧|车载|排行榜|网络流行|流行歌曲速递|试音|打包|大包|第[0-9]+季|[0-9]{3}-[0-9]{3}|(^|[^A-Za-z])DJ([^A-Za-z]|$)|Various Artists`

var compilationNameRe = regexp.MustCompile(CompilationNameRegex)

// IsCompilationAlbum reports whether an album is a compilation
// （合辑） by name or by having >=4 distinct track artists.
func IsCompilationAlbum(name string, distinctArtists int) bool {
	return distinctArtists >= 4 || compilationNameRe.MatchString(name)
}

// CompilationSQL is the SQL predicate (alias i) matching
// compilation albums, mirroring IsCompilationAlbum.
func CompilationSQL() string {
	return `(i.name ~ '` + CompilationNameRegex + `' OR EXISTS (
		SELECT 1 FROM items c WHERE c.parent_id=i.id AND c.type='audio'
		  AND c.name LIKE '% - %'
		GROUP BY c.parent_id
		HAVING count(DISTINCT split_part(c.name,' - ',1)) >= 4))`
}

type musicHit struct {
	Artwork string
	Year    int
	Artist  string
	Genre   string
	Millis  int64
	Source  string
}

// musicHTTP rides the shared transport so the web-settings
// proxy (http_proxy_url) applies to scrape sources too; a
// bare http.Client only honoured env proxies (B5,
// 2026-12-25).
var musicHTTP = httpx.NewClient(20 * time.Second)

// Per-source pacing (2026-12-22 提速）: workers run 4-6 wide,
// but each upstream keeps a minimum request interval so the
// speedup never turns into a rate-limit ban. MusicBrainz
// asks for <=1 req/s; iTunes/Deezer/LRCLIB tolerate far more
// than the old serial 350ms-per-item sleeps allowed.
var musicPaceMu sync.Mutex
var musicPaceNext = map[string]time.Time{}

func musicPace(ctx context.Context, host string) error {
	interval := map[string]time.Duration{
		"itunes.apple.com":    120 * time.Millisecond,
		"api.deezer.com":      80 * time.Millisecond,
		"musicbrainz.org":     1050 * time.Millisecond,
		"coverartarchive.org": 200 * time.Millisecond,
		"lrclib.net":          80 * time.Millisecond,
		"music.163.com":       150 * time.Millisecond,
		"c.y.qq.com":          150 * time.Millisecond,
		"mobilecdn.kugou.com": 100 * time.Millisecond,
		"krcs.kugou.com":      100 * time.Millisecond,
		"lyrics.kugou.com":    100 * time.Millisecond,
	}[host]
	if strings.HasSuffix(host, "wikipedia.org") {
		interval = 150 * time.Millisecond
	}
	if interval == 0 {
		return nil
	}
	musicPaceMu.Lock()
	now := time.Now()
	at := musicPaceNext[host]
	if at.Before(now) {
		at = now
	}
	musicPaceNext[host] = at.Add(interval)
	musicPaceMu.Unlock()
	if d := time.Until(at); d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

// Search-result cache: compilations repeat the same tracks
// and one artist's albums share fallback terms, so identical
// queries within a process lifetime answer from memory
// (hits and clean misses alike; errors never cached).
var musicCacheMu sync.Mutex
var musicCache = map[string]*musicHit{}

func musicCached(key string, fn func() (*musicHit, error)) (*musicHit, error) {
	musicCacheMu.Lock()
	if h, ok := musicCache[key]; ok {
		musicCacheMu.Unlock()
		return h, nil
	}
	musicCacheMu.Unlock()
	h, err := fn()
	if err == nil {
		musicCacheMu.Lock()
		if len(musicCache) > 8192 {
			musicCache = map[string]*musicHit{}
		}
		musicCache[key] = h
		musicCacheMu.Unlock()
	}
	return h, err
}

type musicVersionKey struct{}

// withMusicVersion carries the injected build version
// (Service.Version) into the free-function fetch helpers so
// the outbound User-Agent never hardcodes a release number.
func (s *Service) withMusicVersion(ctx context.Context) context.Context {
	v := s.Version
	if v == "" {
		v = "dev"
	}
	return context.WithValue(ctx, musicVersionKey{}, v)
}

func musicUserAgent(ctx context.Context) string {
	v, _ := ctx.Value(musicVersionKey{}).(string)
	if v == "" {
		v = "dev"
	}
	return "Tesea/" + v + " (https://github.com/cpx8906115/Tesee) music-scrape"
}

func musicGetJSON(ctx context.Context, u string, out any) (int, error) {
	if pu, perr := url.Parse(u); perr == nil {
		if err := musicPace(ctx, pu.Host); err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", musicUserAgent(ctx))
	req.Header.Set("Accept", "application/json")
	// Domestic sources gate on browser UA + Referer.
	switch req.URL.Host {
	case "music.163.com":
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120 Safari/537.36")
		req.Header.Set("Referer", "https://music.163.com")
	case "c.y.qq.com":
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120 Safari/537.36")
		req.Header.Set("Referer", "https://y.qq.com")
	case "mobilecdn.kugou.com", "krcs.kugou.com", "lyrics.kugou.com":
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120 Safari/537.36")
	}
	resp, err := musicHTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return resp.StatusCode, fmt.Errorf("status %d", resp.StatusCode)
	}
	return 200, json.NewDecoder(resp.Body).Decode(out)
}

type itunesResult struct {
	ArtistName      string `json:"artistName"`
	CollectionName  string `json:"collectionName"`
	TrackName       string `json:"trackName"`
	ArtworkURL100   string `json:"artworkUrl100"`
	ReleaseDate     string `json:"releaseDate"`
	PrimaryGenre    string `json:"primaryGenreName"`
	TrackTimeMillis int64  `json:"trackTimeMillis"`
}

// itunesSearch tries TW, then HK, then US until a hit with
// artwork (album) / duration (song) appears.
func itunesSearch(ctx context.Context, term, entity string) (*musicHit, error) {
	return musicCached("itunes|"+entity+"|"+term, func() (*musicHit, error) {
		return itunesSearchRaw(ctx, term, entity)
	})
}

func itunesSearchRaw(ctx context.Context, term, entity string) (*musicHit, error) {
	var lastErr error
	anyOK := false
	for _, country := range []string{"TW", "HK", "US"} {
		u := "https://itunes.apple.com/search?limit=5&country=" + country +
			"&entity=" + url.QueryEscape(entity) + "&term=" + url.QueryEscape(term)
		var body struct {
			Results []itunesResult `json:"results"`
		}
		if _, err := musicGetJSON(ctx, u, &body); err != nil {
			lastErr = err
			continue
		}
		anyOK = true
		for _, r := range body.Results {
			if r.ArtworkURL100 == "" && r.TrackTimeMillis == 0 {
				continue
			}
			return &musicHit{
				Artwork: artwork600(r.ArtworkURL100),
				Year:    releaseYear(r.ReleaseDate),
				Artist:  r.ArtistName, Genre: r.PrimaryGenre,
				Millis: r.TrackTimeMillis, Source: "itunes-" + country,
			}, nil
		}
	}
	if anyOK {
		// At least one region answered cleanly with no hit:
		// a real miss, not a transient failure. Returning the
		// other regions' errors here used to pin the same
		// albums at the head of the queue forever.
		return nil, nil
	}
	return nil, lastErr
}

func deezerSearch(ctx context.Context, term string, album bool) (*musicHit, error) {
	return musicCached(fmt.Sprintf("deezer|%v|%s", album, term), func() (*musicHit, error) {
		return deezerSearchRaw(ctx, term, album)
	})
}

func deezerSearchRaw(ctx context.Context, term string, album bool) (*musicHit, error) {
	kind := "track"
	if album {
		kind = "album"
	}
	u := "https://api.deezer.com/search/" + kind + "?limit=5&q=" + url.QueryEscape(term)
	var body struct {
		Data []struct {
			Title    string `json:"title"`
			Duration int64  `json:"duration"`
			CoverXL  string `json:"cover_xl"`
			CoverBig string `json:"cover_big"`
			Artist   struct {
				Name string `json:"name"`
			} `json:"artist"`
			Album struct {
				CoverXL  string `json:"cover_xl"`
				CoverBig string `json:"cover_big"`
			} `json:"album"`
		} `json:"data"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return nil, err
	}
	for _, d := range body.Data {
		art := d.CoverXL
		if art == "" {
			art = d.CoverBig
		}
		if art == "" {
			art = d.Album.CoverXL
		}
		if art == "" {
			art = d.Album.CoverBig
		}
		if art == "" && d.Duration == 0 {
			continue
		}
		return &musicHit{Artwork: art, Artist: d.Artist.Name,
			Millis: d.Duration * 1000, Source: "deezer"}, nil
	}
	return nil, nil
}

// musicBrainzCover: release search -> Cover Art Archive front.
// MB is often busy (503): error, caller must not mark miss.
func musicBrainzCover(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("mb|"+term, func() (*musicHit, error) {
		return musicBrainzCoverRaw(ctx, term)
	})
}

func musicBrainzCoverRaw(ctx context.Context, term string) (*musicHit, error) {
	u := "https://musicbrainz.org/ws/2/release/?fmt=json&limit=5&query=" +
		url.QueryEscape(term)
	var body struct {
		Releases []struct {
			ID    string `json:"id"`
			Date  string `json:"date"`
			Score int    `json:"score"`
		} `json:"releases"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return nil, err
	}
	for _, rel := range body.Releases {
		if rel.Score < 80 {
			continue
		}
		// Cover Art Archive: front-500 redirects to the image;
		// store the canonical URL (serveImage follows it).
		art := "https://coverartarchive.org/release/" + rel.ID + "/front-500"
		if err := musicPace(ctx, "coverartarchive.org"); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, art, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", musicUserAgent(ctx))
		resp, err := musicHTTP.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == 200 {
			return &musicHit{Artwork: art, Year: releaseYear(rel.Date),
				Source: "musicbrainz"}, nil
		}
	}
	return nil, nil
}

func artwork600(u string) string {
	return strings.Replace(u, "100x100bb", "600x600bb", 1)
}

func releaseYear(s string) int {
	if len(s) >= 4 {
		if y, err := strconv.Atoi(s[:4]); err == nil {
			return y
		}
	}
	return 0
}

// scrapeAlbumCover runs the source chain for one album.
// transient=true means a source errored (rate limit/busy) and
// the album must stay retryable instead of being marked miss.
// Order and per-source switches come from 音乐设置
// (source_priority + individual source toggles).
func scrapeAlbumCover(ctx context.Context, term string, firstTracks []string, cfg MusicSettings) (*musicHit, bool) {
	if !cfg.domesticOn() && !cfg.foreignOn() {
		return nil, true // sources off: stay retryable, never mark miss
	}
	cleanMiss, errs := 0, 0
	domestic := func() *musicHit {
		if !cfg.domesticOn() {
			return nil
		}
		h, clean, e := domesticAlbumRace(ctx, term, cfg)
		cleanMiss += clean
		errs += e
		if h != nil && h.Artwork != "" {
			return h
		}
		return nil
	}
	foreign := func() *musicHit {
		if !cfg.ForeignEnabled {
			return nil
		}
		var fns []musicSourceFn
		if cfg.ItunesEnabled {
			fns = append(fns, func(c context.Context) (*musicHit, error) { return itunesSearch(c, term, "album") })
		}
		if cfg.DeezerEnabled {
			fns = append(fns, func(c context.Context) (*musicHit, error) { return deezerSearch(c, term, true) })
		}
		if len(fns) > 0 {
			h, clean, e := raceMusicHit(ctx, fns...)
			cleanMiss += clean
			errs += e
			if h != nil && h.Artwork != "" {
				return h
			}
		}
		// MusicBrainz (1 req/s pacing) only when the race missed.
		if cfg.MusicBrainzOn {
			if h, err := musicBrainzCover(ctx, term); err != nil {
				errs++
			} else if h != nil && h.Artwork != "" {
				return h
			} else {
				cleanMiss++
			}
		}
		return nil
	}
	first, second := domestic, foreign
	if cfg.SourcePriority == "foreign_first" {
		first, second = foreign, domestic
	}
	if h := first(); h != nil {
		return h, false
	}
	if h := second(); h != nil {
		return h, false
	}
	// Fall back to a track's artwork (compilation packs and
	// obscure albums rarely match as albums anywhere).
	// Only the first track is tried (one track is enough
	// signal; keep pacing cheap).
	if len(firstTracks) > 0 {
		tr := firstTracks[0]
		trackDomestic := func() *musicHit {
			if !cfg.domesticOn() {
				return nil
			}
			h, clean, e := domesticSongRace(ctx, tr, cfg)
			cleanMiss += clean
			errs += e
			if h != nil && h.Artwork != "" {
				h.Source += "-track"
				return h
			}
			return nil
		}
		trackForeign := func() *musicHit {
			if !cfg.ForeignEnabled {
				return nil
			}
			var fns []musicSourceFn
			if cfg.ItunesEnabled {
				fns = append(fns, func(c context.Context) (*musicHit, error) { return itunesSearch(c, tr, "song") })
			}
			if cfg.DeezerEnabled {
				fns = append(fns, func(c context.Context) (*musicHit, error) { return deezerSearch(c, tr, false) })
			}
			if len(fns) == 0 {
				return nil
			}
			h, clean, e := raceMusicHit(ctx, fns...)
			cleanMiss += clean
			errs += e
			if h != nil && h.Artwork != "" {
				h.Source += "-track"
				return h
			}
			return nil
		}
		tf, ts := trackDomestic, trackForeign
		if cfg.SourcePriority == "foreign_first" {
			tf, ts = trackForeign, trackDomestic
		}
		if h := tf(); h != nil {
			return h, false
		}
		if h := ts(); h != nil {
			return h, false
		}
	}
	// Transient only when no source gave a clean answer.
	// One busy source (MusicBrainz 503, iTunes rate limit)
	// must not block miss-marking when the rest answered:
	// that pinned album_cover at 223/9169 for hours while
	// the same 15 albums retried every minute (2026-12-22).
	return nil, errs > 0 && cleanMiss == 0
}

func runMusicWorkers[T any](ctx context.Context, items []T, n int, fn func(T) bool) int {
	if n > len(items) {
		n = len(items)
	}
	if n <= 1 {
		hit := 0
		for _, it := range items {
			if ctx.Err() != nil {
				break
			}
			if fn(it) {
				hit++
			}
		}
		return hit
	}
	jobs := make(chan T)
	hits := make(chan bool, len(items))
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer logx.Recover(nil, "music-scrape-worker")
			defer wg.Done()
			for it := range jobs {
				// Per-item recover: one bad row must not kill
				// the worker (the producer would block on a
				// full jobs channel with no workers left).
				hits <- func() (hit bool) {
					defer logx.Recover(nil, "music-scrape-item")
					return fn(it)
				}()
			}
		}()
	}
	go func() {
		defer logx.Recover(nil, "music-scrape-producer")
		defer close(jobs)
		for _, it := range items {
			select {
			case <-ctx.Done():
				return
			case jobs <- it:
			}
		}
	}()
	wg.Wait()
	close(hits)
	hit := 0
	for h := range hits {
		if h {
			hit++
		}
	}
	return hit
}

type musicRow struct {
	path   string
	id     int64
	name   string
	status string
}

// MusicScrapeBatch scrapes up to limit albums + limit tracks,
// pre-fetches limit lyrics and limit artist avatars.
// Returns (albumCoverHits, totalHits, err): the log line used
// to show only the total, hiding that album covers were stuck
// while lyrics/avatars kept hitting.
func (s *Service) MusicScrapeBatch(ctx context.Context, limit int) (int, int, error) {
	ctx = s.withMusicVersion(ctx)
	// Skip (not queue) when a manual run holds the semaphore:
	// the next minute tick catches up.
	select {
	case musicScrapeSem <- struct{}{}:
		defer func() { <-musicScrapeSem }()
	default:
		return 0, 0, nil
	}
	cfg := s.MusicSettings(ctx)
	start := time.Now()
	albumHits, totalHits, err := s.musicScrapeBatchLocked(ctx, limit, cfg)
	entry := MusicScrapeLogEntry{
		At: time.Now().Unix(), Trigger: "auto", Section: "all",
		Batch: limit, AlbumHits: albumHits, TotalHits: totalHits,
		DurationMs: time.Since(start).Milliseconds(),
	}
	if err != nil && ctx.Err() == nil {
		entry.Error = err.Error()
	}
	recordMusicScrapeLog(entry)
	return albumHits, totalHits, err
}

// musicScrapeBatchLocked is one full batch; caller holds
// musicScrapeSem. Sections run concurrently: each is
// network-paced, so serial execution starved lyrics behind
// the multi-source album chain.
func (s *Service) musicScrapeBatchLocked(ctx context.Context, limit int, cfg MusicSettings) (int, int, error) {
	var wg sync.WaitGroup
	hits := make([]int, 4)
	errs := make([]error, 4)
	wg.Add(4)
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
	go func() {
		defer logx.Recover(s.log, "music-scrape-lyrics")
		defer wg.Done()
		if cfg.LyricsPrefetch {
			hits[2] = s.prefetchLyrics(ctx, limit, cfg)
		}
	}()
	go func() {
		defer logx.Recover(s.log, "music-scrape-avatars")
		defer wg.Done()
		if cfg.AvatarEnabled {
			hits[3] = s.scrapeArtistAvatars(ctx, limit, cfg)
		}
	}()
	wg.Wait()
	hit := hits[0] + hits[1] + hits[2] + hits[3]
	for _, err := range errs {
		if err != nil {
			return hits[0], hit, err
		}
	}
	return hits[0], hit, nil
}

func (s *Service) scrapeAlbums(ctx context.Context, limit int, cfg MusicSettings) (int, error) {
	// Unscraped first, then first-pass misses get the
	// multi-source retry; music_miss2 is terminal.
	compFilter := ""
	if !cfg.CompilationScrape {
		// 合辑刮削关：合辑跳过网络刮削，封面走拼图兜底。
		compFilter = " AND NOT " + CompilationSQL()
	}
	rows, err := s.pool.Query(ctx, `
		SELECT i.id,i.name,i.scrape_status,i.path FROM items i
		JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND i.type='album' AND i.missing_rounds=0
		  AND i.poster_path='' AND i.scrape_status NOT IN ('music_done','music_miss2')`+compFilter+`
		ORDER BY (i.scrape_status='music_miss'), i.updated_at, i.id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	var albums []musicRow
	for rows.Next() {
		var r musicRow
		if err := rows.Scan(&r.id, &r.name, &r.status, &r.path); err == nil {
			albums = append(albums, r)
		}
	}
	rows.Close()
	hit := runMusicWorkers(ctx, albums, 8, func(a musicRow) bool {
		// Local sidecar cover wins, zero network.
		if a.path != "" {
			if local := findCoverArt(a.path); local != "" {
				s.execLog(ctx, `UPDATE items SET poster_path=$2,
					scrape_status='music_done',updated_at=now() WHERE id=$1`, a.id, local)
				return true
			}
		}
		var distinct int
		_ = s.pool.QueryRow(ctx, `SELECT count(DISTINCT split_part(name,' - ',1))
			FROM items WHERE parent_id=$1 AND type='audio' AND name LIKE '% - %'`,
			a.id).Scan(&distinct)
		compilation := IsCompilationAlbum(a.name, distinct)
		var firstTracks []string
		trows, terr := s.pool.Query(ctx, `SELECT name FROM items
			WHERE parent_id=$1 AND type='audio' AND name LIKE '% - %'
			ORDER BY id LIMIT 3`, a.id)
		if terr == nil {
			for trows.Next() {
				var nm string
				if trows.Scan(&nm) == nil {
					firstTracks = append(firstTracks, strings.Replace(nm, " - ", " ", 1))
				}
			}
			trows.Close()
		}
		term := cleanAlbumTerm(a.name)
		res, transient := scrapeAlbumCover(ctx, term, firstTracks, cfg)
		if res == nil {
			if transient && a.status != "music_miss" {
				// Stay retryable, but rotate to the back of
				// the queue so one bad batch cannot starve
				// the rest of the catalog.
				s.execLog(ctx, `UPDATE items SET updated_at=now() WHERE id=$1`, a.id)
				return false
			}
			next := "music_miss"
			if a.status == "music_miss" {
				next = "music_miss2"
			}
			overview := ""
			if compilation {
				overview = "群星 · 合辑"
			}
			s.execLog(ctx, `UPDATE items SET scrape_status=$2,
				overview=CASE WHEN $3<>'' THEN $3 ELSE overview END,
				updated_at=now() WHERE id=$1`, a.id, next, overview)
			return false
		}
		overview := res.Artist
		if compilation {
			overview = "群星 · 合辑"
		} else if res.Genre != "" && overview != "" {
			overview += " · " + res.Genre
		}
		// Genre lands in items.genres (Subsonic/Navidrome
		// genre lists read it; overview keeps the display
		// copy). Only fill when empty — never overwrite.
		s.execLog(ctx, `UPDATE items SET poster_path=$2,
			year=CASE WHEN year=0 THEN $3 ELSE year END,
			overview=CASE WHEN overview='' OR $5 THEN $4 ELSE overview END,
			genres=CASE WHEN $6<>'' AND (genres IS NULL OR genres='[]'::jsonb)
				THEN jsonb_build_array($6) ELSE genres END,
			scrape_status='music_done',updated_at=now() WHERE id=$1`,
			a.id, res.Artwork, res.Year, overview, compilation, res.Genre)
		return true
	})
	return hit, nil
}

func (s *Service) scrapeTracks(ctx context.Context, limit int, cfg MusicSettings) (int, error) {
	trows, err := s.pool.Query(ctx, `
		SELECT i.id,i.name,i.scrape_status FROM items i
		JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND i.type='audio' AND i.missing_rounds=0
		  AND i.runtime_ticks=0 AND i.name LIKE '% - %'
		  AND i.scrape_status NOT IN ('music_done','music_miss2')
		ORDER BY (i.scrape_status='music_miss'), i.updated_at, i.id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	var tracks []musicRow
	for trows.Next() {
		var r musicRow
		if err := trows.Scan(&r.id, &r.name, &r.status); err == nil {
			tracks = append(tracks, r)
		}
	}
	trows.Close()
	hit := runMusicWorkers(ctx, tracks, 6, func(t musicRow) bool {
		term := strings.Replace(t.name, " - ", " ", 1)
		save := func(h *musicHit) bool {
			s.execLog(ctx, `UPDATE items SET runtime_ticks=$2,
				poster_path=CASE WHEN poster_path='' THEN $3 ELSE poster_path END,
				year=CASE WHEN year=0 THEN $4 ELSE year END,
				scrape_status='music_done',updated_at=now() WHERE id=$1`,
				t.id, h.Millis*10000, h.Artwork, h.Year)
			return true
		}
		transient := false
		domestic := func() bool {
			if !cfg.domesticOn() {
				return false
			}
			if h, _, _ := domesticSongRace(ctx, term, cfg); h != nil && h.Millis > 0 {
				return save(h)
			}
			return false
		}
		foreign := func() bool {
			if !cfg.ForeignEnabled || (!cfg.ItunesEnabled && !cfg.DeezerEnabled) {
				return false
			}
			var res *musicHit
			var ierr, derr error
			if cfg.ItunesEnabled {
				res, ierr = itunesSearch(ctx, term, "song")
			}
			if (res == nil || res.Millis == 0) && cfg.DeezerEnabled {
				var dres *musicHit
				dres, derr = deezerSearch(ctx, term, false)
				if derr == nil && dres != nil && dres.Millis > 0 {
					res = dres
				}
			}
			// Transient only when every enabled foreign source errored.
			transient = (cfg.ItunesEnabled && ierr != nil || !cfg.ItunesEnabled) &&
				(cfg.DeezerEnabled && derr != nil || !cfg.DeezerEnabled) &&
				(ierr != nil || derr != nil)
			if res != nil && res.Millis > 0 {
				return save(res)
			}
			return false
		}
		first, second := domestic, foreign
		if cfg.SourcePriority == "foreign_first" {
			first, second = foreign, domestic
		}
		if first() || second() {
			return true
		}
		if !cfg.domesticOn() && !cfg.foreignOn() {
			return false // sources off: stay retryable, never mark miss
		}
		if transient && t.status != "music_miss" {
			s.execLog(ctx, `UPDATE items SET updated_at=now() WHERE id=$1`, t.id)
			return false
		}
		next := "music_miss"
		if t.status == "music_miss" {
			next = "music_miss2"
		}
		s.execLog(ctx, `UPDATE items SET scrape_status=$2,updated_at=now() WHERE id=$1`, t.id, next)
		return false
	})
	return hit, nil
}

// ParseTrackArtistTitle splits "歌手 - 歌名" (also stripping
// leading track numbers from the title); ok=false when the
// name carries no artist.
func ParseTrackArtistTitle(name string) (artist, title string, ok bool) {
	i := strings.Index(name, " - ")
	if i <= 0 {
		return "", name, false
	}
	artist = strings.TrimSpace(name[:i])
	title = strings.TrimSpace(name[i+3:])
	title = strings.TrimLeft(title, "0123456789.、- ")
	return artist, title, artist != "" && title != ""
}

// FetchLyrics queries lyric sources with default settings;
// returns synced/plain (both "" on a clean miss).
func FetchLyrics(ctx context.Context, artist, title string) (synced, plain string, err error) {
	return FetchLyricsMode(ctx, artist, title, DefaultMusicSettings())
}

// FetchLyricsMode honours 音乐设置 lyrics_source + per-source
// switches: domestic （网易云/酷狗/QQ 竞速） vs LRCLIB order,
// or either side only.
func FetchLyricsMode(ctx context.Context, artist, title string, cfg MusicSettings) (synced, plain string, err error) {
	domestic := func() (string, string, bool) {
		if !cfg.domesticOn() {
			return "", "", false
		}
		if text, derr := domesticLyrics(ctx, artist, title, cfg); text != "" {
			return text, "", true
		} else if derr != nil {
			_ = derr // fall through; miss stays cacheable
		}
		return "", "", false
	}
	if cfg.LyricsSource == "domestic_first" || cfg.LyricsSource == "domestic_only" {
		if sy, pl, ok := domestic(); ok {
			return sy, pl, nil
		}
		if cfg.LyricsSource == "domestic_only" {
			return "", "", nil
		}
	}
	u := "https://lrclib.net/api/get?artist_name=" + url.QueryEscape(artist) +
		"&track_name=" + url.QueryEscape(title)
	var body struct {
		SyncedLyrics string `json:"syncedLyrics"`
		PlainLyrics  string `json:"plainLyrics"`
	}
	code, err := musicGetJSON(ctx, u, &body)
	if err == nil && (body.SyncedLyrics != "" || body.PlainLyrics != "") {
		return body.SyncedLyrics, body.PlainLyrics, nil
	}
	if err == nil && cfg.LyricsSource == "lrclib_first" {
		if sy, pl, ok := domestic(); ok {
			return sy, pl, nil
		}
		return "", "", nil
	}
	if err != nil && code != 404 {
		if cfg.LyricsSource == "lrclib_first" {
			if sy, pl, ok := domestic(); ok {
				return sy, pl, nil
			}
		}
		return "", "", err
	}
	// Exact get missed: fuzzy search fallback, first result
	// with lyrics wins.
	su := "https://lrclib.net/api/search?artist_name=" + url.QueryEscape(artist) +
		"&track_name=" + url.QueryEscape(title)
	var results []struct {
		SyncedLyrics string `json:"syncedLyrics"`
		PlainLyrics  string `json:"plainLyrics"`
	}
	if _, serr := musicGetJSON(ctx, su, &results); serr != nil {
		return "", "", nil // clean miss stays negative-cacheable
	}
	for _, r := range results {
		if r.SyncedLyrics != "" || r.PlainLyrics != "" {
			return r.SyncedLyrics, r.PlainLyrics, nil
		}
	}
	if cfg.LyricsSource == "lrclib_first" {
		if sy, pl, ok := domestic(); ok {
			return sy, pl, nil
		}
	}
	return "", "", nil
}

// prefetchLyrics warms the lyrics cache ahead of playback:
// favorites and played tracks first, then recently added.
// Negative results are cached too (empty row), so each track
// costs at most one LRCLIB request ever.
func (s *Service) prefetchLyrics(ctx context.Context, limit int, cfg MusicSettings) int {
	rows, err := s.pool.Query(ctx, `
		WITH artist_counts AS (
			SELECT split_part(name,' - ',1) AS artist, count(*) AS c
			FROM items WHERE type='audio' AND name LIKE '% - %'
			GROUP BY 1)
		SELECT i.id,i.name,i.path FROM items i
		JOIN libraries l ON l.id=i.library_id
		LEFT JOIN music_lyrics ml ON ml.item_id=i.id
		LEFT JOIN artist_counts ac ON ac.artist=split_part(i.name,' - ',1)
		WHERE l.type='music' AND i.type='audio' AND i.missing_rounds=0
		  AND i.name LIKE '% - %' AND ml.item_id IS NULL
		  AND i.name !~ '第[0-9]+[回集章]'
		ORDER BY EXISTS (SELECT 1 FROM play_states ps
			WHERE ps.item_id=i.id AND (ps.favorite OR ps.play_count>0)) DESC,
			coalesce(ac.c,0) DESC, i.added_at DESC, i.id DESC
		LIMIT $1`, limit)
	if err != nil {
		return 0
	}
	var tracks []musicRow
	for rows.Next() {
		var r musicRow
		if err := rows.Scan(&r.id, &r.name, &r.path); err == nil {
			tracks = append(tracks, r)
		}
	}
	rows.Close()
	hit := runMusicWorkers(ctx, tracks, 6, func(t musicRow) bool {
		// Local .lrc wins, zero network.
		if t.path != "" {
			for _, cand := range []string{
				filepath.Join(filepath.Dir(t.path),
					filepath.Base(t.path[:len(t.path)-len(filepath.Ext(t.path))])+".lrc"),
				filepath.Join(filepath.Dir(t.path), "lyrics.lrc"),
			} {
				if b, err := os.ReadFile(cand); err == nil && len(b) > 0 {
					s.execLog(ctx, `INSERT INTO music_lyrics (item_id,synced,plain,source)
						VALUES ($1,$2,'','local-lrc') ON CONFLICT (item_id) DO NOTHING`,
						t.id, string(b))
					return true
				}
			}
		}
		artist, title, ok := ParseTrackArtistTitle(t.name)
		if !ok {
			return false
		}
		synced, plain, err := FetchLyricsMode(ctx, artist, title, cfg)
		if err != nil {
			return false // transient: no negative cache, retry later
		}
		source := "lrclib"
		if synced == "" && plain == "" {
			source = "lrclib-miss"
		}
		s.execLog(ctx, `INSERT INTO music_lyrics (item_id,synced,plain,source)
			VALUES ($1,$2,$3,$4) ON CONFLICT (item_id) DO NOTHING`,
			t.id, synced, plain, source)
		return synced != "" || plain != ""
	})
	return hit
}

// scrapeArtistAvatars fills music_artists for the most-owned
// artists first: Deezer artist picture, then Wikipedia
// pageimage (zh, then en). Negative rows prevent re-querying.
func (s *Service) scrapeArtistAvatars(ctx context.Context, limit int, cfg MusicSettings) int {
	rows, err := s.pool.Query(ctx, `
		SELECT split_part(i.name,' - ',1) AS artist, count(*) AS c
		FROM items i JOIN libraries l ON l.id=i.library_id
		LEFT JOIN music_artists ma ON ma.name=split_part(i.name,' - ',1)
		WHERE l.type='music' AND i.type='audio' AND i.missing_rounds=0
		  AND i.name LIKE '% - %' AND ma.name IS NULL
		  AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')
		GROUP BY 1 ORDER BY c DESC LIMIT $1`, limit)
	if err != nil {
		return 0
	}
	var artists []string
	for rows.Next() {
		var a string
		var c int
		if err := rows.Scan(&a, &c); err == nil && a != "" {
			artists = append(artists, a)
		}
	}
	rows.Close()
	hit := runMusicWorkers(ctx, artists, 4, func(a string) bool {
		var avatar, source string
		if cfg.DomesticEnabled {
			avatar, source = domesticAvatar(ctx, a, cfg)
		}
		if avatar == "" && cfg.ForeignEnabled && cfg.DeezerEnabled {
			avatar, source = deezerArtistAvatar(ctx, a)
		}
		if avatar == "" && cfg.ForeignEnabled {
			avatar, source = wikipediaAvatar(ctx, a)
		}
		s.execLog(ctx, `INSERT INTO music_artists (name,avatar_url,source)
			VALUES ($1,$2,$3) ON CONFLICT (name) DO NOTHING`, a, avatar, source)
		return avatar != ""
	})
	return hit
}

func deezerArtistAvatar(ctx context.Context, artist string) (string, string) {
	u := "https://api.deezer.com/search/artist?limit=5&q=" + url.QueryEscape(artist)
	var body struct {
		Data []struct {
			Name       string `json:"name"`
			PictureXL  string `json:"picture_xl"`
			PictureBig string `json:"picture_big"`
		} `json:"data"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return "", ""
	}
	for _, d := range body.Data {
		pic := d.PictureXL
		if pic == "" {
			pic = d.PictureBig
		}
		// Deezer placeholder: .../images/artist//500x500...
		if pic == "" || strings.Contains(pic, "/artist//") {
			continue
		}
		return pic, "deezer"
	}
	return "", ""
}

func wikipediaAvatar(ctx context.Context, artist string) (string, string) {
	for _, lang := range []string{"zh", "en"} {
		u := "https://" + lang + ".wikipedia.org/w/api.php?action=query&format=json" +
			"&prop=pageimages&piprop=thumbnail&pithumbsize=500&redirects=1&titles=" +
			url.QueryEscape(artist)
		var body struct {
			Query struct {
				Pages map[string]struct {
					Thumbnail struct {
						Source string `json:"source"`
					} `json:"thumbnail"`
				} `json:"pages"`
			} `json:"query"`
		}
		if _, err := musicGetJSON(ctx, u, &body); err != nil {
			continue
		}
		for _, p := range body.Query.Pages {
			if p.Thumbnail.Source != "" {
				return p.Thumbnail.Source, "wikipedia-" + lang
			}
		}
	}
	return "", ""
}

// MusicScrapeStats is the scrape coverage snapshot shown on
// the 8360 home page.
type MusicScrapeStats struct {
	AlbumCover    int `json:"album_cover"`
	AlbumTotal    int `json:"album_total"`
	Compilation   int `json:"compilation_albums"`
	TrackDuration int `json:"track_duration"`
	TrackTotal    int `json:"track_total"`
	LyricsCached  int `json:"lyrics_cached"`
	LyricsHit     int `json:"lyrics_hit"`
	ArtistAvatar  int `json:"artist_avatar"`
	ArtistTotal   int `json:"artist_total"`
}

func (s *Service) MusicScrapeStats(ctx context.Context) MusicScrapeStats {
	var st MusicScrapeStats
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE i.poster_path<>''),
		       count(*),
		       count(*) FILTER (WHERE `+CompilationSQL()+`)
		FROM items i JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND i.type='album' AND i.missing_rounds=0`).
		Scan(&st.AlbumCover, &st.AlbumTotal, &st.Compilation)
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE i.runtime_ticks>0),count(*)
		FROM items i JOIN libraries l ON l.id=i.library_id
		WHERE l.type='music' AND i.type='audio' AND i.missing_rounds=0`).
		Scan(&st.TrackDuration, &st.TrackTotal)
	_ = s.pool.QueryRow(ctx, `
		SELECT count(*),count(*) FILTER (WHERE synced<>'' OR plain<>'')
		FROM music_lyrics`).Scan(&st.LyricsCached, &st.LyricsHit)
	_ = s.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM music_artists WHERE avatar_url<>''),
		       (SELECT count(DISTINCT split_part(i.name,' - ',1))
		        FROM items i JOIN libraries l ON l.id=i.library_id
		        WHERE l.type='music' AND i.type='audio' AND i.name LIKE '% - %'
		          AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists'))`).
		Scan(&st.ArtistAvatar, &st.ArtistTotal)
	return st
}

// MusicScrapeCoverage reports album cover coverage for the
// music library (有封面专辑/总数）.
func (s *Service) MusicScrapeCoverage(ctx context.Context) (covered, total int) {
	st := s.MusicScrapeStats(ctx)
	return st.AlbumCover, st.AlbumTotal
}

// cleanAlbumTerm strips collection-pack noise （群星《…》十倍音效
// MP3/WAV, brackets) so sources can match the real title.
func cleanAlbumTerm(name string) string {
	s := name
	if i := strings.Index(s, "《"); i >= 0 {
		if j := strings.Index(s[i:], "》"); j > 0 {
			inner := s[i+len("《") : i+j]
			prefix := strings.TrimSpace(s[:i])
			if prefix != "" && prefix != "群星" {
				return prefix + " " + inner
			}
			return inner
		}
	}
	for _, noise := range []string{"十倍音效", "MP3", "WAV", "FLAC", "[WAV]", "全新创作",
		"无损5.1", "无损", "5.1", "DTS-ES", "DTS", "UPDTS-WAV分轨", "WAV分轨", "分轨"} {
		s = strings.ReplaceAll(s, noise, " ")
	}
	return strings.Join(strings.Fields(s), " ")
}
