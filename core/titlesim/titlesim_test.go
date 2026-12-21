package titlesim

import (
	"math"
	"testing"
)

// Golden corpus: scores captured 2026-12-15 from the three
// pre-unification implementations (subs/score.go,
// archiveexec/recognize.go, tools/subtitles.go) before they were
// folded into this package. Exact float equality is intentional:
// a refactor must not move any score. Exception: the Recognize
// containment cases were deliberately re-pinned 2026-12-19 when
// the flat 0.85 containment floor (a mis-scrape source: short
// title inside a sequel/subtitle candidate scored near-exact)
// became length-ratio-scaled and direction-aware; see
// RecognizeSimilarity and TestRecognizeContainmentScaling.
func TestGoldenSubs(t *testing.T) {
	cases := []struct {
		a, b string
		want float64
	}{
		{"复仇者联盟5", "复仇者联盟5：毁灭日", 0.94999999999999996},
		{"复仇者联盟", "复仇者联盟5", 0.97499999999999998},
		{"流浪地球", "流浪地球2", 0.96999999999999997},
		{"某某.2024.S01E05.2160p.WEB-DL", "某某", 1},
		{"大夏守墓人", "大夏守墓人 第24集", 1},
		{"大夏守墓人", "大夏守墓", 0.96999999999999997},
		{"1917", "1917", 1},
		{"1917", "1918", 0.66666666666666663},
		{"The Matrix", "Matrix", 0.94999999999999996},
		{"The Matrix", "The Matrix Reloaded", 0.92941176470588238},
		{"庆余年第二季", "庆余年 第2季", 1},
		{"庆余年", "庆余年第二季", 1},
		{"", "abc", 0},
		{"abc", "", 0},
		{"a", "a", 1},
		{"a", "b", 0},
		{"ab", "a", 0.92499999999999993},
		{"星际穿越", "星际穿越 Interstellar", 0.88749999999999996},
		{"Interstellar", "Interstellar 2014 2160p", 1},
		{"肖申克的救赎", "肖申克救赎", 0.66666666666666663},
		{"野兽之心", "野兽之心 S01E01-E12", 0.93571428571428572},
		{"后西游记", "后西游记之大圣归来", 0.91666666666666663},
		{"三体", "三体：地球往事", 0.90000000000000002},
		{"三体", "四体", 0},
		{"Breaking Bad", "Breaking Bad S05E16", 1},
		{"绝命毒师", "绝命毒师 第五季", 1},
		{"繁花", "繁花 2023 全30集", 1},
	}
	for _, c := range cases {
		if got := SubsSimilarity(c.a, c.b); got != c.want {
			t.Errorf("SubsSimilarity(%q,%q)=%.17g want %.17g", c.a, c.b, got, c.want)
		}
	}
	if got := NormalizeRelease("野兽之心 S01E01-E12"); got != "野兽之心e12" {
		t.Errorf("NormalizeRelease golden: %q", got)
	}
}

func TestGoldenRecognize(t *testing.T) {
	cases := []struct {
		a, b string
		want float64
	}{
		{"复仇者联盟5", "复仇者联盟5：毁灭日", 0.8},
		{"复仇者联盟", "复仇者联盟5", 0.90909090909090906},
		{"流浪地球", "流浪地球2", 0.88888888888888884},
		{"某某", "某某", 1},
		{"大夏守墓人", "大夏守墓", 0.88888888888888884},
		{"1917", "1918", 0.75},
		{"The Matrix", "Matrix", 0.8},
		{"The Matrix", "The Matrix Reloaded", 0.6923076923076923},
		{"庆余年", "庆余年第二季", 0.6666666666666666},
		{"", "abc", 0},
		{"a", "a", 1},
		{"a", "b", 0},
		{"ab", "a", 0.66666666666666663},
		{"星际穿越", "星际穿越 Interstellar", 0.425},
		{"肖申克的救赎", "肖申克救赎", 0.90909090909090906},
		{"三体", "三体：地球往事", 0.5},
		{"三体", "四体", 0.5},
		{"Breaking Bad", "Breaking Bad S05E16", 0.7857142857142857},
		{"繁花", "繁花 2023", 0.5},
	}
	for _, c := range cases {
		if got := RecognizeSimilarity(c.a, c.b); got != c.want {
			t.Errorf("RecognizeSimilarity(%q,%q)=%.17g want %.17g", c.a, c.b, got, c.want)
		}
	}
	if got := RecognizeSimilarity("Interstellar", "星际穿越", "Interstellar"); got != 1 {
		t.Errorf("original-title best-of: %v", got)
	}
}

