// Package unlock ports Tesee's resource-site unlock layer:
// HDHaven / 聚影 clients, the unlock gate semantics, points caps
// and the anti-double-spend ledger.
//
// Login state is supplied by the caller (tokens / cookies / headers /
// a signing HTTP transport); this package never reads settings and
// never persists credentials. Base URLs and the HTTP client are
// injectable so every client can be exercised against a mock server.
//
// Gate semantics are preserved exactly from Tesee: auto_unlock off, or
// unlock_daily_max / unlock_max_per_run == 0, pauses unlocking —
// manual unlocks included. 0 never means unlimited there. The direct
// points cap (hdhaven_direct_max_points, default 0) is a
// different knob: 0 means only free (0-point)
// resources auto-unlock, anything pricier needs confirmation. The
// subscription per-item cap (unlock_max_points_per_item; 0 = paid
// paused unless unlock_max_points_unlimited) is an
// additional cap on top of the per-source direct caps (which apply
// to subscription unlocks too).
package unlock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source identifiers, matching Tesee's provider names and the
// unlock_ledger.source values.
const (
	SourceHDHaven = "hdhaven"
	SourceJying   = "jying"
)

// Candidate is one resource offered by a site, normalised across
// providers (Tesee's ResourceCandidate).
type Candidate struct {
	Source       string
	Slug         string // provider resource slug/id; ledger key basis
	Title        string
	MediaType    string // movie / tv / ""
	TMDBID       string
	Year         int
	EpisodeRange string
	Resolution   string
	SizeBytes    int64
	SizeText     string
	Uploader     string
	PanType      string // 115 / guangya / magnet / ed2k / quark / ...
	Points       int    // unlock price in points
	Link         string // already-visible share link, if any
	AccessCode   string
	ResourceID   string
	Ticket       string // 聚影 access_ticket
	NeedsUnlock  bool
	// PriceUnknown: the upstream payload carried no price field, so
	// Points==0 is a parse default, NOT a free unlock. Such a
	// candidate must never auto-unlock as "0 分" (it would bypass
	// the direct caps and the daily budget); it needs explicit
	// confirmation and counts as paid.
	PriceUnknown bool
	// SubCandidateID links back to the sub_candidates row when
	// this candidate came from a subscription (TG paid-confirm
	// stash). The confirm path unlocks outside the subs engine,
	// so without this the row stayed pending after a paid
	// unlock+transfer (2026-12-27 新聊斋 E27/E28, 5 分已扣）.
	SubCandidateID int64
}

