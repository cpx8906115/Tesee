// Package drives implements the 115 / Guangya / 123 cloud-drive
// protocol clients for Tesea, ported from the running Tesee (Python)
// implementation's protocol behaviour.
//
// Login state is supplied by the caller (cookie / token strings read
// from the settings secret store by the upper layer); this package
// never persists credentials and never logs them.
//
// Write paths (transfer / rapid upload / cloud-add / move /
// delete / share listing / status probes) live in *_write.go;
// read paths (list / resolve / direct URL / token refresh) in
// the plain files. Single app, full API, no build tags.
//
// Error classification mirrors Tesee: unknown errors are retryable
// (non-terminal), throttle and auth errors are not retried, and
// "invalid" is only returned on explicit evidence (share gone,
// access code wrong, ...), never as a default for unknown codes.
package drives

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/boolx"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Priority channels for the serial request gate. Playback requests
// (direct-url resolution on the play path) jump ahead of batch work
// (scans, transfers); batch work ages so it cannot starve.
type Priority int

const (
	PriorityPlayback Priority = iota
	PriorityBatch
)

// Kind classifies drive errors for the scheduling layer.
type Kind string

const (
	KindAuth          Kind = "auth"           // login expired / credential rejected: re-login, no retry
	KindThrottle      Kind = "throttle"       // rate limited: stop, no immediate retry
	KindInvalid       Kind = "invalid"        // explicitly invalid (share gone, wrong code, ...)
	KindNotFound      Kind = "not_found"      // path/entry definitively absent
	KindNetwork       Kind = "network"        // transport / 5xx / non-JSON: retryable
	KindManual        Kind = "manual"         // captcha / risk verification: human needed
	KindNotConfigured Kind = "not_configured" // no credential supplied
	KindUnknown       Kind = "unknown"        // unclassified business error: retryable (non-terminal)
)

// Error is the unified drive error. Messages never contain
// credential values.
type Error struct {
	Kind         Kind
	Provider     string // "115" / "guangya" / "123"
	Message      string
	StatusCode   int    // HTTP status, 0 if none
	ProviderCode string // provider business code (errno/code), "" if none
	Err          error  // wrapped cause, if any
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return string(e.Kind)
}

func (e *Error) Unwrap() error { return e.Err }

// Retryable reports whether retrying later (with backoff, bounded by
// the caller) is worthwhile. Throttle/auth/invalid/manual are not
// retried; network and unknown are.
func (e *Error) Retryable() bool {
	return e.Kind == KindNetwork || e.Kind == KindUnknown
}

func newError(provider string, kind Kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Provider: provider, Message: fmt.Sprintf(format, args...)}
}

// KindOf extracts the Kind from an error (KindUnknown if not a drive
// error; context errors keep their identity via errors.Is).
func KindOf(err error) Kind {
	var de *Error
	if errors.As(err, &de) {
		return de.Kind
	}
	return KindUnknown
}

// IsRetryable reports whether err is a retryable drive error.
func IsRetryable(err error) bool {
	var de *Error
	if errors.As(err, &de) {
		return de.Retryable()
	}
	return false
}

// Message hint tables for explicit classification. Order matters:
// manual > throttle > auth > invalid. Anything unmatched stays
// unknown (retryable) instead of being judged invalid.
var (
	manualHints = []string{
		"验证码", "安全验证", "人机验证", "滑块", "风控", "captcha",
		"短信验证码", "微信进行登录", "安全风险",
	}
	throttleHints = []string{
		"请求过于频繁", "操作过于频繁", "too many requests", "rate limit", "限流",
	}
	authHints = []string{
		"未登录", "请先登录", "登录已失效", "登录失效", "登录已过期",
		"令牌已失效", "token expired", "invalid token", "unauthorized",
		"重新登录", "需要登录",
	}
	invalidHints = []string{
		"分享不存在", "分享已失效", "分享已过期", "链接已失效", "链接失效",
		"文件不存在", "已删除", "提取码错误", "访问码错误", "密码错误",
		"访问码不正确", "分享码错误", "含违规内容",
	}
)

