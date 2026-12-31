package imagex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ServeCollage renders a dynamic library cover: a 16:9 mosaic
// of up to four stored backdrop/poster paths (2x2 for four,
// split layouts for fewer), disk-cached by the path set. It
// returns false when no path could be loaded, so the caller can
// fall back to a single image / 404. TMDB-relative paths are
// fetched same-origin through the same fixed-host cache as
// ServeFile; arbitrary http(s) URLs are skipped, never fetched.
func ServeCollage(w http.ResponseWriter, r *http.Request,
	paths []string, log *slog.Logger) bool {
	req := ParseSize(r)
	tw, th := 1280, 720
	if req.W > 0 && req.W < tw {
		tw = req.W
		th = tw * 9 / 16
	}
	if req.H > 0 && req.H < th {
		th = req.H
		tw = th * 16 / 9
	}
	if tw < 16 || th < 9 {
		tw, th = 1280, 720
	}
	uniq := paths[:0:0]
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		uniq = append(uniq, p)
		if len(uniq) == 4 {
			break
		}
	}
	if len(uniq) == 0 {
		return false
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("collage|%dx%d|%s",
		tw, th, strings.Join(uniq, "\x00"))))
	keyHex := hex.EncodeToString(key[:])
	etag := `"` + keyHex[:32] + `"`
	dir := imageCacheDir()
	if dir != "" {
		cachePath := filepath.Join(dir, "collage-"+keyHex+".jpg")
		if _, err := os.Stat(cachePath); err == nil {
			serveCachedImage(w, r, cachePath, etag)
			return true
		}
		lock := &thumbLocks[key[0]%64]
		lock.Lock()
		if _, err := os.Stat(cachePath); err != nil {
			err = generateCollage(r.Context(), uniq, cachePath, tw, th)
			if err != nil && log != nil {
				log.Debug("library collage failed", "err", err)
			}
		}
		lock.Unlock()
		if _, err := os.Stat(cachePath); err == nil {
			maybePruneThumbCache(dir)
			serveCachedImage(w, r, cachePath, etag)
			return true
		}
	}
	// No cache dir: render in memory.
	img, err := renderCollage(r.Context(), uniq, tw, th)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("ETag", etag)
	_ = jpeg.Encode(w, img, &jpeg.Options{Quality: 85})
	return true
}

func generateCollage(ctx context.Context, paths []string,
	dst string, tw, th int) error {
	img, err := renderCollage(ctx, paths, tw, th)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".collage-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := jpeg.Encode(tmp, img, &jpeg.Options{Quality: 85}); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	return os.Rename(tmpName, dst)
}

func renderCollage(ctx context.Context, paths []string,
	tw, th int) (image.Image, error) {
	imgs := []image.Image{}
	for _, p := range paths {
		if img, err := loadStoredImage(ctx, p); err == nil {
			imgs = append(imgs, img)
		}
	}
	if len(imgs) == 0 {
		return nil, fmt.Errorf("collage: no loadable image")
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, tw, th))
	draw.Draw(canvas, canvas.Bounds(),
		&image.Uniform{color.NRGBA{24, 24, 28, 255}},
		image.Point{}, draw.Src)
	tiles := collageTiles(len(imgs), tw, th)
	for i, rect := range tiles {
		tile := coverCrop(imgs[i], rect.Dx(), rect.Dy())
		draw.Draw(canvas, rect, tile, image.Point{}, draw.Src)
	}
	return flattenOnWhite(canvas), nil
}

func collageTiles(n, tw, th int) []image.Rectangle {
	switch n {
	case 1:
		return []image.Rectangle{image.Rect(0, 0, tw, th)}
	case 2:
		return []image.Rectangle{
			image.Rect(0, 0, tw/2, th), image.Rect(tw/2, 0, tw, th)}
	case 3:
		return []image.Rectangle{
			image.Rect(0, 0, tw/2, th),
			image.Rect(tw/2, 0, tw, th/2),
			image.Rect(tw/2, th/2, tw, th)}
	default:
		return []image.Rectangle{
			image.Rect(0, 0, tw/2, th/2), image.Rect(tw/2, 0, tw, th/2),
			image.Rect(0, th/2, tw/2, th), image.Rect(tw/2, th/2, tw, th)}
	}
}

// coverCrop center-crops src to the tile aspect, then scales to
// exactly tw x th (upscaling small art: a soft tile beats a gap).
func coverCrop(src image.Image, tw, th int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	cw, ch := sw, sw*th/tw
	if ch > sh {
		ch, cw = sh, sh*tw/th
	}
	if cw < 1 {
		cw = 1
	}
	if ch < 1 {
		ch = 1
	}
	x0 := b.Min.X + (sw-cw)/2
	y0 := b.Min.Y + (sh-ch)/2
	cropped := image.NewNRGBA(image.Rect(0, 0, cw, ch))
	draw.Draw(cropped, cropped.Bounds(), src,
		image.Point{x0, y0}, draw.Src)
	if cw == tw && ch == th {
		return cropped
	}
	if cw >= tw && ch >= th {
		return downscale(cropped, tw, th)
	}
	// Nearest-neighbour upscale for small sources.
	dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
	for y := 0; y < th; y++ {
		sy := y * ch / th
		for x := 0; x < tw; x++ {
			dst.SetNRGBA(x, y, cropped.NRGBAAt(x*cw/tw, sy))
		}
	}
	return dst
}

// loadStoredImage decodes one stored path: TMDB-relative via
// the disk cache (w500), local file directly. http(s) URLs are
// refused (never fetch arbitrary remote bytes).
func loadStoredImage(ctx context.Context, storedPath string) (image.Image, error) {
	path := storedPath
	if isTMDBPath(storedPath) {
		dir := imageCacheDir()
		if dir == "" {
			return nil, fmt.Errorf("collage: no image cache dir")
		}
		segment := "w500"
		key := sha256.Sum256([]byte(segment + storedPath))
		ext := strings.ToLower(filepath.Ext(storedPath))
		path = filepath.Join(dir,
			"tmdb-"+hex.EncodeToString(key[:])+ext)
		if _, err := os.Stat(path); err != nil {
			lock := &thumbLocks[key[0]%64]
			lock.Lock()
			if _, serr := os.Stat(path); serr != nil {
				err = fetchTMDB(ctx,
					tmdbImagePrefix()+segment+storedPath, path)
			}
			lock.Unlock()
			if err != nil {
				return nil, err
			}
		}
	} else {
		if strings.HasPrefix(storedPath, "http://") ||
			strings.HasPrefix(storedPath, "https://") {
			return nil, fmt.Errorf("collage: remote URL skipped")
		}
		if !filepath.IsAbs(storedPath) {
			clean := filepath.Clean(storedPath)
			if clean == ".." ||
				strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("collage: traversal refused")
			}
		}
		path = ResolvePath(storedPath)
		if !imageExts[strings.ToLower(filepath.Ext(path))] {
			return nil, fmt.Errorf("collage: not an image path")
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.IsDir() ||
		fi.Size() > maxImageBytes {
		return nil, fmt.Errorf("collage: bad file")
	}
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageSide || cfg.Height > maxImageSide ||
		int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return nil, fmt.Errorf("collage: bad dimensions")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	release, ok := acquireDecode() // E1: same cap as thumbnails
	if !ok {
		return nil, fmt.Errorf("collage: decode queue timeout")
	}
	defer release()
	img, _, err := image.Decode(io.LimitReader(f, maxImageBytes))
	return img, err
}