// SplitLinks splits a possibly multi-line unlock result into its
// individual links (trimmed, empties dropped). Every execution
// path must transfer each line; transferring only the first (or
// the whole blob as one URL) silently loses the rest.
func SplitLinks(link string) []string {
	var out []string
	for _, ln := range strings.Split(link, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}

// ResourceKey is the ledger identity of a candidate: the slug (or
// resource id), canonicalised for HDHaven so the compact 32-hex and
// hyphenated UUID forms share one ledger row and cannot double-spend.
func (c Candidate) ResourceKey() string {
	key := c.Slug
	if key == "" {
		key = c.ResourceID
	}
	if c.Source == SourceHDHaven {
		key = CanonicalHDHavenSlug(key)
	}
	return key
}

// Result is the outcome of an unlock (points exchanged for a link).
type Result struct {
	Link         string
	PanType      string
	PointsBefore *int
	PointsAfter  *int
	// Status: "ok", "already_owned" (upstream already had it, no
	// charge), or "reused" (served from the ledger, no upstream call).
	Status string
	// PointsCost is the measured/derived spend; 0 for already_owned
	// and reused.
	PointsCost int
	Reused     bool
}

// Profile is the caller's account state on a site.
type Profile struct {
	ID           string
	Nickname     string
	Points       int
	CheckinToday bool
}

// CheckinResult is a daily check-in outcome. Already=true is a
// terminal success ("already done"), never an error.
type CheckinResult struct {
	Points  int // awarded this time
	Total   *int
	Already bool
	Message string
}

// SearchQuery describes a candidate search.
type SearchQuery struct {
	TMDBID          string
	MediaType       string // movie / tv / ""
	Title           string
	IncludeUnlocked bool // keep already-owned candidates
}

// Client is one resource site. Implementations: HDHaven, Jying.
type Client interface {
	Source() string
	Profile(ctx context.Context) (Profile, error)
	Search(ctx context.Context, q SearchQuery) ([]Candidate, error)
	// Unlock spends at most maxPoints (maxPoints < 0 = no cap check
	// client-side; the gate layer normally passes a concrete cap).
	Unlock(ctx context.Context, cand Candidate, maxPoints int) (Result, error)
	Checkin(ctx context.Context) (CheckinResult, error)
}

// PriceRefresher is implemented by clients with a resource-detail
// endpoint (HDHaven): Service re-checks the price right before
// spending, because a persisted subscription candidate's price
// may be days old. 聚影 has no detail endpoint; the subs layer
// freshness-gates its candidates instead.
type PriceRefresher interface {
	RefreshCandidate(ctx context.Context, cand Candidate) (Candidate, error)
}

// ---------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------

// Kind classifies client failures the way Tesee's ClientError does.
// Only explicitly-proven failures are terminal; anything unknown is
// retryable (non-terminal) so a transient upstream hiccup is never
// misjudged as a dead link or dead login.
type Kind string

const (
	KindAuth          Kind = "auth"           // login state dead; re-bind
	KindThrottle      Kind = "throttle"       // rate limited; back off
	KindInvalid       Kind = "invalid"        // proven invalid (gone / no points / over cap)
	KindNetwork       Kind = "network"        // transient / unknown; retryable
	KindManual        Kind = "manual"         // needs a human (captcha, proof, blocked)
	KindNotConfigured Kind = "not_configured" // missing login state
	KindUnknown       Kind = "unknown"        // unclassified; retryable
)

// Error is the unified client error. Messages never contain
// credentials.
type Error struct {
	Kind       Kind
	Message    string
	Retryable  bool
	StatusCode int
	Code       string // provider business code, if any
	Provider   string
	// CooldownUntil is the upstream-declared recovery time for a
	// throttle / API-key cooldown, when the provider supplied one
	// (Retry-After, a structured field, or a timestamp in the
	// message). Zero means the caller must choose a conservative
	// local cooldown instead of guessing from the HTTP status.
	CooldownUntil time.Time
}

func (e *Error) Error() string {
	if e.Provider != "" {
		return e.Provider + ": " + e.Message
	}
	return e.Message
}

// Terminal reports whether retrying is pointless. Unknown/network/
// throttle failures are not terminal.
func (e *Error) Terminal() bool { return !e.Retryable }

func newError(provider string, kind Kind, msg string) *Error {
	return &Error{
		Kind:      kind,
		Message:   msg,
		Retryable: kind == KindNetwork || kind == KindThrottle || kind == KindUnknown,
		Provider:  provider,
	}
}

// AsError extracts an *Error, classifying anything else as unknown
// (retryable, non-terminal).
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: KindNetwork, Message: err.Error(), Retryable: true}
	}
	return &Error{Kind: KindUnknown, Message: err.Error(), Retryable: true}
}

// IsSourceRestricted reports whether err means the source is
// actively restricting us （风控： 操作行为异常 / 页面过期 / 权限受限 /
// 请求过于频繁） or the login state is dead. Such failures must
// pause searching that source for hours (circuit breaker) and
// must not be counted as a subscription's own failure streak —
// hammering a restricted account makes the restriction worse.
func IsSourceRestricted(err error) bool {
	e := AsError(err)
	if e == nil {
		return false
	}
	switch e.Kind {
	case KindThrottle, KindManual, KindAuth:
		return true
	}
	for _, kw := range []string{
		"操作行为异常", "页面已过期", "页面过期", "操作频繁",
		"请求过于频繁", "请求过于密集", "冷静期", "异常调用",
		"账号受限", "权限受限", "风控", "限制访问",
	} {
		if strings.Contains(e.Message, kw) {
			return true
		}
	}
	return false
}

// IsCooldownRestriction reports whether err is an explicit
// upstream rate/risk restriction （风控： 操作行为异常，已暂时限制 /
// 429 throttle) that must start the shared 6h source cooldown.
// Narrower than IsSourceRestricted on purpose: 页面过期/权限不足
// are recoverable session states with their own refresh/re-login
// handling, and a dead login (KindAuth) needs re-binding, not a
// timed pause that silently expires into the same failure.
func IsCooldownRestriction(err error) bool {
	e := AsError(err)
	if e == nil {
		return false
	}
	if e.Kind == KindAuth || e.Kind == KindNotConfigured {
		return false // dead login needs re-binding, never a timed 风控 pause
	}
	if e.Kind == KindThrottle {
		return true
	}
	return IsCooldownRestrictionText(e.Message)
}

