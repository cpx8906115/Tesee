// Package imagex serves poster/backdrop/person images with
// thumbnail variants, shared by Tesea and Teseo. Extracted
// 2026-12-15 (stage 2) from the two repos' mediaserver/image.go
// plus ResolvePath from playback.go. The two copies had
// diverged in three small ways, unified here: Tesea resolved
// symlinks into the thumbnail cache key, Teseo cached the
// cache-dir resolution per env value; both behaviours are
// kept. Env vars use the TESEA_ prefix.
package imagex

// Poster/backdrop/person image serving with thumbnail variants.
//
// Contract (admin poster endpoint, Emby Images endpoint, person
// images — all funnel through ServeFile):
//
//   - Size parameters: w / width / maxWidth and h / height /
//     maxHeight (Emby clients send maxWidth/maxHeight), plus
//     quality (40–95, default 82) and format=jpg|png. A w-only or
//     h-only request snaps UP to the next tier
//     (92/154/185/342/500/780/1280) so arbitrary client sizes share
//     cache entries; a w+h box fits exactly inside the box.
//     Aspect is always preserved and images are never upscaled —
//     a request at/above the original size serves the original.
//   - No size parameter: the original file, as before (detail
//     views), now with an ETag for revalidation.
//   - TMDB-relative paths are fetched server-side from the
//     configured TMDB image host (tmdb_image_base_url, default
//     image.tmdb.org) at the matching size segment
//     (w92…w1280, original above that), disk-cached, and served
//     same-origin: clients on networks that cannot reach the
//     TMDB CDN (2026-12-16: phone webview poster wall all
//     broken images while the NAS reached TMDB in ~0.1s) still
//     get posters. Only the internally constructed TMDB URL is
//     fetched (stored path validated to a bare filename), so
//     this is not an open proxy; on fetch failure it falls
//     back to the old redirect. Absolute http(s) poster URLs
//     still redirect unchanged — arbitrary remote bytes are
//     never proxied or fetched (SSRF/cache poisoning).
//   - Local files are downscaled (area-average) and re-encoded as
//     JPEG (PNG when format=png, e.g. for transparency) into a
//     disk cache keyed by sha256(source path+size+mtime+target+
//     format+quality); the cache filename carries no user input.
//     WebP encoding is not in the stdlib and no new dependency is
//     taken for it: format=webp / Accept: image/webp therefore
//     still returns JPEG, which every client that asks for WebP
//     also accepts. A source the stdlib cannot decode (e.g. a
//     WebP original) falls back to serving the original bytes.
//   - Responses carry Cache-Control (1d original, 7d thumbnail)
//     and a strong ETag; If-None-Match revalidates to 304 via
//     http.ServeContent.
//   - Traversal hardening: relative stored paths containing ".."
//     are refused, the extension must be an image type, and the
//     sniffed content type must be image/* (a symlink named
//     poster.jpg pointing at a text file is not served). Decode
//     is capped (file size, dimensions, pixels) against bombs.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // register GIF decoder for image.Decode
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SizeReq is one parsed size request; zero W/H = unconstrained.
type SizeReq struct {
	W, H    int
	Quality int
	Format  string // "jpg" (default) or "png"
}

func (r SizeReq) Active() bool { return r.W > 0 || r.H > 0 }

var imageTiers = []int{92, 154, 185, 342, 500, 780, 1280}

const (
	// MaxThumbDim caps any requested thumbnail dimension.
	MaxThumbDim      = 2048
	maxImageBytes    = 32 << 20 // decode cap; originals stream uncapped
	maxImagePixels   = 40_000_000
	maxImageSide     = 12000
	defaultQuality   = 82
	thumbCacheMaxAge = 7 * 24 * time.Hour
)

