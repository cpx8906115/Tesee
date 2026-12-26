package subs

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/cpx8906115/Tesee/core/episodemark"
	"github.com/cpx8906115/Tesee/core/titlesim"
)

// Candidate scoring and hard vetoes.
//
// Hard vetoes exist because of a real Tesee incident class: a sequel
// or wrong-season resource scoring high on title similarity and
// getting unlocked with points (the Avengers mis-unlock). A vetoed
// candidate is persisted with its reason but never ranked or offered,
// no matter how similar the title is:
//
// - year mismatch: candidate year known and!= subscription year
// (movies and TV alike);
// - season mismatch: candidate season field known and!= the
// subscribed season;
// - sequel-number mismatch: the candidate title carries a season
// marker （第N季 / Season N / S0N) that does not include the
// subscribed season, or (movies) a sequel number （尾数 2/3/... or
// 第N部） that differs from the subscription title's — including
// a sequel candidate for a subscription with no tail number;
// - regex rules: the subscription's include_regex does not match
// the candidate title, or its exclude_regex does. An invalid
// pattern never vetoes (ignored + debug warning), so a typo in a
// rule cannot silently kill every candidate.
//
// Survivors score 0..100: title similarity (60), year (15), missing-
// episode coverage (20), source weight, minus a points penalty.

// DefaultSourceWeights are the built-in per-source bonuses; Options
// .SourceWeights overrides or extends them.
var DefaultSourceWeights = map[string]float64{
	"hdhaven": 8,
	"jying":   5,
	"juying":  5,
	"聚影":      5,
	"pt":      4,
	"radar":   3, // candidate_source_priority puts radar last
}

// Score scores one candidate for a subscription. missing is the
// subscription's current missing-episode list (nil when unknown).
func (e *Engine) Score(sub Subscription, in CandidateInput, missing []int) (float64, bool, string) {
	return e.scoreWithWeights(sub, in, missing, defaultScoreWeights)
}

// scoreWithWeights adds the settings-driven quality delta
// (score_weights.go) on top of the base score; vetoed candidates
// stay 0 regardless of weights.
func (e *Engine) scoreWithWeights(sub Subscription, in CandidateInput, missing []int, w scoreWeights) (float64, bool, string) {
	score, vetoed, reason := ScoreCandidate(sub, in, missing, e.sourceWeights())
	if vetoed {
		return score, vetoed, reason
	}
	score += w.qualityDelta(in) + w.tierDelta(in)
	if !w.multiVersion && sub.MediaType != MediaMovie && len(missing) > 0 {
		// 多版本共存 off: a candidate mostly re-covering
		// episodes already in the library is a duplicate
		// version, not a wash upgrade — penalise by overlap
		// share so targeted missing-episode packs win.
		filled := fillFromTitle(in)
		if filled.EpisodeFrom > 0 {
			to := filled.EpisodeTo
			if to < filled.EpisodeFrom {
				to = filled.EpisodeFrom
			}
			span := to - filled.EpisodeFrom + 1
			covered := 0
			for _, ep := range missing {
				if ep >= filled.EpisodeFrom && ep <= to {
					covered++
				}
			}
			if span > covered {
				score -= 6 * float64(span-covered) / float64(span)
			}
		}
	}
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return score, false, ""
}

func (e *Engine) sourceWeights() map[string]float64 {
	if len(e.opts.SourceWeights) == 0 {
		return DefaultSourceWeights
	}
	out := make(map[string]float64, len(DefaultSourceWeights)+len(e.opts.SourceWeights))
	for k, v := range DefaultSourceWeights {
		out[k] = v
	}
	for k, v := range e.opts.SourceWeights {
		out[strings.ToLower(k)] = v
	}
	return out
}

