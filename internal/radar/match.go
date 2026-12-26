package radar

// Subscription matching for channel posts (B6, 2026-12-26).
//
// Root cause of the historical zero matches: both followed
// channels' 直达链接 points at re0.me （影巢）, which DetectLinks
// did not recognize, so every post looked link-less and
// processPost returned before matching ever ran. Matching now
// runs regardless of link kind; a re0-only match notifies and
// wakes the subscription (HDHaven/聚影 search then fills the
// gap) but never upserts an executable candidate — 影巢 unlock
// stays removed.
//
// Match evidence, strongest first:
//  1. TMDB id: posts carry "TMDB: <id>" (or [tmdbid-<id>]);
//     equal to the subscription's id = identity confirmed.
//     Both known and different = NOT this work, even when the
//     title text matches （完美世界 2000 vs 2021 same-name trap).
//  2. Title / alias containment after traditional→simplified
//     folding, against the title candidate (either direction)
//     or the full post text. Aliases come from TMDB
//     alternative titles (English/original/regional names),
//     cached in settings; latin aliases must appear as whole
//     consecutive tokens so "Hero" never matches "Heroes".
//
// A match alone never unlocks: candidates still enter the subs
// flow, where missing-episode coverage, vetoes and the unlock
// gates decide.

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/cpx8906115/Tesee/internal/subs"
)

// tradPairs is a compact traditional→simplified fold table for
// characters common in film/TV titles （聊齋→聊斋， 劍俠→剑侠）.
// It is a matching fold only — display and scoring口径 elsewhere
// are untouched. Pairs are (traditional, simplified) runes.
const tradPairs = "龍龙門门劍剑傳传說说話话劇剧場场國国愛爱戀恋夢梦靈灵戰战爭争殺杀滅灭覺觉歸归來来時时間间歲岁風风雲云電电視视聽听聲声樂乐歡欢淚泪驚惊險险島岛鄉乡鎮镇區区縣县麼么這这個个們们為为與与於于還还進进遠远運运動动過过達达選选邊边點点開开關关閉闭問问題题實实現现發发變变應应當当將将專专東东車车馬马鳥鸟魚鱼蟲虫貝贝見见觀观覽览觸触計计訂订記记認认識识證证評评試试誠诚語语誤误誰谁談谈請请諸诸謀谋謝谢謹谨議议護护譽誉讀读讓让讚赞訝讶許许訴诉詢询該该詳详誇夸誌志誕诞誘诱課课調调論论諾诺謂谓謊谎謎谜齋斋俠侠義义氣气勢势強强勝胜敗败榮荣華华貴贵貧贫賤贱賢贤聖圣異异寶宝書书畫画詩诗戲戏詞词彙汇辭辞辯辩憶忆慮虑憂忧悶闷煩烦惱恼憤愤恥耻耀辉燦灿爛烂燈灯燄焰燒烧熱热溫温涼凉凍冻節节慶庆禮礼儀仪禍祸祿禄壽寿財财圓圆滿满離离別别曉晓陰阴陽阳霧雾閃闪震动靜静亂乱寧宁鬥斗傷伤膚肤髮发齒齿腳脚頭头頸颈臉脸額额響响嘯啸調调韻韵簫箫鑼锣鐘钟鈴铃鏡镜槍枪錘锤鎧铠彈弹毀毁絕绝盡尽終终啟启鎖锁鑰钥戶户牆墙樑梁層层樓楼閣阁臺台宮宫園园樹树葉叶莖茎幹干種种嶼屿濱滨灣湾橋桥國国紀纪冊册頁页線线體体狀状態态勁劲剛刚軟软輕轻遲迟晝昼紅红綠绿藍蓝黃黄銀银銅铜鐵铁鋼钢鉛铅錫锡鋁铝鋅锌鑽钻瑪玛"

var tradFold = func() map[rune]rune {
	r := []rune(tradPairs)
	m := make(map[rune]rune, len(r)/2)
	for i := 0; i+1 < len(r); i += 2 {
		m[r[i]] = r[i+1]
	}
	return m
}()

// FoldTrad folds traditional characters to simplified for
// matching. Exported for tests.
func FoldTrad(s string) string {
	if !strings.ContainsAny(s, tradPairs) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if v, ok := tradFold[r]; ok {
			return v
		}
		return r
	}, s)
}

