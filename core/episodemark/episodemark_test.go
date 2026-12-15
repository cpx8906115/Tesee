package episodemark

import "testing"

func TestParseCandidateRange(t *testing.T) {
	cases := []struct {
		in               string
		season, from, to int
	}{
		{"S01E01-E12", 1, 1, 12},
		{"S02E05", 2, 5, 5},
		{"第1-12集", 0, 1, 12},
		{"第1到12集", 0, 1, 12},
		{"第5集", 0, 5, 5},
		{"全集", 0, 0, 0},
		{"", 0, 0, 0},
	}
	for _, c := range cases {
		s, f, to := ParseCandidateRange(c.in)
		if s != c.season || f != c.from || to != c.to {
			t.Errorf("ParseCandidateRange(%q)=%d,%d,%d want %d,%d,%d",
				c.in, s, f, to, c.season, c.from, c.to)
		}
	}
}

func TestSubsEpisodeRange(t *testing.T) {
	cases := []struct {
		in       string
		from, to int
		ok       bool
	}{
		{"某某 全30集", 1, 30, true},
		{"某某 第3-9集", 3, 9, true},
		{"某某 E03-E09", 3, 9, true},
		{"某某 第5集", 5, 5, true},
		{"某某 EP05", 5, 5, true},
		{"某某 2160p", 0, 0, false},
	}
	for _, c := range cases {
		f, to, ok := SubsEpisodeRange(c.in)
		if f != c.from || to != c.to || ok != c.ok {
			t.Errorf("SubsEpisodeRange(%q)=%d,%d,%v want %d,%d,%v",
				c.in, f, to, ok, c.from, c.to, c.ok)
		}
	}
}

func TestRangeTextProfiles(t *testing.T) {
	if got := RE0RangeText("某某 S01E01-E12 2160p"); got != "S01E01-E12" {
		t.Errorf("RE0RangeText: %q", got)
	}
	if got := RE0RangeText("更新至第24集"); got != "第1-24集" {
		t.Errorf("RE0RangeText up-to: %q", got)
	}
	if got := JyingRangeText("更新至24集"); got != "更新至24集" {
		t.Errorf("JyingRangeText up-to: %q", got)
	}
	if got := JyingRangeText("某某 全集"); got != "全集" {
		t.Errorf("JyingRangeText complete: %q", got)
	}
	if got := JyingRangeText("S1E5-12"); got != "S01E05-E12" {
		t.Errorf("JyingRangeText opt-range: %q", got)
	}
}

func FuzzParseNoPanic(f *testing.F) {
	f.Add("S01E01-E12 第3-9集 更新至24集")
	f.Add("x264 This2")
	f.Fuzz(func(t *testing.T, s string) {
		_, _, _ = ParseCandidateRange(s)
		_, _, _ = SubsEpisodeRange(s)
		_ = RE0RangeText(s)
		_ = JyingRangeText(s)
	})
}