// ScoreCandidate is the pure scoring function (weights may be nil).
// It returns (score, vetoed, vetoReason); vetoed candidates score 0.
func ScoreCandidate(sub Subscription, in CandidateInput, missing []int, weights map[string]float64) (float64, bool, string) {
	in = fillFromTitle(in)
	if reason := vetoReason(sub, in); reason != "" {
		return 0, true, reason
	}

	sim := TitleSimilarity(sub.Title, in.Title)
	if in.IdentityConfirmed {
		sim = 1
	} else {
		for _, alias := range in.Aliases {
			if s := TitleSimilarity(alias, in.Title); s > sim {
				sim = s
			}
		}
	}
	score := 60 * sim

	switch {
	case sub.Year > 0 && in.Year == sub.Year:
		score += 15
	case sub.Year > 0 && in.Year == 0:
		score += 5 // unknown year: neither rewarded nor vetoed
	case sub.Year == 0 && in.Year > 0:
		score += 7
	default:
		score += 5
	}

	score += coverageScore(sub, in, missing)

	w := weights[strings.ToLower(strings.TrimSpace(in.Source))]
	if w > 15 {
		w = 15
	} else if w < -10 {
		w = -10
	}
	score += w

	if in.Points > 0 {
		penalty := float64(in.Points) * 0.5
		if penalty > 15 {
			penalty = 15
		}
		score -= penalty
	}

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return score, false, ""
}

// coverageScore rewards covering episodes that are actually missing
// (max 20). A pack covering the whole gap beats a single episode; a
// candidate covering only episodes already入库 scores 0 here.
func coverageScore(sub Subscription, in CandidateInput, missing []int) float64 {
	if sub.MediaType == MediaMovie {
		return 20
	}
	if in.EpisodeFrom <= 0 {
		// Unknown range: may help, but whole-series packs
		// hiding behind range0 must not outrank a targeted
		// tail pack (duplicate-unlock guard).
		return 4
	}
	to := in.EpisodeTo
	if to < in.EpisodeFrom {
		to = in.EpisodeFrom
	}
	if len(missing) == 0 {
		// Total unknown (still airing): a wider range is mildly better.
		n := to - in.EpisodeFrom + 1
		if n > 10 {
			n = 10
		}
		return 8 + float64(n)*0.4
	}
	covered := 0
	for _, ep := range missing {
		if ep >= in.EpisodeFrom && ep <= to {
			covered++
		}
	}
	score := 20 * float64(covered) / float64(len(missing))
	// New-episode share: a 288-pack adding 5 missing episodes
	// is mostly duplicate unlock; scale down hard.
	if span := to - in.EpisodeFrom + 1; span > 20 && covered*10 < span {
		score *= 0.25
	}
	return score
}

// vetoReason returns "" when the candidate survives, else the
// first hard veto reason (Chinese, shown in the UI/audit and
// persisted on the candidate row). The debug view enumerates
// every applicable reason via vetoReasons.
func vetoReason(sub Subscription, in CandidateInput) string {
	reasons := vetoReasons(sub, in)
	if len(reasons) == 0 {
		return ""
	}
	return reasons[0].Message
}

// vetoReasons returns every hard-veto reason that applies, in
// judgement order (identity vetoes first, then the subscription's
// regex rules), so the debug view can show 年份不符 + 季标记 +
// 正则排除 together instead of only the first. Messages are the
// persisted veto_reason口径， unchanged.
func vetoReasons(sub Subscription, in CandidateInput) []DebugReason {
	reasons := identityVetoReasons(sub, in)
	if veto, _ := evalRegexRules(sub, in.Title); veto != nil {
		reasons = append(reasons, veto...)
	}
	return reasons
}

// candidateOutsideRange reports whether a candidate's known
// episode range lies entirely outside the subscription's
// followed range. Unknown candidate range (from<=0) and
// unbounded subscriptions never count as outside.
func candidateOutsideRange(sub Subscription, from, to int) bool {
	if sub.MediaType != MediaTV || from <= 0 {
		return false
	}
	if to < from {
		to = from
	}
	if sub.EpisodeFrom > 0 && to < sub.EpisodeFrom {
		return true
	}
	if sub.EpisodeTo > 0 && from > sub.EpisodeTo {
		return true
	}
	return false
}

