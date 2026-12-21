// Package titlesim is the single title-normalization / similarity
// implementation behind the three historical call sites, whose
// scoring口径 differ on purpose and must not drift:
//
//   - Subs (subscription candidate scoring): release-name
//     normalization (noise/year/season/episode stripped), Dice
//     bigram coefficient, containment boost 0.85+0.15*ratio.
//   - Recognize (archive TMDB matching): plain normalization,
//     LCS ratio (difflib stand-in), containment floor scaled by
//     the length ratio and direction (see RecognizeSimilarity;
//     the old flat 0.85 floor let a short title contained in a
//     sequel/subtitle candidate score as a near-exact match and
//     was a recurring mis-scrape source, tightened 2026-12-19).
//   - Subtitle (OpenSubtitles candidate scoring): plain
//     normalization done by the caller, Dice, flat containment
//     0.8.
//
// The golden corpus in titlesim_test.go pins every profile's
// scores (captured from the pre-unification implementations);
// changing a profile's numbers is a scoring change, not a refactor.
package titlesim

import (
	"math"
	"regexp"
	"strings"
	"unicode"
)

// NormalizePlain lowercases and keeps only letters/digits (CJK kept
// per character). Recognize/subtitle口径.
func NormalizePlain(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var (
	reNoise = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|8k|uhd|hdr10\+?|hdr|dv|dolby\s*vision|web[-\s]?dl|webrip|bluray|blu[-\s]?ray|bdrip|hdtv|remux|x26[45]|h\.?26[45]|hevc|avc|aac|dts(?:[-\s]?hd)?|atmos|truehd|flac|mp4|mkv|avi|ts)\b`)
	reYear  = regexp.MustCompile(`(^|[^0-9])(?:19|20)[0-9]{2}([^0-9]|$)`)
	// Season/episode markers stripped by NormalizeRelease. These
	// are the subs口径 patterns; episodemark owns the shared
	// candidate-range patterns.
	reSeasonCN    = regexp.MustCompile(`第\s*([0-9]+|[一二三四五六七八九十]+)\s*季`)
	reSeasonEN    = regexp.MustCompile(`(?i)\bseason\s*([0-9]{1,2})\b`)
	reEpCNRange   = regexp.MustCompile(`第\s*([0-9]{1,3})\s*[-~至]\s*([0-9]{1,3})\s*集`)
	reEpAll       = regexp.MustCompile(`(?:全|共)\s*([0-9]{1,3})\s*集`)
	reEpCNSingle  = regexp.MustCompile(`第\s*([0-9]{1,3})\s*集`)
	reNormSeasonE = regexp.MustCompile(`s[0-9]{1,2}e[0-9]{1,3}`)
	reNormEP      = regexp.MustCompile(`ep[0-9]{1,3}`)
)

// CleanRelease removes bracketed segments, release noise and years
// so tail/sequel parsing sees the actual title (subs cleanTitle).
func CleanRelease(title string) string {
	var b strings.Builder
	depth := 0
	for _, r := range title {
		switch r {
		case '[', '(', '【', '（':
			depth++
		case ']', ')', '】', '）':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	t := reNoise.ReplaceAllString(b.String(), " ")
	t = reYear.ReplaceAllString(t, "$1 $2")
	t = strings.ReplaceAll(t, ".", " ")
	return strings.Join(strings.Fields(t), " ")
}

// NormalizeRelease is the subs口径: CleanRelease, then season/
// episode markers stripped, then letters/digits only — so
// "某某.2024.S01E05.2160p.WEB-DL" and "某某" normalize alike. A
// title that is only a year/number (《1917》) keeps its
// alphanumerics instead of normalizing to nothing.
func NormalizeRelease(title string) string {
	t := CleanRelease(title)
	t = reSeasonCN.ReplaceAllString(t, " ")
	t = reSeasonEN.ReplaceAllString(t, " ")
	t = reEpCNRange.ReplaceAllString(t, " ")
	t = reEpAll.ReplaceAllString(t, " ")
	t = reEpCNSingle.ReplaceAllString(t, " ")
	out := NormalizePlain(t)
	out = reNormSeasonE.ReplaceAllString(out, "")
	out = reNormEP.ReplaceAllString(out, "")
	if out == "" {
		out = NormalizePlain(title)
	}
	return out
}

// Dice is the bigram Dice coefficient over runes of two already
// normalized strings. A single-rune side counts as one gram (the
// subs口径; for the subtitle口径 equality/containment pre-empts
// every case where this could differ).
func Dice(a, b string) float64 {
	ba, bb := bigrams(a), bigrams(b)
	if len(ba) == 0 || len(bb) == 0 {
		return 0
	}
	inter, total := 0, 0
	for g, n := range ba {
		inter += min(n, bb[g])
		total += n
	}
	for _, n := range bb {
		total += n
	}
	return 2 * float64(inter) / float64(total)
}

func bigrams(s string) map[string]int {
	r := []rune(s)
	out := map[string]int{}
	if len(r) == 1 {
		out[s] = 1
		return out
	}
	for i := 0; i+1 < len(r); i++ {
		out[string(r[i:i+2])]++
	}
	return out
}

// LCSRatio is 2*LCS/(lenA+lenB) over runes, DP capped at 200
// runes per side (titles are short; pathological inputs stay cheap).
func LCSRatio(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	if len(ra) > 200 {
		ra = ra[:200]
	}
	if len(rb) > 200 {
		rb = rb[:200]
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			if ra[i-1] == rb[j-1] {
				cur[j] = prev[j-1] + 1
			} else if prev[j] >= cur[j-1] {
				cur[j] = prev[j]
			} else {
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
		for j := range cur {
			cur[j] = 0
		}
	}
	return 2 * float64(prev[len(rb)]) / float64(len(ra)+len(rb))
}

func runeLen(s string) int { return len([]rune(s)) }

// SubsSimilarity: subscription candidate口径 (see package doc).
func SubsSimilarity(a, b string) float64 {
	na, nb := NormalizeRelease(a), NormalizeRelease(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	short, long := na, nb
	if runeLen(short) > runeLen(long) {
		short, long = long, short
	}
	if strings.Contains(long, short) {
		ratio := float64(runeLen(short)) / float64(runeLen(long))
		return 0.85 + 0.15*ratio
	}
	return Dice(na, nb)
}

// RecognizeSimilarity: archive TMDB matching口径. Best over the
// candidate's title and original title; empty candidates skipped.
//
// Containment is direction-aware and scaled by the length ratio
// r = short/long (shorter side >= 2 runes), replacing the old
// flat 0.85 floor:
//   - candidate contains the parsed title (《三体》 file vs
//     《三体：地球往事》 candidate): the extra candidate text is
//     a sequel/subtitle marker, i.e. probably a different work,
//     so the floor decays hard: 0.85*sqrt(r) (2-in-6 runes:
//     0.49, under the 0.5 LCS ratio; near-equal lengths keep
//     ~0.8).
//   - parsed title contains the candidate (《星际穿越
//     Interstellar》 file vs 《星际穿越》 candidate): the extra
//     filename text is usually a bilingual tail / season suffix
//     on the same work, so the floor decays gently:
//     0.60+0.25*r. The mirror sequel-file risk (《三体：地球
//     往事》 file vs 《三体》 candidate) is left to the year
//     veto and ambiguity margin in archiveexec, and an exact
//     sequel candidate in the same result set outscores it by
//     far more than that margin.
func RecognizeSimilarity(parsedTitle string, candidates ...string) float64 {
	target := NormalizePlain(parsedTitle)
	if target == "" {
		return 0
	}
	best := 0.0
	for _, cand := range candidates {
		norm := NormalizePlain(cand)
		if norm == "" {
			continue
		}
		if norm == target {
			return 1
		}
		ratio := LCSRatio(target, norm)
		if short := min(runeLen(target), runeLen(norm)); short >= 2 {
			r := float64(short) / float64(max(runeLen(target), runeLen(norm)))
			var floor float64
			switch {
			case strings.Contains(norm, target):
				floor = 0.85 * math.Sqrt(r)
			case strings.Contains(target, norm):
				floor = 0.60 + 0.25*r
			}
			if floor > ratio {
				ratio = floor
			}
		}
		if ratio > best {
			best = ratio
		}
	}
	return best
}

// SubtitleSimilarity: subtitle candidate口径. Inputs are already
// NormalizePlain'd by the caller (release/file names included).
func SubtitleSimilarity(a, b string) float64 {
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1
	}
	if strings.Contains(a, b) || strings.Contains(b, a) {
		return 0.8
	}
	return Dice(a, b)
}
