package mediaserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/imagex"
)

// Dynamic library covers: players only request a CollectionFolder
// image when Views advertises ImageTags (previously empty, so
// "我的媒体" cards were blank even though the image endpoint
// existed). The cover is a 16:9 mosaic of four covers picked
// from the newest 24 top-level items, rotating daily; the tag
// carries the picked ids + day so clients refetch on rotation
// or when new items land.

type libraryCoverPick struct {
	ID       int64
	Poster   string
	Backdrop string
}

func decodableArt(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".jpg") ||
		strings.HasSuffix(lower, ".jpeg") ||
		strings.HasSuffix(lower, ".png") ||
		strings.HasSuffix(lower, ".gif")
}

func (p libraryCoverPick) art() string {
	// Stdlib cannot decode WebP/AVIF/HEIC local art; prefer a
	// decodable poster over a WebP backdrop for the mosaic.
	if decodableArt(p.Backdrop) {
		return p.Backdrop
	}
	if decodableArt(p.Poster) {
		return p.Poster
	}
	if p.Backdrop != "" {
		return p.Backdrop
	}
	return p.Poster
}

type coverCacheEntry struct {
	picks []libraryCoverPick
	at    time.Time
}

// libraryCoverPicks is cached per library for the stats TTL
// (45s): Views asks for every library's picks on each player
// home open, and the DISTINCT ON scan over the whole library
// reran each time (B组 2026-12-25). The mutex doubles as a
// singleflight gate, like libsMu/statsMu. A scan landing new
// art may lag one TTL, same as library counts.
func (s *Service) libraryCoverPicks(ctx context.Context,
	libID int64) []libraryCoverPick {
	s.coverMu.Lock()
	defer s.coverMu.Unlock()
	if e, ok := s.coverCache[libID]; ok &&
		time.Since(e.at) < libStatsCacheTTL {
		return e.picks
	}
	picks := s.libraryCoverPicksFresh(ctx, libID)
	if s.coverCache == nil {
		s.coverCache = map[int64]coverCacheEntry{}
	}
	s.coverCache[libID] = coverCacheEntry{picks: picks, at: time.Now()}
	return picks
}

func (s *Service) libraryCoverPicksFresh(ctx context.Context,
	libID int64) []libraryCoverPick {
	// Newest-400 prefilter before the DISTINCT ON fold: the
	// mosaic pool is the newest 24 distinct titles, so
	// folding the whole library (music: ~9k albums) to find
	// them was pure waste. 400 newest rows hold >=48 distinct
	// titles unless duplicates are extreme, in which case a
	// smaller pool still renders a mosaic.
	rows, err := s.pool.Query(ctx, `
SELECT id, poster_path, backdrop_path FROM (
  SELECT DISTINCT ON (k)
         id, poster_path, backdrop_path, added_at
  FROM (
    SELECT id, poster_path, backdrop_path, added_at,
           COALESCE(NULLIF(tmdb_id,0), -id) AS k
    FROM items
    WHERE library_id=$1 AND parent_id IS NULL AND missing_rounds=0
      AND type IN ('movie','series','video','folder','album','audiobook','audio')
      AND (poster_path <> '' OR backdrop_path <> '')
    ORDER BY added_at DESC, id DESC LIMIT 400
  ) recent
  ORDER BY k, added_at DESC, id DESC
) d ORDER BY added_at DESC, id DESC LIMIT 48`, libID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	pool := []libraryCoverPick{}
	for rows.Next() {
		var p libraryCoverPick
		if err := rows.Scan(&p.ID, &p.Poster, &p.Backdrop); err == nil {
			pool = append(pool, p)
		}
	}
	// Keep only mosaic-decodable picks when any exist (the
	// movie library's newest art is mostly local WebP).
	decodable := pool[:0:0]
	for _, p := range pool {
		if decodableArt(p.art()) {
			decodable = append(decodable, p)
		}
	}
	if len(decodable) > 0 {
		pool = decodable
	}
	if len(pool) > 24 {
		pool = pool[:24]
	}
	if len(pool) <= 4 {
		return pool
	}
	// Daily rotation through the newest pool.
	day := int(time.Now().Unix() / 86400)
	start := (day * 4) % len(pool)
	picks := make([]libraryCoverPick, 0, 4)
	for i := 0; i < 4; i++ {
		picks = append(picks, pool[(start+i)%len(pool)])
	}
	return picks
}

func libraryCoverTag(libID int64, picks []libraryCoverPick) string {
	ids := make([]string, len(picks))
	for i, p := range picks {
		ids[i] = fmt.Sprintf("%d:%s", p.ID, p.art())
	}
	day := time.Now().Unix() / 86400
	sum := sha256.Sum256([]byte(fmt.Sprintf("libcover|%d|%d|%s",
		libID, day, strings.Join(ids, ","))))
	return hex.EncodeToString(sum[:16])
}

// serveLibraryCover serves the mosaic for Primary/Thumb/Backdrop;
// other image types 404 so clients fall back cleanly.
func (s *Service) serveLibraryCover(w http.ResponseWriter,
	r *http.Request, libID int64, imageType string) {
	if !strings.EqualFold(imageType, "Primary") &&
		!strings.EqualFold(imageType, "Thumb") &&
		!strings.EqualFold(imageType, "Backdrop") && imageType != "" {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	picks := s.libraryCoverPicks(r.Context(), libID)
	paths := make([]string, 0, len(picks))
	for _, p := range picks {
		paths = append(paths, p.art())
	}
	if imagex.ServeCollage(w, r, paths, s.log) {
		return
	}
	// Fallback: single newest cover (e.g. all art is remote URL).
	for _, p := range picks {
		it := &Item{ID: p.ID, PosterPath: p.Poster,
			BackdropPath: p.Backdrop}
		s.serveImage(w, r, it, imageType)
		return
	}
	http.Error(w, "no image", http.StatusNotFound)
}
