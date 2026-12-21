// Package mediaparse parses media file/dir names (title/year/
// season/episode/TMDB hint) before scraping. Shared by Tesea/Teseo;
// each repo's mediaserver package re-exports it via parse.go shim.
package mediaparse

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Parsed is what a filename/dirname tells us before TMDB.
type Parsed struct {
	Title   string
	Year    int
	Season  int
	Episode int
	// EpisodeTo > Episode for multi-episode files (S01E01E02,
	// E01-E02): the file covers Episode..EpisodeTo.
	EpisodeTo int
	TmdbID    int64
	IsEpisode bool
	// SeasonSet distinguishes an explicit Season 0 (specials,
	// S00E18 / 第0季) from "no season marker" (Season 0 unset,
	// defaulted to 1 for episodes). Without it specials were
	// folded into Season 1 and polluted gap accounting.
	SeasonSet bool
}

var (
	reTmdbHint = regexp.MustCompile(`(?i)\{tmdb-(\d+)\}|\[tmdb-(\d+)\]|\[tmdbid[=:-](\d+)\]|\{tmdbid-(\d+)\}`)
	// No \b before S: "_S01E05" (underscore is a word char, so \b
	// fails) is a common release shape. The lookbehind-free guard
	// is a non-alphanumeric separator or start. Episode numbers
	// run to 4 digits (long 国漫 absolute numbering).
	reSxxExx        = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S(\d{1,2})[ ._-]*E(\d{1,4})(?:[ ._-]*E(\d{1,4})|[ ._-]*-[ ._-]*E?(\d{1,4}))?(?:[^0-9]|$)`)
	reNxN           = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(\d{1,2})x(\d{1,4})(?:[^0-9]|$)`)
	reSeasonCN      = regexp.MustCompile(`第\s*(\d{1,2}|[一二三四五六七八九十]+)\s*季`)
	reSeasonOrdinal = regexp.MustCompile(`(?i)(?:^|[ ._-])(\d{1,2})(?:st|nd|rd|th)[ ._-]*Season(?:[ ._-]|$)`)
	reSeasonRoman   = regexp.MustCompile(`(?i)(?:^|[ ._-])Season[ ._-]*(I{1,3}|IV|VI{0,3}|IX|X{1,3})(?:[ ._-]|$)`)
	// Standalone season-pack markers: "Person.of.Interest.S05.1080p…",
	// "Show Season 5" — a season, not an episode, and not title text.
	reSeasonOnly = regexp.MustCompile(`(?i)(?:^|[ ._-])S(\d{1,2})(?:[ ._-]|$)`)
	reSeasonWord = regexp.MustCompile(`(?i)(?:^|[ ._-])Season[ ._]*(\d{1,2})(?:[ ._-]|$)`)
	// Anime counters: 第03話 / 02集 / 第01-12话 (range tail in group 2).
	reEpisodeCN = regexp.MustCompile(`(?:第\s*)?(\d{1,4})(?:\s*[-~～至到]\s*(?:第\s*)?(\d{1,4}))?\s*[集话話回]`)
	// Chinese-numeral counters: 第一话 / 第十二集 (第 required, so a
	// bare 十二集 pack total is not an episode).
	reEpisodeCNCN = regexp.MustCompile(`第\s*([一二三四五六七八九十百]+)\s*[集话話回]`)
	// Cour / Japanese season markers (Anitomy season forms):
	// 2nd Cour, Cour 2, 第2クール, 第2シーズン.
	reSeasonCour = regexp.MustCompile(`(?i)(?:^|[ ._-])(\d{1,2})(?:st|nd|rd|th)[ ._-]*Cour(?:[ ._-]|$)|(?:^|[ ._-])Cour[ ._-]*(\d{1,2})(?:[ ._-]|$)|第\s*(\d{1,2}|[一二三四五六七八九十]+)\s*(?:クール|シーズン)`)
	// Tentative season forms, applied only when an episode marker
	// also spoke (a lone "Movie Part 2" / "Rocky II" is a sequel,
	// not a season): Part 2, roman-numeral suffix before the dash
	// episode ("Title II - 01", unicode Ⅱ included).
	reSeasonPart        = regexp.MustCompile(`(?i)(?:^|[ ._-])Part[ ._-]*(\d{1,2})(?:[ ._-]|$)`)
	reSeasonRomanSuffix = regexp.MustCompile(`(?:^|[ ._-])(II|III|IV|VI{0,3}|IX|X|Ⅱ|Ⅲ|Ⅳ|Ⅴ|Ⅵ|Ⅶ|Ⅷ|Ⅸ|Ⅹ)[ ._-]*[-–—]`)
	// Fansub bare episode: "[LoliHouse] Title 01 [1080p]" — the
	// leading release-group bracket is the signal; without it a
	// trailing number stays part of the title ("Apollo 13").
	reEpisodeBareFansub = regexp.MustCompile(`^\s*(?:\[[^\]]*\]|【[^】]*】)\s*(.+?)[ ._-](\d{2,4})(?:\s*[-~～]\s*(\d{2,4}))?(?:v\d)?\s*(?:\[|【|$)`)
	// Anitomy-style specials are Season 0 in Emby/TMDB terms.
	reEpisodeSpecial     = regexp.MustCompile(`(?i)(?:^|[ ._[【-])(?:SP|OVA|OAD|NCOP|NCED)[ ._-]?(\d{1,3})(?:v\d)?(?:[ ._\]】-]|$)`)
	reEpisodeSpecialBare = regexp.MustCompile(`(?i)(?:^|[ ._[【-])(?:SP|OVA|OAD|NCOP|NCED)(?:[ ._\]】-]|$)`)
	// Bracketed / hash episode: [01] 【01-12合集】 #08. Values that
	// are really year/resolution tags are rejected in code.
	reEpisodeBracket = regexp.MustCompile(`(?:\[|【)(\d{2,4})(?:\s*[-~～]\s*(\d{2,4}))?(?:v\d|合集|(?i:fin|end))?(?:\]|】)`)
	reEpisodeHash    = regexp.MustCompile(`(?:^|[ ._-])#(\d{1,4})(?:\s*[-~～]\s*(\d{1,4}))?(?:v\d)?(?:[ ._[【-]|$)`)
	// Separated episode: "Title - 02", "Title_-_01v2_-_EpTitle",
	// "S02 - 02". Two-plus digits only, so a movie sequel
	// ("Title - 2") is not an episode; the tail is validated in
	// code (rejects 12.5 fractional and 1080p).
	reEpisodeDash = regexp.MustCompile(`(?:^|[ ._-])[-–—][ ._-]*(\d{2,4})(?:\s*[-~～]\s*(\d{2,4}))?(?:v\d)?`)
	// E15 / E15_HDR / EP37 / Episode11 / Episode 11, with an
	// optional multi-episode tail (E01E02, E01-E02).
	reEpisodeE       = regexp.MustCompile(`(?i)(?:^|[ ._\[【-])(?:EP|Episode|E)[ ._-]?(\d{1,4})(?:[ ._-]*E(\d{1,4})|[ ._-]*-[ ._-]*E?(\d{1,4}))?(?:[ ._\]】-]|$)`)
	reYear           = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	reSeasonDir      = regexp.MustCompile(`(?i)^(?:season|s|第)\s*(\d{1,2})\s*(?:季)?$`)
	reBrackets       = regexp.MustCompile(`\[[^\]]*\]|【[^】]*】|\{[^}]*\}`)
	reLeadingBracket = regexp.MustCompile(`^\s*(?:\[([^\]]*)\]|【([^】]*)】)\s*`)
	reQuality        = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|hdr10\+?|hdr|dv|dolby[ ._-]?vision|bluray|blu-ray|web[ ._-]?dl|webrip|hdtv|remux|x26[45]|h\.?26[45]|hevc|avc|aac|dts|truehd|atmos|10bit|8bit|proper|repack|extended|uncut|imax)\b.*$`)
)

// ParseName extracts title/year/season/episode/tmdb hint from a file
// or directory name (extension optional).
func ParseName(name string) Parsed {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	var p Parsed
	if m := reTmdbHint.FindStringSubmatch(base); m != nil {
		for _, g := range m[1:] {
			if g != "" {
				p.TmdbID, _ = strconv.ParseInt(g, 10, 64)
			}
		}
	}
	work := reTmdbHint.ReplaceAllString(base, " ")

	if m := reSxxExx.FindStringSubmatch(work); m != nil {
		p.Season, _ = strconv.Atoi(m[1])
		p.SeasonSet = true
		p.Episode, _ = strconv.Atoi(m[2])
		p.EpisodeTo = multiTail(m[3], m[4], p.Episode)
		p.IsEpisode = true
	} else if m := reNxN.FindStringSubmatch(work); m != nil {
		p.Season, _ = strconv.Atoi(m[1])
		p.SeasonSet = true
		p.Episode, _ = strconv.Atoi(m[2])
		p.IsEpisode = true
	}
	if m := reSeasonCN.FindStringSubmatch(work); m != nil && !p.SeasonSet {
		p.Season = cnNumber(m[1])
		p.SeasonSet = p.Season > 0
	}
	if !p.SeasonSet {
		if m := reSeasonOrdinal.FindStringSubmatch(work); m != nil {
			p.Season, _ = strconv.Atoi(m[1])
			p.SeasonSet = true
		} else if m := reSeasonRoman.FindStringSubmatch(work); m != nil {
			p.Season = romanNumber(m[1])
			p.SeasonSet = p.Season > 0
		}
	}
	if !p.SeasonSet {
		for _, re := range []*regexp.Regexp{reSeasonOnly, reSeasonWord} {
			if m := re.FindStringSubmatch(work); m != nil {
				p.Season, _ = strconv.Atoi(m[1])
				p.SeasonSet = true
				break
			}
		}
	}
	if !p.SeasonSet {
		if m := reSeasonCour.FindStringSubmatch(work); m != nil {
			for _, g := range m[1:] {
				if g != "" {
					p.Season = cnNumber(g)
				}
			}
			p.SeasonSet = p.Season > 0
		}
	}
	// Tentative Part/roman-suffix season: resolved after episode
	// detection, applied only for actual episodes.
	tentativeSeason := 0
	if !p.SeasonSet {
		if m := reSeasonPart.FindStringSubmatch(work); m != nil {
			tentativeSeason, _ = strconv.Atoi(m[1])
		} else if m := reSeasonRomanSuffix.FindStringSubmatch(work); m != nil {
			tentativeSeason = romanNumber(normalizeRoman(m[1]))
		}
	}
	// 第N集 only fills in when no SxxExx/NxN marker spoke: when
	// both appear and disagree, SxxExx wins (the CN marker is
	// often a stale/absolute count in the release name).
	bareTitle := ""
	if !p.IsEpisode {
		if loc := reEpisodeCN.FindStringSubmatchIndex(work); loc != nil && !cnTotalPrefix(work[:loc[0]]) {
			m := reEpisodeCN.FindStringSubmatch(work)
			p.Episode, _ = strconv.Atoi(m[1])
			p.EpisodeTo = multiTail(m[2], "", p.Episode)
			p.IsEpisode = true
		} else if m := reEpisodeCNCN.FindStringSubmatch(work); m != nil && cnNumber(m[1]) > 0 {
			p.Episode = cnNumber(m[1])
			p.IsEpisode = true
		} else if m := reEpisodeE.FindStringSubmatch(work); m != nil {
			p.Episode, _ = strconv.Atoi(m[1])
			p.EpisodeTo = multiTail(m[2], m[3], p.Episode)
			p.IsEpisode = true
		} else if m := reEpisodeSpecial.FindStringSubmatch(work); m != nil {
			// SP/OVA/OAD/NCOP/NCED numbered extras live in
			// Season 0, overriding any season marker in the
			// title ("Show S02 SP01" is still a special).
			p.Season, p.SeasonSet = 0, true
			p.Episode, _ = strconv.Atoi(m[1])
			p.IsEpisode = true
		} else if reEpisodeSpecialBare.MatchString(work) {
			// Unnumbered OVA/SP: a single special, S00E01.
			p.Season, p.SeasonSet = 0, true
			p.Episode = 1
			p.IsEpisode = true
		} else if ep, to, ok := bracketEpisode(work); ok {
			p.Episode, p.EpisodeTo, p.IsEpisode = ep, to, true
		} else if m := reEpisodeHash.FindStringSubmatch(work); m != nil {
			p.Episode, _ = strconv.Atoi(m[1])
			p.EpisodeTo = multiTail(m[2], "", p.Episode)
			p.IsEpisode = true
		} else if ep, to, ok := dashEpisode(work); ok {
			p.Episode, p.EpisodeTo, p.IsEpisode = ep, to, true
		} else if title, ep, to, ok := bareFansubEpisode(work); ok {
			p.Episode, p.EpisodeTo, p.IsEpisode, bareTitle = ep, to, true, title
		}
	}
	if p.IsEpisode && !p.SeasonSet && tentativeSeason > 0 {
		p.Season, p.SeasonSet = tentativeSeason, true
	}
	if p.IsEpisode && !p.SeasonSet {
		p.Season = 1
	}
	// Year: last plausible year that is not part of SxxExx; titles
	// like "1917 (2019)" keep the parenthesised/last one.
	if ms := reYear.FindAllStringSubmatch(work, -1); len(ms) > 0 {
		p.Year, _ = strconv.Atoi(ms[len(ms)-1][1])
		if len(ms) == 1 && strings.HasPrefix(strings.TrimSpace(work), ms[0][1]) &&
			len(strings.TrimSpace(work)) > 6 {
			// "1917 ..." style: leading year is the title itself.
			p.Year = 0
		}
	}
	p.Title = cleanTitle(work)
	if bareTitle != "" {
		p.Title = cleanTitle(bareTitle)
	}
	if tentativeSeason > 0 && p.IsEpisode {
		// "Title Part 2 - 01" / "Title II - 01": the season
		// marker is not title text once it resolved as season.
		p.Title = strings.Trim(reTitleSeasonSuffix.ReplaceAllString(p.Title, ""), " -–—·:：")
	}
	return p
}

var reTitleSeasonSuffix = regexp.MustCompile(`(?i)[ ._-]+(?:Part[ ._-]*\d{1,2}|II|III|IV|VI{0,3}|IX|X|Ⅱ|Ⅲ|Ⅳ|Ⅴ|Ⅵ|Ⅶ|Ⅷ|Ⅸ|Ⅹ)$`)

// bareFansubEpisode resolves "[Group] Title 01 [1080p]".
func bareFansubEpisode(work string) (string, int, int, bool) {
	m := reEpisodeBareFansub.FindStringSubmatch(work)
	if m == nil {
		return "", 0, 0, false
	}
	ep, _ := strconv.Atoi(m[2])
	switch ep {
	case 480, 720, 1080, 2160, 4320:
		return "", 0, 0, false
	}
	if ep >= 1900 && ep <= 2099 {
		return "", 0, 0, false
	}
	if strings.Trim(m[1], " ._-") == "" {
		return "", 0, 0, false
	}
	return m[1], ep, multiTail(m[3], "", ep), true
}

// normalizeRoman folds unicode roman numerals (Ⅱ) to ASCII.
func normalizeRoman(s string) string {
	r := strings.NewReplacer(
		"Ⅰ", "I", "Ⅱ", "II", "Ⅲ", "III", "Ⅳ", "IV", "Ⅴ", "V",
		"Ⅵ", "VI", "Ⅶ", "VII", "Ⅷ", "VIII", "Ⅸ", "IX", "Ⅹ", "X",
	)
	return r.Replace(s)
}

// multiTail resolves the optional second episode of a
// multi-episode marker; 0 unless it extends past the first.
// Quality/year tails are NOT episodes: "S01E01-720p" used to
// parse as episodes 1..720 and spawn phantom episode rows.
// A real multi-episode span is also bounded (scanner caps
// extra leaves at +10; a wider "range" is a release tag).
func multiTail(a, b string, first int) int {
	for _, g := range []string{a, b} {
		if g == "" {
			continue
		}
		n, err := strconv.Atoi(g)
		if err != nil || n <= first {
			continue
		}
		switch n {
		case 480, 720, 1080, 2160, 4320: // resolution tags
			continue
		}
		if n >= 1900 && n <= 2099 { // year tag
			continue
		}
		if n-first > 50 {
			continue
		}
		return n
	}
	return 0
}

func cleanTitle(s string) string {
	s = stripLeadingReleaseGroups(s)
	// Cut at episode marker / year / quality tail, whichever first.
	cut := len(s)
	for _, re := range []*regexp.Regexp{reSxxExx, reSeasonCN, reSeasonOrdinal, reSeasonRoman, reSeasonOnly, reSeasonWord, reSeasonCour, reEpisodeCN, reEpisodeCNCN, reEpisodeE, reEpisodeSpecial, reEpisodeSpecialBare, reEpisodeBracket, reEpisodeHash, reEpisodeDash, reQuality} {
		if loc := re.FindStringIndex(s); loc != nil && loc[0] < cut {
			cut = loc[0]
		}
	}
	if locs := reYear.FindAllStringIndex(s, -1); len(locs) > 0 {
		loc := locs[len(locs)-1]
		if loc[0] > 0 && loc[0] < cut {
			cut = loc[0]
		}
	}
	s = s[:cut]
	s = reBrackets.ReplaceAllString(s, " ")
	s = strings.NewReplacer(".", " ", "_", " ").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(s, " -–—·:：()（）[]【】")
	return s
}

// SeasonDirNo returns the season number if dir is a season directory
// ("Season 1", "S01", "第1季", "Season 0" specials), else -1.
// Season 0 is a real season, so "not a season dir" needs its own
// sentinel: returning 0 for both made "Season 0" dirs become
// standalone series shells named "Season 0".
func SeasonDirNo(dir string) int {
	dir = strings.TrimSpace(dir)
	if m := reSeasonDir.FindStringSubmatch(dir); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	if m := reSeasonCN.FindStringSubmatch(dir); m != nil && strings.TrimSpace(reSeasonCN.ReplaceAllString(dir, "")) == "" {
		return cnNumber(m[1])
	}
	if m := reSeasonOrdinal.FindStringSubmatch(dir); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	if m := reSeasonRoman.FindStringSubmatch(dir); m != nil {
		return romanNumber(m[1])
	}
	if m := reSeasonCour.FindStringSubmatch(dir); m != nil &&
		strings.Trim(reSeasonCour.ReplaceAllString(dir, ""), " ._-") == "" {
		for _, g := range m[1:] {
			if g != "" {
				return cnNumber(g)
			}
		}
	}
	if m := reSeasonPart.FindStringSubmatch(dir); m != nil &&
		strings.Trim(reSeasonPart.ReplaceAllString(dir, ""), " ._-") == "" {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return -1
}

// cnNumber parses digits or a Chinese numeral up to 99 （十二=12).
func cnNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	digits := map[rune]int{'一': 1, '二': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	total, cur := 0, 0
	for _, r := range s {
		switch {
		case r == '零':
			// placeholder digit, value already in total
		case r == '百':
			if cur == 0 {
				cur = 1
			}
			total += cur * 100
			cur = 0
		case r == '十':
			if cur == 0 {
				cur = 1
			}
			total += cur * 10
			cur = 0
		case digits[r] > 0:
			cur = digits[r]
		default:
			return 0
		}
	}
	return total + cur
}

func romanNumber(s string) int {
	switch strings.ToUpper(s) {
	case "I":
		return 1
	case "II":
		return 2
	case "III":
		return 3
	case "IV":
		return 4
	case "V":
		return 5
	case "VI":
		return 6
	case "VII":
		return 7
	case "VIII":
		return 8
	case "IX":
		return 9
	case "X":
		return 10
	case "XI":
		return 11
	case "XII":
		return 12
	}
	return 0
}

// bracketEpisode finds [01] / 【01-12合集】, skipping year and
// resolution tags ([2024], [1080] alone is ambiguous and stays
// a tag; 第1080集 is the unambiguous spelling).
func bracketEpisode(work string) (int, int, bool) {
	for _, loc := range reEpisodeBracket.FindAllStringSubmatchIndex(work, -1) {
		ep, _ := strconv.Atoi(work[loc[2]:loc[3]])
		switch ep {
		case 480, 720, 1080, 2160, 4320:
			continue
		}
		if ep >= 1900 && ep <= 2099 {
			continue
		}
		to := 0
		if loc[4] >= 0 {
			to = multiTail(work[loc[4]:loc[5]], "", ep)
		}
		return ep, to, true
	}
	return 0, 0, false
}

// dashEpisode finds the Anitomy separated-number form. The
// number must end the name or be followed by a bracket/tag or
// an episode-title separator; ".5" (fractional), "p" (1080p)
// and glued digits reject the match. A non-empty title must
// precede it.
func dashEpisode(work string) (int, int, bool) {
	for _, loc := range reEpisodeDash.FindAllStringSubmatchIndex(work, -1) {
		if strings.Trim(reBrackets.ReplaceAllString(work[:loc[0]], " "), " ._-") == "" {
			continue
		}
		rest := work[loc[1]:]
		if rest != "" {
			c := rest[0]
			if c == '.' || c == 'p' || c == 'P' || (c >= '0' && c <= '9') {
				continue
			}
		}
		ep, _ := strconv.Atoi(work[loc[2]:loc[3]])
		switch ep {
		case 480, 720, 1080, 2160, 4320:
			continue
		}
		if ep >= 1900 && ep <= 2099 {
			continue
		}
		to := 0
		if loc[4] >= 0 {
			to = multiTail(work[loc[4]:loc[5]], "", ep)
		}
		return ep, to, true
	}
	return 0, 0, false
}

// stripLeadingReleaseGroups drops Anitomy release-group brackets
// ([LoliHouse] Title…, 【字幕组】【Title】【01】) so the group
// does not poison the title. When the name is all brackets, the
// last non-tag segment before the episode bracket is the title.
func stripLeadingReleaseGroups(s string) string {
	var segs []string
	rest := s
	for {
		m := reLeadingBracket.FindStringSubmatchIndex(rest)
		if m == nil {
			break
		}
		seg := ""
		if m[2] >= 0 {
			seg = rest[m[2]:m[3]]
		} else {
			seg = rest[m[4]:m[5]]
		}
		segs = append(segs, strings.TrimSpace(seg))
		rest = rest[m[1]:]
	}
	if len(segs) == 0 {
		return s
	}
	trimmed := strings.Trim(rest, " ._-")
	if trimmed != "" {
		// 【Title】01 …: bracket holds the title, keep it.
		if c := trimmed[0]; c >= '0' && c <= '9' {
			return s
		}
		return rest
	}
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		if seg == "" || reEpisodeBracket.MatchString("["+seg+"]") ||
			reQuality.MatchString(seg) || reYear.MatchString(seg) {
			continue
		}
		if _, err := strconv.Atoi(seg); err == nil {
			continue
		}
		return seg
	}
	return s
}

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true,
	".wmv": true, ".m4v": true, ".ts": true, ".webm": true,
	".mpg": true, ".mpeg": true, ".rmvb": true, ".flv": true,
	".iso": true,
}

// IsVideoFile reports whether name has a known video extension.
func IsVideoFile(name string) bool {
	return videoExts[strings.ToLower(filepath.Ext(name))]
}

// IsStrmFile reports whether name is a .strm file.
func IsStrmFile(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".strm")
}

var audioExts = map[string]bool{
	".mp3": true, ".flac": true, ".m4a": true, ".m4b": true,
	".aac": true, ".ogg": true, ".opus": true, ".wav": true,
	".ape": true, ".wma": true,
}

// IsAudioFile reports whether name has a known audio extension
// (music tracks / audiobook chapters).
func IsAudioFile(name string) bool {
	return audioExts[strings.ToLower(filepath.Ext(name))]
}

var (
	// 第01章 / 第1集 / 第十二回 / 第3节 / 第2首, optionally
	// followed by a separator and the chapter/track title.
	reAudioChapterCN = regexp.MustCompile(
		`^第\s*(\d{1,4}|[一二三四五六七八九十百]+)\s*[章集话話回节節首]\s*[.、:：\-—_ ]*\s*(.*)$`)
	// 01. Title / 01-Title / 01_Title / 01、Title / [01] Title /
	// 【01】Title. A separator is required so a bare leading
	// number that is title text ("2024 Song" with no separator
	// beyond the space is still ambiguous — the space form is
	// accepted only for 1-3 digits, see ParseAudioName).
	reAudioTrackPrefix = regexp.MustCompile(
		`^(?:\[(\d{1,4})\]|【(\d{1,4})】|(\d{1,4})\s*[.、\-—_:：])\s*(.+)$`)
	reAudioTrackSpace = regexp.MustCompile(`^(\d{1,3})\s+(.+)$`)
)

// ParseAudioName extracts the track/chapter number and display
// title from an audio file name. The number is 0 when the name
// carries none; the title is the file stem with the number
// marker stripped when a real title remains ("01. 晴天" →
// 1, "晴天"; "第01章.mp3" → 1, "第01章" — the marker IS the
// title there). Unnumbered names keep their full stem.
func ParseAudioName(name string) (track int, title string) {
	stem := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	if m := reAudioChapterCN.FindStringSubmatch(stem); m != nil {
		if n := cnNumber(m[1]); n > 0 {
			if t := strings.Trim(m[2], " ._-—:："); t != "" {
				return n, t
			}
			return n, stem
		}
	}
	if m := reAudioTrackPrefix.FindStringSubmatch(stem); m != nil {
		num := m[1] + m[2] + m[3]
		// A bare year-like prefix ("2024. Song") is title
		// text, not track 2024; real four-digit chapters use
		// the unambiguous 第N章 form above.
		if n, err := strconv.Atoi(num); err == nil && n > 0 &&
			!(len(num) == 4 && n >= 1900 && n <= 2099) {
			if t := strings.Trim(m[4], " ._-—:："); t != "" {
				return n, t
			}
		}
	}
	if m := reAudioTrackSpace.FindStringSubmatch(stem); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			if t := strings.Trim(m[2], " ._-—:："); t != "" {
				return n, t
			}
		}
	}
	return 0, stem
}

// ContainerOf derives the Emby container from a path/URL.
func ContainerOf(source string) string {
	s := source
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(s)), ".")
	switch ext {
	case "mkv", "mp4", "avi", "mov", "wmv", "m4v", "ts", "webm",
		"mp3", "flac", "m4a", "m4b", "aac", "ogg", "opus", "wav",
		"ape", "wma":
		return ext
	}
	return "mkv"
}

// cnTotalPrefix reports whether a counter match is really a
// pack total （全12集 / 更新至12集）, not episode 12.
func cnTotalPrefix(prefix string) bool {
	prefix = strings.TrimSpace(prefix)
	return strings.HasSuffix(prefix, "全") || strings.HasSuffix(prefix, "共") ||
		strings.HasSuffix(prefix, "至")
}
