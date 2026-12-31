package archiveexec

import (
	"context"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/cpx8906115/Tesee/internal/ai"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/mediaserver"

	"github.com/cpx8906115/Tesee/core/titlesim"
)

// DefaultThreshold is the recognition confidence floor (Tesee
// DEFAULT_CONFIDENCE_THRESHOLD): below it the file is unmatched
// and never archived — a wrong move into the library is worse
// than a file waiting in the watch dir.
const DefaultThreshold = 0.75

// ambiguityMargin: two distinct candidates whose scores (and
// title similarities) land within this gap are ambiguous — the
// file stays unmatched instead of popularity picking a winner
// between same-title works (remakes / tv-vs-movie namesakes).
const ambiguityMargin = 0.05

// aiConfidenceFloor is the model confidence an AI pick must
// clear before it may archive. Below it the file stays
// unmatched: a wrong move into the library is worse than a
// file waiting in the watch dir.
const aiConfidenceFloor = 0.8

// aiCandidateCap bounds candidates offered to the model.
const aiCandidateCap = 12

// directTitleFloor is the title-similarity floor a {tmdb-…}
// hint candidate must clear when the path carries no usable
// year. With a compatible year the hint direct-matches
// regardless of title (identity invariant): translated/alias
// release titles ("Perfect World {tmdb-124003}" = 《完美世界》,
// "Liao Zhai {tmdb-48774}" = 《新聊斋》) are exactly the packs
// that carry hints, and similarity vetoing them re-matched
// 完美世界 to the 2000 British namesake (2026-12-26).
const directTitleFloor = 0.6

// tmdbSearcher is the recognizer's TMDB surface
// (*mediaserver.TMDBClient satisfies it; rate limiting lives in
// the client, configured from tmdb_rate_ms).
type tmdbSearcher interface {
	SearchCandidates(ctx context.Context, mediaType, title string, year int) ([]mediaserver.TMDBCandidate, error)
	CandidateDetails(ctx context.Context, mediaType string, id int64) (*mediaserver.TMDBCandidate, error)
}

// Recognizer turns a source path into an archive.Recognition:
// mediaserver filename parsing, {tmdb-…} path hints to details
// (confidence 1.0, but only after namespace + title/year
// validation — TMDB ids collide across the tv/movie namespaces
// and an unvalidated hint was a recurring mis-scrape source),
// a local exact-title direct hit (year-validated), otherwise
// tv+movie TMDB search scored the Tesee way (0.65 title
// similarity + 0.20 year + 0.15 type) against the threshold,
// with hard year/type vetoes and an ambiguity margin: near-tied
// distinct candidates stay unmatched rather than popularity
// guessing. Search results are cached per recognizer (one run),
// so a season of episodes costs one search. When the rule path
// leaves a file unmatched and the task's use_ai is on, the AI
// assistant gets one shot (aiFallback): pick from the real TMDB
// candidates, or suggest alternative search titles and pick
// from the re-search. The pick must clear aiConfidenceFloor and
// the same year/type vetoes — the model cannot override them.
type Recognizer struct {
	tmdb      tmdbSearcher
	threshold float64
	// ExactOnly （通用配置「启用相似度匹配」关）: only an exact
	// normalized-title candidate is acceptable; similarity
	// scoring still ranks, but a near title never matches.
	ExactOnly bool
	// Persist, when set, is the cross-run TMDB search cache
	// （启用 TMDB 信息持久化）; nil = per-run memory cache only.
	Persist SearchCacheStore
	// LocalLookup resolves an exact library title to its TMDB
	// id (wired from the items table): a new episode of a show
	// already in the library must not depend on TMDB search
	// ranking (遮天 E194 lost to 遮天剧场版 on year filtering).
	LocalLookup func(ctx context.Context, title string, episode bool, year int) (int64, string, bool)
	// AI is the assistant identifier (nil = AI fallback off).
	AI interface {
		Identify(ctx context.Context, req ai.IdentifyRequest) (ai.IdentifyResult, error)
	}

	mu      sync.Mutex
	cache   map[string][]mediaserver.TMDBCandidate
	aiCache map[string]aiCacheEntry
}

// aiCacheEntry memoizes one title's AI verdict for the run, so
// a season of unmatched episodes costs one model call.
type aiCacheEntry struct {
	match *archive.Match // nil = AI did not confirm
	conf  float64
	note  string
	// transient: the AI call itself failed (network/model
	// error); unmatched is retryable, not deterministic.
	transient bool
}

// NewRecognizer builds a recognizer; tmdb may be nil (no API key:
// everything is unmatched with an explanatory note). threshold
// <= 0 means DefaultThreshold.
func NewRecognizer(tmdb tmdbSearcher, threshold float64) *Recognizer {
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultThreshold
	}
	return &Recognizer{tmdb: tmdb, threshold: threshold,
		cache:   map[string][]mediaserver.TMDBCandidate{},
		aiCache: map[string]aiCacheEntry{}}
}

// SearchCacheStore is the persistent TMDB search cache seam.
type SearchCacheStore interface {
	Get(ctx context.Context, key string) ([]mediaserver.TMDBCandidate, bool)
	Put(ctx context.Context, key string, cands []mediaserver.TMDBCandidate)
}