// classifyMessage maps a provider message to a definite Kind.
// ok=false means no explicit evidence: caller should use KindUnknown.
func classifyMessage(msg string) (Kind, bool) {
	lower := strings.ToLower(msg)
	for _, h := range manualHints {
		if strings.Contains(lower, h) {
			return KindManual, true
		}
	}
	for _, h := range throttleHints {
		if strings.Contains(lower, h) {
			return KindThrottle, true
		}
	}
	for _, h := range authHints {
		if strings.Contains(lower, h) {
			return KindAuth, true
		}
	}
	for _, h := range invalidHints {
		if strings.Contains(lower, h) {
			return KindInvalid, true
		}
	}
	return KindUnknown, false
}

// classifyHTTP maps an HTTP status (+ optional provider message) to a
// Kind. 403 and other 4xx without explicit evidence are network
// (retryable): WAF/risk pages must not be judged as login or link
// failure.
func classifyHTTP(status int, msg string) Kind {
	if kind, ok := classifyMessage(msg); ok {
		return kind
	}
	switch {
	case status == 429:
		return KindThrottle
	case status == 401:
		return KindAuth
	case status == 404 || status == 410:
		return KindInvalid
	case status >= 500 || status == 408 || status >= 400:
		return KindNetwork
	default:
		return KindUnknown
	}
}

// Entry is a normalized drive directory entry.
type Entry struct {
	ID        string
	Name      string
	Size      int64
	IsDir     bool
	ParentID  string
	Pickcode  string // 115
	SHA1      string // 115, uppercase hex
	Etag      string // 123
	S3KeyFlag string // 123
	Modified  int64  // unix seconds, 0 if unknown
}

// FileRef is the minimal reference needed to fetch a direct URL.
type FileRef struct {
	Drive     string
	CloudPath string
	FileID    string
	Pickcode  string // 115
	Name      string
	Size      int64
	Etag      string // 123
	S3KeyFlag string // 123
}

// DirectURL is a resolved download URL. TTL is the suggested cache
// lifetime (0 = unknown, use caller's default; negative = the link
// expires inside the safety margin, do not cache).
type DirectURL struct {
	URL string
	TTL time.Duration
}

// Config carries injectable transport/timing knobs shared by all
// clients. Zero values get per-client defaults.
type Config struct {
	// HTTPClient, if set, is used for all requests (tests inject a
	// client pointed at a mock, or set BaseURL).
	HTTPClient *http.Client
	// BaseURL, if set, replaces every provider host (mock servers).
	// Paths are preserved.
	BaseURL string
	// MinInterval is the batch-channel minimum spacing between
	// request starts. 0 = client default, <0 = no spacing.
	MinInterval time.Duration
	// PlaybackInterval is the playback-channel spacing.
	// 0 = client default, <0 = no spacing.
	PlaybackInterval time.Duration
	// RetryBackoffs bounds transport/5xx retries. nil = default
	// (1s,2s,4s); an empty non-nil slice disables retries.
	// Throttle (429) and auth (401) are never retried.
	RetryBackoffs []time.Duration
	// Now supplies the clock (tests).
	Now func() time.Time
	// Sleep waits between retries/polls (tests make it instant).
	Sleep func(ctx context.Context, d time.Duration) error
	// UserAgent overrides the default browser UA where applicable.
	// Direct-url calls take an explicit UA because 115 binds the
	// URL to the fetching UA.
	UserAgent string
}

// ParseMinInterval parses the drive_min_interval_sec setting
// (seconds, Tesee default 0.35): unset/invalid returns 0 (client
// default spacing), values clamp to [0.3s, 5s] so the setting can
// only slow batch requests down, never hammer the drives.
func ParseMinInterval(raw string) time.Duration {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || f <= 0 {
		return 0
	}
	if f < 0.3 {
		f = 0.3
	}
	if f > 5 {
		f = 5
	}
	return time.Duration(f * float64(time.Second))
}

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

type baseClient struct {
	cfg      Config
	provider string
	gate     *serialGate  // nil when spacing-only
	limiter  *rateLimiter // spacing-only clients (123)
}

func (c *baseClient) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