// identityVetoReasons is the year/season/sequel hard vetoes.
func identityVetoReasons(sub Subscription, in CandidateInput) []DebugReason {
	var reasons []DebugReason
	add := func(code, format string, args ...any) {
		reasons = append(reasons, DebugReason{
			Code: code, Blocking: true,
			Message: fmt.Sprintf(format, args...),
		})
	}
	// 1. Year mismatch (candidate year known, subscription year known).
	if in.Year > 0 && sub.Year > 0 && in.Year != sub.Year {
		add("year_mismatch", "年份不符（候选 %d ≠ 订阅 %d）", in.Year, sub.Year)
	}

	markers := seasonMarkers(in.Title)
	if sub.MediaType == MediaTV {
		// 3a. Explicit 第N季/Season N markers must include the
		// subscribed season. Checked separately from S0N markers:
		// a pack titled 「第二季 … S01.Complete」 (season 2
		// mislabeled S01 in the release name) otherwise passes
		// for an S01 subscription via the S01 marker and the
		// wrong season gets unlocked (D5小队， 2026-12-16).
		explicit := explicitSeasonMarkers(in.Title)
		explicitMismatch := len(explicit) > 0 && sub.Season > 0 &&
			!containsInt(explicit, sub.Season)
		if explicitMismatch {
			add("season_marker", "续作序号不符（标题季标记 %v ≠ 订阅第 %d 季）", explicit, sub.Season)
		}
		// Season marker in title must include the subscribed
		// season (a multi-season pack S01-S02 passes for S02).
		// Skipped when the explicit-marker reason already fired:
		// same root cause, near-identical message.
		if !explicitMismatch && len(markers) > 0 && sub.Season > 0 &&
			!containsInt(markers, sub.Season) {
			add("season_marker", "续作序号不符（标题季标记 %v ≠ 订阅第 %d 季）", markers, sub.Season)
		}
		// Episode range: a candidate whose known range lies
		// entirely outside the subscribed range can never fill
		// it. Without this veto, a from-N subscription with
		// unknown total (missing=nil, best candidate wins)
		// could unlock a pack of episodes before N.
		if candidateOutsideRange(sub, in.EpisodeFrom, in.EpisodeTo) {
			add("episode_range_outside", "集数范围外（候选 E%d-E%d 不在订阅范围内）",
				in.EpisodeFrom, max(in.EpisodeTo, in.EpisodeFrom))
		}
		// 2. Season field mismatch (explicit source data; a
		// multi-season pack leaves the field unset).
		if in.Season > 0 && sub.Season > 0 && in.Season != sub.Season &&
			!containsInt(markers, sub.Season) {
			add("season_mismatch", "季不符（候选第 %d 季 ≠ 订阅第 %d 季）", in.Season, sub.Season)
		}
		return reasons
	}

	// Movie: a season marker means it is a series resource, not the film.
	if len(markers) > 0 {
		add("season_marker", "季不符（电影订阅，候选标题含第 %d 季标记）", markers[0])
	}
	// 3b. Sequel tail number. No tail counts as 1, so 某某2 is vetoed
	// for a 某某 subscription, plain 某某 is vetoed for a 某某5
	// subscription, and 某某1 is fine for 某某.
	subTail := sequelNumber(sub.Title, "")
	candTail := sequelNumber(in.Title, sequelBase(sub.Title))
	if effectiveTail(subTail) != effectiveTail(candTail) {
		add("sequel_mismatch", "续作序号不符（候选尾数 %d ≠ 订阅尾数 %d）",
			effectiveTail(candTail), effectiveTail(subTail))
	}
	return reasons
}

// --- subscription regex rules -----------------------------------------------

// regexCache memoizes compiled subscription patterns (and their
// compile errors): scoring and offer-pool checks evaluate the
// same one or two patterns per candidate, and patterns only
// change when the user edits a subscription. RE2 matching is
// linear-time, so a user pattern cannot ReDoS the engine.
var regexCache sync.Map // string -> regexCacheEntry

type regexCacheEntry struct {
	re  *regexp.Regexp
	err error
}

func compileRule(pattern string) (*regexp.Regexp, error) {
	if v, ok := regexCache.Load(pattern); ok {
		e := v.(regexCacheEntry)
		return e.re, e.err
	}
	re, err := regexp.Compile(pattern)
	regexCache.Store(pattern, regexCacheEntry{re: re, err: err})
	return re, err
}