// ParseSize reads the size parameters. Invalid values are
// ignored (treated as unconstrained) rather than erroring: image
// URLs come from many clients and a bad parameter must not blank
// the poster wall.
func ParseSize(r *http.Request) SizeReq {
	q := r.URL.Query()
	get := func(names ...string) int {
		for _, name := range names {
			if v := q.Get(name); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					if n > MaxThumbDim {
						n = MaxThumbDim
					}
					return n
				}
			}
		}
		return 0
	}
	req := SizeReq{
		W:       get("w", "width", "maxWidth", "MaxWidth", "maxwidth"),
		H:       get("h", "height", "maxHeight", "MaxHeight", "maxheight"),
		Quality: defaultQuality,
		Format:  "jpg",
	}
	if v := q.Get("quality"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			req.Quality = min(max(n, 40), 95)
		}
	}
	switch strings.ToLower(q.Get("format")) {
	case "png":
		req.Format = "png"
	}
	// Snap single-dimension requests up to a shared tier.
	if req.W > 0 && req.H == 0 {
		req.W = snapTier(req.W)
	}
	if req.H > 0 && req.W == 0 {
		req.H = snapTier(req.H)
	}
	return req
}

func snapTier(n int) int {
	for _, tier := range imageTiers {
		if n <= tier {
			return tier
		}
	}
	return n
}

// tmdbSizeSegment picks the TMDB image size for a request.
func tmdbSizeSegment(req SizeReq) string {
	if !req.Active() {
		return "w500"
	}
	// TMDB sizes are width-based; a height-only request maps to the
	// same tier list (poster aspect makes this close enough, and
	// the client scales to fit anyway).
	want := req.W
	if want == 0 {
		want = req.H
	}
	for _, tier := range []int{92, 154, 185, 342, 500, 780, 1280} {
		if want <= tier {
			return fmt.Sprintf("w%d", tier)
		}
	}
	return "original"
}

// RedirectURLFor resolves a stored poster/backdrop path to a
// redirect target sized per req, or "" for a local file.
func RedirectURLFor(path string, req SizeReq) string {
	switch {
	case path == "":
		return ""
	case strings.HasPrefix(path, "http://"), strings.HasPrefix(path, "https://"):
		return path
	case strings.HasPrefix(path, "/"):
		// TMDB relative path ("/abc.jpg") vs local absolute path:
		// TMDB paths have no directory depth beyond the file.
		if !strings.Contains(strings.TrimPrefix(path, "/"), "/") {
			return tmdbImagePrefix() + tmdbSizeSegment(req) + path
		}
	}
	return ""
}

// RedirectURL is the unsized form (w500), kept for callers
// that do not carry a request.
func RedirectURL(path string) string {
	return RedirectURLFor(path, SizeReq{})
}

// DefaultTMDBImageBaseURL is the stock TMDB image CDN origin
// (settings tmdb_image_base_url overrides it, Symedia parity).
const DefaultTMDBImageBaseURL = "https://image.tmdb.org"

// tmdbImageBase is the effective TMDB image CDN prefix
// ("<base>/t/p/"); a var so tests can point it at a local
// server. Guarded by tmdbImageBaseMu for the settings setter;
// tests assign it directly while no request is in flight.
var (
	tmdbImageBaseMu sync.RWMutex
	tmdbImageBase   = DefaultTMDBImageBaseURL + "/t/p/"
)

// SetTMDBImageBaseURL installs the tmdb_image_base_url setting
// (e.g. a mirror "https://tmdb-img.example.com"; a trailing
// "/t/p" is tolerated). Empty restores the default. An invalid
// value restores the default, logs a warning and returns the
// error so the caller can surface it.
func SetTMDBImageBaseURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		tmdbImageBaseMu.Lock()
		tmdbImageBase = DefaultTMDBImageBaseURL + "/t/p/"
		tmdbImageBaseMu.Unlock()
		return nil
	}
	base := strings.TrimSuffix(strings.TrimRight(raw, "/"), "/t/p")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		tmdbImageBaseMu.Lock()
		tmdbImageBase = DefaultTMDBImageBaseURL + "/t/p/"
		tmdbImageBaseMu.Unlock()
		slog.Warn("imagex: TMDB 图片域名设置无效，回退默认", "value", raw)
		return fmt.Errorf("invalid tmdb image base url %q", raw)
	}
	tmdbImageBaseMu.Lock()
	tmdbImageBase = base + "/t/p/"
	tmdbImageBaseMu.Unlock()
	return nil
}

// tmdbImagePrefix returns the effective "<base>/t/p/" prefix.
func tmdbImagePrefix() string {
	tmdbImageBaseMu.RLock()
	defer tmdbImageBaseMu.RUnlock()
	return tmdbImageBase
}

