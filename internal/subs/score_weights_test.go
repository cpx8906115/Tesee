package subs

import (
	"encoding/json"
	"testing"
)

func TestQualityDeltaZeroAtDefaults(t *testing.T) {
	inputs := []CandidateInput{
		{Source: "hdhaven", Title: "某剧 2160p 中字 20GB", EpisodeFrom: 1, EpisodeTo: 10},
		{Source: "radar", Title: "某剧 720p 生肉"},
		{Source: "unknown", Title: "某剧"},
		{Source: "jying", Title: "某剧 1080p", Detail: json.RawMessage(`{"size_bytes":4000000000,"resolution":"1080p"}`)},
	}
	for _, in := range inputs {
		if d := defaultScoreWeights.qualityDelta(in); d != 0 {
			t.Errorf("default delta for %+v = %v, want 0", in, d)
		}
	}
}

func TestQualityDeltaRespondsToWeights(t *testing.T) {
	hi := CandidateInput{Source: "hdhaven", Title: "某剧 2160p 中字"}
	lo := CandidateInput{Source: "hdhaven", Title: "某剧 480p 无字幕"}
	w := defaultScoreWeights
	w.resolution = 80 // double resolution weight
	if !(w.qualityDelta(hi) > 0 && w.qualityDelta(lo) < w.qualityDelta(hi)) {
		t.Errorf("resolution weight: hi=%v lo=%v", w.qualityDelta(hi), w.qualityDelta(lo))
	}
	w = defaultScoreWeights
	w.subtitle = 0 // subtitle no longer rewarded
	if !(w.qualityDelta(hi) < 0) {
		t.Errorf("subtitle weight 0: hi delta=%v, want <0", w.qualityDelta(hi))
	}
	// Reordering priority moves the source component.
	w = defaultScoreWeights
	w.priority = []string{"radar", "jying", "hdhaven"}
	radar := CandidateInput{Source: "radar", Title: "某剧"}
	if !(w.qualityDelta(radar) > 0 && w.qualityDelta(hi) < 0) {
		t.Errorf("priority reorder: radar=%v hdhaven=%v", w.qualityDelta(radar), w.qualityDelta(hi))
	}
}

// 权重洗版 sliders scale the tier ruler per component; CAM
// penalty is never scaled away.
func TestTierDeltaWashMultipliers(t *testing.T) {
	dv := CandidateInput{Title: "某剧 S01 2160p WEB-DL DV HEVC"}
	base := defaultScoreWeights.tierDelta(dv)
	w := defaultScoreWeights
	w.dolbyVision = 0
	if got := w.tierDelta(dv); !(got < base) {
		t.Errorf("dolbyVision=0: %v, want < base %v", got, base)
	}
	w = defaultScoreWeights
	w.releaseType = 3
	if got := w.tierDelta(dv); !(got > base) {
		t.Errorf("releaseType=3: %v, want > base %v", got, base)
	}
	cam := CandidateInput{Title: "某剧 2024 HDCAM"}
	w = defaultScoreWeights
	w.releaseType = 0
	if got := w.tierDelta(cam); got != -3 {
		t.Errorf("cam penalty scaled: %v, want -3", got)
	}
}

// 多版本共存 off penalises re-covering owned episodes.
func TestMultiVersionOffOverlapPenalty(t *testing.T) {
	e := &Engine{}
	sub := Subscription{Title: "某剧", MediaType: MediaTV, Season: 1, Year: 2024}
	in := CandidateInput{Source: "hdhaven", Title: "某剧 S01E01-E12 1080p 中字", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12}
	missing := []int{11, 12}
	on, _, _ := e.scoreWithWeights(sub, in, missing, defaultScoreWeights)
	w := defaultScoreWeights
	w.multiVersion = false
	off, _, _ := e.scoreWithWeights(sub, in, missing, w)
	if !(off < on) {
		t.Errorf("multiVersion off=%v on=%v, want off<on", off, on)
	}
}