// IsCooldownRestrictionText is IsCooldownRestriction over a plain
// message (e.g. a persisted ledger error string).
func IsCooldownRestrictionText(msg string) bool {
	for _, kw := range []string{
		"操作行为异常", "已暂时限制", "暂时限制", "操作频繁",
		"请求过于频繁", "请求过于密集", "冷静期", "异常调用",
		"账号受限", "风控限制",
	} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// IsInvalidLink reports whether err is a *proven* dead link
// (all slug forms verified gone), as opposed to a parse/network
// failure where the link may still be fine.
func IsInvalidLink(err error) bool {
	e := AsError(err)
	return e != nil && e.Kind == KindInvalid && e.Code == "invalid_link"
}

// ---------------------------------------------------------------------
// Shared HTTP plumbing
// ---------------------------------------------------------------------

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func defaultHTTPClient() *http.Client { return httpx.NewClient(20 * time.Second) }

// rateLimiter enforces a minimum gap between request starts.
type rateLimiter struct {
	mu   sync.Mutex
	next time.Time
}

// reset clears the schedule (tests: the process-wide Jying
// limiter must not leak pacing state between test cases).
func (l *rateLimiter) reset() {
	l.mu.Lock()
	l.next = time.Time{}
	l.mu.Unlock()
}

func (l *rateLimiter) wait(ctx context.Context, interval time.Duration) error {
	if l == nil || interval <= 0 {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	at := l.next
	l.next = l.next.Add(interval)
	l.mu.Unlock()
	if d := time.Until(at); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

// retryAfterUntil parses a Retry-After header (delta-seconds or
// HTTP-date) into a cooldown deadline; zero when absent/invalid.
func retryAfterUntil(h http.Header) time.Time {
	if h == nil {
		return time.Time{}
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return time.Time{}
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Now().Add(time.Duration(secs) * time.Second)
	}
	if t, err := http.ParseTime(v); err == nil && t.After(time.Now()) {
		return t
	}
	return time.Time{}
}

type rawResponse struct {
	Status  int
	Header  http.Header
	Body    []byte
	JSON    map[string]any // nil when body is not a JSON object
	JSONArr []any          // set when body is a JSON array
	JSONOK  bool
}

// doJSON performs one request and parses the body leniently. Transport
// errors become retryable network errors (provider-tagged).
func doJSON(ctx context.Context, client httpDoer, provider, method, url string,
	headers http.Header, body []byte) (*rawResponse, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, newError(provider, KindInvalid, "构造请求失败: "+err.Error())
	}
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, newError(provider, KindNetwork, "网络错误: "+sanitizeTransportErr(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	out := &rawResponse{Status: resp.StatusCode, Header: resp.Header, Body: raw}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && obj != nil {
		out.JSON, out.JSONOK = obj, true
		return out, nil
	}
	var arr []any
	if json.Unmarshal(raw, &arr) == nil && arr != nil {
		out.JSONArr, out.JSONOK = arr, true
	}
	return out, nil
}

// sanitizeTransportErr keeps URLs (which may carry query secrets) out
// of error messages: *url.Error embeds the full URL.
func sanitizeTransportErr(err error) string {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		if inner := ue.Unwrap(); inner != nil {
			return inner.Error()
		}
	}
	return fmt.Sprintf("%T", err)
}

// ---------------------------------------------------------------------
// Lenient JSON field access (site payloads are shape-shifting)
// ---------------------------------------------------------------------

func firstValue(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil && v != "" {
			return v, true
		}
	}
	return nil, false
}

func firstStr(m map[string]any, keys ...string) string {
	if v, ok := firstValue(m, keys...); ok {
		return stringify(v)
	}
	return ""
}

func stringify(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprint(v)
	}
}

func toInt(v any, def int) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case json.Number:
		n, err := t.Int64()
		if err == nil {
			return int(n)
		}
	case string:
		s := strings.TrimSpace(t)
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int(f)
		}
	case bool:
		if t {
			return 1
		}
		return 0
	}
	return def
}

func firstInt(m map[string]any, def int, keys ...string) int {
	if v, ok := firstValue(m, keys...); ok {
		return toInt(v, def)
	}
	return def
}

// parseIntStrict parses a JSON value as a non-negative integer
// price. Anything unparsable (non-numeric string, bool, object,
// negative, fractional) is NOT a known price: treating it as 0
// made an unparsable price look free and bypassed the paid
// confirmation + daily budget.
func parseIntStrict(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		if t < 0 || t != float64(int64(t)) {
			return 0, false
		}
		return int(t), true
	case int:
		return t, t >= 0
	case int64:
		return int(t), t >= 0
	case json.Number:
		n, err := t.Int64()
		return int(n), err == nil && n >= 0
	case string:
		s := strings.TrimSpace(t)
		n, err := strconv.Atoi(s)
		return n, err == nil && n >= 0
	}
	return 0, false
}