// TMDBImageURL builds a poster/backdrop URL for a TMDB-relative
// path ("/abc.jpg") at a size segment ("w185"/"w500"/...),
// honouring tmdb_image_base_url. Absolute http(s) paths pass
// through; anything else returns "".
func TMDBImageURL(size, path string) string {
	if strings.HasPrefix(path, "http://") ||
		strings.HasPrefix(path, "https://") {
		return path
	}
	if !strings.HasPrefix(path, "/") || size == "" {
		return ""
	}
	return tmdbImagePrefix() + size + path
}

// isTMDBPath reports whether a stored path is a TMDB-relative
// image path ("/abc.jpg"): a bare filename, image extension,
// no directory depth (that would be a local absolute path).
func isTMDBPath(path string) bool {
	if len(path) < 2 || path[0] != '/' ||
		strings.Contains(path[1:], "/") {
		return false
	}
	for _, c := range path[1:] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return imageExts[strings.ToLower(filepath.Ext(path))]
}

// tmdbNegCacheTTL bounds how long a failed TMDB fetch suppresses
// retries (the redirect fallback still serves the client).
// Transient failures (network/5xx) retry soon; only a real
// 404 earns the long negative cache. Marker content records
// which: "404" vs "transient".
const tmdbNegCacheTTL = time.Hour
const tmdbNegCacheTransientTTL = 2 * time.Minute

// serveTMDB serves a TMDB-relative image same-origin from the
// disk cache, fetching it from the configured TMDB image host on first use.
// Fetch failure falls back to the redirect (no worse than
// before); a cached copy is served even if TMDB is down.
func serveTMDB(w http.ResponseWriter, r *http.Request,
	storedPath string, req SizeReq, log *slog.Logger) {
	segment := tmdbSizeSegment(req)
	key := sha256.Sum256([]byte(segment + storedPath))
	keyHex := hex.EncodeToString(key[:])
	etag := `"` + keyHex[:32] + `"`
	ext := strings.ToLower(filepath.Ext(storedPath))
	if dir := imageCacheDir(); dir != "" {
		cachePath := filepath.Join(dir, "tmdb-"+keyHex+ext)
		if _, err := os.Stat(cachePath); err == nil {
			serveCachedImage(w, r, cachePath, etag)
			return
		}
		// Negative cache: a dead TMDB path (404) previously
		// re-fetched on every poster-wall render (up to the 15s
		// timeout each) before redirecting to the same dead URL.
		negPath := cachePath + ".neg"
		negTTL := tmdbNegCacheTransientTTL
		if b, err := os.ReadFile(negPath); err == nil && string(b) == "404" {
			negTTL = tmdbNegCacheTTL
		}
		if fi, err := os.Stat(negPath); err == nil &&
			time.Since(fi.ModTime()) < negTTL {
			http.Redirect(w, r, tmdbImagePrefix()+segment+storedPath,
				http.StatusFound)
			return
		}
		lock := &thumbLocks[key[0]%64]
		lock.Lock()
		_, statErr := os.Stat(cachePath)
		if statErr != nil {
			statErr = fetchTMDB(r.Context(),
				tmdbImagePrefix()+segment+storedPath, cachePath)
			if statErr != nil {
				kind := "transient"
				if errors.Is(statErr, errTMDBNotFound) {
					kind = "404"
				}
				_ = os.WriteFile(negPath, []byte(kind), 0o644)
			} else {
				_ = os.Remove(negPath)
			}
		}
		lock.Unlock()
		if statErr == nil {
			maybePruneThumbCache(dir)
			serveCachedImage(w, r, cachePath, etag)
			return
		}
		if log != nil {
			log.Debug("tmdb image fetch failed, redirecting",
				"path", storedPath, "err", statErr)
		}
	}
	http.Redirect(w, r, tmdbImagePrefix()+segment+storedPath,
		http.StatusFound)
}

var errTMDBNotFound = errors.New("tmdb image: 404")

