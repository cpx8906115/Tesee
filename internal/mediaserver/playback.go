package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/core/playback"
)

// RecordPlayStartAsync records off the stream hot path: the
// 302/first byte must not wait on the play_records write.
// Detached from the request ctx (client disconnect after the
// redirect must not lose the record), bounded at 5s.
func (s *Service) RecordPlayStartAsync(ctx context.Context, userID, itemID int64, client string) {
	if userID <= 0 {
		return
	}
	go func() {
		defer logx.Recover(s.log, "record-play-start")
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		s.RecordPlayStart(bg, userID, itemID, client)
	}()
}

// RecordPlayStart logs a playback start and bumps the user's
// play count. The 30-minute dedup window keeps seek-triggered
// stream re-GETs (each seek restarts the HTTP stream) from
// recounting one viewing many times. Callers record only after
// playback actually started (302 issued / local file served):
// recording before serveStream counted failed resolves and
// 404s as plays (2026-12-18 audit P2-12).
//
// The check-then-insert runs under a per-(user,item) advisory
// lock: two concurrent stream GETs both passed the NOT EXISTS
// probe under READ COMMITTED and double-counted.
func (s *Service) RecordPlayStart(ctx context.Context, userID, itemID int64, client string) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.log.Warn("record play start: begin failed", "err", err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("play-start:%d:%d", userID, itemID)); err != nil {
		s.log.Warn("record play start: lock failed", "err", err)
		return
	}
	if _, err := tx.Exec(ctx, `
WITH ins AS (
  INSERT INTO play_records(user_id,item_id,event,client)
  SELECT $1,$2,'start',$3
  WHERE NOT EXISTS (
    SELECT 1 FROM play_records
    WHERE user_id=$1 AND item_id=$2 AND event='start'
      AND created_at > now() - interval '30 minutes')
  RETURNING 1)
INSERT INTO play_states(user_id,item_id,play_count,last_played_at,updated_at)
SELECT $1,$2,1,now(),now() WHERE EXISTS (SELECT 1 FROM ins)
ON CONFLICT(user_id,item_id) DO UPDATE SET
  play_count=play_states.play_count+1,last_played_at=now(),updated_at=now()`,
		userID, itemID, client); err != nil {
		s.log.Warn("record play start failed", "err", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.log.Warn("record play start: commit failed", "err", err)
	}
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
// A positive position below the threshold unmarks played: rewatching a
// finished item must return it to continue-watching / the unplayed
// badge instead of leaving played=true with a resume point nobody
// surfaces (Resume filters NOT played).
var ErrInvalidProgress = errors.New("invalid progress")

func (s *Service) UpdateProgress(ctx context.Context, userID int64, it *Item, positionTicks int64, event, client string) error {
	return s.UpdateProgressWithDuration(ctx, userID, it, positionTicks, 0, event, client)
}

// UpdateProgressWithDuration is UpdateProgress plus the
// client's own duration (Emby RunTimeTicks / web
// video.duration) for items whose stored runtime is unknown
// (1446 episodes at runtime=0 could never cross the 90%
// played threshold, 2026-12-18 audit P1-2). A plausible client
// duration both drives the played crossing for this report
// and backfills items.runtime_ticks (only when still 0, so a
// probed/TMDB runtime is never overwritten by a client guess).
// A bare stop event with neither stored nor client runtime
// does NOT mark played: Emby clients send Stopped on every
// mid-play exit too, and treating it as finished would erase
// resume points; the web player's 'ended' path already calls
// SetPlayed explicitly.
func (s *Service) UpdateProgressWithDuration(ctx context.Context, userID int64, it *Item, positionTicks, durationTicks int64, event, client string) error {
	if it == nil || !it.Playable() {
		// Series/season/folder progress pollutes continue-watching.
		return ErrInvalidProgress
	}
	switch event {
	case "start", "progress", "pause", "paused", "stop", "stopped":
	default:
		return ErrInvalidProgress
	}
	if positionTicks < 0 || durationTicks < 0 {
		return ErrInvalidProgress
	}
	runtime := it.RuntimeTicks
	if runtime <= 0 && durationTicks > 0 {
		// Sanity-bound the client value (1s .. 24h) before
		// trusting it as the item's runtime.
		if durationTicks >= 10_000_000 &&
			durationTicks <= 24*3600*10_000_000 {
			runtime = durationTicks
			it.RuntimeTicks = durationTicks
			s.execLog(ctx, `
UPDATE items SET runtime_ticks=$2 WHERE id=$1 AND runtime_ticks=0`,
				it.ID, durationTicks)
		}
	}
	if runtime > 0 && positionTicks > runtime {
		positionTicks = runtime
	}
	played := false
	if runtime > 0 && positionTicks >= runtime*9/10 {
		played = true
		positionTicks = 0
	}
	if event == "progress" && !played && !s.claimProgressWrite(userID, it.ID) {
		return nil // throttled; next report after the interval lands
	}
	// Terminal/start events reporting position 0 must not erase
	// an existing resume point: players fire start/stop before
	// the resume seek lands (currentTime still 0), which used to
	// wipe continue-watching. The 90%-played crossing above is
	// exempt (played=true, resume clears). A genuine seek-to-0
	// arrives as 'progress' and still lands.
	preserveResume := positionTicks == 0 && !played && event != "progress"
	_, err := s.pool.Exec(ctx, `
INSERT INTO play_states(user_id,item_id,position_ticks,played,last_played_at,updated_at)
VALUES($1,$2,$3,$4,now(),now())
ON CONFLICT(user_id,item_id) DO UPDATE SET
  position_ticks=CASE WHEN $5 AND play_states.position_ticks>0
    THEN play_states.position_ticks ELSE EXCLUDED.position_ticks END,
  played=EXCLUDED.played OR (play_states.played AND EXCLUDED.position_ticks=0),
  last_played_at=now(),updated_at=now()`,
		userID, it.ID, positionTicks, played, preserveResume)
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

// itemExistsLive reports whether id names a live item. Played/
// favorite writes validate first: a bogus id used to fall
// through the cascade CTE and die on the play_states FK as a
// 500 instead of a 404 (2026-12-18 audit P2-10).
func (s *Service) itemExistsLive(ctx context.Context, itemID int64) (bool, error) {
	if itemID <= 0 {
		return false, nil
	}
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM items WHERE id=$1 AND missing_rounds=0)`,
		itemID).Scan(&ok)
	return ok, err
}

// SetPlayed marks/unmarks played (clearing resume when played).
// A series/season target cascades to every episode copy in the
// merge group (dual-root shells included): players mark a whole
// show watched from the poster, and a single-shell update left
// the sibling copies unplayed, so the badge never cleared.
func (s *Service) SetPlayed(ctx context.Context, userID, itemID int64, played bool) error {
	return s.SetPlayedAt(ctx, userID, itemID, played, nil)
}

// SetPlayedAt is SetPlayed with an explicit played date (Emby
// DatePlayed): marking played stamps last_played_at (the date
// when given, else now) — it previously stayed NULL/stale, so
// DatePlayed sorting and LastPlayedDate never moved for
// manually marked items. Unmarking keeps the last-played stamp
// (it records when it was last played, not the mark state).
func (s *Service) SetPlayedAt(ctx context.Context, userID, itemID int64, played bool, datePlayed *time.Time) error {
	if ok, err := s.itemExistsLive(ctx, itemID); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	var playedAt any
	if datePlayed != nil {
		playedAt = *datePlayed
	}
	_, err := s.pool.Exec(ctx, `
WITH target AS (SELECT * FROM items WHERE id=$2),
ids AS (
  SELECT $2::bigint AS id
  UNION
  -- A movie mark applies to every copy of the identity: the
  -- shelf shows one canonical card, so marking it played must
  -- not leave the folded sibling unplayed (and vice versa).
  SELECT o.id FROM items o, target t
  WHERE o.type='movie' AND o.missing_rounds=0
    AND t.type='movie' AND `+identityGroupMatch("t", "o")+`
  UNION
  SELECT e.id FROM items e, target t
  WHERE e.type='audio' AND e.missing_rounds=0
    AND t.type IN ('album','audiobook') AND e.parent_id=t.id
  UNION
  SELECT e.id FROM items e, target t
  WHERE e.type='episode' AND e.missing_rounds=0 AND (
    (t.type='series' AND e.series_id IN (
      SELECT g.id FROM items g WHERE g.type='series' AND (
        (`+identityGroupMatch("t", "g")+` OR (t.identity_key='' AND g.id=t.id)))))
    OR (t.type='season' AND e.season_no=t.season_no AND e.series_id IN (
      SELECT g.id FROM items g JOIN items par ON par.id=t.parent_id
      WHERE g.type='series' AND (
        (`+identityGroupMatch("par", "g")+` OR (par.identity_key='' AND g.id=par.id)))))
    OR (t.type='episode' AND e.season_no=t.season_no
        AND e.episode_no=t.episode_no AND t.episode_no>0
        AND e.series_id IN (
          SELECT g.id FROM items g JOIN items par ON par.id=t.series_id
          WHERE g.type='series' AND (
            (`+identityGroupMatch("par", "g")+` OR (par.identity_key='' AND g.id=par.id)))))
  ))
INSERT INTO play_states(user_id,item_id,played,position_ticks,last_played_at,updated_at)
SELECT $1, id, $3, 0,
  CASE WHEN $3 THEN COALESCE($4::timestamptz, now()) END, now() FROM ids
ON CONFLICT(user_id,item_id) DO UPDATE SET played=EXCLUDED.played,
  position_ticks=CASE WHEN EXCLUDED.played THEN 0
                      ELSE play_states.position_ticks END,
  last_played_at=CASE WHEN EXCLUDED.played
    THEN COALESCE($4::timestamptz, now())
    ELSE play_states.last_played_at END,
  updated_at=now()`, userID, itemID, played, playedAt)
	return err
}

// SetFavorite toggles the favorite flag on the item and every
// same-work copy in its merge group (series/movie shells, the same
// season number / episode across shells). groupFavorite ORs
// shells for display, so toggling only the canonical shell
// could never un-favorite a show favorited on a sibling shell.
func (s *Service) SetFavorite(ctx context.Context, userID, itemID int64, fav bool) error {
	if ok, err := s.itemExistsLive(ctx, itemID); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	_, err := s.pool.Exec(ctx, `
WITH target AS (SELECT * FROM items WHERE id=$2),
ids AS (
  SELECT $2::bigint AS id
  UNION
  SELECT o.id FROM items o, target t
  WHERE o.type=t.type AND (
    (t.type IN ('series','movie') AND `+identityGroupMatch("t", "o")+`)
    OR (t.type='season' AND o.season_no=t.season_no AND o.parent_id IN (
      SELECT g.id FROM items g JOIN items par ON par.id=t.parent_id
      WHERE g.type='series' AND (
        (`+identityGroupMatch("par", "g")+` OR (par.identity_key='' AND g.id=par.id)))))
    OR (t.type='episode' AND t.episode_no>0
        AND o.season_no=t.season_no AND o.episode_no=t.episode_no
        AND o.series_id IN (
          SELECT g.id FROM items g JOIN items par ON par.id=t.series_id
          WHERE g.type='series' AND (
            (`+identityGroupMatch("par", "g")+` OR (par.identity_key='' AND g.id=par.id)))))
  ))
INSERT INTO play_states(user_id,item_id,favorite,favorite_at,updated_at)
SELECT $1, id, $3, CASE WHEN $3 THEN now() END, now() FROM ids
ON CONFLICT(user_id,item_id) DO UPDATE SET favorite=EXCLUDED.favorite,
  -- Real starred time (schema v45): stamp on the
  -- false->true transition (re-starring an already-favorite
  -- copy keeps the original time), clear on unstar.
  favorite_at=CASE
    WHEN NOT EXCLUDED.favorite THEN NULL
    WHEN play_states.favorite AND play_states.favorite_at IS NOT NULL
      THEN play_states.favorite_at
    ELSE now() END,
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
// serveStream reports whether playback actually started (302
// issued or local file served) so callers record the play only
// on success, never for a failed resolve/404.
// statusCaptureWriter records the status ServeContent chose
// (200/206 vs 304/416) so only a real byte-serving response
// counts as a play.
type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// httpSourceAlive HEAD-checks a plain HTTP STRM target before
// redirecting/counting a play: a dead link previously counted
// as a successful play. 405/501 (HEAD unsupported) and 3xx
// count as alive; network error / 4xx / 5xx do not. Bounded
// 3s; only for GET (HEAD probes never count anyway).
var httpProbeClient = httpx.NewClient(3 * time.Second)

func httpSourceAlive(ctx context.Context, url, ua string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := httpProbeClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusMethodNotAllowed ||
		resp.StatusCode == http.StatusNotImplemented {
		return true
	}
	return resp.StatusCode < 400
}

func (s *Service) serveStream(w http.ResponseWriter, r *http.Request, it *Item) bool {
	start := time.Now()
	if it.IsStrm && it.SourcePath == "" {
		// Dangling-symlink STRM ingested without a target:
		// there is nothing to play, and falling back to the
		// .strm path itself served pointer text as video.
		http.Error(w, "media source unavailable", http.StatusNotFound)
		return false
	}
	source := it.SourcePath
	if source == "" {
		source = it.Path
	}
	if playback.IsHTTPURL(source) {
		// Redirect regardless (player may still reach it), but
		// only a live source counts as a play.
		alive := r.Method != http.MethodGet ||
			httpSourceAlive(r.Context(), source, r.UserAgent())
		if !alive {
			s.log.Warn("stream http source dead, not counting play", "item", it.ID)
		}
		s.log.Info("stream", "item", it.ID, "action", "redirect",
			"drive", "http", "method", r.Method,
			"resolve_ms", 0, "ms", time.Since(start).Milliseconds())
		http.Redirect(w, r, source, http.StatusFound)
		return alive
	}
	if s.playback != nil {
		resolveStart := time.Now()
		d := s.playback.Resolve(r.Context(), source, r.UserAgent())
		resolveMs := time.Since(resolveStart).Milliseconds()
		if d.Action != playback.ActionProxy {
			if d.Action == playback.ActionRedirect {
				s.log.Info("stream", "item", it.ID, "action", "redirect",
					"drive", d.Drive, "cache_hit", d.CacheHit,
					"prefetch_hit", d.PrefetchHit, "stale", d.Stale,
					"method", r.Method,
					"resolve_ms", resolveMs,
					"ms", time.Since(start).Milliseconds())
				// HEAD probes must not trigger prefetch (or
				// play records — handlers already gate those).
				if r.Method == http.MethodGet {
					s.prefetchNext(r, it)
				}
				http.Redirect(w, r, d.URL, http.StatusFound)
				return true
			}
			// Mapped cloud path but resolution failed: local mount
			// fallback below, else 502.
			if !localFileAccessible(source) {
				s.log.Warn("stream", "item", it.ID, "action", "failed",
					"drive", d.Drive, "path", d.CloudPath, "err", d.Err,
					"method", r.Method, "resolve_ms", resolveMs,
					"cache_hit", d.CacheHit,
					"ms", time.Since(start).Milliseconds())
				http.Error(w, "direct link resolve failed: "+errText(d.Err),
					http.StatusBadGateway)
				return false
			}
			s.log.Warn("stream direct-link failed, serving local mount",
				"item", it.ID, "drive", d.Drive, "err", d.Err)
		}
	}
	openStart := time.Now()
	f, err := os.Open(source)
	if err != nil {
		http.Error(w, "media file not accessible", http.StatusNotFound)
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.Error(w, "media file not accessible", http.StatusNotFound)
		return false
	}
	s.log.Info("stream", "item", it.ID, "action", "local",
		"method", r.Method, "range", r.Header.Get("Range") != "",
		"open_ms", time.Since(openStart).Milliseconds(),
		"ms", time.Since(start).Milliseconds())
	w.Header().Set("Accept-Ranges", "bytes")
	if ct := audioContentType(source); ct != "" {
		// Go's mime table lacks several audio extensions
		// (flac/opus/m4b/ape/wma); ServeContent would sniff
		// or fall back to octet-stream and some players
		// refuse the leaf.
		w.Header().Set("Content-Type", ct)
	}
	// ServeContent handles Range/If-Range and content type by ext.
	// Only 200/206 actually served bytes: 304/416/failures must
	// not count as plays.
	cw := &statusCaptureWriter{ResponseWriter: w}
	http.ServeContent(cw, r, filepath.Base(source), fi.ModTime(), f)
	return cw.status == http.StatusOK || cw.status == http.StatusPartialContent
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
// the series being played (NextEpisode tuple order, gaps included),
// with the playing client's UA so the 115 UA binding matches.
// Gated by the prefetch_next_episode setting (default on).
func (s *Service) prefetchNext(r *http.Request, it *Item) {
	if s.playback == nil || it.Type != ItemEpisode || it.SeriesID <= 0 {
		return
	}
	if !s.claimPrefetch(it.ID) {
		return // Range/retry burst: next-episode lookup already done
	}
	ctx := r.Context()
	ua := r.UserAgent()
	go func() {
		defer logx.Recover(s.log, "prefetch-next")
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		// Setting check inside the goroutine: a settings DB read
		// must not sit on the stream response path.
		if !s.playback.PrefetchEnabled(bg) {
			return
		}
		if it.EpisodeNo <= 0 {
			return // unnumbered extra: no well-defined next episode
		}
		var source string
		// Union across merge-group shells (the next episode may
		// hang under the sibling shell) and never prefetch a
		// missing file. Largest copy wins, matching dedupe rank.
		err := s.pool.QueryRow(bg, `
SELECT e.source_path FROM items e
WHERE e.type='episode' AND e.missing_rounds=0 AND e.source_path <> ''
  AND e.series_id IN (
    SELECT g.id FROM items g JOIN items par ON par.id=$1
    WHERE g.type='series' AND (
      (`+identityGroupMatch("par", "g")+` OR (par.identity_key='' AND g.id=par.id))))
  AND (e.season_no, e.episode_no) > ($2, $3)
ORDER BY e.season_no, e.episode_no, `+copyPlayableRank("e")+` DESC,
  `+copySizeExpr("e")+` DESC, e.id LIMIT 1`,
			it.SeriesID, it.SeasonNo, it.EpisodeNo).Scan(&source)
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
SELECT i.id, COALESCE(i.series_id,0), COALESCE(i.parent_id,0), i.path,
`+artFallback("poster_path")+`, `+artFallback("backdrop_path")+`
FROM items i WHERE i.id=$1 AND i.missing_rounds=0`, id).
		Scan(&it.ID, &it.SeriesID, &it.ParentID, &it.Path, &it.PosterPath, &it.BackdropPath)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (s *Service) serveImage(w http.ResponseWriter, r *http.Request, it *Item, imageType string) {
	// Only Primary/Backdrop art exists (Thumb maps to backdrop,
	// then poster). Logo/Art/Banner previously returned the
	// poster, which clients stretched into logo slots; 404 lets
	// them fall back cleanly. ImageTags never advertises them.
	backdrop := strings.EqualFold(imageType, "Backdrop") ||
		strings.EqualFold(imageType, "Thumb")
	if !backdrop && !strings.EqualFold(imageType, "Primary") && imageType != "" {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	path := it.PosterPath
	if backdrop {
		path = it.BackdropPath
	}
	// Audio leaf without own art falls back to the
	// album/audiobook cover (its parent row).
	if path == "" && it.ParentID > 0 && !backdrop {
		if parent, err := s.imageItem(r.Context(), it.ParentID); err == nil {
			path = parent.PosterPath
		}
	}
	// Episode/season without own art falls back to the series art.
	if path == "" && it.SeriesID > 0 {
		if series, err := s.imageItem(r.Context(), it.SeriesID); err == nil {
			path = series.PosterPath
			if backdrop {
				path = series.BackdropPath
			}
		}
	}
	if path == "" && backdrop && it.PosterPath != "" &&
		strings.EqualFold(imageType, "Thumb") {
		path = it.PosterPath
	}
	// The sidecar next to the media file is a poster; serving it
	// as a Backdrop gave portrait art in landscape slots.
	if path == "" && !backdrop {
		// Local sidecar poster next to the media file.
		for _, cand := range []string{"poster.jpg", "poster.png", "folder.jpg", "folder.png", "cover.jpg", "cover.png", "front.jpg", "front.png"} {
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

// claimPrefetch dedupes next-episode prefetch per item for
// 5 minutes: every Range request / player retry on the same
// episode previously re-ran the next-episode DB lookup (the
// resolver fetch itself already single-flights). The window
// is well inside the direct-URL cache TTL, so a later play
// session still re-warms.
func (s *Service) claimPrefetch(itemID int64) bool {
	now := time.Now()
	s.prefetchMu.Lock()
	defer s.prefetchMu.Unlock()
	if s.prefetchClaims == nil {
		s.prefetchClaims = map[int64]time.Time{}
	}
	if last, ok := s.prefetchClaims[itemID]; ok &&
		now.Sub(last) < 5*time.Minute {
		return false
	}
	if len(s.prefetchClaims) > 1024 {
		for k, t := range s.prefetchClaims {
			if now.Sub(t) >= 5*time.Minute {
				delete(s.prefetchClaims, k)
			}
		}
	}
	s.prefetchClaims[itemID] = now
	return true
}

// audioContentType maps audio extensions to their MIME type
// for local Range serving; "" for non-audio sources.
func audioContentType(source string) string {
	switch strings.ToLower(filepath.Ext(source)) {
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".m4a", ".m4b":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".ogg":
		return "audio/ogg"
	case ".opus":
		return "audio/opus"
	case ".wav":
		return "audio/wav"
	case ".ape":
		return "audio/ape"
	case ".wma":
		return "audio/x-ms-wma"
	}
	return ""
}

// StreamItemProxy serves audio bytes with Range forwarding for
// Subsonic clients (DS One) that fail on 302 to cloud direct
// links / wrong suffix. No play record (scrobble signals it).
// streamProxyClient is the Subsonic/Navidrome audio proxy
// client: shared transport (web-settings proxy applies, B5
// 2026-12-25) with no total timeout — a long track streams
// for minutes; dial/TLS timeouts still come from the shared
// transport, and the request context bounds a hung upstream
// when the client disconnects. The 302 direct-link semantics
// of serveStream are untouched; this proxy exists only for
// clients that drop redirects (DS One).
var streamProxyClient = httpx.NewClient(0)

func (s *Service) StreamItemProxy(w http.ResponseWriter, r *http.Request, id int64) {
	it, err := s.streamItem(r.Context(), id)
	if err != nil || !it.Playable() {
		http.Error(w, "not playable", 404)
		return
	}
	source := it.SourcePath
	if source == "" {
		source = it.Path
	}
	url := ""
	if playback.IsHTTPURL(source) {
		url = source
	} else if s.playback != nil {
		d := s.playback.Resolve(r.Context(), source, r.UserAgent())
		if d.Action == playback.ActionRedirect {
			url = d.URL
		}
	}
	if url == "" {
		s.serveStream(w, r, it)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, nil)
	if err != nil {
		http.Error(w, "bad upstream", http.StatusBadGateway)
		return
	}
	if v := r.Header.Get("Range"); v != "" {
		req.Header.Set("Range", v)
	}
	req.Header.Set("User-Agent", r.UserAgent())
	resp, err := streamProxyClient.Do(req)
	if err != nil {
		http.Error(w, "upstream failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if ct := audioContentType(source); ct != "" && (resp.Header.Get("Content-Type") == "" || strings.Contains(resp.Header.Get("Content-Type"), "octet")) {
		w.Header().Set("Content-Type", ct)
	}
	if w.Header().Get("Accept-Ranges") == "" {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

// UserDataUpdate is one Emby POST /Users/{id}/Items/{id}/
// UserData sync payload (B7, 2026-12-25): clients that track
// watched/favorite/resume state locally push it here; the
// route previously 404'd, so cross-client sync silently
// failed. Pointer fields distinguish "absent" (leave alone)
// from an explicit zero/false.
type UserDataUpdate struct {
	Played         *bool
	Favorite       *bool
	PositionTicks  *int64
	PlayCount      *int
	LastPlayedDate *time.Time
}

// ApplyUserData applies a UserData sync to the item (merge
// group included via SetPlayedAt/SetFavorite). Played is
// applied before position so an explicit resume position in
// the same payload wins over the played-clear; favorite_at
// stamping rides SetFavorite.
func (s *Service) ApplyUserData(ctx context.Context, userID, itemID int64, upd UserDataUpdate) error {
	if ok, err := s.itemExistsLive(ctx, itemID); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	if upd.Played != nil {
		if err := s.SetPlayedAt(ctx, userID, itemID, *upd.Played,
			upd.LastPlayedDate); err != nil {
			return err
		}
	}
	if upd.PositionTicks != nil || upd.PlayCount != nil ||
		(upd.LastPlayedDate != nil && upd.Played == nil) {
		pos := int64(-1)
		if upd.PositionTicks != nil {
			pos = max(*upd.PositionTicks, 0)
		}
		playCount := -1
		if upd.PlayCount != nil {
			playCount = max(*upd.PlayCount, 0)
		}
		var lastPlayed any
		if upd.LastPlayedDate != nil && upd.Played == nil {
			lastPlayed = *upd.LastPlayedDate
		}
		_, err := s.pool.Exec(ctx, `
INSERT INTO play_states(user_id,item_id,position_ticks,play_count,last_played_at,updated_at)
VALUES($1,$2,GREATEST($3,0),GREATEST($4,0),$5,now())
ON CONFLICT(user_id,item_id) DO UPDATE SET
  position_ticks=CASE WHEN $3>=0 THEN $3
                      ELSE play_states.position_ticks END,
  play_count=CASE WHEN $4>=0 THEN $4
                  ELSE play_states.play_count END,
  last_played_at=COALESCE($5, play_states.last_played_at),
  updated_at=now()`, userID, itemID, pos, playCount, lastPlayed)
		if err != nil {
			return err
		}
	}
	if upd.Favorite != nil {
		if err := s.SetFavorite(ctx, userID, itemID, *upd.Favorite); err != nil {
			return err
		}
	}
	return nil
}
