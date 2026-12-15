package tgbot

import (
	"net/url"
	"regexp"
	"strings"
)

// Link kinds recognized in admin messages.
const (
	KindHDHaven = "hdhaven"
	KindRE0     = "re0"
	KindJying   = "jying"
	Kind115     = "115"
	KindGuangya = "guangya"
	Kind123     = "123"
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
	schemelessRe = regexp.MustCompile(`(?i)(?:[a-z0-9\-]+\.)*(?:115\.com|115cdn\.com|anxia\.com|123pan\.com|123684\.com|123865\.com|123912\.com|123yunpan\.com|guangyapan\.com|hdhaven\.com|re0\.me|jying\.top)/[^\s<>"'` + "`" + `]+`)
	slugUUIDRe   = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	slugImpRe    = regexp.MustCompile(`imp-[0-9a-fA-F]{16,64}`)
	slugHex32Re  = regexp.MustCompile(`[0-9a-fA-F]{32}`)
	shareKeyRe   = regexp.MustCompile(`/s/([A-Za-z0-9][A-Za-z0-9_-]*)`)
	codeTextRe   = regexp.MustCompile(`(?i)(?:访问码|提取码|密码|access\s*code|share\s*code|code|pwd)\s*[:：=]?\s*([A-Za-z0-9]{4,8})`)
	codeValueRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{2,15}$`)
	host123Re    = regexp.MustCompile(`123pan|123684|123865|123912|123yun`)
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
	case hostIs(host, "re0.me"):
		return KindRE0
	case hostIs(host, "jying.top"):
		return KindJying
	case hostIs(host, "115.com"), hostIs(host, "115cdn.com"), hostIs(host, "anxia.com"):
		return Kind115
	case hostIs(host, "guangyapan.com"):
		return KindGuangya
	case host123Re.MatchString(host):
		return Kind123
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
	case KindHDHaven, KindRE0, KindJying:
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
// a share); HDHaven/RE0/聚影 resource URLs are accepted as-is.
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
		if (kind == Kind115 || kind == KindGuangya || kind == Kind123) && id == "" {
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