// fetchTMDB downloads one TMDB image to dst atomically,
// refusing non-200, oversized or non-image responses.
func fetchTMDB(ctx context.Context, url, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx,
		http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("User-Agent", "Tesea image cache")
	client, err := imageHTTPClient(url, 15*time.Second)
	if err != nil {
		return err
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errTMDBNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tmdb image: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return err
	}
	if len(body) == 0 || len(body) > maxImageBytes ||
		!strings.HasPrefix(http.DetectContentType(body), "image/") {
		return fmt.Errorf("tmdb image: bad body (%d bytes)", len(body))
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmdb-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after rename
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	return os.Rename(tmpName, dst)
}

// touchCacheFile refreshes a cache file's mtime at most
// hourly so pruneThumbCache evicts by last access (true LRU),
// not by generation time: a poster served daily must not be
// evicted as "old" while one-hit wonders stay (B组
// 2026-12-25). The stat+chtimes pair is throttled by the
// mtime itself.
func touchCacheFile(path string) {
	if fi, err := os.Stat(path); err == nil &&
		time.Since(fi.ModTime()) > time.Hour {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
}

// serveCachedImage serves a disk-cached image with the
// thumbnail cache headers (7d + ETag revalidation).
func serveCachedImage(w http.ResponseWriter, r *http.Request,
	path, etag string) {
	touchCacheFile(path)
	maybePruneThumbCache(filepath.Dir(path))
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control",
		fmt.Sprintf("private, max-age=%d", int(thumbCacheMaxAge/time.Second)))
	w.Header().Set("ETag", etag)
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), f)
}

var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	".gif": true, ".bmp": true, ".avif": true, ".heic": true,
	".heif": true,
}

// ServeFile serves one stored image path (item poster/backdrop,
// person poster, sidecar file) honouring the request's size params.
// log may be nil (thumbnail failures then go unlogged).
func ServeFile(w http.ResponseWriter, r *http.Request, storedPath string, log *slog.Logger) {
	req := ParseSize(r)
	if isTMDBPath(storedPath) {
		serveTMDB(w, r, storedPath, req, log)
		return
	}
	if u := RedirectURLFor(storedPath, req); u != "" {
		http.Redirect(w, r, u, http.StatusFound)
		return
	}
	// Relative traversal in a stored path is never legitimate:
	// imported rows are "media-images/<file>" or absolute.
	if !filepath.IsAbs(storedPath) {
		clean := filepath.Clean(storedPath)
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			http.Error(w, "no image", http.StatusNotFound)
			return
		}
	}
	path := ResolvePath(storedPath)
	if !imageExts[strings.ToLower(filepath.Ext(path))] {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	// Sniff: extension alone does not make it an image (symlink to
	// a text file). AVIF/HEIC sniff as octet-stream in stdlib;
	// those extensions are allowed through to the original serve.
	head := make([]byte, 512)
	n, _ := f.ReadAt(head, 0)
	ct := http.DetectContentType(head[:n])
	ext := strings.ToLower(filepath.Ext(path))
	if !strings.HasPrefix(ct, "image/") &&
		ext != ".avif" && ext != ".heic" && ext != ".heif" {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	if req.Active() && fi.Size() <= maxImageBytes {
		if thumb, etag, ok := thumbnail(path, fi, req, log); ok {
			serveThumb(w, r, thumb, etag, req.Format)
			return
		}
		// Undecodable / already small enough: original below.
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("ETag", imageETag(path, fi))
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), f)
}

