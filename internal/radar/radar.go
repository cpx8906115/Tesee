// Package radar is the TG public-channel radar ported from Tesee
// (app/tesee/clients/radar.py + the run_radar_once half of
// engine/subs.py): it scrapes the public preview page
// https://t.me/s/<channel> (no account needed), extracts share /
// resource links from new posts, matches them against following
// subscriptions and feeds them into the subscription candidate
// flow (subs.Engine.UpsertCandidates, source "radar").
//
// Honest degradation is a hard rule here: a channel without a
// public preview (302 back to t.me/<channel>, an empty preview, or
// 404) is reported as unavailable with the reason, skipped for the
// rest of the local day, and logged once — never shown healthy and
// never retried every poll. Transient failures (429/5xx/network)
// do not advance the per-channel last_id, so no post is skipped.
package radar

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// Fetch failure classes. ErrNoPreview / ErrNotFound are permanent
// for the channel (until the operator points at a channel with a
// public preview); the rest are transient.
var (
	ErrNoPreview = errors.New("频道无公开预览")
	ErrNotFound  = errors.New("频道不存在")
	ErrThrottled = errors.New("抓取被限流")
	ErrFetch     = errors.New("抓取失败")
)

// IsUnavailable reports whether err means the channel cannot be
// scraped at all (no public preview / does not exist), as opposed
// to a transient fetch failure worth retrying next poll.
func IsUnavailable(err error) bool {
	return errors.Is(err, ErrNoPreview) || errors.Is(err, ErrNotFound)
}

// Post is one channel post from the preview page.
type Post struct {
	Channel        string
	PostID         int64
	Text           string
	Links          []tgbot.Link
	Date           string // RFC3339 from <time datetime>, "" if absent
	TitleCandidate string
	Edited         bool
	// TMDBID is the post's declared TMDB id ("TMDB: <id>" line
	// or [tmdbid-<id>] tag), 0 when absent. Both followed
	// channels print it; it is the strongest match evidence.
	TMDBID int64
	// Year is the (YYYY) year on the title line, 0 when absent.
	Year int
}

// URL is the canonical post URL.
func (p Post) URL() string {
	return fmt.Sprintf("https://t.me/%s/%d", p.Channel, p.PostID)
}

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Client fetches preview pages. BaseURL/HTTP are injectable for
// tests (httptest); production uses https://t.me.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func (c *Client) base() string {
	if c != nil && c.BaseURL != "" {
		return strings.TrimSuffix(c.BaseURL, "/")
	}
	return "https://t.me"
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return httpx.NewClient(15 * time.Second)
}

// NormalizeChannel strips @, whitespace and any t.me URL dressing
// down to the bare channel name; "" means unusable.
func NormalizeChannel(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "t.me/s/")
	s = strings.TrimPrefix(s, "t.me/")
	s = strings.TrimPrefix(s, "@")
	if i := strings.IndexAny(s, "/?# "); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

var channelNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{3,64}$`)

// ValidChannel reports whether name looks like a TG channel name.
func ValidChannel(name string) bool { return channelNameRe.MatchString(name) }

// FetchPage returns one preview page (oldest first, as served).
// before > 0 pages towards older posts (?before=<id>).
func (c *Client) FetchPage(ctx context.Context, channel string, before int64) ([]Post, error) {
	channel = NormalizeChannel(channel)
	u := c.base() + "/s/" + url.PathEscape(channel)
	if before > 0 {
		u += "?before=" + strconv.FormatInt(before, 10)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrFetch, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w（HTTP 429）", ErrThrottled)
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w（HTTP 404）", ErrNotFound)
	case resp.StatusCode >= 400:
		// 403 etc. are treated as transient: only no-preview/404
		// may mark a channel dead for the day (Tesee parity).
		return nil, fmt.Errorf("%w（HTTP %d）", ErrFetch, resp.StatusCode)
	}
	// A redirect away from /s/<channel> (to t.me/<channel>) is how
	// t.me says "this channel has no public preview".
	if final := resp.Request.URL.Path; !strings.HasPrefix(final, "/s/"+channel) {
		return nil, fmt.Errorf("%w（t.me 未提供 /s/ 预览页）", ErrNoPreview)
	}
	posts := ParseChannelHTML(string(body), channel)
	if len(posts) == 0 {
		return nil, fmt.Errorf("%w（预览页无帖子）", ErrNoPreview)
	}
	return posts, nil
}

// fetchNewMaxPages bounds paging back towards lastID. 20 pages
// (~400 posts) covers a busy channel between polls; beyond
// that FetchNew reports connected=false instead of silently
// skipping the unseen stretch (2026-12-18 audit P2-4: the old
// 5-page cap still advanced the watermark to maxID, losing
// every post between lastID and the oldest fetched page).
const fetchNewMaxPages = 20

// FetchNew returns posts with id > lastID (ascending), the max
// id seen, and whether the fetched range connects back to
// lastID (a page reached id <= lastID, or the channel start).
// First run (lastID == 0) takes only the newest page — no
// history backfill — and is trivially connected. When
// connected is false the caller must NOT advance its watermark
// to maxID: posts between lastID and the oldest fetched post
// are still unseen. On error nothing is returned and the
// caller must not advance state.
func (c *Client) FetchNew(ctx context.Context, channel string, lastID int64) ([]Post, int64, bool, error) {
	page, err := c.FetchPage(ctx, channel, 0)
	if err != nil {
		return nil, lastID, false, err
	}
	maxID := lastID
	collected := map[int64]Post{}
	minID := int64(0)
	for _, p := range page {
		collected[p.PostID] = p
		if p.PostID > maxID {
			maxID = p.PostID
		}
		if minID == 0 || p.PostID < minID {
			minID = p.PostID
		}
	}
	if lastID == 0 {
		return sortedPosts(collected, 0), maxID, true, nil
	}
	for pages := 1; minID > lastID && pages < fetchNewMaxPages; pages++ {
		older, err := c.FetchPage(ctx, channel, minID)
		if err != nil {
			if errors.Is(err, ErrNoPreview) {
				// First page worked but paging older hit
				// an empty preview: channel start reached,
				// the gap is deleted posts, not unseen ones.
				return sortedPosts(collected, lastID), maxID, true, nil
			}
			return nil, lastID, false, err
		}
		if len(older) == 0 {
			break
		}
		newMin := minID
		for _, p := range older {
			if _, dup := collected[p.PostID]; !dup {
				collected[p.PostID] = p
			}
			if p.PostID < newMin {
				newMin = p.PostID
			}
		}
		if newMin >= minID { // server did not advance; stop
			break
		}
		minID = newMin
	}
	return sortedPosts(collected, lastID), maxID, minID <= lastID, nil
}

func sortedPosts(m map[int64]Post, after int64) []Post {
	out := make([]Post, 0, len(m))
	for id, p := range m {
		if id > after {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PostID < out[j].PostID })
	return out
}

// --- HTML parsing -------------------------------------------------------------
//
// A small tag scanner mirroring the Python HTMLParser port: track
// the open-element stack (tag + classes); a
// div.tgme_widget_message[data-post] opens a post; text inside
// .tgme_widget_message_text is the body (<br> = newline); hrefs and
// the .tgme_widget_message_date time[datetime] are captured.

type elem struct {
	tag     string
	classes map[string]bool
}

var (
	tagRe  = regexp.MustCompile(`(?s)<!--.*?-->|<[^>]+>|[^<]+`)
	attrRe = regexp.MustCompile(`([A-Za-z_:][-A-Za-z0-9_:.]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+)))?`)
)

var voidTags = map[string]bool{
	"br": true, "img": true, "input": true, "hr": true,
	"meta": true, "link": true, "source": true, "wbr": true,
}

type postBuilder struct {
	id       int64
	text     strings.Builder
	hrefs    []string
	date     string
	metaText strings.Builder
	depth    int // stack depth when the post div opened
}

// ParseChannelHTML parses a t.me/s preview page into posts, in
// page order (oldest first). Exported for tests.
func ParseChannelHTML(body, channel string) []Post {
	var posts []Post
	var stack []elem
	var cur *postBuilder

	inClass := func(cls string) bool {
		for _, e := range stack {
			if e.classes[cls] {
				return true
			}
		}
		return false
	}
	finish := func() {
		if cur == nil {
			return
		}
		b := cur
		cur = nil
		if b.id <= 0 {
			return
		}
		text := strings.TrimSpace(multiNLRe.ReplaceAllString(b.text.String(), "\n\n"))
		post := Post{
			Channel: channel, PostID: b.id, Text: text, Date: b.date,
			TitleCandidate: TitleCandidate(text),
			Edited:         strings.Contains(strings.ToLower(b.metaText.String()), "edited"),
			TMDBID:         ParseTMDBID(text),
		}
		post.Year = ParsePostYear(post.TitleCandidate, text)
		post.Links = postLinks(text, b.hrefs)
		posts = append(posts, post)
	}

	for _, tok := range tagRe.FindAllString(body, -1) {
		if !strings.HasPrefix(tok, "<") {
			if cur == nil {
				continue
			}
			data := html.UnescapeString(tok)
			if inClass("tgme_widget_message_text") {
				cur.text.WriteString(data)
			}
			if inClass("tgme_widget_message_meta") ||
				inClass("tgme_widget_message_footer") ||
				inClass("tgme_widget_message_date") {
				cur.metaText.WriteString(data)
			}
			continue
		}
		if strings.HasPrefix(tok, "<!--") || strings.HasPrefix(tok, "<!") ||
			strings.HasPrefix(tok, "<?") {
			continue
		}
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(tok, "<"), ">"))
		if inner == "" {
			continue
		}
		if strings.HasPrefix(inner, "/") { // end tag
			name := strings.ToLower(strings.Fields(inner[1:])[0])
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].tag == name {
					stack = stack[:i]
					break
				}
			}
			if cur != nil && len(stack) < cur.depth {
				finish()
			}
			continue
		}
		selfClose := strings.HasSuffix(inner, "/")
		inner = strings.TrimSpace(strings.TrimSuffix(inner, "/"))
		name := strings.ToLower(strings.Fields(inner)[0])
		attrs := parseAttrs(inner[len(strings.Fields(inner)[0]):])
		classes := map[string]bool{}
		for _, c := range strings.Fields(attrs["class"]) {
			classes[c] = true
		}
		if name == "br" {
			if cur != nil && inClass("tgme_widget_message_text") {
				cur.text.WriteString("\n")
			}
			continue
		}
		if voidTags[name] || selfClose {
			continue
		}
		stack = append(stack, elem{tag: name, classes: classes})
		if name == "div" && classes["tgme_widget_message"] && attrs["data-post"] != "" {
			finish() // tolerate an unclosed previous post
			ref := attrs["data-post"]
			id, _ := strconv.ParseInt(ref[strings.LastIndex(ref, "/")+1:], 10, 64)
			cur = &postBuilder{id: id, depth: len(stack)}
			continue
		}
		if cur == nil {
			continue
		}
		if name == "a" && attrs["href"] != "" {
			cur.hrefs = append(cur.hrefs, html.UnescapeString(attrs["href"]))
		}
		if name == "time" && cur.date == "" && attrs["datetime"] != "" &&
			inClass("tgme_widget_message_date") {
			cur.date = attrs["datetime"]
		}
	}
	finish()
	return posts
}

func parseAttrs(s string) map[string]string {
	out := map[string]string{}
	for _, m := range attrRe.FindAllStringSubmatch(s, -1) {
		v := m[2]
		if v == "" {
			v = m[3]
		}
		if v == "" {
			v = m[4]
		}
		out[strings.ToLower(m[1])] = v
	}
	return out
}

var multiNLRe = regexp.MustCompile(`\n{3,}`)

// postLinks merges links found in the visible text with links only
// present as hrefs (anchor text is often just 点击下载）, deduped by
// kind+id/url — same recognition as the TG bot / manual transfer.
func postLinks(text string, hrefs []string) []tgbot.Link {
	links := tgbot.DetectLinks(text)
	seen := map[string]bool{}
	for _, l := range links {
		seen[l.Kind+"|"+l.ID+"|"+l.URL] = true
	}
	for _, href := range hrefs {
		for _, l := range tgbot.DetectLinks(href) {
			key := l.Kind + "|" + l.ID + "|" + l.URL
			if seen[key] {
				continue
			}
			seen[key] = true
			// 提取码 usually sits in the post text, not the href.
			if l.Code == "" {
				if m := codeTextRe.FindStringSubmatch(text); m != nil {
					l.Code = m[1]
				}
			}
			links = append(links, l)
		}
	}
	return links
}

var codeTextRe = regexp.MustCompile(`(?i)(?:访问码|提取码|密码|code)\s*[:：]?\s*([A-Za-z0-9]{4,8})`)

// --- title candidate ----------------------------------------------------------

var metaSegRes = []*regexp.Regexp{
	regexp.MustCompile(`^(19|20)\d{2}$`),
	regexp.MustCompile(`(?i)^(480|720|1080|2160)p$`),
	regexp.MustCompile(`(?i)^4k$`),
	regexp.MustCompile(`(?i)^\d+(\.\d+)?\s*(g|gb|m|mb)$`),
	regexp.MustCompile(`集|更新|全集|完结`),
	regexp.MustCompile(`(?i)^(mp4|mkv|avi|web-?dl|bluray|hdr|dv)$`),
	regexp.MustCompile(`中字|国语|粤语|台标|水印|字幕|配音|原盘`),
}

var (
	bracketSegRe  = regexp.MustCompile(`\[([^\]]+)\]`)
	hashtagTailRe = regexp.MustCompile(`(?:\s+#\S+)+\s*$`)
)

// TitleCandidate picks the likely title from post text: the first
// non-empty line; for [剧名][2024][1080p] bracket layouts the
// non-metadata segment (Tesee parity).
func TitleCandidate(text string) string {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(raw), "#"))
		if line == "" {
			continue
		}
		if segs := bracketSegRe.FindAllStringSubmatch(line, -1); len(segs) > 0 {
			var candidates []string
			for _, s := range segs {
				seg := strings.TrimSpace(s[1])
				if seg == "" {
					continue
				}
				meta := false
				for _, re := range metaSegRes {
					if re.MatchString(seg) {
						meta = true
						break
					}
				}
				if !meta {
					candidates = append(candidates, seg)
				}
			}
			for _, seg := range candidates {
				if cjkCount(seg) >= 2 && !strings.ContainsAny(seg, "，、") {
					return seg
				}
			}
			if len(candidates) > 0 {
				return candidates[0]
			}
			if stripped := strings.Trim(bracketSegRe.ReplaceAllString(line, " "), " -|"); stripped != "" {
				return stripped
			}
			return line
		}
		return strings.TrimSpace(hashtagTailRe.ReplaceAllString(line, ""))
	}
	return ""
}

func cjkCount(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			n++
		}
	}
	return n
}
