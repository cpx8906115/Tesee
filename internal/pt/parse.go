package pt

import (
	"html"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// NexusPHP list-page parsing, ported from Tesee app/pt/nexus.py.
// Pure functions: same HTML in, same torrents out, no I/O. Sites
// mangle the standard torrents.php table in small ways, so parsing
// is tolerant — missing fields take zero values, never errors.

var (
	sizeRe      = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(TB|GB|MB|KB|B)\b`)
	datetimeRe  = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2}(?::\d{2})?)`)
	detailsRe   = regexp.MustCompile(`details\.php\?id=(\d+)`)
	tagRe       = regexp.MustCompile(`<[^>]+>`)
	scriptRe    = regexp.MustCompile(`(?is)<script\b.*?</script>`)
	svgRe       = regexp.MustCompile(`(?is)<svg\b.*?</svg>`)
	svgOpenRe   = regexp.MustCompile(`(?is)<svg\b.*$`)
	pathTagRe   = regexp.MustCompile(`(?i)<path\b[^>]*`)
	danglingRe  = regexp.MustCompile(`<[a-zA-Z][^>]*$`)
	rowSplitRe  = regexp.MustCompile(`(?i)<tr[\s>]`)
	cellRe      = regexp.MustCompile(`(?is)<td[^>]*>(.*?)</td>`)
	firstIntRe  = regexp.MustCompile(`\d[\d,]*`)
	tooltipRe   = regexp.MustCompile(`(?is)['’][^'’]*['’],\s*(?:true|false)\b.*$`)
	trailRe     = regexp.MustCompile(`(?is)['’],\s*['’]trail['’].*$`)
	titleAttrRe = regexp.MustCompile(`title="([^"]+)"`)
	seedersRe   = regexp.MustCompile(`(?is)seeders\.php\?id=\d+[^>]*>\s*([\d,]+)`)
	leechersRe  = regexp.MustCompile(`(?is)(?:leechers|downloaders)\.php\?id=\d+[^>]*>\s*([\d,]+)`)
	remainRe    = regexp.MustCompile(`剩余(?:时间)?\s*[:：]?\s*([0-9][0-9\s天时分秒:：]{0,23})`)
	discountRe  = regexp.MustCompile(`(?i)(\d{1,3})\s*%\s*(?:off|优惠|折扣)?`)
)

var sizeUnits = map[string]int64{
	"TB": 1024 * 1024 * 1024 * 1024,
	"GB": 1024 * 1024 * 1024,
	"MB": 1024 * 1024,
	"KB": 1024,
	"B":  1,
}

// ParseSize extracts the first size ("1.23 GB") from text as bytes.
func ParseSize(text string) int64 {
	m := sizeRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	return int64(n * float64(sizeUnits[strings.ToUpper(m[2])]))
}

// stripTags turns an HTML fragment into plain text. Unescape FIRST,
// then strip tags: sites embed SVG/<font> escaped as &lt;...&gt; in
// title cells, and stripping first would resurrect them as visible
// text (the exact Tesee lesson). Dangling half-tags from truncated
// fragments are removed too.
func stripTags(fragment string) string {
	text := html.UnescapeString(fragment)
	text = scriptRe.ReplaceAllString(text, " ")
	text = svgRe.ReplaceAllString(text, " ")
	text = svgOpenRe.ReplaceAllString(text, " ")
	text = pathTagRe.ReplaceAllString(text, " ")
	text = tagRe.ReplaceAllString(text, " ")
	text = danglingRe.ReplaceAllString(text, " ")
	text = html.UnescapeString(text)
	text = pathTagRe.ReplaceAllString(text, " ")
	// Leftover JS tooltip argument fragments ('trail', false, …).
	text = tooltipRe.ReplaceAllString(text, " ")
	text = trailRe.ReplaceAllString(text, " ")
	text = strings.ReplaceAll(text, "\u00a0", " ")
	return strings.TrimRight(strings.Join(strings.Fields(text), " "), "',’ ")
}