func imageETag(path string, fi os.FileInfo) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d",
		path, fi.Size(), fi.ModTime().UnixNano())))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func serveThumb(w http.ResponseWriter, r *http.Request, thumbPath, etag, format string) {
	f, err := os.Open(thumbPath)
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	name := "poster.jpg"
	if format == "png" {
		name = "poster.png"
	}
	w.Header().Set("Cache-Control",
		fmt.Sprintf("private, max-age=%d", int(thumbCacheMaxAge/time.Second)))
	w.Header().Set("ETag", etag)
	w.Header().Set("Vary", "Accept")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// thumbLocks stripes thumbnail generation so a poster-wall burst
// for the same image generates once, without serializing distinct
// images behind one global lock.
var thumbLocks [64]sync.Mutex

// decodeSem caps concurrent image decode+downscale+encode at 2
// (E1): under the 1.05-core container cap a poster-wall burst of
// uncached thumbnails otherwise timeshares the single core and
// starves playback/API. Cache hits never touch it. A waiter
// that cannot get a slot within decodeWaitTimeout gives up and
// the caller serves the original — a slower poster beats a
// queued connection pile-up.
var decodeSem = make(chan struct{}, 2)

const decodeWaitTimeout = 10 * time.Second

func acquireDecode() (release func(), ok bool) {
	select {
	case decodeSem <- struct{}{}:
		return func() { <-decodeSem }, true
	case <-time.After(decodeWaitTimeout):
		return nil, false
	}
}

// thumbnail returns the cached thumbnail path for (source, req),
// generating it on first use. ok=false means "serve the original"
// (already fits, undecodable, or cache unavailable).
func thumbnail(srcPath string, fi os.FileInfo, req SizeReq, log *slog.Logger) (string, string, bool) {
	// Dimensions first (header only) for the no-upscale check and
	// the target size; this also rejects decode bombs early.
	cfgFile, err := os.Open(srcPath)
	if err != nil {
		return "", "", false
	}
	cfg, _, err := image.DecodeConfig(cfgFile)
	cfgFile.Close()
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageSide || cfg.Height > maxImageSide ||
		int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return "", "", false
	}
	tw, th := TargetDims(cfg.Width, cfg.Height, req)
	if tw >= cfg.Width && th >= cfg.Height {
		return "", "", false // never upscale; original is smaller/equal
	}
	abs := srcPath
	if resolved, err := filepath.EvalSymlinks(srcPath); err == nil {
		abs = resolved
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%dx%d|%s|%d",
		abs, fi.Size(), fi.ModTime().UnixNano(), tw, th, req.Format, req.Quality)))
	keyHex := hex.EncodeToString(key[:])
	etag := `"` + keyHex[:32] + `"`
	dir := imageCacheDir()
	if dir == "" {
		return "", "", false
	}
	ext := ".jpg"
	if req.Format == "png" {
		ext = ".png"
	}
	thumbPath := filepath.Join(dir, keyHex+ext)
	if _, err := os.Stat(thumbPath); err == nil {
		touchCacheFile(thumbPath)
		maybePruneThumbCache(dir)
		return thumbPath, etag, true
	}
	lock := &thumbLocks[key[0]%64]
	lock.Lock()
	defer lock.Unlock()
	if _, err := os.Stat(thumbPath); err == nil {
		touchCacheFile(thumbPath)
		return thumbPath, etag, true
	}
	if err := generateThumb(srcPath, thumbPath, tw, th, req); err != nil {
		if log != nil {
			log.Debug("thumbnail generation failed, serving original",
				"path", srcPath, "err", err)
		}
		return "", "", false
	}
	maybePruneThumbCache(dir)
	return thumbPath, etag, true
}

// TargetDims fits (w,h) inside the request box, preserving aspect,
// never upscaling.
func TargetDims(w, h int, req SizeReq) (int, int) {
	scale := 1.0
	if req.W > 0 && float64(req.W)/float64(w) < scale {
		scale = float64(req.W) / float64(w)
	}
	if req.H > 0 && float64(req.H)/float64(h) < scale {
		scale = float64(req.H) / float64(h)
	}
	tw := max(1, int(float64(w)*scale+0.5))
	th := max(1, int(float64(h)*scale+0.5))
	return tw, th
}

// imageCacheDir resolves (and creates) the thumbnail cache dir:
// $TESEA_IMAGE_CACHE_DIR, else $TESEA_DATA_DIR + /image-cache, else
// ./data/image-cache, else a temp dir. "" when nothing is writable.
// Resolution is cached per env value (was MkdirAll per request);
// the env key keeps tests that repoint the dir working.
var imageCacheDirCache struct {
	sync.Mutex
	env string
	dir string
}

func imageCacheDir() string {
	env := envFirst("IMAGE_CACHE_DIR") + "\x00" + envFirst("DATA_DIR")
	imageCacheDirCache.Lock()
	defer imageCacheDirCache.Unlock()
	if imageCacheDirCache.env == env && imageCacheDirCache.dir != "" {
		return imageCacheDirCache.dir
	}
	dir := resolveImageCacheDir()
	imageCacheDirCache.env, imageCacheDirCache.dir = env, dir
	return dir
}

