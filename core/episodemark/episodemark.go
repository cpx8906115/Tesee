// Package episodemark owns every season/episode marker regexp
// that used to be re-declared per package (subs wiring, unlock
// re0/jying, pt, radar, subtitles, subs scoring). Patterns whose
// semantics genuinely differ stay distinct named variants —
// digit caps (1-3 vs PT's 1-4), tight vs spaced SxxExx, boundary
// handling — so converging the definition site changes no parse
// result. mediaparse keeps its own filename patterns (word-
// boundary口径 for library files, a different job).
package episodemark

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	// SeasonEpisodeRange: S01E01-E12 / S01E01-至S01E12 (1-3 digit eps).
	SeasonEpisodeRange = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,3})\s*(?:-|~|至|到)\s*(?:S\d{1,2}\s*)?E(\d{1,3})`)
	// SeasonEpisode: S01E05 (spaced variant allowed).
	SeasonEpisode = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,3})`)
	// SeasonEpisodeTight: S01E05 with no space (subtitle release names).
	SeasonEpisodeTight = regexp.MustCompile(`(?i)S(\d{1,2})E(\d{1,3})`)
	// SeasonEpisodeOptRange: S01E05 / S01E05-E12 / S01E05-12 (jying).
	SeasonEpisodeOptRange = regexp.MustCompile(`[Ss](\d{1,2})[Ee](\d{1,3})(?:\s*[-~至]\s*[Ee]?(\d{1,3}))?`)
	// CNRange: 第1-12集.
	CNRange = regexp.MustCompile(`第\s*(\d{1,3})\s*(?:-|~|至|到)\s*(\d{1,3})\s*集`)
	// CNRangePlain: 第1-12集 without 到 (subs scoring / radar口径).
	CNRangePlain = regexp.MustCompile(`第\s*([0-9]{1,3})\s*[-~至]\s*([0-9]{1,3})\s*集`)
	// CNSingle: 第5集.
	CNSingle = regexp.MustCompile(`第\s*(\d{1,3})\s*集`)
	// ERange: E01-E12.
	ERange = regexp.MustCompile(`(?i)E(\d{1,3})\s*(?:-|~)\s*E(\d{1,3})`)
	// UpTo: 更新至/更至/全 第12集 (re0).
	UpTo = regexp.MustCompile(`(?:更新至|更至|全)\s*第?\s*(\d{1,3})\s*集`)
	// UpdatedTo: 更新至12集 (jying, no 第/全 variants).
	UpdatedTo = regexp.MustCompile(`更新至\s*(\d{1,3})\s*集`)
	// All: 全/共30集 (subs scoring / radar).
	All = regexp.MustCompile(`(?:全|共)\s*([0-9]{1,3})\s*集`)
	// SeasonCN: 第2季 / 第二季 / 第十二季.
	SeasonCN = regexp.MustCompile(`第\s*([0-9]+|[一二三四五六七八九十]+)\s*季`)
	// SeasonEN: Season 2.
	SeasonEN = regexp.MustCompile(`(?i)\bseason\s*([0-9]{1,2})\b`)
	// SeasonS: S02 / S02E05; boundary checks are the caller's
	// (MarkerBoundary) because RE2 has no lookbehind.
	SeasonS = regexp.MustCompile(`(?i)s([0-9]{1,2})(?:e[0-9]{1,3})?`)
	// PartCN: 第3部 (movie sequel marker).
	PartCN = regexp.MustCompile(`第\s*([0-9]+|[一二三四五六七八九十]+)\s*部`)
	// EpRangeLoose / EpSingleLoose: E01-E12 / EP05 in candidate
	// titles (subs scoring; boundary-checked by the caller).
	EpRangeLoose  = regexp.MustCompile(`(?i)e(?:p)?\s*([0-9]{1,3})\s*[-~至]\s*e?(?:p)?\s*([0-9]{1,3})`)
	EpSingleLoose = regexp.MustCompile(`(?i)e(?:p)?\s*([0-9]{1,3})`)
	// RadarSeason: S02 / S02E05-E12 with a leading boundary char
	// consumed (radar post text口径).
	RadarSeason = regexp.MustCompile(`(?i)(?:^|[^A-Za-z])S([0-9]{1,2})(?:E([0-9]{1,3})(?:\s*[-~至]\s*(?:S[0-9]{1,2})?E?([0-9]{1,3}))?)?`)

	// PT variants: 1-4 digit episodes (long-running shows) and
	// extra total/complete forms. Distinct on purpose.
	PTRange    = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,4})\s*[-~至]\s*(?:S\d{1,2}\s*)?E?(\d{1,4})`)
	PTSingle   = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,4})`)
	PTEpOnly   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])E(\d{1,4})(?:[^\d]|$)`)
	PTSeason   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z])S(\d{1,2})(?:[^\d]|$)`)
	PTSeasonCN = regexp.MustCompile(`第\s*(\d{1,2})\s*季`)
	PTCNRange  = regexp.MustCompile(`第\s*(\d{1,4})\s*(?:集\s*)?[-~至]\s*(?:第\s*)?(\d{1,4})\s*集`)
	PTCNSingle = regexp.MustCompile(`第\s*(\d{1,4})\s*[集话期]`)
	PTTotal    = regexp.MustCompile(`(?:全|共)\s*(\d{1,4})\s*集|(\d{1,4})\s*集全|更新至\s*(?:第\s*)?(\d{1,4})\s*集`)
	PTComplete = regexp.MustCompile(`(?i)全集|完结|全季|整季|complete\s*pack|complete`)
	Year       = regexp.MustCompile(`(19|20)\d{2}`)
)

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// MarkerBoundary reports whether a marker match at [start,end) is
// not glued to a latin letter/digit on either side (so "This2"
// and "x264" never read as markers, while "某某S02E05" and
// "S01-S02" do). Subs scoring口径, verbatim.
func MarkerBoundary(title string, start, end int) bool {
	if start > 0 {
		c := title[start-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return false
		}
	}
	if end < len(title) {
		c := title[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// ParseCandidateRange extracts (season, from, to) from an unlock
// candidate's EpisodeRange ("S01E01-E12" / "第1-12集" / "第5集").
// Zeros mean unknown. Subs wiring口径/precedence, verbatim.
func ParseCandidateRange(s string) (season, from, to int) {
	if m := SeasonEpisodeRange.FindStringSubmatch(s); m != nil {
		return atoi(m[1]), atoi(m[2]), atoi(m[3])
	}
	if m := CNRange.FindStringSubmatch(s); m != nil {
		return 0, atoi(m[1]), atoi(m[2])
	}
	if m := SeasonEpisode.FindStringSubmatch(s); m != nil {
		return atoi(m[1]), atoi(m[2]), atoi(m[2])
	}
	if m := CNSingle.FindStringSubmatch(s); m != nil {
		return 0, atoi(m[1]), atoi(m[1])
	}
	return 0, 0, 0
}

// SubsEpisodeRange is the subs scoring title口径: 全N集 first,
// then 第N-M集， loose E-range (boundary-checked), 第N集， loose
// E-single (boundary-checked).
func SubsEpisodeRange(title string) (int, int, bool) {
	if m := All.FindStringSubmatch(title); m != nil {
		return 1, atoi(m[1]), true
	}
	if m := CNRangePlain.FindStringSubmatch(title); m != nil {
		return atoi(m[1]), atoi(m[2]), true
	}
	if loc := EpRangeLoose.FindStringSubmatchIndex(title); loc != nil &&
		MarkerBoundary(title, loc[0], loc[1]) {
		return atoi(title[loc[2]:loc[3]]), atoi(title[loc[4]:loc[5]]), true
	}
	if m := CNSingle.FindStringSubmatch(title); m != nil {
		n := atoi(m[1])
		return n, n, true
	}
	if loc := EpSingleLoose.FindStringSubmatchIndex(title); loc != nil &&
		MarkerBoundary(title, loc[0], loc[1]) {
		n := atoi(title[loc[2]:loc[3]])
		return n, n, true
	}
	return 0, 0, false
}

func pad2(s string) string {
	n := atoi(s)
	return strconv.Itoa(n/10) + strconv.Itoa(n%10)
}

func trimZero(s string) string { return strconv.Itoa(atoi(s)) }

// RE0RangeText formats the episode range found in RE0 resource
// text ("S01E01-E12" / "第1-12集" / "第5集"), "" when none.
// Precedence verbatim from unlock/re0.go.
func RE0RangeText(text string) string {
	if text == "" {
		return ""
	}
	if m := SeasonEpisodeRange.FindStringSubmatch(text); m != nil {
		return "S" + pad2(m[1]) + "E" + pad2(m[2]) + "-E" + pad2(m[3])
	}
	if m := SeasonEpisode.FindStringSubmatch(text); m != nil {
		return "S" + pad2(m[1]) + "E" + pad2(m[2])
	}
	if m := CNRange.FindStringSubmatch(text); m != nil {
		return "第" + trimZero(m[1]) + "-" + trimZero(m[2]) + "集"
	}
	if m := ERange.FindStringSubmatch(text); m != nil {
		return "第" + trimZero(m[1]) + "-" + trimZero(m[2]) + "集"
	}
	if m := UpTo.FindStringSubmatch(text); m != nil {
		return "第1-" + trimZero(m[1]) + "集"
	}
	if m := CNSingle.FindStringSubmatch(text); m != nil {
		return "第" + trimZero(m[1]) + "集"
	}
	return ""
}

// JyingRangeText formats the episode range found in Jying resource
// text; note its distinct 更新至N集 / 全集 spellings, preserved.
func JyingRangeText(text string) string {
	if m := SeasonEpisodeOptRange.FindStringSubmatch(text); m != nil {
		if m[3] != "" {
			return "S" + pad2(m[1]) + "E" + pad2(m[2]) + "-E" + pad2(m[3])
		}
		return "S" + pad2(m[1]) + "E" + pad2(m[2])
	}
	if m := UpdatedTo.FindStringSubmatch(text); m != nil {
		return "更新至" + trimZero(m[1]) + "集"
	}
	if m := CNSingle.FindStringSubmatch(text); m != nil {
		return "第" + trimZero(m[1]) + "集"
	}
	if strings.Contains(text, "全集") || strings.Contains(text, "完结") {
		return "全集"
	}
	return ""
}
