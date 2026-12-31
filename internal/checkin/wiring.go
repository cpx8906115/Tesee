package checkin

// Batch-6 wiring: the daily check-in sources — 聚影 (jying),
// HDHaven and 115 （枫叶） — with Tesee's source names, so
// imported checkin history lines up. HDHaven/聚影 reuse the
// unlock clients' Checkin; 115's points-sign endpoint is
// implemented here (the drives package has no check-in yet).
//
// Execution stays behind the engine's Enabled gate, wired to
// cloud_write_enabled (the master cloud-write gate). The 115
// toggle: p115_checkin_enabled, default off on new installs
// (v44 seeds existing installs that relied on default-on).
// A source whose login state is absent reports Skipped instead of
// failing the day.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// Source names (checkin_records.source), matching Tesee.
const (
	SourceJying   = "jying"
	SourceHDHaven = "hdhaven"
	SourceP115    = "p115"
)

// defaultWiring builds the sources and the write gate from
// settings. Returns nil sources when settings is not the real
// store (tests inject their own sources).
func defaultWiring(settings Settings) ([]Source, func(ctx context.Context) bool) {
	st, ok := settings.(*store.Settings)
	if !ok || st == nil {
		return nil, nil
	}
	return DefaultSources(st), func(ctx context.Context) bool {
		return subs.WriteEnabled(ctx, st)
	}
}

// DefaultSources returns the production check-in sources.
// Login state is re-read from settings on every attempt, so a
// re-login applies without restart.
func DefaultSources(settings *store.Settings) []Source {
	return []Source{
		&unlockCheckinSource{name: SourceJying, source: unlock.SourceJying, settings: settings},
		&unlockCheckinSource{name: SourceHDHaven, source: unlock.SourceHDHaven, settings: settings},
		&P115Source{Settings: settings},
	}
}

func toggleOn(ctx context.Context, settings *store.Settings, key string) bool {
	if key == "" || settings == nil {
		return true
	}
	v, _ := settings.Get(ctx, key, "0")
	return boolx.Parse(v, false)
}

// unlockCheckinSource adapts an unlock.Client's Checkin.
type unlockCheckinSource struct {
	name     string
	source   string // unlock source id
	settings *store.Settings
	// clientsOverride lets tests inject mock-backed clients.
	clientsOverride *subs.UnlockClients
}

func (s *unlockCheckinSource) Name() string { return s.name }

func (s *unlockCheckinSource) Checkin(ctx context.Context) (Result, error) {
	clients := s.clientsOverride
	if clients == nil {
		clients = subs.NewUnlockClients(ctx, s.settings)
	}
	if !clients.Configured(s.source) {
		return Result{Skipped: true, Detail: "未配置登录态，跳过"}, nil
	}
	// A known 风控 restriction (shared cooldown) must not be
	// re-hit by check-in at all today — not even after the 6h
	// cooldown expires (2026-12-20: expiry 12:30, retry job
	// re-hit at 12:45 and re-seeded the cooldown to 18:45).
	// NoRetry makes it terminal for the local day; tomorrow's
	// daily pass is the single fresh probe. Attempt refunded.
	if until := subs.SourceCooldownUntil(ctx, s.settings, clients,
		s.source, s.settings.Pool()); until.After(time.Now()) {
		return Result{Skipped: true, NoRetry: true,
			Detail: "风控冷却中（至 " + until.Format("01-02 15:04:05") +
				"），今日不再重试，明日只试一次"}, nil
	}
	res, err := clients.Client(s.source).Checkin(ctx)
	if err != nil {
		if _, restricted := subs.MaybeStartSourceCooldown(ctx,
			s.settings, clients, s.source, err); restricted {
			// The probe itself hit the restriction: seed the
			// shared cooldown (above) and stop for today, so
			// the retry job cannot re-hit after expiry.
			return Result{NoRetry: true,
				Detail: "风控限制，今日不再重试，明日只试一次"}, err
		}
		return Result{}, err
	}
	return Result{AlreadyDone: res.Already, Points: res.Points, Detail: res.Message}, nil
}

// --- 115 points sign-in -------------------------------------------------------

// P115Source is the 115 daily sign-in （枫叶）: GET the sign status
// first (already signed today => no POST), otherwise POST the
// sha1(uid-Points_Sign@#115-<ts>) token. Ported from Tesee's
// live-verified client (2026-12-11). Cookie is read from the
// p115_cookie secret per attempt and never logged.
type P115Source struct {
	Settings *store.Settings
	// SignURL / BalanceURL override endpoints (tests).
	SignURL    string
	BalanceURL string
	// Client defaults to a 30s-timeout http.Client.
	Client *http.Client
	Now    func() time.Time
}

const (
	p115SignURL    = "https://proapi.115.com/android/2.0/user/points_sign"
	p115BalanceURL = "https://points.115.com/api/1.0/web/1.0/user/balance"
	p115UA         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
)

func (s *P115Source) Name() string { return SourceP115 }

func (s *P115Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *P115Source) httpClient() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return httpx.NewClient(30 * time.Second)
}

type p115Payload struct {
	State     bool           `json:"state"`
	Errno     json.Number    `json:"errno"`
	ErrNo     json.Number    `json:"errNo"`
	ErrorCode json.Number    `json:"error_code"`
	Code      json.Number    `json:"code"`
	Msg       string         `json:"msg"`
	Message   string         `json:"message"`
	Error     string         `json:"error"`
	Data      map[string]any `json:"data"`
}

func (p *p115Payload) errno() int64 {
	for _, n := range []json.Number{p.Errno, p.ErrNo, p.ErrorCode, p.Code} {
		if v, err := n.Int64(); err == nil && v != 0 {
			return v
		}
	}
	return 0
}