func resolveImageCacheDir() string {
	candidates := []string{envFirst("IMAGE_CACHE_DIR")}
	if d := envFirst("DATA_DIR"); d != "" {
		candidates = append(candidates, filepath.Join(d, "image-cache"))
	}
	candidates = append(candidates,
		filepath.Join("data", "image-cache"),
		filepath.Join(os.TempDir(), "tesea-image-cache"))
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return dir
		}
	}
	return ""
}

var pruneState struct {
	sync.Mutex
	last time.Time
}

// maybePruneThumbCache bounds the image cache in the
// background, at most once per pruneInterval: files untouched
// (last access, see touchCacheFile) for 90 days go first
// (cache keys embed the source mtime, so replaced posters
// orphan their old thumbnails), then least-recently-used
// first until the cache fits the size cap
// (TESEA_IMAGE_CACHE_MAX_MB, default 512MB — the production cache
// sat at 156MB/1014 files with 55GB disk free, so 512MB
// bounds growth without thrashing the poster wall; 0 = no
// cap). Triggered from cache hits as well as generations
// (B组 2026-12-25: write-only triggering at 24h intervals
// let a read-mostly cache drift unbounded between writes).
const pruneInterval = time.Hour

func maybePruneThumbCache(dir string) {
	pruneState.Lock()
	if time.Since(pruneState.last) < pruneInterval {
		pruneState.Unlock()
		return
	}
	pruneState.last = time.Now()
	pruneState.Unlock()
	logx.Go(nil, "thumb-cache-prune", func() { pruneThumbCache(dir, thumbCacheMaxBytes()) })
}

func thumbCacheMaxBytes() int64 {
	if v := envFirst("IMAGE_CACHE_MAX_MB"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n << 20
		}
	}
	return 512 << 20
}

func pruneThumbCache(dir string, maxBytes int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type file struct {
		name string
		size int64
		mod  time.Time
	}
	cutoff := time.Now().Add(-90 * 24 * time.Hour)
	var files []file
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		files = append(files, file{e.Name(), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if maxBytes <= 0 || total <= maxBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= maxBytes {
			break
		}
		if os.Remove(filepath.Join(dir, f.name)) == nil {
			total -= f.size
		}
	}
}

// generateThumb decodes src, downscales to tw×th and encodes to
// dst atomically (temp file + rename in the cache dir).
func generateThumb(srcPath, dstPath string, tw, th int, req SizeReq) error {
	release, ok := acquireDecode()
	if !ok {
		return fmt.Errorf("thumbnail decode queue timeout")
	}
	defer release()
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	img, _, err := image.Decode(io.LimitReader(f, maxImageBytes))
	if err != nil {
		return err
	}
	scaled := downscale(img, tw, th)
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".thumb-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after rename
	if req.Format == "png" {
		err = png.Encode(tmp, scaled)
	} else {
		err = jpeg.Encode(tmp, flattenOnWhite(scaled),
			&jpeg.Options{Quality: req.Quality})
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	return os.Rename(tmpName, dstPath)
}

// downscale area-averages src into tw×th (both <= source dims).
// Each destination pixel averages the source rectangle it covers,
// which stays clean at large ratios where point sampling aliases.
// The source is converted to NRGBA once and read via Pix directly:
// per-pixel interface conversion was seconds-slow on a 1000×1500
// poster under the container CPU cap.
func downscale(src image.Image, tw, th int) *image.NRGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	nrgba, ok := src.(*image.NRGBA)
	if !ok {
		nrgba = image.NewNRGBA(image.Rect(0, 0, sw, sh))
		draw.Draw(nrgba, nrgba.Bounds(), src, b.Min, draw.Src)
	} else if b.Min != (image.Point{}) {
		shifted := image.NewNRGBA(image.Rect(0, 0, sw, sh))
		draw.Draw(shifted, shifted.Bounds(), src, b.Min, draw.Src)
		nrgba = shifted
	}
	dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
	for y := 0; y < th; y++ {
		y0 := y * sh / th
		y1 := (y + 1) * sh / th
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < tw; x++ {
			x0 := x * sw / tw
			x1 := (x + 1) * sw / tw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var rSum, gSum, bSum, aSum, count uint64
			for sy := y0; sy < y1; sy++ {
				row := nrgba.Pix[sy*nrgba.Stride:]
				for sx := x0; sx < x1; sx++ {
					p := row[sx*4:]
					rSum += uint64(p[0])
					gSum += uint64(p[1])
					bSum += uint64(p[2])
					aSum += uint64(p[3])
					count++
				}
			}
			off := dst.PixOffset(x, y)
			dst.Pix[off] = uint8(rSum / count)
			dst.Pix[off+1] = uint8(gSum / count)
			dst.Pix[off+2] = uint8(bSum / count)
			dst.Pix[off+3] = uint8(aSum / count)
		}
	}
	return dst
}

// flattenOnWhite composites alpha over white for JPEG (posters are
// opaque in practice; transparent PNGs would otherwise go black).
func flattenOnWhite(src *image.NRGBA) image.Image {
	b := src.Bounds()
	dst := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := src.NRGBAAt(x, y)
			a := uint32(c.A)
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((uint32(c.R)*a + 255*(255-a)) / 255),
				G: uint8((uint32(c.G)*a + 255*(255-a)) / 255),
				B: uint8((uint32(c.B)*a + 255*(255-a)) / 255),
				A: 255,
			})
		}
	}
	return dst
}