// firstIntKnown is firstInt plus field presence AND parsability:
// ok=false means no key carried a parsable price (price unknown,
// not price 0). A later key with a parsable value still wins over
// an earlier unparsable one.
func firstIntKnown(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil && v != "" {
			if n, ok := parseIntStrict(v); ok {
				return n, true
			}
		}
	}
	return 0, false
}

func toBool(v any, def bool) bool { return boolx.ParseAny(v, def) }

func firstBool(m map[string]any, def bool, keys ...string) bool {
	if v, ok := firstValue(m, keys...); ok {
		return toBool(v, def)
	}
	return def
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

// ---------------------------------------------------------------------
// Pan / size / resolution helpers (from clients/common.py + hdhaven.py)
// ---------------------------------------------------------------------

var panAliases = map[string]string{
	"115": "115", "p115": "115", "115pan": "115",
	"guangya": "guangya", "guangyapan": "guangya", "光鸭": "guangya",
	"ed2k": "ed2k", "magnet": "magnet",
}

// NormalizePan maps a site pan label (or a link) to the canonical pan
// name: 115 / guangya / magnet / ed2k, or "" when unknown.
func NormalizePan(value, link string) string {
	raw := strings.ToLower(strings.TrimSpace(value))
	if p, ok := panAliases[raw]; ok {
		return p
	}
	text := strings.ToLower(raw + " " + link)
	switch {
	case strings.Contains(text, "115.com"), strings.Contains(text, "115cdn"),
		strings.Contains(text, "anxia.com"):
		return "115"
	case strings.Contains(text, "guangyapan"):
		return "guangya"
	case strings.Contains(text, "magnet:"):
		return "magnet"
	case strings.Contains(text, "ed2k://"):
		return "ed2k"
	}
	return ""
}

// FoldAccessCode appends the extraction code to a share link using
// the pan's parameter name (115: password=, guangya: code=).
func FoldAccessCode(url, code, pan string) string {
	if url == "" || code == "" {
		return url
	}
	param := map[string]string{"115": "password=", "guangya": "code="}[pan]
	if param == "" {
		return url
	}
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	return url + sep + param + code
}

var sizeRe = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*([KMGTPE]?I?B?|字节)?`)

var sizeUnits = map[string]int64{
	"": 1, "B": 1, "字节": 1,
	"K": 1 << 10, "KB": 1 << 10, "KIB": 1 << 10,
	"M": 1 << 20, "MB": 1 << 20, "MIB": 1 << 20,
	"G": 1 << 30, "GB": 1 << 30, "GIB": 1 << 30,
	"T": 1 << 40, "TB": 1 << 40, "TIB": 1 << 40,
	"P": 1 << 50, "PB": 1 << 50, "PIB": 1 << 50,
}

// ParseSizeToBytes parses "1.5GB" / "500 MB" / plain numbers (1024-based).
func ParseSizeToBytes(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int:
		return int64(t)
	case int64:
		return t
	case string:
		m := sizeRe.FindStringSubmatch(strings.ReplaceAll(t, ",", ""))
		if m == nil {
			return 0
		}
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return 0
		}
		return int64(n * float64(sizeUnits[strings.ToUpper(m[2])]))
	}
	return 0
}

var resNumRe = regexp.MustCompile(`(\d{3,4})\s*[pi]\b`)

// ResolutionRank ranks a resolution label (2160 for 4K, 1080, ...; 0 unknown).
func ResolutionRank(text string) int {
	lower := strings.ToLower(text)
	if m := resNumRe.FindStringSubmatch(lower); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	switch {
	case strings.Contains(lower, "8k"):
		return 4320
	case strings.Contains(lower, "4k"), strings.Contains(lower, "uhd"),
		strings.Contains(lower, "2160"):
		return 2160
	case strings.Contains(lower, "2k"), strings.Contains(lower, "1440"):
		return 1440
	case strings.Contains(lower, "1080"), strings.Contains(text, "蓝光"),
		strings.Contains(lower, "bluray"), strings.Contains(lower, "blu-ray"):
		return 1080
	case strings.Contains(lower, "720"):
		return 720
	case strings.Contains(lower, "480"):
		return 480
	case strings.Contains(lower, "360"):
		return 360
	}
	return 0
}

func intPtr(n int) *int { return &n }
