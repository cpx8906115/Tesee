package drives

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/episodemark"
)

// Episode selection (P0 A4): pure annotation of a share tree
// against a subscription's missing/have episodes, plus the auto
// plan. No I/O — unit-testable and shared by the preview API and
// the auto transfer path so both judge identically.
//
// States: missing （缺集， auto-selected at root level) / have
// （已有） / unknown （集号不明） / subtitle （字幕， selected when
// its episode is missing) / other （非视频文件） / dir.

const (
	ShareStateMissing  = "missing"
	ShareStateHave     = "have"
	ShareStateUnknown  = "unknown"
	ShareStateSubtitle = "subtitle"
	ShareStateOther    = "other"
	ShareStateDir      = "dir"
)

var (
	videoExts = map[string]bool{
		".mkv": true, ".mp4": true, ".avi": true, ".ts": true,
		".m2ts": true, ".mov": true, ".wmv": true, ".flv": true,
		".webm": true, ".rmvb": true, ".rm": true, ".mpg": true,
		".mpeg": true, ".iso": true,
	}
	subtitleExts = map[string]bool{
		".srt": true, ".ass": true, ".ssa": true, ".vtt": true,
		".sub": true, ".sup": true, ".idx": true, ".smi": true,
	}
	// Bare episode numbers in pack filenames: "[01]", "- 01 ",
	// "第01话", "EP01" (EP handled by EpSingleLoose), " 01.mkv".
	// Deliberately conservative: a 4-digit year/resolution must
	// never read as an episode.
	bareBracketEp = regexp.MustCompile(`[\[【(（]\s*(\d{1,3})\s*[\]】)）]`)
	bareDashEp    = regexp.MustCompile(`(?:^|[\s_\-])(\d{1,3})(?:\s*(?:话|集|期))?(?:[\s_\-.\]]|$)`)
	cnEpHua       = regexp.MustCompile(`第\s*(\d{1,3})\s*[话期]`)
)