// RecognizeContext carries the file facts the path alone does
// not: size (duration/size veto) and sibling names in the same
// directory (bare-number episode packs: 01.mkv..08.mkv must
// never be searched as movie titles "01".."08" — 2026-12-30
// 明日乐园聚影包整包误配).
type RecognizeContext struct {
	FileSize int64
	Siblings []string // basenames in the same directory, incl. self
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
	// Share-pack folder markers without braces:
	// "凡人修仙传 (2020) [tmdbid=106449]" / "[tmdbid-106449]".
	// Missing this dropped the explicit identity and the whole
	// 206-episode anime pack was captured by the same-title
	// live-action series (2026-12-30).
	reHintSquare = regexp.MustCompile(`(?i)\[tmdb(?:id)?[-=](\d+)\]`)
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
	if m := reHintSquare.FindStringSubmatch(sourcePath); m != nil {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		if id > 0 {
			return &tmdbHint{id: id}
		}
	}
	if m := reHintSimple.FindStringSubmatch(sourcePath); m != nil {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		if id > 0 {
			return &tmdbHint{id: id}
		}
	}
	return nil
}

// Recognize identifies one file by its (logical or local) path,
// rule path only. It never returns an error: external failures
// degrade to unmatched with a note, and the monitor's
// throttle/cap bounds retries.
func (r *Recognizer) Recognize(ctx context.Context, sourcePath string) Outcome {
	return r.recognize(ctx, sourcePath, false, RecognizeContext{})
}

// RecognizeTask is Recognize plus the AI-assistant fallback for
// rule-unmatched files when the task's use_ai is on.
func (r *Recognizer) RecognizeTask(ctx context.Context, sourcePath string, useAI bool) Outcome {
	return r.recognize(ctx, sourcePath, useAI, RecognizeContext{})
}

// RecognizeTaskContext is RecognizeTask with file facts (size +
// siblings) for the bare-number / duration guards.
func (r *Recognizer) RecognizeTaskContext(ctx context.Context, sourcePath string, useAI bool, rc RecognizeContext) Outcome {
	return r.recognize(ctx, sourcePath, useAI, rc)
}

