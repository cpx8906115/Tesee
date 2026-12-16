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
	w.priority = []string{"radar", "jying", "re0", "hdhaven"}
	radar := CandidateInput{Source: "radar", Title: "某剧"}
	if !(w.qualityDelta(radar) > 0 && w.qualityDelta(hi) < 0) {
		t.Errorf("priority reorder: radar=%v hdhaven=%v", w.qualityDelta(radar), w.qualityDelta(hi))
	}
}
