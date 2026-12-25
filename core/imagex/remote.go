package imagex

// ServeRemote proxies an externally-hosted image (music cover
// art / artist avatar from scrape sources) same-origin through
// the shared disk cache. Before this, the Subsonic cover path
// re-fetched the origin on every request with an unbounded
// io.Copy, and artist avatars were 302s that DS One drops.
//
// Guards: http(s) only, no URL credentials, 8MiB body cap,
// image sniff, 10s fetch timeout, at most 4 concurrent origin
// fetches (poster-wall bursts queue on the striped lock for
// the same URL and on the semaphore across URLs), negative
// cache 10min on failure. The URL comes from stored scrape
// metadata, never from the request. Cached bytes then serve
// through ServeFile, so thumbnail size params, ETag and
// Cache-Control match local posters exactly.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
)

const (
	remoteCoverMaxBytes = 8 << 20
	remoteNegCacheTTL   = 10 * time.Minute
)

var remoteFetchSem = make(chan struct{}, 4)
var remoteClient = httpx.NewClient(10 * time.Second)

// ServeRemote serves rawURL's image from cache/origin.
// Returns false when unavailable (caller serves placeholder).
func ServeRemote(w http.ResponseWriter, r *http.Request, rawURL string, log *slog.Logger) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil {
		return false
	}
	dir := imageCacheDir()
	if dir == "" {
		return false
	}
	key := sha256.Sum256([]byte(rawURL))
	keyHex := hex.EncodeToString(key[:])
	ext := strings.ToLower(filepath.Ext(u.Path))
	if !imageExts[ext] {
		ext = ".jpg"
	}
	cachePath := filepath.Join(dir, "remote-"+keyHex+ext)
	if _, err := os.Stat(cachePath); err == nil {
		touchCacheFile(cachePath)
		ServeFile(w, r, cachePath, log)
		return true
	}
	negPath := cachePath + ".neg"
	if fi, err := os.Stat(negPath); err == nil &&
		time.Since(fi.ModTime()) < remoteNegCacheTTL {
		return false
	}
	lock := &thumbLocks[key[0]%64]
	lock.Lock()
	defer lock.Unlock()
	if _, err := os.Stat(cachePath); err == nil {
		ServeFile(w, r, cachePath, log)
		return true
	}
	if err := fetchRemote(r.Context(), rawURL, cachePath); err != nil {
		_ = os.WriteFile(negPath, []byte("fail"), 0o644)
		if log != nil {
			log.Debug("remote cover fetch failed", "host", u.Host, "err", err)
		}
		return false
	}
	_ = os.Remove(negPath)
	maybePruneThumbCache(dir)
	ServeFile(w, r, cachePath, log)
	return true
}

func fetchRemote(ctx context.Context, rawURL, dst string) error {
	select {
	case remoteFetchSem <- struct{}{}:
		defer func() { <-remoteFetchSem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15")
	req.Header.Set("Accept", "image/*")
	resp, err := remoteClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &httpError{status: resp.Status}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, remoteCoverMaxBytes+1))
	if err != nil {
		return err
	}
	if len(body) == 0 || len(body) > remoteCoverMaxBytes ||
		!strings.HasPrefix(http.DetectContentType(body), "image/") {
		return &httpError{status: "bad image body"}
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".remote-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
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

type httpError struct{ status string }

func (e *httpError) Error() string { return "remote image: " + e.status }