func (c *baseClient) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if c.cfg.Sleep != nil {
		return c.cfg.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sharedTransport is the drives-dedicated transport:
// DefaultTransport caps idle conns per host at 2, so Guangya
// wave paging (concurrency 4) + direct-url fetches churned
// TLS handshakes on every cold resolve. 16 idle/host keeps
// the wave warm; HTTP/2 attempted for multiplexing.
var sharedTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.ForceAttemptHTTP2 = true
	return tr
}()

func (c *baseClient) httpClient() *http.Client {
	if c.cfg.HTTPClient != nil {
		return c.cfg.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: sharedTransport}
}

func (c *baseClient) backoffs() []time.Duration {
	if c.cfg.RetryBackoffs != nil {
		return c.cfg.RetryBackoffs
	}
	return []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
}

// acquire takes the serial gate (or spacing limiter) for one request.
func (c *baseClient) acquire(ctx context.Context, p Priority) (func(), error) {
	if c.gate != nil {
		if err := c.gate.acquire(ctx, p); err != nil {
			return nil, err
		}
		return func() { c.gate.releasePriority(p) }, nil
	}
	if c.limiter != nil {
		if err := c.limiter.acquire(ctx); err != nil {
			return nil, err
		}
	}
	return func() {}, nil
}

// rawResponse is one HTTP exchange result.
type rawResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// doRaw performs a single HTTP request (no gate, no retry).
func (c *baseClient) doRaw(ctx context.Context, method, url string, headers map[string]string, body []byte) (*rawResponse, error) {
	return c.doRawTimeout(ctx, method, url, headers, body, 0)
}