func (r *Recognizer) recognize(ctx context.Context, sourcePath string, useAI bool, rc RecognizeContext) Outcome {
	slash := strings.ReplaceAll(sourcePath, "\\", "/")
	name := path.Base(slash)
	parsed := mediaserver.ParseName(name)
	// Parent-folder title (skipping a Season dir): the fallback
	// title when the filename carries none, and an extra TMDB
	// search / AI-candidate source when the filename title fails.
	parentTitle := ""
	parentYear := 0
	{
		dir := path.Dir(slash)
		if mediaserver.SeasonDirNo(path.Base(dir)) >= 0 {
			dir = path.Dir(dir)
		}
		p := mediaserver.ParseName(path.Base(dir))
		parentYear = p.Year
		if usableParentTitle(p.Title) {
			parentTitle = stripReleaseTags(p.Title)
		}
	}
	if titleNeedsParent(parsed) {
		// Episode-only filenames ("E05.mkv") and year-only
		// episode names ("2026.S01E03.第3集.1080p.mkv", title
		// parsed as the bare year "2026") carry the real title
		// in the parent folder (skipping a Season dir). Searching
		// TMDB for "2026" only finds same-named works and ties.
		dir := path.Dir(slash)
		if mediaserver.SeasonDirNo(path.Base(dir)) >= 0 {
			if !parsed.SeasonSet && parsed.IsEpisode {
				parsed.Season = mediaserver.SeasonDirNo(path.Base(dir))
			}
			dir = path.Dir(dir)
		}
		if parent := mediaserver.ParseName(path.Base(dir)); usableParentTitle(parent.Title) {
			if parsed.Year == 0 {
				// The discarded numeric title is the year.
				if y, err := strconv.Atoi(strings.TrimSpace(parsed.Title)); err == nil &&
					y >= 1900 && y <= 2099 {
					parsed.Year = y
				} else {
					parsed.Year = parent.Year
				}
			}
			parsed.Title = parent.Title
			if parsed.TmdbID == 0 {
				parsed.TmdbID = parent.TmdbID
			}
		}
	}
	parsed.Title = stripReleaseTags(parsed.Title)
	// Bare-number filename ("02.mkv") under a dated pack folder
	// ("… (2026)"): the folder year is the work's year for the
	// veto — without it "02" matched a 2006 short (2026-12-30).
	if parsed.Year == 0 && parentYear > 0 && bareNumberStem(name) > 0 {
		parsed.Year = parentYear
	}
	// Episode file with no year under a dated same-title pack
	// folder ("凡人修仙传 (2020) [tmdbid=…]/Season 01/凡人修仙传
	// - S01E01 - ….mp4"): the folder year is the work's year.
	// Without it the year veto never fired and the same-title
	// 2025 live-action series captured the 2020 anime pack
	// (2026-12-30). Only when folder and file titles agree, so
	// a dated collection folder cannot poison other works.
	if parsed.Year == 0 && parentYear > 0 && looksTV(parsed) &&
		parentTitle != "" &&
		titlesim.NormalizePlain(parentTitle) == titlesim.NormalizePlain(parsed.Title) {
		parsed.Year = parentYear
	}
	out := Outcome{Parsed: parsed}
	season, episode := parsed.Season, parsed.Episode
	// transient/transientNoCap mark an unmatched verdict caused
	// by a transient external failure (A3); finish stamps them
	// onto the Recognition so the monitor throttle-retries
	// instead of terminally processing the file.
	transient, transientNoCap := false, false
	finish := func(match *archive.Match, conf float64, note string) Outcome {
		out.Confidence = conf
		out.Recognition = archive.Recognition{Match: match, Note: note}
		if match == nil {
			out.Recognition.Transient = transient
			out.Recognition.TransientNoCap = transientNoCap
		}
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
		transient, transientNoCap = true, true
		return finish(nil, 0, "TMDB API key 未配置，无法识别（配置后自动重试）")
	}

	// rejectNotes records why a direct path (hint / local) was
	// refused, appended to whatever outcome follows so a wrong
	// marker is visible instead of silently overridden.
	var rejectNotes []string
	noteSuffix := func() string {
		if len(rejectNotes) == 0 {
			return ""
		}
		seen := map[string]bool{}
		var uniq []string
		for _, n := range rejectNotes {
			if !seen[n] {
				seen[n] = true
				uniq = append(uniq, n)
			}
		}
		return "；" + strings.Join(uniq, "；")
	}

	// Path TMDB marker: direct only after validation. The
	// namespace is the hint's explicit type, else decided by
	// IsEpisode (episode -> tv, otherwise movie) — never "try
	// tv first": TMDB ids exist in both namespaces, so a movie
	// id resolved as tv hangs the file on an unrelated show.
	// The resolved candidate must also agree with the parsed
	// title (when there is one) and survive the year veto;
	// otherwise fall through to local/search.
	hint := extractHint(slash)
	if hint == nil && parsed.TmdbID > 0 {
		hint = &tmdbHint{id: parsed.TmdbID}
	}
	if hint != nil {
		mediaType := hint.mediaType
		if mediaType == "" {
			mediaType = "movie"
			if looksTV(parsed) {
				mediaType = "tv"
			}
		}
		cand, err := r.tmdb.CandidateDetails(ctx, mediaType, hint.id)
		vetoReason, titleSim := "", 1.0
		if err == nil && cand != nil {
			// An explicit type= overrides the episode/movie
			// type check (operator-placed marker), never the
			// year veto.
			vetoReason = candidateVeto(*cand, parsed, hint.mediaType == "")
			if strings.TrimSpace(parsed.Title) != "" {
				titleSim = directTitleSimilarity(parsed.Title, *cand)
			}
		}
		switch {
		case err != nil:
			transient = true
			rejectNotes = append(rejectNotes, fmt.Sprintf(
				"路径 TMDB 标记 {tmdb-%d} 详情获取失败（待重试），未直达：%v", hint.id, err))
		case cand == nil:
			rejectNotes = append(rejectNotes, fmt.Sprintf(
				"路径 TMDB 标记 {tmdb-%d} 在 %s 命名空间无此条目，未直达", hint.id, mediaType))
		case vetoReason != "":
			rejectNotes = append(rejectNotes, fmt.Sprintf(
				"路径 TMDB 标记 {tmdb-%d} 未直达：%s", hint.id, vetoReason))
		case parsed.Year > 0 && cand.Year > 0:
			// Explicit identity + compatible year (candidateVeto
			// above already refused a >1 clash / type mismatch;
			// TV season years pass): direct-match. Title
			// similarity never vetoes an explicit hint.
			if hint.season > 0 {
				season = hint.season
			}
			return finish(matchOf(*cand), 1.0,
				"路径 TMDB 标记直达（显式身份+年份吻合，标题不否决）")
		case titleSim < directTitleFloor:
			rejectNotes = append(rejectNotes, fmt.Sprintf(
				"路径 TMDB 标记 {tmdb-%d} 未直达：标题《%s》与候选《%s》相似度 %.2f 过低",
				hint.id, parsed.Title, cand.Title, titleSim))
		default:
			if hint.season > 0 {
				season = hint.season
			}
			return finish(matchOf(*cand), 1.0, "路径 TMDB 标记直达（命名空间/标题/年份校验通过）")
		}
	}

	// Bare-number episode pack guard: "01.mkv".."08.mkv" in one
	// directory are episode numbers, not movie titles. Searching
	// TMDB for "02" exact-matches an unrelated short and the
	// whole pack mis-archives (2026-12-30 明日乐园聚影包）.
	// Explicit {tmdb-} hints already returned above; fixed
	// tasks never reach here. Stay unmatched for manual/AI
	// naming instead of guessing.
	if n := bareNumberStem(name); n > 0 && bareNumberSiblings(name, rc.Siblings) >= 2 {
		return finish(nil, 0, fmt.Sprintf(
			"裸数字文件名 %s 与同目录裸数字编号文件构成集号包（含跳号），不按电影名搜索 TMDB，未匹配（待人工确认剧名）%s",
			name, noteSuffix()))
	}
	if strings.TrimSpace(parsed.Title) == "" {
		return finish(nil, 0, "文件名无法解析出标题，未匹配"+noteSuffix())
	}
	// Local exact-title direct hit first. Release titles often
	// carry an English tail ("遮天 Shrounding The Heavens"), so
	// also try the leading CJK run and the first field. The
	// local entry's TMDB candidate must survive the same
	// year/type veto as search candidates: a same-title remake
	// already in the library must not capture the new file
	// (TV season-year exception applies, see candidateVeto).
	if r.LocalLookup != nil {
		for _, variant := range titleVariants(parsed.Title) {
			id, mediaType, ok := r.LocalLookup(ctx, variant, parsed.IsEpisode, parsed.Year)
			if !ok || id <= 0 {
				continue
			}
			if mediaType == "" {
				mediaType = "movie"
				if looksTV(parsed) {
					mediaType = "tv"
				}
			}
			cand, err := r.tmdb.CandidateDetails(ctx, mediaType, id)
			if err != nil {
				transient = true
				continue
			}
			if cand == nil {
				continue
			}
			if reason := candidateVeto(*cand, parsed, true); reason != "" {
				rejectNotes = append(rejectNotes, fmt.Sprintf(
					"本地同名《%s》未直达：%s", variant, reason))
				continue
			}
			return finish(matchOf(*cand), 1.0, "本地同名剧 TMDB 直达（年份校验通过）")
		}
	}
	candidates, searchErr := r.search(ctx, parsed.Title, parsed.Year)
	if len(candidates) == 0 && parsed.Year > 0 {
		// Year-filtered search came back empty (season year
		// in the release name): retry unfiltered.
		candidates, searchErr = r.search(ctx, parsed.Title, 0)
	}
	// Parent-folder title as an extra candidate source: the
	// folder often carries the Chinese title while the filename
	// is an English/numeric release name. Its candidates join
	// the rule pick (scored against the parent title) and, when
	// still unmatched, the AI candidate pool.
	parentParsed := parsed
	parentParsed.Title = parentTitle
	searchParent := func() []mediaserver.TMDBCandidate {
		if parentTitle == "" ||
			titlesim.NormalizePlain(parentTitle) == titlesim.NormalizePlain(parsed.Title) {
			return nil
		}
		found, err := r.search(ctx, parentTitle, parsed.Year)
		if len(found) == 0 && parsed.Year > 0 {
			found, err = r.search(ctx, parentTitle, 0)
		}
		if err != nil {
			transient = true
			return nil
		}
		return found
	}
	if len(candidates) == 0 {
		if found := searchParent(); len(found) > 0 {
			candidates, searchErr = found, nil
		}
	}
	if len(candidates) == 0 {
		if searchErr != nil {
			// Transient TMDB failure: throttle-retry next
			// rounds, do not spend an AI call on an empty
			// candidate list, and never terminally process.
			transient = true
			return finish(nil, 0, "TMDB 搜索失败，未匹配（待重试）："+searchErr.Error()+noteSuffix())
		}
		note := "TMDB 无搜索结果，未匹配" + noteSuffix()
		if useAI {
			return r.aiFallback(ctx, slash, parsed, nil, 0, note, finish)
		}
		return finish(nil, 0, note)
	}
	// Duration/size veto on an otherwise-acceptable pick: a
	// ~1GB file cannot be a 4-minute short (2026-12-30 "02"
	// 982MB vs TMDB runtime 4min, "04:05" 1.4GB vs 4min).
	durationVeto := func(c *mediaserver.TMDBCandidate) string {
		if c == nil || rc.FileSize < 300<<20 {
			return ""
		}
		runtime := c.RuntimeMin
		if runtime == 0 {
			if det, err := r.tmdb.CandidateDetails(ctx, c.MediaType, c.ID); err == nil && det != nil {
				runtime = det.RuntimeMin
			}
		}
		if runtime <= 0 {
			return ""
		}
		mbps := float64(rc.FileSize) * 8 / float64(runtime*60) / 1e6
		if (runtime <= 10 && rc.FileSize >= 800<<20) || (runtime < 30 && mbps > 40) {
			return fmt.Sprintf("时长与文件大小矛盾（候选《%s》时长 %d 分钟，文件 %.1fGB，隐含码率 %.0fMbps），否决",
				c.Title, runtime, float64(rc.FileSize)/(1<<30), mbps)
		}
		return ""
	}
	pick := pickBest(candidates, parsed, r.threshold)
	acceptable := func(p pickResult) bool {
		if p.best == nil || p.ambiguous || p.score < r.threshold {
			return false
		}
		// 相似度匹配关： only exact titles match.
		return !r.ExactOnly || p.titleSim >= 0.999
	}
	if parsed.Year > 0 && !acceptable(pick) {
		if retry, rerr := r.search(ctx, parsed.Title, 0); rerr == nil && len(retry) > 0 {
			candidates = mergeCandidates(candidates, retry)
			if rp := pickBest(retry, parsed, r.threshold); acceptable(rp) ||
				(!pick.ambiguous && !rp.ambiguous && rp.score > pick.score) {
				pick = rp
			}
		}
	}
	if acceptable(pick) {
		if reason := durationVeto(pick.best); reason != "" {
			return finish(nil, pick.score, "TMDB 候选被防错规则否决，未匹配："+reason+noteSuffix())
		}
		return finish(matchOf(*pick.best), pick.score, "TMDB 规则搜索命中"+noteSuffix())
	}
	if found := searchParent(); len(found) > 0 {
		candidates = mergeCandidates(candidates, found)
		if pp := pickBest(found, parentParsed, r.threshold); acceptable(pp) {
			if reason := durationVeto(pp.best); reason != "" {
				return finish(nil, pp.score, "TMDB 候选被防错规则否决，未匹配："+reason+noteSuffix())
			}
			return finish(matchOf(*pp.best), pp.score,
				"TMDB 父目录标题搜索命中"+noteSuffix())
		}
	}
	var note string
	switch {
	case pick.ambiguous:
		note = fmt.Sprintf("TMDB 候选歧义，未匹配：《%s》(%d,%s) 与 《%s》(%d,%s) 分数接近（%.2f）",
			pick.best.Title, pick.best.Year, pick.best.MediaType,
			pick.runnerUp.Title, pick.runnerUp.Year, pick.runnerUp.MediaType,
			pick.score)
	case pick.best == nil && pick.vetoed != nil:
		note = fmt.Sprintf("TMDB 候选被防错规则否决，未匹配；最佳被否决候选《%s》(%d,%s)：%s",
			pick.vetoed.Title, pick.vetoed.Year, pick.vetoed.MediaType, pick.vetoReason)
	default:
		note = fmt.Sprintf("TMDB 未达置信阈值（%.2f < %.2f），未匹配", pick.score, r.threshold)
		if pick.best != nil {
			note += fmt.Sprintf("；最佳候选《%s》(%d)", pick.best.Title, pick.best.Year)
		}
	}
	note += noteSuffix()
	if useAI {
		return r.aiFallback(ctx, slash, parsed, candidates, pick.score, note, finish)
	}
	return finish(nil, pick.score, note)
}

