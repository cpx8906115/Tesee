package subs

// Candidate quality weights from settings (Tesee parity):
// candidate_score_weight_resolution / _subtitle / _size / _source
// (defaults 40/20/15/25) and candidate_source_priority
// (default "hdhaven,jying,radar").
//
// The Go score scale (similarity 60 + year 15 + coverage 20 +
// source bonus − points penalty, threshold 60) differs from
// Tesee's weighted-sum, so the settings apply as a delta against
// the defaults: at default weights/priority the delta is exactly
// 0 and scores are unchanged; raising a weight rewards candidates
// strong in that component, reordering the priority list moves
// the source component. Component scores (0..1) mirror Tesee's
// tracking.py: resolution rank/4, subtitle words, per-episode
// size (log, ~2GB/ep cap), source priority position.

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Setting keys for candidate scoring. The first four are the
// legacy 40/20/15/25-scale weights; the wash multipliers
// (权重洗版 page sliders, 1.0 = current ruler) scale the
// release-type / Dolby Vision / dynamic-range / codec parts of
// qualityTierDelta. MultiVersion off penalises candidates that
// mostly re-cover episodes already in the library.
const (
	KeyWeightResolution  = "candidate_score_weight_resolution"
	KeyWeightSubtitle    = "candidate_score_weight_subtitle"
	KeyWeightSize        = "candidate_score_weight_size"
	KeyWeightSource      = "candidate_score_weight_source"
	KeySourcePriority    = "candidate_source_priority"
	KeyWeightReleaseType = "candidate_score_weight_release_type"
	KeyWeightDolbyVision = "candidate_score_weight_dolby_vision"
	KeyWeightDynamic     = "candidate_score_weight_dynamic_range"
	KeyWeightCodec       = "candidate_score_weight_codec"
	KeyWashMultiVersion  = "candidate_wash_multi_version"
)

var defaultScoreWeights = scoreWeights{
	resolution: 40, subtitle: 20, size: 15, source: 25,
	releaseType: 1, dolbyVision: 1, dynamicRange: 1, codec: 1,
	multiVersion: true,
	priority:     []string{"hdhaven", "jying", "radar"},
}

type scoreWeights struct {
	resolution, subtitle, size, source     float64
	releaseType, dolbyVision, dynamicRange float64
	codec                                  float64
	multiVersion                           bool
	priority                               []string
}

// loadScoreWeights reads the weight settings; missing/invalid
// values fall back to the defaults (Tesee parse_weights口径：
// negative weights clamp to 0).
func (e *Engine) loadScoreWeights(ctx context.Context) scoreWeights {
	w := defaultScoreWeights
	if e.settings == nil {
		return w
	}
	read := func(key string, dst *float64) {
		v, _ := e.settings.Get(ctx, key, "")
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			*dst = math.Max(0, f)
		}
	}
	read(KeyWeightResolution, &w.resolution)
	read(KeyWeightSubtitle, &w.subtitle)
	read(KeyWeightSize, &w.size)
	read(KeyWeightSource, &w.source)
	readMul := func(key string, dst *float64) {
		v, _ := e.settings.Get(ctx, key, "")
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			*dst = math.Min(5, math.Max(0, f))
		}
	}
	readMul(KeyWeightReleaseType, &w.releaseType)
	readMul(KeyWeightDolbyVision, &w.dolbyVision)
	readMul(KeyWeightDynamic, &w.dynamicRange)
	readMul(KeyWeightCodec, &w.codec)
	if v, _ := e.settings.Get(ctx, KeyWashMultiVersion, ""); v != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "off", "no":
			w.multiVersion = false
		case "1", "true", "on", "yes":
			w.multiVersion = true
		}
	}
	if raw, _ := e.settings.Get(ctx, KeySourcePriority, ""); strings.TrimSpace(raw) != "" {
		order := []string{}
		for _, s := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == '，' || r == ' ' || r == '\t'
		}) {
			if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
				order = append(order, s)
			}
		}
		if len(order) > 0 {
			// Known sources the user did not list keep working:
			// append them after the listed order (Tesee口径）.
			for _, s := range defaultScoreWeights.priority {
				found := false
				for _, o := range order {
					if o == s {
						found = true
						break
					}
				}
				if !found {
					order = append(order, s)
				}
			}
			w.priority = order
		}
	}
	return w
}

// qualityDelta is the settings-driven adjustment added to the
// base score. Zero at default weights and priority.
func (w scoreWeights) qualityDelta(in CandidateInput) float64 {
	d := defaultScoreWeights
	delta := resolutionScore(in)*(w.resolution-d.resolution) +
		subtitleScore(in)*(w.subtitle-d.subtitle) +
		sizeScore(in)*(w.size-d.size) +
		sourceScore(in.Source, w.priority)*w.source -
		sourceScore(in.Source, d.priority)*d.source
	// Weights sum to 100 at defaults; scale to a ±10-ish band so
	// quality tuning reorders candidates without swamping the
	// similarity/coverage core or the 60-point threshold.
	return delta / 10
}

func resolutionScore(in CandidateInput) float64 {
	text := strings.ToLower(in.Title + " " + detailString(in.Detail, "resolution"))
	switch {
	case strings.Contains(text, "2160") || strings.Contains(text, "4k") || strings.Contains(text, "uhd"):
		return 1
	case strings.Contains(text, "1080"):
		return 0.75
	case strings.Contains(text, "720"):
		return 0.5
	case strings.Contains(text, "480") || strings.Contains(text, "360"):
		return 0.25
	}
	return 0
}

