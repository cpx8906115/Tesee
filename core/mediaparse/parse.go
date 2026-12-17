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
	reSxxExx   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S(\d{1,2})[ ._-]*E(\d{1,4})(?:[ ._-]*E(\d{1,4})|[ ._-]*-[ ._-]*E?(\d{1,4}))?(?:[^0-9]|$)`)
	reNxN      = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(\d{1,2})x(\d{1,4})(?:[^0-9]|$)`)
	reSeasonCN = regexp.MustCompile(`第\s*(\d{1,2})\s*季`)
	// Standalone season-pack markers: "Person.of.Interest.S05.1080p…",
	// "Show Season 5" — a season, not an episode, and not title text.
	reSeasonOnly = regexp.MustCompile(`(?i)(?:^|[ ._-])S(\d{1,2})(?:[ ._-]|$)`)
	reSeasonWord = regexp.MustCompile(`(?i)(?:^|[ ._-])Season[ ._-]*(\d{1,2})(?:[ ._-]|$)`)
	reEpisodeCN  = regexp.MustCompile(`第\s*(\d{1,4})\s*[集话回]`)
	// E15 / E15_HDR / EP37 / Episode11 / Episode 11, with an
	// optional multi-episode tail (E01E02, E01-E02).
	reEpisodeE  = regexp.MustCompile(`(?i)(?:^|[ ._\[【-])(?:EP|Episode|E)[ ._-]?(\d{1,4})(?:[ ._-]*E(\d{1,4})|[ ._-]*-[ ._-]*E?(\d{1,4}))?(?:[ ._\]】-]|$)`)
	reYear      = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	reSeasonDir = regexp.MustCompile(`(?i)^(?:season|s|第)\s*(\d{1,2})\s*(?:季)?$`)
	reBrackets  = regexp.MustCompile(`\[[^\]]*\]|\{[^}]*\}`)
	reQuality   = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|hdr10\+?|hdr|dv|dolby[ ._-]?vision|bluray|blu-ray|web[ ._-]?dl|webrip|hdtv|remux|x26[45]|h\.?26[45]|hevc|avc|aac|dts|truehd|atmos|10bit|8bit|proper|repack|extended|uncut|imax)\b.*$`)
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
		p.Season, _ = strconv.Atoi(m[1])
		p.SeasonSet = true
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
	// 第N集 only fills in when no SxxExx/NxN marker spoke: when
	// both appear and disagree, SxxExx wins (the CN marker is
	// often a stale/absolute count in the release name).
	if !p.IsEpisode {
		if m := reEpisodeCN.FindStringSubmatch(work); m != nil {
			p.Episode, _ = strconv.Atoi(m[1])
			p.IsEpisode = true
		} else if m := reEpisodeE.FindStringSubmatch(work); m != nil {
			p.Episode, _ = strconv.Atoi(m[1])
			p.EpisodeTo = multiTail(m[2], m[3], p.Episode)
			p.IsEpisode = true
		}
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
	return p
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
	// Cut at episode marker / year / quality tail, whichever first.
	cut := len(s)
	for _, re := range []*regexp.Regexp{reSxxExx, reSeasonCN, reSeasonOnly, reSeasonWord, reEpisodeCN, reEpisodeE, reQuality} {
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
	m := reSeasonDir.FindStringSubmatch(strings.TrimSpace(dir))
	if m == nil {
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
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

// ContainerOf derives the Emby container from a path/URL.
func ContainerOf(source string) string {
	s := source
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(s)), ".")
	switch ext {
	case "mkv", "mp4", "avi", "mov", "wmv", "m4v", "ts", "webm":
		return ext
	}
	return "mkv"
}
