package archiveexec

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/mediaserver"

	"github.com/cpx8906115/Tesee/core/titlesim"
)

// DefaultThreshold is the recognition confidence floor (Tesee
// DEFAULT_CONFIDENCE_THRESHOLD): below it the file is unmatched
// and never archived — a wrong move into the library is worse
// than a file waiting in the watch dir.
const DefaultThreshold = 0.6

// tmdbSearcher is the recognizer's TMDB surface
// (*mediaserver.TMDBClient satisfies it; rate limiting lives in
// the client, configured from tmdb_rate_ms).
type tmdbSearcher interface {
	SearchCandidates(ctx context.Context, mediaType, title string, year int) ([]mediaserver.TMDBCandidate, error)
	CandidateDetails(ctx context.Context, mediaType string, id int64) (*mediaserver.TMDBCandidate, error)
}

// Recognizer turns a source path into an archive.Recognition:
// mediaserver filename parsing, {tmdb-…} path hints straight to
// details (confidence 1.0), otherwise tv+movie TMDB search scored
// the Tesee way (0.65 title similarity + 0.20 year + 0.15 type,
// popularity tie-break) against the threshold. Search results are
// cached per recognizer (one run), so a season of episodes costs
// one search. AI-assisted re-search (Tesee use_ai) is not wired:
// low-confidence files stay unmatched for the operator instead of
// being guessed into the library.
type Recognizer struct {
	tmdb      tmdbSearcher
	threshold float64
	// LocalLookup resolves an exact library title to its TMDB
	// id (wired from the items table): a new episode of a show
	// already in the library must not depend on TMDB search
	// ranking (遮天 E194 lost to 遮天剧场版 on year filtering).
	LocalLookup func(ctx context.Context, title string, episode bool) (int64, string, bool)

	mu    sync.Mutex
	cache map[string][]mediaserver.TMDBCandidate
}

// NewRecognizer builds a recognizer; tmdb may be nil (no API key:
// everything is unmatched with an explanatory note). threshold
// <= 0 means DefaultThreshold.
func NewRecognizer(tmdb tmdbSearcher, threshold float64) *Recognizer {
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultThreshold
	}
	return &Recognizer{tmdb: tmdb, threshold: threshold,
		cache: map[string][]mediaserver.TMDBCandidate{}}
}

// Outcome is one recognition attempt.
type Outcome struct {
	Recognition archive.Recognition
	Confidence  float64
	Parsed      mediaserver.Parsed
}

var (
	reHintBracket = regexp.MustCompile(`(?i)\{\[tmdbid=([^\]]+)\]\}`)
	reHintSimple  = regexp.MustCompile(`(?i)\{tmdb-(\d+)\}`)
)

type tmdbHint struct {
	id        int64
	mediaType string
	season    int
}