var (
	zhSubtitleWords = []string{"中字", "中文", "国语", "双语", "简中", "繁中", "中英"}
	subtitleWords   = []string{"字幕", "外挂", "内封", "内嵌"}
	noSubtitleWords = []string{"无字幕", "生肉", "raw", "无字"}
	sizeTextRe      = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(TB|GB|G|MB|M)\b`)
)

func subtitleScore(in CandidateInput) float64 {
	text := strings.ToLower(in.Title)
	for _, w := range noSubtitleWords {
		if strings.Contains(text, w) {
			return 0
		}
	}
	for _, w := range zhSubtitleWords {
		if strings.Contains(text, w) {
			return 1
		}
	}
	for _, w := range subtitleWords {
		if strings.Contains(text, w) {
			return 0.7
		}
	}
	return 0.3
}

func sizeScore(in CandidateInput) float64 {
	gb, ok := sizeGB(in)
	if !ok {
		return 0.3
	}
	eps := 1
	if in.EpisodeTo >= in.EpisodeFrom && in.EpisodeFrom > 0 {
		eps = in.EpisodeTo - in.EpisodeFrom + 1
	}
	perEp := gb / float64(eps)
	if perEp <= 0 {
		return 0
	}
	return math.Min(1, math.Log1p(perEp)/math.Log1p(2))
}

func sizeGB(in CandidateInput) (float64, bool) {
	if n := detailInt(in.Detail, "size_bytes"); n > 0 {
		return float64(n) / 1e9, true
	}
	m := sizeTextRe.FindStringSubmatch(in.Title)
	if m == nil {
		return 0, false
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	switch strings.ToUpper(m[2]) {
	case "TB":
		return val * 1000, true
	case "GB", "G":
		return val, true
	default:
		return val / 1000, true
	}
}

func sourceScore(source string, priority []string) float64 {
	name := strings.ToLower(strings.TrimSpace(source))
	if name == "" || len(priority) == 0 {
		return 0.2
	}
	for i, s := range priority {
		if s == name {
			return float64(len(priority)-i) / float64(len(priority))
		}
	}
	return 0.2
}

func detailString(raw json.RawMessage, key string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	var s string
	_ = json.Unmarshal(m[key], &s)
	return s
}

// qualityTierDelta is the fixed 选片标尺 (MpTtdLink-style wash
// ruler, adapted): dynamic range, release source and codec parsed
// from the release title. It only reorders candidates that already
// pass the vetoes/coverage core — a DV REMUX pack must not beat a
// targeted tail pack on tier alone, so the band is small (+4 max,
// CAM/TS heavily penalised). No markers = 0, keeping plain titles
// at their previous score. Points stay a tie-break via the
// points penalty + list order (score desc, points asc): same tier,
// fewer points (free first) wins.
func qualityTierDelta(in CandidateInput) float64 {
	return defaultScoreWeights.tierDelta(in)
}

// tierDelta is qualityTierDelta with the 权重洗版 slider
// multipliers applied per component (1.0 = the fixed ruler).
// The CAM/TS penalty is never scaled down by a slider.
func (w scoreWeights) tierDelta(in CandidateInput) float64 {
	text := " " + strings.NewReplacer(".", " ", "_", " ", "-", " ", "+", "plus ").Replace(
		strings.ToLower(in.Title)) + " "
	delta := 0.0
	// Dynamic range: DV > HDR10+ > HDR10/HDR > HLG. DV has its
	// own slider on top of the dynamic-range slider.
	switch {
	case strings.Contains(text, " dolby vision ") || strings.Contains(text, " dovi ") ||
		strings.Contains(text, " dv ") || strings.Contains(in.Title, "杜比视界"):
		delta += 2 * w.dolbyVision
	case strings.Contains(text, "hdr10plus") || strings.Contains(text, "hdr10 plus"):
		delta += 1.7 * w.dynamicRange
	case strings.Contains(text, "hdr10") || strings.Contains(text, " hdr "):
		delta += 1.4 * w.dynamicRange
	case strings.Contains(text, " hlg "):
		delta += 0.8 * w.dynamicRange
	}
	// Release source （资源类型）.
	switch {
	case strings.Contains(text, " remux "):
		delta += 1.5 * w.releaseType
	case strings.Contains(text, "bluray") || strings.Contains(text, "blu ray") ||
		strings.Contains(text, " bdrip "):
		delta += 1.2 * w.releaseType
	case strings.Contains(text, "web dl") || strings.Contains(text, "webdl"):
		delta += 1 * w.releaseType
	case strings.Contains(text, "webrip") || strings.Contains(text, " web "):
		delta += 0.6 * w.releaseType
	case strings.Contains(text, "hdtv"):
		delta += 0.3 * w.releaseType
	case strings.Contains(text, " hdcam ") || strings.Contains(text, " cam ") ||
		strings.Contains(text, " ts ") || strings.Contains(text, "枪版"):
		delta -= 3
	}
	// Codec.
	switch {
	case strings.Contains(text, "av1"):
		delta += 0.5 * w.codec
	case strings.Contains(text, "hevc") || strings.Contains(text, "h265") ||
		strings.Contains(text, "x265"):
		delta += 0.4 * w.codec
	case strings.Contains(text, "avc") || strings.Contains(text, "h264") ||
		strings.Contains(text, "x264"):
		delta += 0.1 * w.codec
	}
	return delta
}

func detailInt(raw json.RawMessage, key string) int64 {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return 0
	}
	var n int64
	_ = json.Unmarshal(m[key], &n)
	return n
}