// evalRegexRules judges a candidate title against the
// subscription's include/exclude regex rules. It returns the
// veto reasons (include pattern present but not matching, and/or
// exclude pattern matching) and non-blocking warnings for invalid
// patterns. An invalid pattern is ignored — never a veto — so a
// typo cannot silently exclude every candidate; the warning is
// what the debug view records instead. Matching is against the
// raw candidate title, case-sensitive unless the pattern carries
// (?i).
func evalRegexRules(sub Subscription, title string) (veto []DebugReason, warnings []DebugReason) {
	if p := strings.TrimSpace(sub.IncludeRegex); p != "" {
		re, err := compileRule(p)
		switch {
		case err != nil:
			warnings = append(warnings, DebugReason{
				Code:    "invalid_include_regex",
				Message: fmt.Sprintf("包含正则非法，已忽略该规则（不排除候选）：%s（%v）", p, err),
			})
		case !re.MatchString(title):
			veto = append(veto, DebugReason{
				Code: "regex_include_miss", Blocking: true,
				Message: fmt.Sprintf("正则排除（标题未匹配包含正则 %q）", p),
			})
		}
	}
	if p := strings.TrimSpace(sub.ExcludeRegex); p != "" {
		re, err := compileRule(p)
		switch {
		case err != nil:
			warnings = append(warnings, DebugReason{
				Code:    "invalid_exclude_regex",
				Message: fmt.Sprintf("排除正则非法，已忽略该规则（不排除候选）：%s（%v）", p, err),
			})
		case re.MatchString(title):
			veto = append(veto, DebugReason{
				Code: "regex_exclude", Blocking: true,
				Message: fmt.Sprintf("正则排除（标题匹配排除正则 %q）", p),
			})
		}
	}
	return veto, warnings
}

// ValidateRegexRules returns Chinese warnings for the
// subscription's invalid regex patterns (empty when both are
// empty or valid). For settings/UI validation hints; saving an
// invalid pattern is allowed and simply has no effect.
func ValidateRegexRules(sub Subscription) []string {
	_, warnings := evalRegexRules(sub, "")
	out := []string{}
	for _, w := range warnings {
		out = append(out, w.Message)
	}
	return out
}

