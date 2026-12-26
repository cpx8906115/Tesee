package tgbot

import (
	"net/url"
	"regexp"
	"strings"
)

// Link kinds recognized in admin messages.
const (
	KindHDHaven = "hdhaven"
	KindJying   = "jying"
	Kind115     = "115"
	KindGuangya = "guangya"
	// KindRe0 is a 影巢 (re0.me) resource page. The 影巢 unlock
	// integration was removed 2026-12-20 and stays removed: the
	// kind exists so radar/TG can recognize the link (channel
	// posts' 直达链接 points here) and report/match it honestly
	// instead of treating the post as link-less. Handling it
	// never unlocks or spends.
	KindRe0 = "re0"
)

// Link is one detected resource/share link. ID is the resource
// slug or share key when extractable; Code is the share extraction
// code (from the URL query or nearby 提取码 text).
type Link struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
	ID   string `json:"id,omitempty"`
	Code string `json:"code,omitempty"`
	Raw  string `json:"raw,omitempty"`
}

var (
	httpTokenRe = regexp.MustCompile(`(?i)https?://[^\s<>"'` + "`" + `]+`)
	// Schemeless share links admins paste without https://.
	schemelessRe = regexp.MustCompile(`(?i)(?:[a-z0-9\-]+\.)*(?:115\.com|115cdn\.com|anxia\.com|guangyapan\.com|hdhaven\.com|jying\.top|re0\.me)/[^\s<>"'` + "`" + `]+`)
	slugUUIDRe   = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	slugImpRe    = regexp.MustCompile(`imp-[0-9a-fA-F]{16,64}`)
	slugHex32Re  = regexp.MustCompile(`[0-9a-fA-F]{32}`)
	shareKeyRe   = regexp.MustCompile(`/s/([A-Za-z0-9][A-Za-z0-9_-]*)`)
	codeTextRe   = regexp.MustCompile(`(?i)(?:访问码|提取码|密码|access\s*code|share\s*code|code|pwd)\s*[:：=]?\s*([A-Za-z0-9]{4,8})`)
	codeValueRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{2,15}$`)
)

const trailingJunk = ".,;:!?#)]}>\"'、，。；：！？）】》」』…·*"

var codeParamNames = map[string]bool{
	"password": true, "receive_code": true, "pwd": true, "code": true,
	"passcode": true, "accesscode": true, "access_code": true,
	"share_pwd": true, "share_password": true,
}

// cleanToken truncates a URL token at the first CJK character
// (Chinese prose glued to a pasted link) and strips trailing
// punctuation, mirroring Tesee's link parser.
func cleanToken(token string) string {
	for i, r := range token {
		if r >= 0x2E80 {
			token = token[:i]
			break
		}
	}
	return strings.TrimRight(token, trailingJunk)
}

func hostOf(raw string) string {
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "//" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func hostIs(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// classify maps a host to a link kind ("" = unrecognized).
func classify(host string) string {
	switch {
	case hostIs(host, "hdhaven.com"):
		return KindHDHaven
	case hostIs(host, "jying.top"):
		return KindJying
	case hostIs(host, "115.com"), hostIs(host, "115cdn.com"), hostIs(host, "anxia.com"):
		return Kind115
	case hostIs(host, "guangyapan.com"):
		return KindGuangya
	case hostIs(host, "re0.me"):
		return KindRe0
	}
	return ""
}

func extractID(kind, rawURL string) string {
	u, err := url.Parse(rawURL)
	path := rawURL
	if err == nil {
		path = u.Path
	}
	switch kind {
	case KindHDHaven, KindJying, KindRe0:
		for _, re := range []*regexp.Regexp{slugImpRe, slugUUIDRe, slugHex32Re} {
			if m := re.FindString(path); m != "" {
				return m
			}
		}
		// Fall back to the last meaningful path segment.
		segments := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
		for i := len(segments) - 1; i >= 0; i-- {
			if seg := segments[i]; len(seg) >= 4 {
				return seg
			}
		}
		return ""
	default: // share links: /s/<key>
		if m := shareKeyRe.FindStringSubmatch(path); m != nil {
			return m[1]
		}
		return ""
	}
}

func codeFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	for name, values := range u.Query() {
		if codeParamNames[strings.ToLower(name)] && len(values) > 0 &&
			codeValueRe.MatchString(values[0]) {
			return values[0]
		}
	}
	return ""
}

// DetectLinks extracts every recognized link from a message, in
// order, deduplicated by kind+id (or kind+url). Share links
// without a /s/<key> are rejected (a bare 115.com homepage is not
// a share); HDHaven/聚影 resource URLs are accepted as-is.
// Extraction codes come from the URL query first, else from
// 提取码 text shortly after the link.
func DetectLinks(text string) []Link {
	type token struct {
		raw   string
		start int
		end   int
	}
	var tokens []token
	seenSpan := map[[2]int]bool{}
	for _, loc := range httpTokenRe.FindAllStringIndex(text, -1) {
		tokens = append(tokens, token{text[loc[0]:loc[1]], loc[0], loc[1]})
		seenSpan[[2]int{loc[0], loc[1]}] = true
	}
	for _, loc := range schemelessRe.FindAllStringIndex(text, -1) {
		// Skip schemeless matches already inside an http token.
		inside := false
		for span := range seenSpan {
			if loc[0] >= span[0] && loc[1] <= span[1] {
				inside = true
				break
			}
		}
		if !inside {
			tokens = append(tokens, token{text[loc[0]:loc[1]], loc[0], loc[1]})
		}
	}
	// Restore message order.
	for i := 1; i < len(tokens); i++ {
		for j := i; j > 0 && tokens[j].start < tokens[j-1].start; j-- {
			tokens[j], tokens[j-1] = tokens[j-1], tokens[j]
		}
	}

	var links []Link
	seen := map[string]bool{}
	for _, tok := range tokens {
		cleaned := cleanToken(tok.raw)
		if cleaned == "" {
			continue
		}
		kind := classify(hostOf(cleaned))
		if kind == "" {
			continue
		}
		normalized := cleaned
		if !strings.Contains(normalized, "://") {
			normalized = "https://" + normalized
		}
		if u, err := url.Parse(normalized); err == nil {
			u.Scheme = strings.ToLower(u.Scheme)
			u.Host = strings.ToLower(u.Host)
			u.Fragment = ""
			normalized = u.String()
		}
		id := extractID(kind, normalized)
		if (kind == Kind115 || kind == KindGuangya) && id == "" {
			continue
		}
		key := kind + "|" + id
		if id == "" {
			key = kind + "|" + normalized
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		code := codeFromURL(normalized)
		if code == "" {
			// 提取码 shortly after the link (same message).
			window := text[tok.start+len(cleaned):]
			if len(window) > 200 {
				window = window[:200]
			}
			if m := codeTextRe.FindStringSubmatch(window); m != nil {
				code = m[1]
			}
		}
		links = append(links, Link{
			Kind: kind, URL: normalized, ID: id, Code: code, Raw: tok.raw,
		})
	}
	return links
}

// DetectLink returns the first recognized link, if any.
func DetectLink(text string) (Link, bool) {
	links := DetectLinks(text)
	if len(links) == 0 {
		return Link{}, false
	}
	return links[0], true
}

// MessageEntity is one Telegram formatting entity. A forwarded
// channel post hides its resource URL behind anchor text such as
// 「直达链接」: the visible text carries no URL at all, the real
// address only arrives here as a text_link entity (Offset/Length
// are UTF-16 code units, per the Bot API).
type MessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	URL    string `json:"url,omitempty"` // text_link only
}

// InlineKeyboardMarkup / InlineKeyboardButton: channel posts may
// also carry the resource URL on an inline button. Forwarding
// usually strips buttons, but a post delivered with them intact
// must still resolve.
type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

type InlineKeyboardButton struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

// utf16ToByte converts a Telegram entity offset (UTF-16 code
// units) into a byte offset into s, clamped to the string.
func utf16ToByte(s string, units int) int {
	if units <= 0 {
		return 0
	}
	seen := 0
	for i, r := range s {
		if seen >= units {
			return i
		}
		if r > 0xFFFF {
			seen += 2
		} else {
			seen++
		}
	}
	return len(s)
}

// DetectMessageLinks extracts every recognized link from a bot
// message: visible URLs in the text/caption, hidden text_link
// entities (the forwarded-post 「直达链接」 case), and inline
// button URLs — deduplicated, because a channel post typically
// links both the sharer name and 「直达链接」 to the same resource
// and it must unlock exactly once. hidden counts the text_link /
// button URLs that were present but not recognized, so the bot
// can say so instead of answering with the generic help text.
func DetectMessageLinks(text string, entities []MessageEntity,
	markup *InlineKeyboardMarkup) (links []Link, hidden int) {
	links = DetectLinks(text)
	seen := map[string]bool{}
	for _, l := range links {
		seen[linkKey(l)] = true
	}
	add := func(rawURL, codeWindow string) {
		found := DetectLinks(rawURL)
		if len(found) == 0 {
			hidden++
			return
		}
		for _, l := range found {
			if seen[linkKey(l)] {
				continue
			}
			seen[linkKey(l)] = true
			if l.Code == "" && codeWindow != "" {
				if m := codeTextRe.FindStringSubmatch(codeWindow); m != nil {
					l.Code = m[1]
				}
			}
			links = append(links, l)
		}
	}
	for _, e := range entities {
		if e.Type != "text_link" || strings.TrimSpace(e.URL) == "" {
			continue
		}
		// 提取码, when present, sits in the prose after the anchor.
		window := ""
		if end := utf16ToByte(text, e.Offset+e.Length); end < len(text) {
			window = text[end:]
			if len(window) > 200 {
				window = window[:200]
			}
		}
		add(e.URL, window)
	}
	if markup != nil {
		for _, row := range markup.InlineKeyboard {
			for _, btn := range row {
				if strings.TrimSpace(btn.URL) != "" {
					add(btn.URL, text)
				}
			}
		}
	}
	return links, hidden
}

// kindLabel is the Chinese display name for a link kind.
func kindLabel(kind string) string {
	switch kind {
	case KindHDHaven:
		return "HDHaven"
	case KindJying:
		return "聚影"
	case KindGuangya:
		return "光鸭"
	case KindRe0:
		return "影巢"
	default:
		return kind
	}
}

func linkKey(l Link) string {
	if l.ID != "" {
		return l.Kind + "|" + l.ID
	}
	return l.Kind + "|" + l.URL
}
