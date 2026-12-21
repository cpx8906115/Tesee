package checkin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
)

// HTTPSource is a generic cookie-authenticated HTTP check-in source,
// enough to wire most cloud-drive / PT-site sign-in endpoints without
// a bespoke client: one GET or POST, response-body pattern matching
// for already-done / failure / success, optional points extraction.
//
// Matching order on the response body (case-insensitive substrings):
// already patterns first (many sites answer 已签到 with an error
// status), then failure patterns, then HTTP status >= 400, then —
// only if SuccessPatterns is non-empty — a required success match.
// With no SuccessPatterns, any non-error response counts as success;
// set SuccessPatterns for sites that return 200 with a login page
// when the cookie has expired, so an expired cookie fails loudly
// instead of being recorded as a phantom success.
//
// The cookie is never logged or included in errors/details. Prefer
// CookieFunc reading the current secret from settings at call time
// over a static Cookie captured at wiring time.
type HTTPSource struct {
	SourceName string
	URL        string
	Method     string // GET (default) or POST

	// Cookie is sent as the Cookie header when CookieFunc is nil.
	Cookie string
	// CookieFunc, when set, supplies the Cookie header per call
	// (e.g. decrypting the current settings secret). An error or an
	// empty cookie fails the attempt without a request.
	CookieFunc func(ctx context.Context) (string, error)

	Headers   map[string]string
	UserAgent string // default: a desktop-browser UA (PT sites check)
	// Form, when non-empty, is sent url-encoded (POST) and takes
	// precedence over Body.
	Form map[string]string
	// Body is the raw request body; ContentType its header (unset =
	// no Content-Type header).
	Body        string
	ContentType string

	// AlreadyPatterns default to explicit already-checked-in
	// phrases. Setting the field
	// replaces the defaults entirely.
	AlreadyPatterns []string
	// FailurePatterns: any match fails the attempt (e.g. 未登录,
	// "login required"). No defaults.
	FailurePatterns []string
	// SuccessPatterns: when non-empty, one must match (e.g. 签到成功).
	SuccessPatterns []string
	// PointsPattern is a regexp whose first capture group is the
	// points earned (e.g. `获得\s*(\d+)\s*积分`). Optional.
	PointsPattern string

	// Client defaults to a 30s-timeout http.Client. Inject to share
	// transport/proxy settings or to follow custom redirect policy.
	Client *http.Client

	mu        sync.Mutex
	pointsRe  *regexp.Regexp
	pointsFor string
}

// NewHTTPSource builds a source with default already-patterns; tweak
// the exported fields before handing it to the engine.
func NewHTTPSource(name, rawURL string) *HTTPSource {
	return &HTTPSource{SourceName: name, URL: rawURL, Method: http.MethodGet}
}

func (h *HTTPSource) Name() string { return h.SourceName }

const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Explicit phrases only: bare "already" matched expired/used
// errors and reported a successful check-in that never happened.
var defaultAlreadyPatterns = []string{
	"已签到", "已经签到", "今日已签", "今天已签", "签到过了", "重复签到",
	"already checked in", "already signed in", "already signed",
}

func (h *HTTPSource) Checkin(ctx context.Context) (Result, error) {
	if h.URL == "" {
		return Result{}, fmt.Errorf("%s: check-in URL not configured", h.SourceName)
	}
	cookie := h.Cookie
	if h.CookieFunc != nil {
		c, err := h.CookieFunc(ctx)
		if err != nil {
			return Result{}, fmt.Errorf("%s: load cookie: %w", h.SourceName, err)
		}
		cookie = c
	}
	if strings.TrimSpace(cookie) == "" {
		return Result{}, fmt.Errorf("%s: cookie not configured", h.SourceName)
	}

	method := h.Method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	contentType := h.ContentType
	if len(h.Form) > 0 {
		values := url.Values{}
		for k, v := range h.Form {
			values.Set(k, v)
		}
		body = strings.NewReader(values.Encode())
		if contentType == "" {
			contentType = "application/x-www-form-urlencoded"
		}
	} else if h.Body != "" {
		body = strings.NewReader(h.Body)
	}

	req, err := http.NewRequestWithContext(ctx, method, h.URL, body)
	if err != nil {
		return Result{}, fmt.Errorf("%s: build request: %w", h.SourceName, err)
	}
	req.Header.Set("Cookie", cookie)
	ua := h.UserAgent
	if ua == "" {
		ua = defaultUserAgent
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range h.Headers {
		req.Header.Set(k, v)
	}

	client := h.Client
	if client == nil {
		client = httpx.NewClient(30 * time.Second)
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error can embed the URL (may carry a token query);
		// keep only the underlying cause.
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		return Result{}, fmt.Errorf("%s: request: %w", h.SourceName, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Result{}, fmt.Errorf("%s: read response: %w", h.SourceName, err)
	}
	text := string(raw)
	snippet := snippetOf(text)

	already := h.AlreadyPatterns
	if already == nil {
		already = defaultAlreadyPatterns
	}
	if matchAny(text, already) {
		return Result{AlreadyDone: true, Detail: snippet}, nil
	}
	if matchAny(text, h.FailurePatterns) {
		return Result{Detail: snippet},
			fmt.Errorf("%s: check-in rejected: %s", h.SourceName, snippet)
	}
	if resp.StatusCode >= 400 {
		return Result{Detail: snippet},
			fmt.Errorf("%s: HTTP %d: %s", h.SourceName, resp.StatusCode, snippet)
	}
	if len(h.SuccessPatterns) > 0 && !matchAny(text, h.SuccessPatterns) {
		return Result{Detail: snippet},
			fmt.Errorf("%s: success pattern not found (cookie expired?): %s",
				h.SourceName, snippet)
	}

	result := Result{Detail: snippet}
	if h.PointsPattern != "" {
		if pts, perr := h.extractPoints(text); perr != nil {
			return Result{}, fmt.Errorf("%s: %w", h.SourceName, perr)
		} else {
			result.Points = pts
		}
	}
	return result, nil
}

func (h *HTTPSource) extractPoints(text string) (int, error) {
	h.mu.Lock()
	if h.pointsRe == nil || h.pointsFor != h.PointsPattern {
		re, err := regexp.Compile(h.PointsPattern)
		if err != nil {
			h.mu.Unlock()
			return 0, fmt.Errorf("invalid PointsPattern: %w", err)
		}
		h.pointsRe, h.pointsFor = re, h.PointsPattern
	}
	re := h.pointsRe
	h.mu.Unlock()

	m := re.FindStringSubmatch(text)
	if len(m) < 2 {
		return 0, nil // no points mentioned; not a failure
	}
	pts, err := strconv.Atoi(strings.TrimSpace(m[1]))
	if err != nil {
		return 0, nil
	}
	return pts, nil
}

func matchAny(text string, patterns []string) bool {
	lower := strings.ToLower(text)
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// snippetOf condenses a response body for detail/brief display:
// a JSON msg/message field when present, else whitespace-collapsed
// body; secrets redacted, length capped either way.
func snippetOf(text string) string {
	if msg := jsonMessage(text); msg != "" {
		return truncate(logx.Redact(msg), 200)
	}
	s := strings.Join(strings.Fields(text), " ")
	return truncate(logx.Redact(s), 200)
}

func jsonMessage(text string) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &obj); err != nil {
		return ""
	}
	for _, key := range []string{"msg", "message", "detail", "info", "tip", "error"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if data, ok := obj["data"].(map[string]any); ok {
		for _, key := range []string{"msg", "message", "detail", "info", "tip"} {
			if v, ok := data[key].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}
