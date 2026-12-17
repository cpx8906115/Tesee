package mediaserver

import (
	"context"
	"net/http"
	"time"

	"github.com/cpx8906115/Tesee/core/logx"
)

// warmPlaybackInfo preheats the cloud caches for the item a
// PlaybackInfo request just named, so the stream request that
// follows seconds later does not pay the cold path walk /
// direct-URL fetch before its 302. The drive-specific safety
// split (115: path only, its direct URL is UA-bound and the
// PlaybackInfo UA may differ from the stream UA; Guangya:
// full direct URL, UA-free) lives in
// playback.Resolver.WarmPlaybackInfo.
//
// Bounds: background goroutine (the PlaybackInfo response
// never waits), gated by the same prefetch_next_episode
// switch as next-episode prefetch (one kill switch for all
// speculative drive traffic), deduped per item for 5 minutes
// (players re-ask PlaybackInfo on retry/quality switches),
// and failures only log at debug inside the resolver — a
// failed warm never blocks or negative-caches the real play.
func (s *Service) warmPlaybackInfo(r *http.Request, it *Item) {
	if s.playback == nil || it == nil || !it.Playable() {
		return
	}
	source := it.SourcePath
	if source == "" {
		source = it.Path
	}
	if source == "" || !s.claimPlaybackInfoWarm(it.ID) {
		return
	}
	ctx := r.Context()
	ua := r.UserAgent()
	go func() {
		defer logx.Recover(s.log, "playbackinfo-warm")
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		// Setting check inside the goroutine: a settings DB
		// read must not sit on the response path.
		if !s.playback.PrefetchEnabled(bg) {
			return
		}
		s.playback.WarmPlaybackInfo(bg, source, ua)
	}()
}

// claimPlaybackInfoWarm dedupes PlaybackInfo preheating per
// item for 5 minutes, mirroring claimPrefetch's window and
// opportunistic pruning.
func (s *Service) claimPlaybackInfoWarm(itemID int64) bool {
	now := time.Now()
	s.pbWarmMu.Lock()
	defer s.pbWarmMu.Unlock()
	if s.pbWarmClaims == nil {
		s.pbWarmClaims = map[int64]time.Time{}
	}
	if last, ok := s.pbWarmClaims[itemID]; ok &&
		now.Sub(last) < 5*time.Minute {
		return false
	}
	if len(s.pbWarmClaims) > 1024 {
		for k, t := range s.pbWarmClaims {
			if now.Sub(t) >= 5*time.Minute {
				delete(s.pbWarmClaims, k)
			}
		}
	}
	s.pbWarmClaims[itemID] = now
	return true
}