// mergeCandidates unions two candidate lists by mediaType/id.
func mergeCandidates(a, b []mediaserver.TMDBCandidate) []mediaserver.TMDBCandidate {
	seen := map[string]bool{}
	out := a[:0:0]
	for _, list := range [][]mediaserver.TMDBCandidate{a, b} {
		for _, c := range list {
			key := c.MediaType + "/" + strconv.FormatInt(c.ID, 10)
			if !seen[key] {
				seen[key] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// aiFallback gives the AI assistant one shot at a rule-unmatched
// file: pick from the searched candidates, or suggest search
// titles and pick from the re-search (one extra round). A pick
// archives only when it names a real candidate, clears
// aiConfidenceFloor, and passes the same year/type veto as the
// rule path. Every other outcome stays unmatched with the AI
// verdict appended to the rule note.
func (r *Recognizer) aiFallback(ctx context.Context, filename string, parsed mediaserver.Parsed,
	candidates []mediaserver.TMDBCandidate, ruleScore float64, ruleNote string,
	finish func(*archive.Match, float64, string) Outcome) Outcome {
	if r.AI == nil {
		return finish(nil, ruleScore, ruleNote)
	}
	cacheKey := titlesim.NormalizePlain(parsed.Title) + "|" +
		strconv.Itoa(parsed.Year) + "|" + strconv.FormatBool(looksTV(parsed))
	r.mu.Lock()
	cached, hit := r.aiCache[cacheKey]
	r.mu.Unlock()
	if hit {
		if cached.match != nil {
			if reason := candidateVeto(matchCandidate(*cached.match), parsed, true); reason == "" {
				return finish(cached.match, cached.conf, cached.note)
			}
		}
		out := finish(nil, ruleScore, ruleNote+"；"+cached.note)
		if cached.transient {
			out.Recognition.Transient = true
		}
		return out
	}
	entry := r.aiIdentify(ctx, filename, parsed, candidates)
	r.mu.Lock()
	if r.aiCache == nil {
		r.aiCache = map[string]aiCacheEntry{}
	}
	r.aiCache[cacheKey] = entry
	r.mu.Unlock()
	if entry.match != nil {
		return finish(entry.match, entry.conf, entry.note+"；规则未命中："+ruleNote)
	}
	out := finish(nil, ruleScore, ruleNote+"；"+entry.note)
	if entry.transient {
		out.Recognition.Transient = true
	}
	return out
}

// aiIdentify runs the model round(s) and validates the verdict.
func (r *Recognizer) aiIdentify(ctx context.Context, filename string, parsed mediaserver.Parsed,
	candidates []mediaserver.TMDBCandidate) aiCacheEntry {
	ask := func(cands []mediaserver.TMDBCandidate) (ai.IdentifyResult, error) {
		req := ai.IdentifyRequest{
			Filename: filename, ParsedTitle: parsed.Title,
			Year: parsed.Year, IsEpisode: parsed.IsEpisode,
			Season: parsed.Season, Episode: parsed.Episode,
		}
		for _, c := range rankForAI(cands, parsed) {
			overview := []rune(c.Overview)
			if len(overview) > 120 {
				overview = overview[:120]
			}
			req.Candidates = append(req.Candidates, ai.IdentifyCandidate{
				ID: c.ID, Title: c.Title, OriginalTitle: c.OriginalTitle,
				Year: c.Year, MediaType: c.MediaType,
				Overview: string(overview),
			})
		}
		return r.AI.Identify(ctx, req)
	}
	validate := func(res ai.IdentifyResult, cands []mediaserver.TMDBCandidate) aiCacheEntry {
		if res.TMDBID <= 0 {
			return aiCacheEntry{note: fmt.Sprintf(
				"AI助手未确认（置信 %.2f）：%s", res.Confidence, res.Reason)}
		}
		for _, c := range cands {
			if c.ID != res.TMDBID || (res.MediaType != "" && c.MediaType != res.MediaType) {
				continue
			}
			if reason := candidateVeto(c, parsed, true); reason != "" {
				return aiCacheEntry{note: fmt.Sprintf(
					"AI助手选了《%s》(%d,%s) 但被防错规则否决：%s，未归档",
					c.Title, c.Year, c.MediaType, reason)}
			}
			if res.Confidence < aiConfidenceFloor {
				return aiCacheEntry{note: fmt.Sprintf(
					"AI助手倾向《%s》(%d) 但置信 %.2f < %.2f，未归档：%s",
					c.Title, c.Year, res.Confidence, aiConfidenceFloor, res.Reason)}
			}
			return aiCacheEntry{
				match: matchOf(c), conf: res.Confidence,
				note: fmt.Sprintf("AI助手识别命中《%s》(%d,%s，置信 %.2f)：%s",
					c.Title, c.Year, c.MediaType, res.Confidence, res.Reason),
			}
		}
		return aiCacheEntry{note: fmt.Sprintf(
			"AI助手选的 tmdb-%d 不在候选列表，未归档", res.TMDBID)}
	}

	res, err := ask(candidates)
	if err != nil {
		return aiCacheEntry{note: "AI助手识别失败，未归档（待重试）：" + err.Error(), transient: true}
	}
	if entry := validate(res, candidates); entry.match != nil || res.TMDBID > 0 {
		return entry
	}
	// No pick: try the suggested search titles once.
	var extra []mediaserver.TMDBCandidate
	for _, title := range res.SearchTitles {
		title = strings.TrimSpace(title)
		if title == "" || titlesim.NormalizePlain(title) == titlesim.NormalizePlain(parsed.Title) {
			continue
		}
		found, serr := r.search(ctx, title, parsed.Year)
		if len(found) == 0 && parsed.Year > 0 {
			found, serr = r.search(ctx, title, 0)
		}
		if serr == nil {
			extra = mergeCandidates(extra, found)
		}
	}
	if len(extra) == 0 {
		return aiCacheEntry{note: fmt.Sprintf(
			"AI助手未确认（置信 %.2f），建议搜索词无结果，未归档：%s",
			res.Confidence, res.Reason)}
	}
	all := mergeCandidates(candidates, extra)
	res2, err := ask(all)
	if err != nil {
		return aiCacheEntry{note: "AI助手识别失败，未归档（待重试）：" + err.Error(), transient: true}
	}
	return validate(res2, all)
}

// rankForAI orders candidates for the model (rule score desc,
// vetoed last) and caps the list.
func rankForAI(cands []mediaserver.TMDBCandidate, parsed mediaserver.Parsed) []mediaserver.TMDBCandidate {
	ranked := append([]mediaserver.TMDBCandidate(nil), cands...)
	sort.SliceStable(ranked, func(i, j int) bool {
		return scoreCandidate(ranked[i], parsed) > scoreCandidate(ranked[j], parsed)
	})
	if len(ranked) > aiCandidateCap {
		ranked = ranked[:aiCandidateCap]
	}
	return ranked
}

// matchCandidate rebuilds a veto-checkable candidate from a
// cached match.
func matchCandidate(m archive.Match) mediaserver.TMDBCandidate {
	return mediaserver.TMDBCandidate{
		ID: m.ID, Title: m.Title, Year: m.Year, MediaType: m.MediaType,
	}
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
	if r.Persist != nil {
		if cached, ok := r.Persist.Get(ctx, key); ok {
			r.mu.Lock()
			r.cache[key] = cached
			r.mu.Unlock()
			return cached, nil
		}
	}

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
	if r.Persist != nil {
		r.Persist.Put(ctx, key, all)
	}
	return all, nil
}

// looksTV reports whether the filename carries TV structure:
// an episode marker, or an explicit season marker (season
// pack). It decides the hint namespace and the movie-candidate
// type veto.
func looksTV(parsed mediaserver.Parsed) bool {
	return parsed.IsEpisode || parsed.SeasonSet
}

// candidateVeto is the hard anti-mis-scrape gate shared by the
// hint, local and search paths. It returns "" when the candidate
// may match, else a Chinese reason. Rules:
//
//   - Type: an episode/season-pack file never matches a movie
//     candidate
//     (strictType; an explicit {tmdbid=…;type=movie} marker
//     overrides this, the year rule below still applies). A
//     non-episode file may still be a season pack, so tv
//     candidates are not vetoed for it.
//   - Year: |file year - candidate year| > 1 vetoes, except the
//     TV season-year case: a later season/episode of a running
//     show carries its own release year, years after the
//     series' first-air year TMDB reports (遮天 2026 episode vs
//     2023 series; also S02+ season packs). That exception
//     needs an episode or season>1 marker and a file year after
//     the candidate year — a file predating the series, a
//     first-season pack years off, and any movie years off
//     (remake/sequel namesake) all veto. Unknown years never
//     veto.
func candidateVeto(c mediaserver.TMDBCandidate, parsed mediaserver.Parsed, strictType bool) string {
	if strictType && looksTV(parsed) && c.MediaType == "movie" {
		return "剧集文件与电影候选类型不合"
	}
	if parsed.Year > 0 && c.Year > 0 {
		diff := parsed.Year - c.Year
		if diff > 1 || diff < -1 {
			if c.MediaType == "tv" && diff > 1 && (parsed.IsEpisode || parsed.Season > 1) {
				return "" // season year of a running show
			}
			return fmt.Sprintf("年份不合（文件 %d，候选 %d）", parsed.Year, c.Year)
		}
	}
	return ""
}

// pickResult is pickBest's outcome: the winning candidate, the
// closest distinct runner-up, whether the two are ambiguous,
// and the best vetoed candidate (for the unmatched note).
type pickResult struct {
	best       *mediaserver.TMDBCandidate
	runnerUp   *mediaserver.TMDBCandidate
	vetoed     *mediaserver.TMDBCandidate
	vetoReason string
	score      float64
	titleSim   float64
	ambiguous  bool
}

// pickBest scores candidates the Tesee way, excluding vetoed
// ones. Ranking is score, then title similarity — popularity
// no longer breaks ties: when a distinct runner-up also clears
// the threshold and lands within ambiguityMargin on both score
// and title similarity (same-title remake / tv-vs-movie
// namesake), the pick is ambiguous and the caller leaves the
// file unmatched. A runner-up with clearly worse title
// similarity does not create ambiguity: the title evidence
// itself breaks that tie.
func pickBest(candidates []mediaserver.TMDBCandidate, parsed mediaserver.Parsed, threshold float64) pickResult {
	type scored struct {
		cand     *mediaserver.TMDBCandidate
		score    float64
		titleSim float64
	}
	var ranked []scored
	var res pickResult
	vetoedSim := -1.0
	for i := range candidates {
		c := &candidates[i]
		sim := titleSimilarity(parsed.Title, *c)
		if reason := candidateVeto(*c, parsed, true); reason != "" {
			if sim > vetoedSim {
				res.vetoed, res.vetoReason, vetoedSim = c, reason, sim
			}
			continue
		}
		ranked = append(ranked, scored{c, scoreCandidate(*c, parsed), sim})
	}
	if len(ranked) == 0 {
		return res
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].titleSim > ranked[j].titleSim
	})
	res.best, res.score, res.titleSim = ranked[0].cand, ranked[0].score, ranked[0].titleSim
	for _, r := range ranked[1:] {
		if r.cand.ID == res.best.ID && r.cand.MediaType == res.best.MediaType {
			continue // duplicate of the winner, not an alternative
		}
		res.runnerUp = r.cand
		res.ambiguous = r.score >= threshold &&
			res.score-r.score <= ambiguityMargin+1e-9 &&
			math.Abs(ranked[0].titleSim-r.titleSim) <= ambiguityMargin+1e-9
		if res.ambiguous && hasCJK(parsed.Title) {
			// Triple validation, country leg: same title/year/
			// type candidates under a CJK title are decided by
			// origin country when exactly one side is CN/TW/HK
			// （黑盒子 CN vs GB namesake). Both or neither stays
			// ambiguous -> unmatched （待处理）, never guessed.
			bestCN := originIsCJK(res.best.OriginCountry)
			runnerCN := originIsCJK(r.cand.OriginCountry)
			if bestCN != runnerCN {
				if runnerCN {
					res.runnerUp, res.best = res.best, r.cand
					res.score, res.titleSim = r.score, r.titleSim
				}
				res.ambiguous = false
			}
		}
		break
	}
	return res
}

func scoreCandidate(c mediaserver.TMDBCandidate, parsed mediaserver.Parsed) float64 {
	if candidateVeto(c, parsed, true) != "" {
		return 0
	}
	titleSim := titleSimilarity(parsed.Title, c)
	yearScore := 0.5
	if parsed.Year > 0 && c.Year > 0 {
		switch diff := parsed.Year - c.Year; {
		case diff == 0:
			yearScore = 1
		case diff == 1 || diff == -1:
			yearScore = 0.5
		default:
			// Only reachable for the TV season-year exception
			// (everything else vetoed above): no year credit,
			// exact title + type must carry it (0.65+0.15).
			yearScore = 0
		}
	}
	hint := ""
	if looksTV(parsed) {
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
// (exact=1, length-ratio-scaled containment, LCS ratio; golden
// corpus pins it).
func titleSimilarity(parsedTitle string, c mediaserver.TMDBCandidate) float64 {
	return titlesim.RecognizeSimilarity(parsedTitle, c.Title, c.OriginalTitle)
}

// directTitleSimilarity is titleSimilarity for validating a
// {tmdb-…} hint, additionally trying the parsed title's
// leading CJK run so a bilingual release title ("遮天
// Shrounding The Heavens") validates against 《遮天》. The
// first-field variant used for local lookup is deliberately
// excluded: a lone "The" must not validate a hint.
func directTitleSimilarity(parsedTitle string, c mediaserver.TMDBCandidate) float64 {
	best := titleSimilarity(parsedTitle, c)
	if run := leadingCJKRun(parsedTitle); run != "" && run != parsedTitle {
		if sim := titleSimilarity(run, c); sim > best {
			best = sim
		}
	}
	return best
}

func hasCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

// originIsCJK reports whether an origin-country list is
// CN/TW/HK (country leg of triple validation).
func originIsCJK(countries []string) bool {
	for _, c := range countries {
		if c == "CN" || c == "TW" || c == "HK" {
			return true
		}
	}
	return false
}

// leadingCJKRun returns the title's leading CJK run when it is
// at least 2 runes, else "".
func leadingCJKRun(title string) string {
	runes := []rune(title)
	end := 0
	for end < len(runes) && runes[end] >= 0x4e00 && runes[end] <= 0x9fff {
		end++
	}
	if end >= 2 {
		return string(runes[:end])
	}
	return ""
}

// titleNeedsParent reports whether the filename title cannot
// identify the work: empty, or — for episode/season files only —
// purely numeric (a bare year like "2026" from
// "2026.S01E03.第3集…"). Numeric movie titles ("1917") are real
// titles and never trigger the parent fallback.
func titleNeedsParent(parsed mediaserver.Parsed) bool {
	title := strings.TrimSpace(parsed.Title)
	if title == "" {
		return true
	}
	if !looksTV(parsed) {
		return false
	}
	for _, r := range title {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// bareNumberStem returns n for a purely numeric filename stem
// of 1-3 digits ("02.mkv" -> 2), else 0. Four-digit stems are
// years / numeric movie titles ("1917.mkv") and stay searchable.
func bareNumberStem(name string) int {
	stem := strings.TrimSuffix(path.Base(name), path.Ext(name))
	if len(stem) == 0 || len(stem) > 3 {
		return 0
	}
	for _, r := range stem {
		if r < '0' || r > '9' {
			return 0
		}
	}
	n, err := strconv.Atoi(stem)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// bareNumberSiblings counts distinct bare-number files in the
// directory including self. >=2 means an episode pack — also
// for 跳号 packs (01,03,05… / 02,05…) where a consecutive-run
// count saw only isolated numbers and let each search TMDB as
// a movie title (A5). A lone "02.mkv" stays searchable (the
// duration/size veto still guards it).
func bareNumberSiblings(name string, siblings []string) int {
	self := bareNumberStem(name)
	if self <= 0 {
		return 0
	}
	nums := map[int]bool{self: true}
	for _, s := range siblings {
		if n := bareNumberStem(s); n > 0 {
			nums[n] = true
		}
	}
	return len(nums)
}

// genericParentDirs are staging/category folders that must never
// become a search title when a file sits directly inside them.
var genericParentDirs = map[string]bool{
	"sylink": true, "最近接收": true, "来自：分享": true,
	"来自：离线": true, "来自:分享": true, "来自:离线": true,
	"media": true, "媒体": true, "电影": true, "电视剧": true,
	"动漫": true, "国漫": true, "综艺": true, "纪录片": true,
	"cloudnas": true, "115open": true, "guangya": true,
	"season": true, ".": true, "/": true,
}

// usableParentTitle reports whether a parent-folder title may
// stand in for a missing filename title.
func usableParentTitle(title string) bool {
	title = strings.TrimSpace(title)
	if title == "" || genericParentDirs[strings.ToLower(title)] {
		return false
	}
	// A purely numeric parent is no better than the filename.
	for _, r := range title {
		if r < '0' || r > '9' {
			return true
		}
	}
	return false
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
	add(leadingCJKRun(title))
	if fields := strings.Fields(title); len(fields) > 1 {
		add(fields[0])
	}
	return out
}

// RecognizeFixed resolves a file under a fixed-mapping task
// (schema v29): the work is pinned by the operator, so only the
// season/episode numbers are parsed from the path — a pure
// numeric filename ("24.mp4") is the episode, a "-S01" parent
// dir or the task's fixed season gives the season. The garbled
// source name never reaches TMDB search or the AI fallback, so
// it cannot be mis-scraped onto another work. A TV file with no
// parseable episode stays unmatched (never guessed as E01).
func (r *Recognizer) RecognizeFixed(ctx context.Context, sourcePath string,
	tmdbID int64, mediaType string, fixedSeason int) Outcome {
	slash := strings.ReplaceAll(sourcePath, "\\", "/")
	name := path.Base(slash)
	parsed := mediaserver.ParseName(name)
	season, episode := parsed.Season, parsed.Episode
	if episode <= 0 {
		stem := strings.TrimSuffix(name, path.Ext(name))
		if n, err := strconv.Atoi(strings.TrimSpace(stem)); err == nil && n > 0 {
			episode = n
		}
	}
	if season <= 0 {
		// Parent dir season marker: "…-S01", "Season 1", "第1季".
		if n := mediaserver.SeasonDirNo(path.Base(path.Dir(slash))); n >= 0 {
			season = n
		} else if m := reFixedSeasonSuffix.FindStringSubmatch(path.Base(path.Dir(slash))); m != nil {
			season, _ = strconv.Atoi(m[1])
		}
	}
	if season <= 0 {
		season = fixedSeason
	}
	if season <= 0 {
		season = 1
	}
	out := Outcome{Parsed: parsed}
	finish := func(match *archive.Match, conf float64, note string) Outcome {
		out.Confidence = conf
		out.Recognition = archive.Recognition{Match: match, Note: note}
		if match != nil && match.MediaType == "tv" {
			s, e := season, episode
			out.Recognition.Season = &s
			out.Recognition.Episode = &e
		}
		return out
	}
	if mediaType != "tv" && mediaType != "movie" {
		mediaType = "tv"
		if episode <= 0 {
			mediaType = "movie"
		}
	}
	if mediaType == "tv" && episode <= 0 {
		return finish(nil, 0, "固定映射任务：文件名无法解析集号，未归档（不猜测集号）")
	}
	if r.tmdb == nil {
		out := finish(nil, 0, "TMDB API key 未配置，无法识别（配置后自动重试）")
		out.Recognition.Transient = true
		out.Recognition.TransientNoCap = true
		return out
	}
	cand, err := r.tmdb.CandidateDetails(ctx, mediaType, tmdbID)
	if err != nil || cand == nil {
		out := finish(nil, 0, fmt.Sprintf(
			"固定映射 tmdb-%d（%s）详情获取失败，未归档（待重试）", tmdbID, mediaType))
		if err != nil {
			out.Recognition.Transient = true
		}
		return out
	}
	return finish(matchOf(*cand), 1.0, fmt.Sprintf(
		"固定映射直达《%s》{tmdb-%d}（目录名不可读，人工确认）", cand.Title, tmdbID))
}

var reFixedSeasonSuffix = regexp.MustCompile(`(?i)[-_. ]S(\d{1,2})$`)