// extractHint finds a TMDB marker anywhere in the path
// ({tmdb-123} or {[tmdbid=123;type=tv;s=1]}), Tesee parity.
func extractHint(sourcePath string) *tmdbHint {
	if m := reHintBracket.FindStringSubmatch(sourcePath); m != nil {
		h := &tmdbHint{}
		for _, part := range strings.Split(m[1], ";") {
			k, v, hasEq := strings.Cut(strings.TrimSpace(part), "=")
			if !hasEq {
				if n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && h.id == 0 {
					h.id = n
				}
				continue
			}
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "tmdbid", "tmdb_id", "id", "tmdb":
				h.id, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			case "type":
				if t := strings.ToLower(strings.TrimSpace(v)); t == "tv" || t == "movie" {
					h.mediaType = t
				}
			case "s", "season":
				h.season, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if h.id > 0 {
			return h
		}
		return nil
	}
	if m := reHintSimple.FindStringSubmatch(sourcePath); m != nil {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		if id > 0 {
			return &tmdbHint{id: id}
		}
	}
	return nil
}

// Recognize identifies one file by its (logical or local) path.
// It never returns an error: external failures degrade to
// unmatched with a note, and the monitor's throttle/cap bounds
// retries.
func (r *Recognizer) Recognize(ctx context.Context, sourcePath string) Outcome {
	slash := strings.ReplaceAll(sourcePath, "\\", "/")
	name := path.Base(slash)
	parsed := mediaserver.ParseName(name)
	if strings.TrimSpace(parsed.Title) == "" {
		// Episode-only filenames ("E05.mkv") carry the title in
		// the parent folder (skipping a Season dir).
		dir := path.Dir(slash)
		if mediaserver.SeasonDirNo(path.Base(dir)) >= 0 {
			if !parsed.SeasonSet && parsed.IsEpisode {
				parsed.Season = mediaserver.SeasonDirNo(path.Base(dir))
			}
			dir = path.Dir(dir)
		}
		if parent := mediaserver.ParseName(path.Base(dir)); parent.Title != "" {
			parsed.Title = parent.Title
			if parsed.Year == 0 {
				parsed.Year = parent.Year
			}
			if parsed.TmdbID == 0 {
				parsed.TmdbID = parent.TmdbID
			}
		}
	}
	parsed.Title = stripReleaseTags(parsed.Title)
	out := Outcome{Parsed: parsed}
	season, episode := parsed.Season, parsed.Episode
	finish := func(match *archive.Match, conf float64, note string) Outcome {
		out.Confidence = conf
		out.Recognition = archive.Recognition{Match: match, Note: note}
		if match != nil && match.MediaType == "tv" {
			if season > 0 {
				s := season
				out.Recognition.Season = &s
			}
			if episode > 0 {
				e := episode
				out.Recognition.Episode = &e
			}
		}
		return out
	}
	if r.tmdb == nil {
		return finish(nil, 0, "TMDB API key 未配置，无法识别")
	}

	// Path TMDB marker wins outright.
	hint := extractHint(slash)
	if hint == nil && parsed.TmdbID > 0 {
		hint = &tmdbHint{id: parsed.TmdbID}
	}
	if hint != nil {
		order := []string{"tv", "movie"}
		if hint.mediaType == "movie" {
			order = []string{"movie", "tv"}
		} else if hint.mediaType == "tv" {
			order = []string{"tv"}
		}
		for _, mediaType := range order {
			cand, err := r.tmdb.CandidateDetails(ctx, mediaType, hint.id)
			if err == nil && cand != nil {
				if hint.season > 0 {
					season = hint.season
				}
				return finish(matchOf(*cand), 1.0, "路径 TMDB 标记直达")
			}
		}
		// Marker unresolvable: fall through to search.
	}

	if strings.TrimSpace(parsed.Title) == "" {
		return finish(nil, 0, "文件名无法解析出标题，未匹配")
	}
	// Local exact-title direct hit first. Release titles often
	// carry an English tail ("遮天 Shrounding The Heavens"), so
	// also try the leading CJK run and the first field.
	if r.LocalLookup != nil {
		for _, variant := range titleVariants(parsed.Title) {
			id, mediaType, ok := r.LocalLookup(ctx, variant, parsed.IsEpisode)
			if !ok || id <= 0 {
				continue
			}
			order := []string{mediaType}
			if mediaType == "" {
				order = []string{"tv", "movie"}
			}
			for _, mt := range order {
				if cand, err := r.tmdb.CandidateDetails(ctx, mt, id); err == nil && cand != nil {
					return finish(matchOf(*cand), 1.0, "本地同名剧 TMDB 直达")
				}
			}
		}
	}
	candidates, searchErr := r.search(ctx, parsed.Title, parsed.Year)
	if len(candidates) == 0 && parsed.Year > 0 {
		// Year-filtered search came back empty (season year
		// in the release name): retry unfiltered.
		candidates, searchErr = r.search(ctx, parsed.Title, 0)
	}
	if len(candidates) == 0 {
		if searchErr != nil {
			return finish(nil, 0, "TMDB 搜索失败，未匹配（待重试）："+searchErr.Error())
		}
		return finish(nil, 0, "TMDB 无搜索结果，未匹配")
	}
	best, conf := pickBest(candidates, parsed)
	if (best == nil || conf < r.threshold) && parsed.Year > 0 {
		if retry, rerr := r.search(ctx, parsed.Title, 0); rerr == nil && len(retry) > 0 {
			if b2, c2 := pickBest(retry, parsed); c2 > conf {
				best, conf = b2, c2
			}
		}
	}
	if best != nil && conf >= r.threshold {
		return finish(matchOf(*best), conf, "TMDB 规则搜索命中")
	}
	note := fmt.Sprintf("TMDB 未达置信阈值（%.2f < %.2f），未匹配", conf, r.threshold)
	if best != nil {
		note += fmt.Sprintf("；最佳候选《%s》(%d)", best.Title, best.Year)
	}
	return finish(nil, conf, note)
}

func matchOf(c mediaserver.TMDBCandidate) *archive.Match {
	return &archive.Match{
		ID: c.ID, Title: c.Title, Year: c.Year,
		MediaType: c.MediaType, GenreIDs: c.GenreIDs,
		OriginCountry: c.OriginCountry, Rating: c.Rating,
		PosterPath: c.PosterPath, Overview: c.Overview,
	}
}

// search queries tv and movie (one failing does not sink the
// other) with a per-run cache. Only successful searches cache, so
// a transient TMDB outage retries next round.
func (r *Recognizer) search(ctx context.Context, title string, year int) ([]mediaserver.TMDBCandidate, error) {
	key := titlesim.NormalizePlain(title) + "|" + strconv.Itoa(year)
	r.mu.Lock()
	if cached, ok := r.cache[key]; ok {
		r.mu.Unlock()
		return cached, nil
	}
	r.mu.Unlock()

	var all []mediaserver.TMDBCandidate
	var firstErr error
	okCount := 0
	for _, mediaType := range []string{"tv", "movie"} {
		results, err := r.tmdb.SearchCandidates(ctx, mediaType, title, year)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		okCount++
		all = append(all, results...)
	}
	if okCount == 0 {
		return nil, firstErr
	}
	r.mu.Lock()
	r.cache[key] = all
	r.mu.Unlock()
	return all, nil
}

// pickBest scores candidates the Tesee way; popularity breaks ties.
func pickBest(candidates []mediaserver.TMDBCandidate, parsed mediaserver.Parsed) (*mediaserver.TMDBCandidate, float64) {
	var best *mediaserver.TMDBCandidate
	bestScore := -1.0
	for i := range candidates {
		c := &candidates[i]
		score := scoreCandidate(*c, parsed)
		if score > bestScore ||
			(score == bestScore && best != nil && c.Popularity > best.Popularity) {
			best, bestScore = c, score
		}
	}
	if best == nil {
		return nil, 0
	}
	return best, bestScore
}

func scoreCandidate(c mediaserver.TMDBCandidate, parsed mediaserver.Parsed) float64 {
	titleSim := titleSimilarity(parsed.Title, c)
	yearScore := 0.5
	if parsed.Year > 0 && c.Year > 0 {
		switch diff := parsed.Year - c.Year; {
		case diff == 0:
			yearScore = 1
		case diff == 1 || diff == -1:
			yearScore = 0.5
		default:
			yearScore = 0
		}
	}
	hint := ""
	if parsed.IsEpisode {
		hint = "tv"
	}
	typeScore := 0.5
	if hint != "" {
		if c.MediaType == hint {
			typeScore = 1
		} else {
			typeScore = 0
		}
	}
	score := 0.65*titleSim + 0.20*yearScore + 0.15*typeScore
	if score > 1 {
		score = 1
	}
	if score < 0 {
		score = 0
	}
	return score
}

// titleSimilarity: recognize profile in core/titlesim
// (exact=1, containment floor 0.85, LCS ratio; golden corpus pins it).
func titleSimilarity(parsedTitle string, c mediaserver.TMDBCandidate) float64 {
	return titlesim.RecognizeSimilarity(parsedTitle, c.Title, c.OriginalTitle)
}

var reLeadingTag = regexp.MustCompile(`^[\[【][^\]】]*[\]】]\s*`)

// stripReleaseTags removes leading language/quality bracket
// tags ([国语]、【中字】…) that survive filename parsing and
// poison title similarity.
func stripReleaseTags(title string) string {
	t := strings.TrimSpace(title)
	for {
		next := reLeadingTag.ReplaceAllString(t, "")
		if next == t {
			return strings.TrimSpace(t)
		}
		t = strings.TrimSpace(next)
	}
}

// titleVariants returns lookup candidates for a parsed title:
// the full title, its leading CJK run, and its first field.
func titleVariants(title string) []string {
	out := []string{title}
	seen := map[string]bool{title: true}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	runes := []rune(title)
	end := 0
	for end < len(runes) && runes[end] >= 0x4e00 && runes[end] <= 0x9fff {
		end++
	}
	if end >= 2 {
		add(string(runes[:end]))
	}
	if fields := strings.Fields(title); len(fields) > 1 {
		add(fields[0])
	}
	return out
}