func cellTexts(rowHTML string) []string {
	cells := cellRe.FindAllStringSubmatch(rowHTML, -1)
	out := make([]string, 0, len(cells))
	for _, c := range cells {
		out = append(out, stripTags(c[1]))
	}
	return out
}

func firstInt(text string) (int, bool) {
	m := firstIntRe.FindString(text)
	if m == "" {
		return 0, false
	}
	n, err := strconv.Atoi(strings.ReplaceAll(m, ",", ""))
	return n, err == nil
}

var freeMarkers = []string{
	"pro_free", "freeleech", "free_leech", "profree",
	`alt="free"`, "alt='free'", "免费",
}
var twoXFreeMarkers = []string{"2xfree", "2x free", "twoupfree", "2x免费"}

// freeKind classifies a row's promotion: "2xfree", "free" or "".
func freeKind(rowHTML string) string {
	low := strings.ToLower(rowHTML)
	for _, marker := range twoXFreeMarkers {
		if strings.Contains(low, marker) {
			return "2xfree"
		}
	}
	for _, marker := range freeMarkers {
		if strings.Contains(low, marker) {
			return "free"
		}
	}
	return ""
}

// promoText is the human promotion label （免费/2x免费/折扣）.
func promoText(rowHTML, kind string) string {
	switch kind {
	case "2xfree":
		return "2x免费"
	case "free":
		return "免费"
	}
	low := strings.ToLower(rowHTML)
	if m := discountRe.FindStringSubmatch(rowHTML); m != nil &&
		(strings.Contains(low, "pro_") || strings.Contains(rowHTML, "优惠") || strings.Contains(rowHTML, "折扣")) {
		return m[1] + "% 优惠"
	}
	return ""
}

func joinURL(base, path string) string {
	if base == "" {
		return path
	}
	return strings.TrimRight(base, "/") + "/" + path
}