func effectiveTail(n int) int {
	if n <= 0 {
		return 1
	}
	return n
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// --- title parsing ------------------------------------------------------------

// Season/episode marker patterns live in core/episodemark
// (single definition site; subs口径 variants preserved there).
var (
	reSeasonCN = episodemark.SeasonCN
	reSeasonEN = episodemark.SeasonEN
	reSeasonS  = episodemark.SeasonS
	rePartCN   = episodemark.PartCN
)

// explicitSeasonMarkers extracts 第N季 / Season N markers only
// (not S0N release tags, which packs routinely mislabel).
func explicitSeasonMarkers(title string) []int {
	var out []int
	seen := map[int]bool{}
	add := func(n int) {
		if n > 0 && n <= 99 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, m := range reSeasonCN.FindAllStringSubmatch(title, -1) {
		add(parseNumber(m[1]))
	}
	for _, m := range reSeasonEN.FindAllStringSubmatch(title, -1) {
		add(atoi(m[1]))
	}
	return out
}

// seasonMarkers extracts every season number a title claims.
func seasonMarkers(title string) []int {
	var out []int
	seen := map[int]bool{}
	add := func(n int) {
		if n > 0 && n <= 99 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, m := range reSeasonCN.FindAllStringSubmatch(title, -1) {
		add(parseNumber(m[1]))
	}
	for _, m := range reSeasonEN.FindAllStringSubmatch(title, -1) {
		add(atoi(m[1]))
	}
	for _, loc := range reSeasonS.FindAllStringSubmatchIndex(title, -1) {
		if !markerBoundary(title, loc[0], loc[1]) {
			continue
		}
		add(atoi(title[loc[2]:loc[3]]))
	}
	return out
}

// markerBoundary: see episodemark.MarkerBoundary.
var markerBoundary = episodemark.MarkerBoundary

// fillFromTitle fills Season/EpisodeFrom/EpisodeTo from title markers
// when the source did not provide them, so coverage scoring and the
// persisted row reflect what the title claims.
func fillFromTitle(in CandidateInput) CandidateInput {
	if in.Season <= 0 {
		// Only a single marker pins the season; a multi-season
		// pack (S01-S02) leaves it unset rather than claiming S01.
		if markers := seasonMarkers(in.Title); len(markers) == 1 {
			in.Season = markers[0]
		}
	}
	if in.EpisodeFrom <= 0 {
		if from, to, ok := episodeRange(in.Title); ok {
			in.EpisodeFrom, in.EpisodeTo = from, to
		}
	}
	if in.EpisodeFrom > 0 && in.EpisodeTo < in.EpisodeFrom {
		in.EpisodeTo = in.EpisodeFrom
	}
	return in
}

// episodeRange: subs scoring口径 in episodemark.SubsEpisodeRange.
var episodeRange = episodemark.SubsEpisodeRange

// sequelBase is a subscription title with any tail number / subtitle
// removed, used as the prefix a candidate title is matched against
// (复仇者联盟5：毁灭日 -> 复仇者联盟； 流浪地球 -> 流浪地球）.
func sequelBase(title string) string {
	t := cleanTitle(title)
	if i := strings.IndexAny(t, ":："); i >= 0 {
		t = t[:i]
	}
	t = strings.TrimSpace(t)
	t = strings.TrimSpace(rePartCN.ReplaceAllString(t, " "))
	// Strip a trailing sequel number (but not a year-like 4-digit).
	if n := trailingNumber(t); n > 0 && n <= 30 {
		t = strings.TrimSpace(t[:len(t)-len(strconv.Itoa(n))])
	}
	if n := trailingRoman(t); n >= 2 {
		fields := strings.Fields(t)
		t = strings.Join(fields[:len(fields)-1], " ")
	}
	return t
}

// sequelNumber extracts a movie sequel number from a title: 第N部， a
// number right after the subscription's base title （复仇者联盟5：毁灭日
// / 复仇者联盟5 2160p), a trailing number （流浪地球2), or a trailing
// roman numeral (II..X). 0 means none. Year-like and quality numbers
// never count.
func sequelNumber(title, base string) int {
	if m := rePartCN.FindStringSubmatch(title); m != nil {
		return parseNumber(m[1])
	}
	t := cleanTitle(title)
	if base != "" && strings.HasPrefix(t, base) {
		rest := strings.TrimSpace(t[len(base):])
		rest = strings.TrimLeft(rest, ":：-—· ")
		if n, digits := leadingNumber(rest); digits > 0 && n <= 30 {
			// A 4-digit year right after the base is not a sequel.
			if !(digits == 4 && n >= 1900 && n <= 2099) {
				return n
			}
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			if n := romanTails[strings.ToUpper(fields[0])]; n >= 2 {
				return n
			}
		}
		// Base matched with no number after it: plain title.
		// (Fall through would misread e.g. a subtitle's number.)
		if rest == "" || strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "：") {
			return 0
		}
		return 0
	}
	// No base match: trailing number before any subtitle, else at end.
	head := t
	if i := strings.IndexAny(head, ":："); i >= 0 {
		head = strings.TrimSpace(head[:i])
	}
	if n := trailingNumber(head); n > 0 && n <= 30 {
		return n
	}
	if n := trailingRoman(head); n >= 2 {
		return n
	}
	return 0
}

// cleanTitle: titlesim.CleanRelease (shared with NormalizeRelease).
var cleanTitle = titlesim.CleanRelease

func trailingNumber(t string) int {
	i := len(t)
	for i > 0 && t[i-1] >= '0' && t[i-1] <= '9' {
		i--
	}
	if i == len(t) {
		return 0
	}
	// 第N集/季 already handled elsewhere; a number glued to a latin
	// letter is a codec/tag remnant (e.g. "x264" after noise strip
	// should be gone, but be safe).
	if i > 0 {
		r := rune(t[i-1])
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return 0
		}
	}
	return atoi(t[i:])
}

func leadingNumber(t string) (int, int) {
	i := 0
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, 0
	}
	return atoi(t[:i]), i
}

var romanTails = map[string]int{
	"II": 2, "III": 3, "IV": 4, "V": 5, "VI": 6,
	"VII": 7, "VIII": 8, "IX": 9, "X": 10,
}

func trailingRoman(t string) int {
	fields := strings.Fields(t)
	if len(fields) < 2 {
		return 0
	}
	return romanTails[strings.ToUpper(fields[len(fields)-1])]
}

// parseNumber parses arabic or Chinese numerals （一..九十九）.
func parseNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	digits := map[rune]int{
		'一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5,
		'六': 6, '七': 7, '八': 8, '九': 9,
	}
	total, current := 0, 0
	for _, r := range s {
		switch {
		case r == '十':
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
		default:
			d, ok := digits[r]
			if !ok {
				return 0
			}
			current = d
		}
	}
	return total + current
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// --- title similarity ---------------------------------------------------------
//
// Implementation lives in core/titlesim (subs profile; golden
// corpus pins the scores). These wrappers keep the exported API.

func NormalizeTitle(title string) string { return titlesim.NormalizeRelease(title) }

func TitleSimilarity(a, b string) float64 { return titlesim.SubsSimilarity(a, b) }