// Warm pre-generates the cached variant ServeFile would
// serve for storedPath at req size, without a request: TMDB
// paths fetch into the disk cache, local files generate the
// thumbnail. Absolute http(s) URLs are skipped (arbitrary
// remote bytes are never fetched here; ServeRemote owns
// those). Already-cached variants are a stat, so callers may
// warm speculatively (8320 home poster prewarm, B组
// 2026-12-25). Best-effort: failures are silent, the real
// request retries through the normal path.
func Warm(ctx context.Context, storedPath string, req SizeReq, log *slog.Logger) {
	if storedPath == "" || strings.HasPrefix(storedPath, "http://") ||
		strings.HasPrefix(storedPath, "https://") {
		return
	}
	if isTMDBPath(storedPath) {
		segment := tmdbSizeSegment(req)
		key := sha256.Sum256([]byte(segment + storedPath))
		dir := imageCacheDir()
		if dir == "" {
			return
		}
		ext := strings.ToLower(filepath.Ext(storedPath))
		cachePath := filepath.Join(dir,
			"tmdb-"+hex.EncodeToString(key[:])+ext)
		if _, err := os.Stat(cachePath); err == nil {
			return
		}
		lock := &thumbLocks[key[0]%64]
		lock.Lock()
		defer lock.Unlock()
		if _, err := os.Stat(cachePath); err == nil {
			return
		}
		if err := fetchTMDB(ctx, tmdbImagePrefix()+segment+storedPath,
			cachePath); err == nil {
			maybePruneThumbCache(dir)
		}
		return
	}
	if !filepath.IsAbs(storedPath) {
		clean := filepath.Clean(storedPath)
		if clean == ".." ||
			strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return
		}
	}
	path := ResolvePath(storedPath)
	if !imageExts[strings.ToLower(filepath.Ext(path))] {
		return
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() > maxImageBytes {
		return
	}
	if req.Active() {
		_, _, _ = thumbnail(path, fi, req, log)
	}
}

// envFirst reads TESEA_<suffix>.
func envFirst(suffix string) string {
	return os.Getenv("TESEA_" + suffix)
}

// ResolvePath maps a stored relative image path (imported
// Tesee rows carry "media-images/<file>") to an on-disk file.
// Candidates: $TESEA_IMAGE_DIR, /data, $TESEA_DATA_DIR, /data/app,
// then the path as-is. The Tesee image tree is mounted read-only
// at /data/media-images in the single-container deployment.
func ResolvePath(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	clean := filepath.Clean(path)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return path
	}
	for _, base := range []string{envFirst("IMAGE_DIR"), "/data",
		envFirst("DATA_DIR"), "/data/app"} {
		if base == "" {
			continue
		}
		cand := filepath.Join(base, clean)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
		// IMAGE_DIR may point at the media-images dir itself.
		if filepath.Base(clean) != clean {
			cand = filepath.Join(base, filepath.Base(clean))
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
	}
	return path
}
