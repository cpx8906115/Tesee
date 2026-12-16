package subs

// Candidate quality weights from settings (Tesee parity):
// candidate_score_weight_resolution / _subtitle / _size / _source
// (defaults 40/20/15/25) and candidate_source_priority
// (default "hdhaven,re0,jying,radar").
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

// Setting keys for candidate scoring.
const (
	KeyWeightResolution = "candidate_score_weight_resolution"
	KeyWeightSubtitle   = "candidate_score_weight_subtitle"
	KeyWeightSize       = "candidate_score_weight_size"
	KeyWeightSource     = "candidate_score_weight_source"
	KeySourcePriority   = "candidate_source_priority"
)

var defaultScoreWeights = scoreWeights{
	resolution: 40, subtitle: 20, size: 15, source: 25,
	priority: []string{"hdhaven", "re0", "jying", "radar"},
}

type scoreWeights struct {
	resolution, subtitle, size, source float64
	priority                           []string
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

func detailInt(raw json.RawMessage, key string) int64 {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return 0
	}
	var n int64
	_ = json.Unmarshal(m[key], &n)
	return n
}
