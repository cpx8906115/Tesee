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
	Title     string
	Year      int
	Season    int
	Episode   int
	TmdbID    int64
	IsEpisode bool
}

var (
	reTmdbHint  = regexp.MustCompile(`(?i)\{tmdb-(\d+)\}|\[tmdbid[=:-](\d+)\]|\{tmdbid-(\d+)\}`)
	reSxxExx    = regexp.MustCompile(`(?i)\bS(\d{1,2})[ ._-]*E(\d{1,3})\b`)
	reNxN       = regexp.MustCompile(`\b(\d{1,2})x(\d{1,3})\b`)
	reSeasonCN  = regexp.MustCompile(`第\s*(\d{1,2})\s*季`)
	reEpisodeCN = regexp.MustCompile(`第\s*(\d{1,4})\s*[集话回]`)
	reEpisodeE  = regexp.MustCompile(`(?i)(?:^|[ ._-])E(\d{1,3})(?:[ ._-]|$)`)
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
		p.Episode, _ = strconv.Atoi(m[2])
		p.IsEpisode = true
	} else if m := reNxN.FindStringSubmatch(work); m != nil {
		p.Season, _ = strconv.Atoi(m[1])
		p.Episode, _ = strconv.Atoi(m[2])
		p.IsEpisode = true
	}
	if m := reSeasonCN.FindStringSubmatch(work); m != nil && p.Season == 0 {
		p.Season, _ = strconv.Atoi(m[1])
	}
	if m := reEpisodeCN.FindStringSubmatch(work); m != nil {
		p.Episode, _ = strconv.Atoi(m[1])
		p.IsEpisode = true
	} else if !p.IsEpisode {
		if m := reEpisodeE.FindStringSubmatch(work); m != nil {
			p.Episode, _ = strconv.Atoi(m[1])
			p.IsEpisode = true
			if p.Season == 0 {
				p.Season = 1
			}
		}
	}
	if p.IsEpisode && p.Season == 0 {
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

func cleanTitle(s string) string {
	// Cut at episode marker / year / quality tail, whichever first.
	cut := len(s)
	for _, re := range []*regexp.Regexp{reSxxExx, reSeasonCN, reEpisodeCN, reEpisodeE, reQuality} {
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
// ("Season 1", "S01", "第1季"), else 0.
func SeasonDirNo(dir string) int {
	m := reSeasonDir.FindStringSubmatch(strings.TrimSpace(dir))
	if m == nil {
		return 0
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