var (
	tmdbIDLineRe = regexp.MustCompile(`(?i)\bTMDB\s*[:：]\s*([0-9]{2,9})\b`)
	tmdbIDTagRe  = regexp.MustCompile(`(?i)tmdbid[-_ ]?([0-9]{2,9})\b`)
	yearParenRe  = regexp.MustCompile(`[\(（]\s*((?:19|20)[0-9]{2})\s*[\)）]`)
)

// ParseTMDBID extracts the post's declared TMDB id
// ("TMDB: 261305" line or [tmdbid-44263] tag); 0 = none.
func ParseTMDBID(text string) int64 {
	for _, re := range []*regexp.Regexp{tmdbIDLineRe, tmdbIDTagRe} {
		if m := re.FindStringSubmatch(text); m != nil {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

// ParsePostYear extracts the (YYYY) year from the title line.
func ParsePostYear(titleCandidate, text string) int {
	for _, s := range []string{titleCandidate, firstLine(text, 120)} {
		if m := yearParenRe.FindStringSubmatch(s); m != nil {
			if y, err := strconv.Atoi(m[1]); err == nil {
				return y
			}
		}
	}
	return 0
}

// MatchResult is one subscription↔post match verdict.
type MatchResult struct {
	Matched bool
	// IdentityConfirmed: TMDB ids equal — scoring may treat
	// the title as exact (vetoes still apply).
	IdentityConfirmed bool
	// Via names the evidence: "tmdb" | "title" | "alias".
	Via string
}

// MatchSubscription decides whether post is the subscribed
// work. aliases are the subscription's TMDB alternative
// titles (may be nil).
func MatchSubscription(sub subs.Subscription, post Post, aliases []string) MatchResult {
	if post.TMDBID > 0 && sub.TmdbID > 0 {
		if post.TMDBID == sub.TmdbID {
			return MatchResult{Matched: true, IdentityConfirmed: true, Via: "tmdb"}
		}
		// Same title, different work: never match on text.
		return MatchResult{}
	}
	// Year veto (text-evidence path only; TMDB-confirmed above
	// already returned): both years known and different = not
	// this work. The candidate scorer hard-vetoes the same
	// mismatch, so matching here would only notify/wake on a
	// same-name different-year post （完美世界 2000 vs 2021
	// without a TMDB line).
	if post.Year > 0 && sub.Year > 0 && post.Year != sub.Year {
		return MatchResult{}
	}
	if titleMatches(sub.Title, post) {
		return MatchResult{Matched: true, Via: "title"}
	}
	for _, alias := range aliases {
		if alias == sub.Title {
			continue
		}
		if titleMatches(alias, post) {
			return MatchResult{Matched: true, Via: "alias"}
		}
	}
	return MatchResult{}
}

// titleMatches is the text-evidence check for one name
// (subscription title or one alias) against a post.
func titleMatches(name string, post Post) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if isLatinName(name) {
		// Whole consecutive tokens only: substring matching on
		// concatenated latin text false-positives ("up" in
		// "group", "hero" in "heroes").
		needle := latinTokens(name)
		if len(needle) == 0 || (len(needle) == 1 && len(needle[0]) < 3) {
			return false
		}
		return containsTokens(latinTokens(post.TitleCandidate), needle) ||
			containsTokens(latinTokens(post.Text), needle)
	}
	needle := FoldTrad(subs.NormalizeTitle(name))
	if len([]rune(needle)) < 2 {
		return false
	}
	titleNorm := FoldTrad(normalizePlain(post.TitleCandidate))
	if strings.Contains(titleNorm, needle) ||
		(titleNorm != "" && len([]rune(titleNorm)) >= 2 &&
			strings.Contains(needle, titleNorm)) {
		return true
	}
	return strings.Contains(FoldTrad(normalizePlain(post.Text)), needle)
}

// normalizePlain keeps letters/digits only (bracket content
// kept, unlike NormalizeTitle's release-name cleaning, so a
// [剧名] bracket layout still contains the title).
func normalizePlain(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isLatinName(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return false
		}
	}
	return true
}

// latinTokens splits into lowercase alphanumeric tokens.
func latinTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func containsTokens(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		ok := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