// Containment scaling (2026-12-19 anti-mis-scrape): a short
// parsed title inside a long sequel/subtitle candidate must not
// score near-exact, while a bilingual filename tail containing
// the candidate title stays a strong match.
func TestRecognizeContainmentScaling(t *testing.T) {
	// Candidate contains parsed (sequel/subtitle risk): decays
	// with the length ratio, far below the old flat 0.85.
	if got := RecognizeSimilarity("三体", "三体：地球往事"); got > 0.55 {
		t.Errorf("short-in-sequel = %v, want <= 0.55", got)
	}
	if got := RecognizeSimilarity("繁花", "繁花传奇故事外传"); got > 0.5 {
		t.Errorf("2-in-8 containment = %v, want <= 0.5", got)
	}
	if got := RecognizeSimilarity("The Matrix", "The Matrix Reloaded"); got > 0.75 {
		t.Errorf("sequel candidate = %v, want <= 0.75", got)
	}
	// Near-equal containment stays high (sequel numeral only).
	if got := RecognizeSimilarity("流浪地球", "流浪地球2"); got < 0.85 {
		t.Errorf("near-equal containment = %v, want >= 0.85", got)
	}
	// Parsed contains candidate (bilingual tail): still strong.
	if got := RecognizeSimilarity("星际穿越 Interstellar", "星际穿越"); got < 0.6 {
		t.Errorf("bilingual tail = %v, want >= 0.6", got)
	}
	if got := RecognizeSimilarity("遮天 Shrounding The Heavens", "遮天"); got < 0.6 {
		t.Errorf("CJK + English tail = %v, want >= 0.6", got)
	}
	// English original title exact via best-of candidates.
	if got := RecognizeSimilarity("Interstellar", "星际穿越", "Interstellar"); got != 1 {
		t.Errorf("original exact = %v, want 1", got)
	}
	// Monotonic: longer candidate tail, lower or equal score.
	prev := 1.0
	for _, cand := range []string{"三体往事", "三体地球往事", "三体地球往事外传篇"} {
		got := RecognizeSimilarity("三体", cand)
		if got > prev {
			t.Errorf("containment not monotonic: %q = %v > %v", cand, got, prev)
		}
		prev = got
	}
}

func TestGoldenSubtitle(t *testing.T) {
	cases := []struct {
		a, b string
		want float64
	}{
		{"复仇者联盟5", "复仇者联盟5毁灭日", 0.80000000000000004},
		{"大夏守墓人", "大夏守墓", 0.80000000000000004},
		{"thematrix", "matrix", 0.80000000000000004},
		{"thematrix", "thematrixreloaded", 0.80000000000000004},
		{"", "abc", 0},
		{"a", "a", 1},
		{"a", "b", 0},
		{"ab", "a", 0.80000000000000004},
		{"肖申克的救赎", "肖申克救赎", 0.66666666666666663},
		{"三体", "三体地球往事", 0.80000000000000004},
		{"三体", "四体", 0},
		{"breakingbad", "breakingbads05e16", 0.80000000000000004},
	}
	for _, c := range cases {
		if got := SubtitleSimilarity(c.a, c.b); got != c.want {
			t.Errorf("SubtitleSimilarity(%q,%q)=%.17g want %.17g", c.a, c.b, got, c.want)
		}
	}
	if got := NormalizePlain("Breaking Bad S05E16"); got != "breakingbads05e16" {
		t.Errorf("NormalizePlain golden: %q", got)
	}
	if got := NormalizePlain("繁花 2023 全30集"); got != "繁花2023全30集" {
		t.Errorf("NormalizePlain golden: %q", got)
	}
}

// Fuzz: similarity stays in [0,1], symmetric for subs/subtitle,
// and never panics on arbitrary unicode.
func FuzzSimilarityBounds(f *testing.F) {
	f.Add("复仇者联盟5", "复仇者联盟5：毁灭日")
	f.Add("", "abc")
	f.Add("S01E05", "第5集")
	f.Fuzz(func(t *testing.T, a, b string) {
		for _, v := range []float64{
			SubsSimilarity(a, b), RecognizeSimilarity(a, b),
			SubtitleSimilarity(NormalizePlain(a), NormalizePlain(b)),
			Dice(NormalizePlain(a), NormalizePlain(b)),
			LCSRatio(NormalizePlain(a), NormalizePlain(b)),
		} {
			if math.IsNaN(v) || v < 0 || v > 1 {
				t.Fatalf("similarity out of range: %v for %q/%q", v, a, b)
			}
		}
		if SubsSimilarity(a, b) != SubsSimilarity(b, a) {
			t.Fatalf("subs similarity asymmetric for %q/%q", a, b)
		}
	})
}

func BenchmarkSubsSimilarity(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = SubsSimilarity("复仇者联盟5", "复仇者联盟5：毁灭日 2026 2160p WEB-DL")
	}
}

func BenchmarkRecognizeSimilarity(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = RecognizeSimilarity("肖申克的救赎", "肖申克救赎", "The Shawshank Redemption")
	}
}
