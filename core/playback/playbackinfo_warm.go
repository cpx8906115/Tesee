package playback

import (
	"context"
	"strings"

	"github.com/cpx8906115/Tesee/core/drives"
)

// PlaybackInfo preheating.
//
// PlaybackInfo is the first request of every Emby play; the
// stream request follows seconds later and, on a cold cache,
// pays the full cloud path walk (+ direct-URL fetch) before
// the 302. WarmPlaybackInfo starts that work at PlaybackInfo
// time, in the background, so the stream request hits warm
// caches. What may be warmed differs per drive, by UA binding:
//
//   - 115: the signed direct URL is bound to the fetching UA
//     (drives.P115.DirectURL), and the PlaybackInfo request's
//     UA is not guaranteed to be the stream request's UA
//     (players commonly fetch PlaybackInfo with the app UA and
//     stream with an mpv/ffmpeg UA). Fetching a direct URL
//     here would cache it under the wrong UA key — useless to
//     the stream, which would re-fetch anyway — and burn a
//     downurl call against 风控 budget. So 115 warms the path
//     only: Resolve to pickcode, persisting path+siblings into
//     the path cache (UA-free). The stream request then pays
//     only the single DirectURL fetch, with its real UA.
//   - Guangya: signed URLs do not bind UA (cache keys are
//     UA-free), so the full direct URL is prefetched and the
//     stream request is a pure cache hit.
//
// Safety bounds: unmapped/local/http sources are ignored, a
// drive without login state is skipped silently (no network,
// no auth-failure noise), failures are logged at debug and
// never negative-cached (prefetch semantics — the imminent
// real play must be free to retry), and the caller dedupes
// per item. Warming runs at playback priority: it is the
// imminent play's own work moved earlier, not batch traffic,
// and the shared gate's batch-aging still protects queued
// batch work from starvation.

// playbackPathWarmer is implemented by adapters that can warm
// a path at playback priority (115; see WarmPlaybackInfo).
type playbackPathWarmer interface {
	WarmPathPlayback(ctx context.Context, cloudPath string) error
}

// WarmPathPlayback is p115Adapter.WarmPath at playback
// priority: PlaybackInfo warming is the imminent play's path
// walk moved earlier, so it takes the playback lane the
// stream Resolve would have taken — batch priority would let
// the stream request jump it and duplicate the listing walk.
func (a p115Adapter) WarmPathPlayback(ctx context.Context, cloudPath string) error {
	ref, err := a.client.Resolve(ctx, cloudPath, drives.PriorityPlayback)
	if err != nil {
		return err
	}
	if ref.Pickcode == "" || ref.FileID == "" {
		return &drives.Error{Kind: drives.KindInvalid, Provider: Drive115,
			Message: "115 预热解析缺少 pickcode，无法取直链"}
	}
	return nil
}

// WarmPlaybackInfo preheats source for the imminent stream
// request and reports what was warmed: (drive, "path") for
// 115, (drive, "direct") for Guangya, ("", "") when the
// source is not a mapped cloud STRM or the drive is not
// configured. It blocks until the warm completes or ctx ends;
// callers run it in the background. clientUA is used only for
// the Guangya direct-URL fetch (UA-free there); it is never
// used to fetch a 115 direct URL.
func (r *Resolver) WarmPlaybackInfo(ctx context.Context, source, clientUA string) (drive, mode string) {
	source = strings.TrimSpace(source)
	if source == "" || IsHTTPURL(source) {
		return "", ""
	}
	mapped, ok := r.mapSource(ctx, source)
	if !ok {
		return "", ""
	}
	// 省流 audit (stats.go): one PlaybackInfo warm attempt,
	// counted here so the 115 path-only warm (which never
	// reaches resolve) and the 光鸭 direct prefetch both land
	// in warm_playbackinfo exactly once.
	r.stats.warmPlayback.Add(1)
	switch mapped.Drive {
	case Drive115:
		if !r.p115Configured(ctx) {
			return Drive115, ""
		}
		drv, err := r.drive(ctx, Drive115)
		if err != nil {
			r.log.Debug("playbackinfo warm failed", "drive", Drive115,
				"path", mapped.CloudPath, "err", err)
			return Drive115, ""
		}
		// Path only — never ResolveURL (UA binding, above). An
		// injected resolver without path warming warms nothing
		// rather than falling back to a direct-URL fetch.
		var werr error
		if warmer, ok := drv.(playbackPathWarmer); ok {
			werr = warmer.WarmPathPlayback(ctx, mapped.CloudPath)
		} else if warmer, ok := drv.(pathWarmer); ok {
			werr = warmer.WarmPath(ctx, mapped.CloudPath)
		} else {
			return Drive115, ""
		}
		if werr != nil {
			r.log.Debug("playbackinfo warm failed", "drive", Drive115,
				"path", mapped.CloudPath, "err", werr)
		}
		return Drive115, "path"
	case DriveGuangya:
		if !r.guangyaConfigured(ctx) {
			return DriveGuangya, ""
		}
		// UA-free signed URL: full prefetch, marked prefetched
		// so the stream hit counts as a prefetch hit, and a
		// failure is not negative-cached against the real play.
		d := r.resolve(ctx, source, clientUA, originWarmPlaybackInfo)
		if d.Action == ActionFailed {
			r.log.Debug("playbackinfo warm failed", "drive", DriveGuangya,
				"path", mapped.CloudPath, "err", d.Err)
		}
		return DriveGuangya, "direct"
	default:
		return "", ""
	}
}