func (p *p115Payload) msg() string {
	for _, m := range []string{p.Msg, p.Message, p.Error} {
		if strings.TrimSpace(m) != "" {
			return m
		}
	}
	return ""
}

func p115Int(data map[string]any, key string) (int, bool) {
	v, ok := data[key]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return int(t), true
	case json.Number:
		f, err := t.Float64()
		return int(f), err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return int(f), err == nil
	}
	return 0, false
}

// request performs one points-API call; non-JSON bodies yield an
// empty payload (classified by status/errno upstream, as in Tesee).
func (s *P115Source) request(ctx context.Context, cookie, method, rawURL string, form url.Values) (int, *p115Payload, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", p115UA)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Origin", "https://115.com")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err // never echo the URL
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	payload := &p115Payload{}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	_ = dec.Decode(payload)
	return resp.StatusCode, payload, nil
}

func p115AuthError(status int, payload *p115Payload) bool {
	if status == 401 || status == 403 || status == 405 {
		return true
	}
	if payload == nil {
		return false
	}
	if e := payload.errno(); e == 99 || e == 40101032 {
		return true
	}
	for _, hint := range []string{"登录", "未登录", "失效", "重新登录"} {
		if strings.Contains(payload.msg(), hint) {
			return true
		}
	}
	return false
}

func p115UID(cookie string) (string, bool) {
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "UID=") {
			head := strings.SplitN(strings.TrimPrefix(part, "UID="), "_", 2)[0]
			if head != "" {
				if _, err := strconv.ParseInt(head, 10, 64); err == nil {
					return head, true
				}
			}
		}
	}
	return "", false
}

func (s *P115Source) balance(ctx context.Context, cookie string) (int, bool) {
	rawURL := s.BalanceURL
	if rawURL == "" {
		rawURL = p115BalanceURL
	}
	status, payload, err := s.request(ctx, cookie, http.MethodGet, rawURL, nil)
	if err != nil || status != 200 || payload == nil {
		return 0, false
	}
	return p115Int(payload.Data, "balance")
}

func (s *P115Source) Checkin(ctx context.Context) (Result, error) {
	if !toggleOn(ctx, s.Settings, "p115_checkin_enabled") {
		return Result{Skipped: true, Detail: "115 自动签到已关闭"}, nil
	}
	cookie := ""
	if s.Settings != nil {
		v, _ := s.Settings.Get(ctx, "p115_cookie", "")
		cookie = strings.TrimSpace(v)
	}
	if cookie == "" {
		// Sign-in is enabled but the login state is gone:
		// explicit failure (A6), not a skipped success.
		return Result{}, fmt.Errorf("115 登录态丢失（p115_cookie 为空），请重新扫码登录")
	}
	signURL := s.SignURL
	if signURL == "" {
		signURL = p115SignURL
	}

	status, payload, err := s.request(ctx, cookie, http.MethodGet, signURL, nil)
	if err != nil {
		return Result{}, fmt.Errorf("115 签到状态查询失败：%w", err)
	}
	if status != 200 || !payload.State {
		if p115AuthError(status, payload) {
			return Result{}, fmt.Errorf("115 登录失效，请重新扫码登录")
		}
		return Result{}, fmt.Errorf("115 签到状态查询失败（HTTP %d）%s", status, msgSuffix(payload))
	}
	continuous, _ := p115Int(payload.Data, "continuous_day")
	if signed, _ := p115Int(payload.Data, "is_sign_today"); signed != 0 {
		detail := "今日已签到"
		if continuous > 0 {
			detail += fmt.Sprintf("，连续 %d 天", continuous)
		}
		if bal, ok := s.balance(ctx, cookie); ok {
			detail += fmt.Sprintf("，枫叶余额 %d", bal)
		}
		return Result{AlreadyDone: true, Detail: detail}, nil
	}

	uid, ok := p115UID(cookie)
	if !ok {
		return Result{}, fmt.Errorf("115 登录失效，请重新扫码登录")
	}
	tokenTime := s.now().Unix()
	sum := sha1.Sum([]byte(fmt.Sprintf("%s-Points_Sign@#115-%d", uid, tokenTime)))
	form := url.Values{
		"token":      {hex.EncodeToString(sum[:])},
		"token_time": {strconv.FormatInt(tokenTime, 10)},
	}
	status, payload, err = s.request(ctx, cookie, http.MethodPost, signURL, form)
	if err != nil {
		return Result{}, fmt.Errorf("115 签到失败：%w", err)
	}
	if status != 200 || !payload.State {
		if strings.Contains(payload.msg(), "已签到") || strings.Contains(payload.msg(), "已经签到") {
			return Result{AlreadyDone: true, Detail: "今日已签到"}, nil
		}
		if p115AuthError(status, payload) {
			return Result{}, fmt.Errorf("115 登录失效，请重新扫码登录")
		}
		return Result{}, fmt.Errorf("115 签到失败（HTTP %d）%s", status, msgSuffix(payload))
	}
	points, _ := p115Int(payload.Data, "points_num")
	if c, ok := p115Int(payload.Data, "continuous_day"); ok && c > 0 {
		continuous = c
	}
	detail := "签到成功"
	if continuous > 0 {
		detail += fmt.Sprintf("，连续 %d 天", continuous)
	}
	if bal, ok := s.balance(ctx, cookie); ok {
		detail += fmt.Sprintf("，枫叶余额 %d", bal)
	}
	return Result{Points: points, Detail: detail}, nil
}

func msgSuffix(payload *p115Payload) string {
	if payload == nil {
		return ""
	}
	if m := strings.TrimSpace(payload.msg()); m != "" {
		return "：" + truncate(m, 200)
	}
	if e := payload.errno(); e != 0 {
		return fmt.Sprintf("（errno %d）", e)
	}
	return ""
}