// ParseTorrentList parses a torrents.php list page into torrents.
// baseURL (site root) absolutizes detail/download URLs; pass "" to
// keep them relative. Rows without a details link, a title, or both
// a download link and a size column are skipped (sidebar/header
// noise), and duplicate ids keep the first occurrence.
func ParseTorrentList(pageHTML, baseURL string) []Torrent {
	base := NormalizeBaseURL(baseURL)
	rows := rowSplitRe.Split(pageHTML, -1)
	out := []Torrent{}
	seen := map[string]bool{}
	for _, row := range rows {
		m := detailsRe.FindStringSubmatch(row)
		if m == nil {
			continue
		}
		tid := m[1]
		if seen[tid] {
			continue
		}
		// Title: details-link text, preferring the title attribute
		// when longer (NexusPHP truncates the visible title).
		title := ""
		linkRe := regexp.MustCompile(`(?is)<a[^>]*href="[^"]*details\.php\?id=` + tid + `[^"]*"[^>]*>(.*?)</a>`)
		linkLoc := linkRe.FindStringSubmatchIndex(row)
		var linkEnd int
		if linkLoc != nil {
			title = stripTags(row[linkLoc[2]:linkLoc[3]])
			linkEnd = linkLoc[1]
			if attr := titleAttrRe.FindStringSubmatch(row[linkLoc[0]:linkLoc[1]]); attr != nil {
				if t := strings.TrimSpace(html.UnescapeString(attr[1])); len([]rune(t)) > len([]rune(title)) {
					title = t
				}
			}
		}
		if title == "" {
			continue
		}
		if !strings.Contains(strings.ToLower(row), "download.php") && !sizeRe.MatchString(row) {
			continue
		}
		seen[tid] = true

		cells := cellTexts(row)
		var sizeBytes int64
		sizeText := ""
		sizeIdx := -1
		for i, cell := range cells {
			if sb := ParseSize(cell); sb > 0 {
				sizeBytes, sizeText, sizeIdx = sb, cell, i
				break
			}
		}
		seeders, leechers, completed := 0, 0, 0
		if sizeIdx >= 0 {
			// NexusPHP column order after size: seeders, leechers,
			// completed, uploader — take the first three numeric
			// cells that are not another size.
			var nums []int
			for _, cell := range cells[sizeIdx+1:] {
				if n, ok := firstInt(cell); ok && !sizeRe.MatchString(cell) {
					nums = append(nums, n)
				}
				if len(nums) >= 3 {
					break
				}
			}
			if len(nums) >= 1 {
				seeders = nums[0]
			}
			if len(nums) >= 2 {
				leechers = nums[1]
			}
			if len(nums) >= 3 {
				completed = nums[2]
			}
		}
		if seeders == 0 {
			if sm := seedersRe.FindStringSubmatch(row); sm != nil {
				seeders, _ = firstInt(sm[1])
			}
		}
		if leechers == 0 {
			if lm := leechersRe.FindStringSubmatch(row); lm != nil {
				leechers, _ = firstInt(lm[1])
			}
		}
		addedAt := ""
		if dm := datetimeRe.FindStringSubmatch(row); dm != nil {
			addedAt = dm[1] + " " + dm[2]
		}
		// Subtitle: plain text after the title link in the same cell
		// (NexusPHP puts it after a <br> there).
		subtitle := ""
		if linkLoc != nil {
			tail := row[linkEnd:]
			if len(tail) > 2000 {
				tail = tail[:2000]
			}
			if idx := strings.Index(strings.ToLower(tail), "</td>"); idx >= 0 {
				tail = tail[:idx]
			}
			subtitle = stripTags(tail)
			if r := []rune(subtitle); len(r) > 120 {
				subtitle = string(r[:120])
			}
		}
		kind := freeKind(row)
		remaining := ""
		if kind != "" {
			if rm := remainRe.FindStringSubmatch(stripTags(row) + " " + html.UnescapeString(row)); rm != nil {
				remaining = strings.TrimSpace(rm[1])
			}
		}
		out = append(out, Torrent{
			ID: tid, Title: title, Subtitle: subtitle,
			SizeBytes: sizeBytes, SizeText: sizeText,
			Seeders: seeders, Leechers: leechers, Completed: completed,
			AddedAt: addedAt, Free: kind != "", FreeKind: kind,
			Promo: promoText(row, kind), FreeRemaining: remaining,
			DetailURL:   joinURL(base, "details.php?id="+tid),
			DownloadURL: joinURL(base, "download.php?id="+tid),
		})
	}
	return out
}

// SortTorrents ranks search results free-first: free (2xfree ahead
// of plain free), then seeders, then size — all descending. Stable,
// so equal rows keep site order. Used per-site and on the merged
// aggregate; the progressive UI re-sorts after each site lands.
func SortTorrents(ts []Torrent) {
	rank := func(t Torrent) int {
		switch t.FreeKind {
		case "2xfree":
			return 2
		case "free":
			return 1
		}
		if t.Free {
			return 1
		}
		return 0
	}
	sort.SliceStable(ts, func(i, j int) bool {
		if rank(ts[i]) != rank(ts[j]) {
			return rank(ts[i]) > rank(ts[j])
		}
		if ts[i].Seeders != ts[j].Seeders {
			return ts[i].Seeders > ts[j].Seeders
		}
		return ts[i].SizeBytes > ts[j].SizeBytes
	})
}

// loggedInPage reports whether a page carries a logged-in marker
// (logout / user-details link), mirroring Tesee's parse_user_info.
func loggedInPage(pageHTML string) bool {
	low := strings.ToLower(pageHTML)
	return strings.Contains(low, "logout.php") || strings.Contains(low, "userdetails.php?id=")
}

func loginPage(pageHTML string) bool {
	low := strings.ToLower(pageHTML)
	return !loggedInPage(pageHTML) &&
		(strings.Contains(low, "login.php") || strings.Contains(low, `name="password"`))
}
