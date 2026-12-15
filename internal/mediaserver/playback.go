package mediaserver

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/playback"
)

// RecordPlayStart logs a play and bumps the user's play count.
// Deduped within 60s per (user,item): Range requests and the
// session-start + stream-GET pair previously each wrote a record
// and bumped play_count, inflating both.
func (s *Service) RecordPlayStart(ctx context.Context, userID, itemID int64, client string) {
	s.execLog(ctx, `
WITH ins AS (
  INSERT INTO play_records(user_id,item_id,event,client)
  SELECT $1,$2,'start',$3
  WHERE NOT EXISTS (
    SELECT 1 FROM play_records
    WHERE user_id=$1 AND item_id=$2 AND event='start'
      AND created_at > now() - interval '60 seconds')
  RETURNING 1)
INSERT INTO play_states(user_id,item_id,play_count,last_played_at,updated_at)
SELECT $1,$2,1,now(),now() WHERE EXISTS (SELECT 1 FROM ins)
ON CONFLICT(user_id,item_id) DO UPDATE SET
  play_count=play_states.play_count+1,last_played_at=now(),updated_at=now()`,
		userID, itemID, client)
}

// progressWriteInterval throttles 'progress' play_states writes:
// clients report every ~10s, so persisting each one is 6 writes +
// 6 play_records dedup probes a minute per viewer for a resume
// point nobody reads mid-play. Terminal events (stop/pause/start)
// and the 90%-played crossing always write immediately, so the
// final position is exact; a crash without a stop event loses at
// most this much resume accuracy.
const progressWriteInterval = 30 * time.Second

// UpdateProgress stores the resume position. Crossing 90% of runtime
// marks the item played (Emby convention) and clears the resume point.
func (s *Service) UpdateProgress(ctx context.Context, userID int64, it *Item, positionTicks int64, event, client string) error {
	played := false
	if it.RuntimeTicks > 0 && positionTicks >= it.RuntimeTicks*9/10 {
		played = true
		positionTicks = 0
	}
	if event == "progress" && !played && !s.claimProgressWrite(userID, it.ID) {
		return nil // throttled; next report after the interval lands
	}
	_, err := s.pool.Exec(ctx, `
INSERT INTO play_states(user_id,item_id,position_ticks,played,last_played_at,updated_at)
VALUES($1,$2,$3,$4,now(),now())
ON CONFLICT(user_id,item_id) DO UPDATE SET
  position_ticks=EXCLUDED.position_ticks,
  played=play_states.played OR EXCLUDED.played,
  last_played_at=now(),updated_at=now()`,
		userID, it.ID, positionTicks, played)
	if err != nil {
		return err
	}
	// Record throttling: 'start' is already logged by
	// RecordPlayStart; 'progress' fires every ~10s per client, so
	// persist at most one progress record per minute per
	// (user,item). Terminal events (stop/pause/…) always record.
	if event != "start" {
		s.execLog(ctx, `
INSERT INTO play_records(user_id,item_id,event,position_ticks,client)
SELECT $1,$2,$3,$4,$5
WHERE $3 <> 'progress' OR NOT EXISTS (
  SELECT 1 FROM play_records
  WHERE user_id=$1 AND item_id=$2 AND event='progress'
    AND created_at > now() - interval '60 seconds')`,
			userID, it.ID, event, positionTicks, client)
	}
	return nil
}

// claimProgressWrite reports whether a 'progress' write may land
// now, recording the claim. The map is pruned opportunistically
// so it cannot grow without bound across items/users.
func (s *Service) claimProgressWrite(userID, itemID int64) bool {
	now := time.Now()
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	if s.progressWrites == nil {
		s.progressWrites = map[[2]int64]time.Time{}
	}
	key := [2]int64{userID, itemID}
	if last, ok := s.progressWrites[key]; ok &&
		now.Sub(last) < progressWriteInterval {
		return false
	}
	if len(s.progressWrites) > 1024 {
		for k, t := range s.progressWrites {
			if now.Sub(t) >= progressWriteInterval {
				delete(s.progressWrites, k)
			}
		}
	}
	s.progressWrites[key] = now
	return true
}

// SetPlayed marks/unmarks played (clearing resume when played).
func (s *Service) SetPlayed(ctx context.Context, userID, itemID int64, played bool) error {
	_, err := s.pool.Exec(ctx, `
INSERT INTO play_states(user_id,item_id,played,position_ticks,updated_at)
VALUES($1,$2,$3,0,now())
ON CONFLICT(user_id,item_id) DO UPDATE SET played=EXCLUDED.played,
  position_ticks=CASE WHEN EXCLUDED.played THEN 0
                      ELSE play_states.position_ticks END,
  updated_at=now()`, userID, itemID, played)
	return err
}

// SetFavorite toggles the favorite flag.
func (s *Service) SetFavorite(ctx context.Context, userID, itemID int64, fav bool) error {
	_, err := s.pool.Exec(ctx, `
INSERT INTO play_states(user_id,item_id,favorite,updated_at)
VALUES($1,$2,$3,now())
ON CONFLICT(user_id,item_id) DO UPDATE SET favorite=EXCLUDED.favorite,
  updated_at=now()`, userID, itemID, fav)
	return err
}