// ParseShareEpisode extracts (season, episodes) from a share
// filename. episodes has >1 entries for a range file
// (S01E01-E12). Empty means unknown.
func ParseShareEpisode(name string) (int, []int) {
	base := name
	if ext := path.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	if m := episodemark.SeasonEpisodeRange.FindStringSubmatch(base); m != nil {
		from, to := atoiSafe(m[2]), atoiSafe(m[3])
		if from > 0 && to >= from && to-from < 500 {
			eps := make([]int, 0, to-from+1)
			for ep := from; ep <= to; ep++ {
				eps = append(eps, ep)
			}
			return atoiSafe(m[1]), eps
		}
	}
	if m := episodemark.CNRange.FindStringSubmatch(base); m != nil {
		from, to := atoiSafe(m[1]), atoiSafe(m[2])
		if from > 0 && to >= from && to-from < 500 {
			eps := make([]int, 0, to-from+1)
			for ep := from; ep <= to; ep++ {
				eps = append(eps, ep)
			}
			return 0, eps
		}
	}
	if m := episodemark.SeasonEpisode.FindStringSubmatch(base); m != nil {
		return atoiSafe(m[1]), []int{atoiSafe(m[2])}
	}
	if m := episodemark.CNSingle.FindStringSubmatch(base); m != nil {
		return 0, []int{atoiSafe(m[1])}
	}
	if m := cnEpHua.FindStringSubmatch(base); m != nil {
		return 0, []int{atoiSafe(m[1])}
	}
	if loc := episodemark.EpSingleLoose.FindStringSubmatchIndex(base); loc != nil &&
		episodemark.MarkerBoundary(base, loc[0], loc[1]) {
		return 0, []int{atoiSafe(base[loc[2]:loc[3]])}
	}
	if m := bareBracketEp.FindStringSubmatch(base); m != nil {
		if ep := atoiSafe(m[1]); ep > 0 {
			return 0, []int{ep}
		}
	}
	// Bare number: only when the name carries no year-like or
	// resolution token that would make the number ambiguous,
	// and the number is not a plausible year/resolution.
	if m := bareDashEp.FindStringSubmatch(base); m != nil {
		if ep := atoiSafe(m[1]); ep > 0 && ep < 1000 {
			return 0, []int{ep}
		}
	}
	return 0, nil
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// IsVideoName / IsSubtitleName classify by extension.
func IsVideoName(name string) bool {
	return videoExts[strings.ToLower(path.Ext(name))]
}

func IsSubtitleName(name string) bool {
	return subtitleExts[strings.ToLower(path.Ext(name))]
}

// AnnotateShareTree fills Episode/Episodes/State/Selected on
// every node. season>0: files explicitly marked with another
// season are "other" (never auto-selected for this season).
// missing/have are episode numbers of the followed season;
// missing=nil (unknown total) annotates everything unknown.
func AnnotateShareTree(tree *ShareTree, season int, missing, have []int) {
	if tree == nil {
		return
	}
	miss := map[int]bool{}
	for _, ep := range missing {
		miss[ep] = true
	}
	haveSet := map[int]bool{}
	for _, ep := range have {
		haveSet[ep] = true
	}
	var walk func(nodes []*ShareNode)
	walk = func(nodes []*ShareNode) {
		for _, n := range nodes {
			if n.IsDir {
				n.State = ShareStateDir
				walk(n.Children)
				continue
			}
			n.IsSubtitle = IsSubtitleName(n.Name)
			fileSeason, eps := ParseShareEpisode(n.Name)
			if len(eps) == 1 {
				n.Episode = eps[0]
			}
			if len(eps) > 1 {
				n.Episodes = eps
			}
			otherSeason := season > 0 && fileSeason > 0 && fileSeason != season
			anyMissing, allHave := false, len(eps) > 0
			for _, ep := range eps {
				if miss[ep] {
					anyMissing = true
				}
				if !haveSet[ep] {
					allHave = false
				}
			}
			switch {
			case otherSeason:
				n.State = ShareStateOther
			case n.IsSubtitle:
				n.State = ShareStateSubtitle
				// Root subtitles for a missing episode ride
				// along; nested ones stay manual (auto plan
				// is flat-only).
				n.Selected = anyMissing && n.Depth == 0
			case !IsVideoName(n.Name):
				n.State = ShareStateOther
			case len(eps) == 0 || missing == nil:
				n.State = ShareStateUnknown
			case anyMissing:
				n.State = ShareStateMissing
				n.Selected = n.Depth == 0
			case allHave:
				n.State = ShareStateHave
			default:
				// Parsed episode neither missing nor have
				// (outside the followed range / unaired).
				n.State = ShareStateOther
			}
		}
	}
	walk(tree.Root)
}

// ShareAutoPlan is the automatic transfer decision for one pack.
type ShareAutoPlan struct {
	// Mode: selected （只转缺集）| whole_pack （整包回退）|
	// nothing （分享内无缺集，不转）
	Mode        string   `json:"mode"`
	SelectedIDs []string `json:"selected_ids,omitempty"`
	// CoveredEpisodes: missing episodes the selection covers.
	CoveredEpisodes []int `json:"covered_episodes,omitempty"`
	// Note is the explicit Chinese explanation, always set for
	// whole_pack/nothing so the fallback is never silent.
	Note string `json:"note,omitempty"`
}

// PlanAutoSelection decides selected-vs-whole-pack from an
// annotated tree. Flat-only: nested selected transfer is not
// live-verified upstream, so when any missing episode is only
// reachable nested (or behind an unparseable filename), the
// plan falls back to the whole pack and says why. When the
// share provably contains no missing episode (every video is
// have/other-season), nothing transfers.
func PlanAutoSelection(tree *ShareTree, missing []int) ShareAutoPlan {
	if tree == nil || len(missing) == 0 {
		return ShareAutoPlan{Mode: "nothing", Note: "无缺集，未转存"}
	}
	if tree.Truncated {
		return ShareAutoPlan{Mode: "whole_pack",
			Note: "分享目录过大预览被截断，无法确认选集，整包转存"}
	}
	miss := map[int]bool{}
	for _, ep := range missing {
		miss[ep] = true
	}
	covered := map[int]bool{}
	var selected []string
	nestedMissing, unknownVideo := false, false
	anyMissingAnywhere := false
	for _, n := range tree.FlatFiles() {
		eps := n.Episodes
		if n.Episode > 0 {
			eps = []int{n.Episode}
		}
		coversMissing := false
		for _, ep := range eps {
			if miss[ep] {
				coversMissing = true
			}
		}
		if coversMissing && IsVideoName(n.Name) {
			anyMissingAnywhere = true
		}
		switch {
		case n.Selected:
			selected = append(selected, n.ID)
			if IsVideoName(n.Name) {
				for _, ep := range eps {
					if miss[ep] {
						covered[ep] = true
					}
				}
			}
		case n.State == ShareStateMissing && n.Depth > 0:
			nestedMissing = true
		case n.State == ShareStateUnknown && IsVideoName(n.Name):
			unknownVideo = true
		}
	}
	var uncovered []int
	for _, ep := range missing {
		if !covered[ep] {
			uncovered = append(uncovered, ep)
		}
	}
	sort.Ints(uncovered)
	if len(uncovered) == 0 && len(selected) > 0 {
		cov := make([]int, 0, len(covered))
		for ep := range covered {
			cov = append(cov, ep)
		}
		sort.Ints(cov)
		return ShareAutoPlan{Mode: "selected", SelectedIDs: selected,
			CoveredEpisodes: cov,
			Note:            "只转缺集（平铺选集），已有集不重复转存"}
	}
	if !anyMissingAnywhere && !unknownVideo {
		return ShareAutoPlan{Mode: "nothing",
			Note: "分享内没有缺集文件（均为已有集/其他季），未转存"}
	}
	reason := "缺集未在分享根目录平铺找到"
	if nestedMissing {
		reason = "缺集在嵌套目录内（嵌套选集未实测）"
	} else if unknownVideo {
		reason = "分享内有集号不明的文件，无法确认选集"
	}
	return ShareAutoPlan{Mode: "whole_pack",
		Note: reason + "，整包转存回退"}
}