// doRawTimeout is doRaw with a data-plane timeout override
// (OSS part uploads: 10MB over a slow uplink legitimately
// exceeds the 30s API timeout, and restarting the part from
// zero on every timeout never converges). timeout<=0 or an
// injected HTTPClient keeps the default behaviour.
func (c *baseClient) doRawTimeout(ctx context.Context, method, url string, headers map[string]string, body []byte, timeout time.Duration) (*rawResponse, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, newError(c.provider, KindInvalid, "%s 请求构造失败", c.provider)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	client := c.httpClient()
	if timeout > 0 && c.cfg.HTTPClient == nil {
		client = &http.Client{Timeout: timeout, Transport: sharedTransport}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err // transport error; caller classifies/retries
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	return &rawResponse{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
}

// splitCloudPath splits a cloud path into segments.
func splitCloudPath(p string) []string {
	p = strings.ReplaceAll(p, "\\", "/")
	var out []string
	for _, seg := range strings.Split(p, "/") {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

type jobj map[string]any

func decodeJSON(body []byte) (jobj, error) {
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok {
		return jobj(m), nil
	}
	return jobj{"data": v}, nil
}

func (o jobj) get(keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := o[k]; ok && v != nil {
			return v, true
		}
	}
	return nil, false
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

func asInt(v any) int64 {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n
		}
		if f, err := t.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(t)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return int64(f)
		}
	case bool:
		if t {
			return 1
		}
	}
	return 0
}

func asFloat(v any) float64 {
	switch t := v.(type) {
	case json.Number:
		f, _ := t.Float64()
		return f
	case float64:
		return t
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f
	}
	return 0
}

func truthy(v any) bool { return boolx.ParseAny(v, false) }

func (o jobj) str(keys ...string) string {
	if v, ok := o.get(keys...); ok {
		return asString(v)
	}
	return ""
}

func (o jobj) integer(keys ...string) int64 {
	if v, ok := o.get(keys...); ok {
		return asInt(v)
	}
	return 0
}

func (o jobj) obj(keys ...string) jobj {
	if v, ok := o.get(keys...); ok {
		if m, ok := v.(map[string]any); ok {
			return jobj(m)
		}
	}
	return nil
}

func (o jobj) list(keys ...string) []jobj {
	if v, ok := o.get(keys...); ok {
		if arr, ok := v.([]any); ok {
			out := make([]jobj, 0, len(arr))
			for _, item := range arr {
				if m, ok := item.(map[string]any); ok {
					out = append(out, jobj(m))
				}
			}
			return out
		}
	}
	return nil
}

// serialGate serializes requests with dual-channel priority,
// batch aging, per-channel spacing, and a total-rate window cap
// (playback jumping the queue must not raise the aggregate rate
// beyond the batch-interval budget plus a small burst).
//
// Playback concurrency is opt-in (setPlaybackConcurrency, Guangya
// cold path resolution only; 115 stays at 1): up to N playback
// requests may overlap so paging a huge directory is bounded by
// start spacing instead of sum-of-RTTs. Batch requests stay
// exclusive (run only when nothing else runs), an aged batch
// waiter blocks new playback grants until it runs, and playback
// starts keep their spacing — only the window cap for playback
// switches to the playback-interval budget, since the
// batch-interval cap (≈33 starts/10s at 0.35s) is what made a
// ~65-page cold resolve take ~24s. Batch tickets still count all
// starts against the batch cap, so scans back off after a burst.
type serialGate struct {
	batchInterval    time.Duration
	playbackInterval time.Duration
	batchMaxWait     time.Duration
	batchMaxBurst    int
	window           time.Duration
	burst            int
	maxPlayback      int // concurrent playback grants; 1 = serial

	mu              sync.Mutex
	runningBatch    bool
	runningPlayback int
	seq             int64
	waiters         []*gateTicket
	playbackGrants  int64
	lastStart       time.Time
	starts          []time.Time
}

type gateTicket struct {
	priority        Priority
	seq             int64
	enqueuedAt      time.Time
	grantsAtEnqueue int64
}

func newSerialGate(batchInterval, playbackInterval time.Duration) *serialGate {
	if batchInterval < 0 {
		batchInterval = 0
	}
	if playbackInterval < 0 {
		playbackInterval = 0
	}
	return &serialGate{
		batchInterval:    batchInterval,
		playbackInterval: playbackInterval,
		batchMaxWait:     2 * time.Second,
		batchMaxBurst:    4,
		window:           10 * time.Second,
		burst:            4,
		maxPlayback:      1,
	}
}

// setPlaybackConcurrency allows n overlapping playback requests
// (n < 1 means 1, i.e. fully serial as before).
func (g *serialGate) setPlaybackConcurrency(n int) {
	if n < 1 {
		n = 1
	}
	g.mu.Lock()
	g.maxPlayback = n
	g.mu.Unlock()
}

func (g *serialGate) windowCapFor(p Priority) int {
	base := g.batchInterval
	if p == PriorityPlayback && g.maxPlayback > 1 {
		base = g.playbackInterval
	}
	if g.window <= 0 || base <= 0 {
		return 0
	}
	return int(math.Ceil(float64(g.window)/float64(base))) + g.burst
}

// spacingWaitLocked returns how long until a request of this
// priority may start (spacing + window cap).
func (g *serialGate) spacingWaitLocked(p Priority, now time.Time) time.Duration {
	interval := g.batchInterval
	if p == PriorityPlayback {
		interval = g.playbackInterval
	}
	var wait time.Duration
	if !g.lastStart.IsZero() && interval > 0 {
		if w := g.lastStart.Add(interval).Sub(now); w > wait {
			wait = w
		}
	}
	if cap := g.windowCapFor(p); cap > 0 {
		cutoff := now.Add(-g.window)
		recent := g.starts[:0]
		for _, t := range g.starts {
			if t.After(cutoff) {
				recent = append(recent, t)
			}
		}
		g.starts = recent
		if len(recent) >= cap {
			if w := recent[0].Add(g.window).Sub(now); w > wait {
				wait = w
			}
		}
	}
	return wait
}

func (g *serialGate) boostedBatchLocked(now time.Time) *gateTicket {
	var boosted *gateTicket
	for _, w := range g.waiters {
		if w.priority == PriorityBatch &&
			(now.Sub(w.enqueuedAt) >= g.batchMaxWait ||
				g.playbackGrants-w.grantsAtEnqueue >= int64(g.batchMaxBurst)) {
			if boosted == nil || w.seq < boosted.seq {
				boosted = w
			}
		}
	}
	return boosted
}

func (g *serialGate) chosenLocked(now time.Time) *gateTicket {
	if len(g.waiters) == 0 {
		return nil
	}
	if boosted := g.boostedBatchLocked(now); boosted != nil {
		return boosted
	}
	var playback, first *gateTicket
	for _, w := range g.waiters {
		if first == nil || w.seq < first.seq {
			first = w
		}
		if w.priority == PriorityPlayback &&
			(playback == nil || w.seq < playback.seq) {
			playback = w
		}
	}
	if playback != nil {
		return playback
	}
	return first
}

// canRunLocked reports whether ticket may start now (ignoring
// spacing). Batch is exclusive and follows chosenLocked order;
// playback may overlap up to maxPlayback, FIFO among playback
// waiters, and never jumps an aged batch waiter.
func (g *serialGate) canRunLocked(ticket *gateTicket, now time.Time) bool {
	if ticket.priority == PriorityBatch {
		return !g.runningBatch && g.runningPlayback == 0 &&
			g.chosenLocked(now) == ticket
	}
	if g.runningBatch || g.runningPlayback >= g.maxPlayback {
		return false
	}
	if g.boostedBatchLocked(now) != nil {
		return false
	}
	for _, w := range g.waiters {
		if w.priority == PriorityPlayback && w.seq < ticket.seq {
			return false // earlier playback waiter first
		}
	}
	return true
}

func (g *serialGate) acquire(ctx context.Context, p Priority) error {
	if p != PriorityPlayback {
		p = PriorityBatch
	}
	g.mu.Lock()
	g.seq++
	ticket := &gateTicket{priority: p, seq: g.seq, enqueuedAt: time.Now(), grantsAtEnqueue: g.playbackGrants}
	g.waiters = append(g.waiters, ticket)
	g.mu.Unlock()

	remove := func() {
		g.mu.Lock()
		for i, w := range g.waiters {
			if w == ticket {
				g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
				break
			}
		}
		g.mu.Unlock()
	}

	for {
		if err := ctx.Err(); err != nil {
			remove()
			return err
		}
		g.mu.Lock()
		now := time.Now()
		if g.canRunLocked(ticket, now) {
			wait := g.spacingWaitLocked(p, now)
			if wait <= 0 {
				for i, w := range g.waiters {
					if w == ticket {
						g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
						break
					}
				}
				if p == PriorityPlayback {
					g.runningPlayback++
					g.playbackGrants++
				} else {
					g.runningBatch = true
				}
				g.lastStart = now
				g.starts = append(g.starts, now)
				g.mu.Unlock()
				return nil
			}
			g.mu.Unlock()
			if err := sleepCtx(ctx, minDuration(wait, 50*time.Millisecond)); err != nil {
				remove()
				return err
			}
			continue
		}
		g.mu.Unlock()
		if err := sleepCtx(ctx, 5*time.Millisecond); err != nil {
			remove()
			return err
		}
	}
}

func (g *serialGate) releasePriority(p Priority) {
	g.mu.Lock()
	if p == PriorityPlayback {
		if g.runningPlayback > 0 {
			g.runningPlayback--
		}
	} else {
		g.runningBatch = false
	}
	g.mu.Unlock()
}

// release frees whichever channel is running (tests / single
// outstanding grant). Production code uses releasePriority.
func (g *serialGate) release() {
	g.mu.Lock()
	if g.runningBatch {
		g.runningBatch = false
	} else if g.runningPlayback > 0 {
		g.runningPlayback--
	}
	g.mu.Unlock()
}

// rateLimiter enforces minimum spacing between request starts
// without serializing execution (123).
type rateLimiter struct {
	interval time.Duration
	mu       sync.Mutex
	last     time.Time
}

func (l *rateLimiter) acquire(ctx context.Context) error {
	if l.interval <= 0 {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	slot := now
	if !l.last.IsZero() && l.last.Add(l.interval).After(now) {
		slot = l.last.Add(l.interval)
	}
	l.last = slot
	l.mu.Unlock()
	if wait := slot.Sub(now); wait > 0 {
		return sleepCtx(ctx, wait)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// sortedKeys is a small helper for deterministic map iteration.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