// serveStream delivers playback bytes the only two ways allowed:
// local files via http.ServeContent (Range), STRM targets via 302.
// Media bytes for remote sources are never proxied (standing rule).
//
// Stock STRMs carry Tesee-internal mount paths (/CloudNAS/115open,
// /CloudNAS/光鸭云盘, /media aliases): those resolve through
// internal/playback to a signed 115/光鸭 direct URL (cached, UA-bound
// for 115) and 302. A resolution failure falls back to serving the
// source as a local file when the mount is actually present, and
// otherwise reports 502 with the drive error — never a misleading
// 404 for a file that exists in the cloud.
func (s *Service) serveStream(w http.ResponseWriter, r *http.Request, it *Item) {
	source := it.SourcePath
	if source == "" {
		source = it.Path
	}
	if playback.IsHTTPURL(source) {
		http.Redirect(w, r, source, http.StatusFound)
		return
	}
	if s.playback != nil {
		if d := s.playback.Resolve(r.Context(), source, r.UserAgent()); d.Action != playback.ActionProxy {
			if d.Action == playback.ActionRedirect {
				s.log.Debug("stream redirect", "item", it.ID, "drive", d.Drive,
					"cache_hit", d.CacheHit, "prefetch_hit", d.PrefetchHit)
				s.prefetchNext(r, it)
				http.Redirect(w, r, d.URL, http.StatusFound)
				return
			}
			// Mapped cloud path but resolution failed: local mount
			// fallback below, else 502.
			if !localFileAccessible(source) {
				s.log.Warn("stream direct-link failed", "item", it.ID,
					"drive", d.Drive, "path", d.CloudPath, "err", d.Err)
				http.Error(w, "direct link resolve failed: "+errText(d.Err),
					http.StatusBadGateway)
				return
			}
			s.log.Warn("stream direct-link failed, serving local mount",
				"item", it.ID, "drive", d.Drive, "err", d.Err)
		}
	}
	f, err := os.Open(source)
	if err != nil {
		http.Error(w, "media file not accessible", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.Error(w, "media file not accessible", http.StatusNotFound)
		return
	}
	w.Header().Set("Accept-Ranges", "bytes")
	// ServeContent handles Range/If-Range and content type by ext.
	http.ServeContent(w, r, filepath.Base(source), fi.ModTime(), f)
}

func localFileAccessible(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func errText(err error) string {
	if err == nil {
		return "unknown error"
	}
	return err.Error()
}

// prefetchNext warms the direct-URL cache for the next episode of
// the series being played (same season E+1, else next season E1),
// with the playing client's UA so the 115 UA binding matches.
// Gated by the prefetch_next_episode setting (default on).
func (s *Service) prefetchNext(r *http.Request, it *Item) {
	if s.playback == nil || it.Type != ItemEpisode || it.SeriesID <= 0 {
		return
	}
	ctx := r.Context()
	if !s.playback.PrefetchEnabled(ctx) {
		return
	}
	ua := r.UserAgent()
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		var source string
		err := s.pool.QueryRow(bg, `
SELECT source_path FROM items
WHERE series_id=$1 AND type='episode'
  AND (season_no=$2 AND episode_no=$3 OR season_no=$2+1 AND episode_no=1)
ORDER BY season_no, episode_no LIMIT 1`,
			it.SeriesID, it.SeasonNo, it.EpisodeNo+1).Scan(&source)
		if err != nil || source == "" {
			return
		}
		s.playback.Prefetch(bg, source, ua)
	}()
}

// imageItem loads only the fields image serving needs. Poster-wall
// bursts hit this per card; the full GetItem (episode-count
// subqueries, play-state join) was wasted work there.
func (s *Service) imageItem(ctx context.Context, id int64) (*Item, error) {
	var it Item
	err := s.pool.QueryRow(ctx, `
SELECT id, COALESCE(series_id,0), path, poster_path, backdrop_path
FROM items WHERE id=$1`, id).
		Scan(&it.ID, &it.SeriesID, &it.Path, &it.PosterPath, &it.BackdropPath)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// libraryCoverItem is the newest top-level item with a poster
// in a library (light columns only, for the library cover).
func (s *Service) libraryCoverItem(ctx context.Context, libID int64) (*Item, error) {
	var it Item
	err := s.pool.QueryRow(ctx, `
SELECT id, COALESCE(series_id,0), path, poster_path, backdrop_path
FROM items
WHERE library_id=$1 AND parent_id IS NULL AND poster_path <> ''
ORDER BY added_at DESC, id DESC LIMIT 1`, libID).
		Scan(&it.ID, &it.SeriesID, &it.Path, &it.PosterPath, &it.BackdropPath)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (s *Service) serveImage(w http.ResponseWriter, r *http.Request, it *Item, imageType string) {
	path := it.PosterPath
	if strings.EqualFold(imageType, "Backdrop") {
		path = it.BackdropPath
	}
	// Episode/season without own art falls back to the series poster.
	if path == "" && it.SeriesID > 0 {
		if series, err := s.imageItem(r.Context(), it.SeriesID); err == nil {
			path = series.PosterPath
			if strings.EqualFold(imageType, "Backdrop") {
				path = series.BackdropPath
			}
		}
	}
	if path == "" {
		// Local sidecar poster next to the media file.
		for _, cand := range []string{"poster.jpg", "poster.png", "folder.jpg", "cover.jpg"} {
			p := filepath.Join(filepath.Dir(it.Path), cand)
			if _, err := os.Stat(p); err == nil {
				path = p
				break
			}
		}
	}
	if path == "" {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	// Sized redirect (TMDB) / local original / cached thumbnail,
	// per the request's size parameters (see core/imagex).
	s.serveImageFile(w, r, path)
}
