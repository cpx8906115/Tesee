package mediaserver

// Item playback acceptance (P0 C2): the mediaserver half of the
// probe. Cloud/HTTP sources go through core/playback's Resolver
// acceptance (signed URL never surfaces); local files get a
// ≤1KB read. Nothing here writes play_records/play_states —
// acceptance must not pollute continue-watching or play counts,
// which is exactly why it cannot reuse the stream endpoint.

import (
	"context"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/playback"
)

// PlaybackAcceptance probes one playable item. Series/season
// items resolve to nothing playable and report unknown with the
// reason, rather than probing an arbitrary episode.
func (s *Service) PlaybackAcceptance(ctx context.Context, itemID int64, clientUA string) (playback.AcceptanceResult, error) {
	it, err := s.getItemAny(ctx, itemID, 0)
	if err != nil {
		return playback.AcceptanceResult{}, err
	}
	if !it.Playable() {
		return playback.AcceptanceResult{
			State: playback.AcceptanceUnknown, ErrorKind: "not_playable",
			Message: "该条目不是可播放文件（剧集/季请对具体集验收）",
		}, nil
	}
	source := strings.TrimSpace(it.SourcePath)
	if source == "" && it.IsStrm {
		return playback.AcceptanceResult{
			State: playback.AcceptanceDead, ErrorKind: "empty_source",
			Message: "STRM 无目标（空 source），无法播放",
		}, nil
	}
	if source == "" {
		source = it.Path
	}
	resolver := s.playback
	if resolver == nil {
		resolver = playback.New(nil, s.log)
	}
	if playback.IsHTTPURL(source) {
		return resolver.Acceptance(ctx, source, clientUA), nil
	}
	if _, _, mapped := resolver.MappedSource(ctx, source); mapped {
		return resolver.Acceptance(ctx, source, clientUA), nil
	}
	// Local file: open + read at most 1KB. A missing file whose
	// directory exists is dead; an unreachable directory is
	// unknown (mount offline), matching the STRM audit.
	start := time.Now()
	res := playback.AcceptanceResult{Drive: "local", CloudPath: source}
	f, err := os.Open(source)
	if err != nil {
		res.ProbeMs = time.Since(start).Milliseconds()
		if os.IsNotExist(err) && dirExists(dirOf(source)) {
			res.State, res.ErrorKind = playback.AcceptanceDead, "local_missing"
			res.Message = "本地文件不存在（目录仍在），判定为死链"
		} else {
			res.State, res.ErrorKind = playback.AcceptanceUnknown, "local_unreachable"
			res.Message = "本地文件不可达（目录/挂载异常），未判定死链"
		}
		return res, nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.IsDir() {
		res.State, res.ErrorKind = playback.AcceptanceUnknown, "local_not_file"
		res.Message = "本地目标不是普通文件，未判定死链"
		res.ProbeMs = time.Since(start).Milliseconds()
		return res, nil
	}
	body, _ := io.ReadAll(io.LimitReader(f, playback.AcceptanceMaxBytes))
	res.BytesRead = len(body)
	res.RangeSupported = true // local ServeContent range path
	res.ProbeMs = time.Since(start).Milliseconds()
	if len(body) == 0 {
		res.State, res.ErrorKind = playback.AcceptanceUnknown, "empty_file"
		res.Message = "本地文件为空，无法确认可播放（未判定死链）"
		return res, nil
	}
	res.State = playback.AcceptanceAlive
	res.Message = "验收通过：本地文件可读（限读 1KB，未记播放记录）"
	return res, nil
}

func dirOf(path string) string {
	if i := strings.LastIndex(path, "/"); i > 0 {
		return path[:i]
	}
	return "/"
}
