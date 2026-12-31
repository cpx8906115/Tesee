// Package notifyx sends text notifications to the non-Telegram
// channels copied from Symedia's settings page: 企业微信 (WeCom
// group-robot webhook) and OnePush (custom URL template / Bark /
// Server酱 / PushPlus). Telegram stays in internal/tgbot; the bot
// fans each notice out to notifyx alongside its own send, so these
// channels also work when Telegram is not configured at all.
//
// All configuration is read from store.Settings on every send (the
// settings store caches reads), so toggling a channel or rotating
// a webhook/token in the settings UI takes effect immediately:
//
//	wechat_notify_enabled   0/1
//	wechat_webhook_url      secret; 企业微信群机器人 webhook 完整 URL
//	onepush_notify_enabled  0/1
//	onepush_provider        custom|bark|serverchan|pushplus
//	onepush_url             custom: URL 模板（{title}/{content} 占位，GET）
//	                        bark: 基址，如 https://api.day.app/<key>
//	onepush_token           secret; bark 的 key / Server酱 sendkey /
//	                        PushPlus token（custom 不用）
//	notify_event_archive    归档事件开关，默认开
//	notify_event_subs       订阅事件开关，默认开
//	notify_event_sync       同步任务完成事件开关，默认关
//
// Errors never echo the webhook URL or token: failures report only
// the provider and the HTTP status / provider error code.
package notifyx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
)

// Setting keys (whitelisted in settingsapi; the two secret keys are
// stored encrypted there).
const (
	KeyWeChatEnabled   = "wechat_notify_enabled"
	KeyWeChatWebhook   = "wechat_webhook_url"
	KeyOnePushEnabled  = "onepush_notify_enabled"
	KeyOnePushProvider = "onepush_provider"
	KeyOnePushURL      = "onepush_url"
	KeyOnePushToken    = "onepush_token"

	KeyEventArchive = "notify_event_archive"
	KeyEventSubs    = "notify_event_subs"
	KeyEventSync    = "notify_event_sync"
)

// Events gated by the notify_event_* switches.
const (
	EventArchive = "archive"
	EventSubs    = "subs"
	EventSync    = "sync"
)

// Channels accepted by Test.
const (
	ChannelWeChat  = "wechat"
	ChannelOnePush = "onepush"
)

// OnePush providers (onepush_provider values).
const (
	ProviderCustom     = "custom"
	ProviderBark       = "bark"
	ProviderServerChan = "serverchan"
	ProviderPushPlus   = "pushplus"
)

const (
	// requestTimeout bounds each channel send.
	requestTimeout = 10 * time.Second

	defaultBarkBase       = "https://api.day.app"
	defaultServerChanBase = "https://sctapi.ftqq.com"
	defaultPushPlusURL    = "https://www.pushplus.plus/send"

	// weChatTextLimit is the 企业微信群机器人 text content limit
	// (2048 bytes); longer notices are truncated rune-safely
	// instead of failing with errcode 40058.
	weChatTextLimit = 2048

	defaultTitle = "Tesea 通知"
)

// Settings is the read side of store.Settings (secret values are
// decrypted transparently by Get).
type Settings interface {
	Get(ctx context.Context, key, def string) (string, error)
}

// Notifier dispatches notices to the enabled 企业微信/OnePush
// channels. The zero value (or nil Settings) sends nothing and
// reports no error from Send, mirroring a Bot without Settings.
type Notifier struct {
	Settings Settings
	// HTTPClient may be injected (tests); nil uses
	// httpx.NewClient (proxy/NO_PROXY aware) with a 10s timeout.
	HTTPClient *http.Client

	// Endpoint overrides for self-hosted services and tests;
	// empty uses the public defaults. BarkBaseURL only applies
	// when onepush_url is empty and the key comes from
	// onepush_token.
	BarkBaseURL       string
	ServerChanBaseURL string
	PushPlusURL       string

	// retryBase is the first transient-failure retry delay
	// (doubles per attempt); tests shrink it. Zero = 2s.
	retryBase time.Duration
}

// New builds a Notifier over settings with the shared proxied
// HTTP client.
func New(settings Settings) *Notifier {
	return &Notifier{
		Settings:   settings,
		HTTPClient: httpx.NewClient(requestTimeout),
	}
}

func (n *Notifier) client() *http.Client {
	if n.HTTPClient != nil {
		return n.HTTPClient
	}
	return httpx.NewClient(requestTimeout)
}

func (n *Notifier) get(ctx context.Context, key string) (string, error) {
	raw, err := n.Settings.Get(ctx, key, "")
	if err != nil {
		return "", fmt.Errorf("notifyx: 读取通知配置失败（%s）", key)
	}
	return strings.TrimSpace(raw), nil
}

func (n *Notifier) getBool(ctx context.Context, key string, def bool) (bool, error) {
	raw, err := n.get(ctx, key)
	if err != nil {
		return false, err
	}
	return boolx.Parse(raw, def), nil
}

// eventEnabled applies the notify_event_* switch for event.
// Unknown events fall under the subs switch (the generic bucket),
// matching the kind mapping in tgbot.Notify.
func (n *Notifier) eventEnabled(ctx context.Context, event string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case EventArchive:
		return n.getBool(ctx, KeyEventArchive, true)
	case EventSync:
		return n.getBool(ctx, KeyEventSync, false)
	default: // EventSubs and anything else
		return n.getBool(ctx, KeyEventSubs, true)
	}
}

// Send fans one notice out to every enabled channel, subject to
// the event switch. No channel enabled (or the event switched
// off) is not an error: it returns nil without any request.
// Enabled channels are sent in parallel; failures are joined in
// channel order （企业微信 first) and never contain URLs/tokens.
func (n *Notifier) Send(ctx context.Context, event, title, text string) error {
	if n == nil || n.Settings == nil {
		return nil
	}
	on, err := n.eventEnabled(ctx, event)
	if err != nil {
		return err
	}
	if !on {
		return nil
	}
	weChatOn, err := n.getBool(ctx, KeyWeChatEnabled, false)
	if err != nil {
		return err
	}
	onePushOn, err := n.getBool(ctx, KeyOnePushEnabled, false)
	if err != nil {
		return err
	}
	if !weChatOn && !onePushOn {
		return nil
	}
	title, text = normalize(title, text)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	if weChatOn {
		wg.Add(1)
		go func() {
			defer logx.Recover(nil, "notify-wechat")
			defer wg.Done()
			errs[0] = n.retryTransient(ctx, func() error {
				return n.sendWeChat(ctx, title, text)
			})
		}()
	}
	if onePushOn {
		wg.Add(1)
		go func() {
			defer logx.Recover(nil, "notify-onepush")
			defer wg.Done()
			errs[1] = n.retryTransient(ctx, func() error {
				return n.sendOnePush(ctx, title, text)
			})
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// retryTransient retries one channel send on transient
// failures only (network error, HTTP 429/5xx): bounded at 3
// total tries with backoff (A4). Configuration/provider
// errors (missing webhook, errcode, HTTP 4xx) return at once —
// retrying them only delays the caller. Per-channel retry
// also avoids re-sending to a channel that already succeeded.
func (n *Notifier) retryTransient(ctx context.Context, send func() error) error {
	base := n.retryBase
	if base <= 0 {
		base = 2 * time.Second
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(base << (attempt - 1)):
			}
		}
		if err = send(); err == nil || !transientSendError(err) {
			return err
		}
	}
	return err
}

func transientSendError(err error) bool {
	msg := err.Error()
	if strings.Contains(msg, "网络错误") {
		return true
	}
	for _, code := range []string{"HTTP 429", "HTTP 500", "HTTP 502", "HTTP 503", "HTTP 504"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

// Test sends a fixed test notice on one channel
// (wechat|onepush), ignoring the event switches and the channel's
// enabled flag so the settings page can verify a configuration
// before turning it on. Missing configuration returns a clear
// Chinese error naming the field to fill.
func (n *Notifier) Test(ctx context.Context, channel string) error {
	if n == nil || n.Settings == nil {
		return errors.New("notifyx: 通知配置不可用（Settings 未注入）")
	}
	title := "Tesea 测试通知"
	text := "这是一条来自 Tesea 的测试通知，渠道配置正常。"
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case ChannelWeChat:
		return n.sendWeChat(ctx, title, text)
	case ChannelOnePush:
		return n.sendOnePush(ctx, title, text)
	default:
		return fmt.Errorf("notifyx: 未知通知渠道 %q（应为 wechat 或 onepush）", channel)
	}
}

// normalize fills the title/text fallbacks every channel needs:
// a title for Bark/Server酱/PushPlus, a body for all of them.
func normalize(title, text string) (string, string) {
	title = strings.TrimSpace(title)
	text = strings.TrimSpace(text)
	if title == "" {
		title = defaultTitle
	}
	if text == "" {
		text = title
	}
	return title, text
}

// combine renders title+text as one body for channels without a
// separate title field （企业微信）, without repeating the title
// when the text already starts with it.
func combine(title, text string) string {
	if title == "" || strings.HasPrefix(text, title) {
		return text
	}
	return title + "\n" + text
}

// sendWeChat posts {"msgtype":"text","text":{"content":...}} to
// the 企业微信群机器人 webhook.
func (n *Notifier) sendWeChat(ctx context.Context, title, text string) error {
	webhook, err := n.get(ctx, KeyWeChatWebhook)
	if err != nil {
		return err
	}
	if webhook == "" {
		return errors.New("企业微信通知未配置：请填写 Webhook URL（wechat_webhook_url）")
	}
	if !validHTTPURL(webhook) {
		return errors.New("企业微信 Webhook URL 无效：请填写完整的 http(s) 地址（wechat_webhook_url）")
	}
	content := truncateBytes(combine(title, text), weChatTextLimit)
	body, err := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]any{"content": content},
	})
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ChannelWeChat)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ChannelWeChat)
	}
	req.Header.Set("Content-Type", "application/json")
	return n.do(ctx, ChannelWeChat, req, true)
}

// sendOnePush dispatches on onepush_provider. An empty provider
// means custom (the URL-template mode), matching the settings
// page default.
func (n *Notifier) sendOnePush(ctx context.Context, title, text string) error {
	provider, err := n.get(ctx, KeyOnePushProvider)
	if err != nil {
		return err
	}
	provider = strings.ToLower(provider)
	if provider == "" {
		provider = ProviderCustom
	}
	rawURL, err := n.get(ctx, KeyOnePushURL)
	if err != nil {
		return err
	}
	token, err := n.get(ctx, KeyOnePushToken)
	if err != nil {
		return err
	}
	switch provider {
	case ProviderCustom:
		return n.sendOnePushCustom(ctx, rawURL, title, text)
	case ProviderBark:
		return n.sendBark(ctx, rawURL, token, title, text)
	case ProviderServerChan:
		return n.sendServerChan(ctx, rawURL, token, title, text)
	case ProviderPushPlus:
		return n.sendPushPlus(ctx, rawURL, token, title, text)
	default:
		return fmt.Errorf("OnePush provider 不支持：%q（应为 custom/bark/serverchan/pushplus）", provider)
	}
}

// sendOnePushCustom GETs the URL template with {title}/{content}
// replaced by their QueryEscape forms.
func (n *Notifier) sendOnePushCustom(ctx context.Context, tmpl, title, text string) error {
	if tmpl == "" {
		return errors.New("OnePush 未配置：custom 模式请填写 URL 模板（onepush_url，含 {title}/{content} 占位）")
	}
	target := strings.NewReplacer(
		"{title}", url.QueryEscape(title),
		"{content}", url.QueryEscape(text),
	).Replace(tmpl)
	if !validHTTPURL(target) {
		return errors.New("OnePush custom URL 模板无效：替换后不是完整的 http(s) 地址（onepush_url）")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ProviderCustom)
	}
	// Custom endpoints have no standard response code; HTTP
	// status alone decides.
	return n.do(ctx, ProviderCustom, req, false)
}

// sendBark GETs <base>/<title>/<content> with path-escaped
// segments. The base comes from onepush_url when set
// (https://api.day.app/<key>, or a bare host plus the token as
// key); with no URL the token is the key on the public Bark
// service.
func (n *Notifier) sendBark(ctx context.Context, rawURL, token, title, text string) error {
	base := strings.TrimRight(rawURL, "/")
	switch {
	case base != "":
		if !validHTTPURL(base) {
			return errors.New("OnePush bark 基址无效：请填写完整的 http(s) 地址（onepush_url，如 https://api.day.app/<key>）")
		}
		if u, _ := url.Parse(base); strings.Trim(u.Path, "/") == "" {
			// Bare host: the key must come from the token.
			if token == "" {
				return errors.New("OnePush 未配置：bark 模式请填写 onepush_token（key），或把 key 写进 onepush_url 基址")
			}
			base += "/" + url.PathEscape(token)
		}
	case token != "":
		host := strings.TrimRight(n.BarkBaseURL, "/")
		if host == "" {
			host = defaultBarkBase
		}
		base = host + "/" + url.PathEscape(token)
	default:
		return errors.New("OnePush 未配置：bark 模式请填写 onepush_token（key），或把 key 写进 onepush_url 基址")
	}
	target := base + "/" + url.PathEscape(title) + "/" + url.PathEscape(text)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ProviderBark)
	}
	return n.do(ctx, ProviderBark, req, true)
}

// sendServerChan POSTs form title/desp to
// https://sctapi.ftqq.com/<sendkey>.send. The sendkey comes from
// onepush_token; onepush_url is only a fallback (a bare sendkey,
// or a full endpoint URL for self-hosted relays).
func (n *Notifier) sendServerChan(ctx context.Context, rawURL, token, title, text string) error {
	target := ""
	switch {
	case token != "":
		base := strings.TrimRight(n.ServerChanBaseURL, "/")
		if base == "" {
			base = defaultServerChanBase
		}
		target = base + "/" + url.PathEscape(token) + ".send"
	case rawURL != "" && validHTTPURL(rawURL):
		target = rawURL
	case rawURL != "":
		base := strings.TrimRight(n.ServerChanBaseURL, "/")
		if base == "" {
			base = defaultServerChanBase
		}
		target = base + "/" + url.PathEscape(rawURL) + ".send"
	default:
		return errors.New("OnePush 未配置：serverchan 模式请填写 onepush_token（Server酱 sendkey）")
	}
	form := url.Values{"title": {title}, "desp": {text}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target,
		strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ProviderServerChan)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return n.do(ctx, ProviderServerChan, req, true)
}

// sendPushPlus POSTs JSON {token,title,content} to PushPlus. The
// token comes from onepush_token (onepush_url as bare-token
// fallback).
func (n *Notifier) sendPushPlus(ctx context.Context, rawURL, token, title, text string) error {
	if token == "" && rawURL != "" && !validHTTPURL(rawURL) {
		token = rawURL
	}
	if token == "" {
		return errors.New("OnePush 未配置：pushplus 模式请填写 onepush_token（PushPlus token）")
	}
	endpoint := n.PushPlusURL
	if endpoint == "" {
		endpoint = defaultPushPlusURL
	}
	body, err := json.Marshal(map[string]any{
		"token":   token,
		"title":   title,
		"content": text,
	})
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ProviderPushPlus)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（请求构造）", ProviderPushPlus)
	}
	req.Header.Set("Content-Type", "application/json")
	return n.do(ctx, ProviderPushPlus, req, true)
}

// do executes req with a 10s bound and maps every failure to a
// sanitized error: provider + HTTP status / provider code only,
// never the URL or token (http errors would echo both). When
// checkCode is set, a parseable JSON body carrying a non-success
// errcode （企业微信， 0 = ok) or code (Bark/PushPlus 200,
// Server酱 0) is a failure even on HTTP 200; unparseable bodies
// on 2xx count as success.
func (n *Notifier) do(ctx context.Context, provider string, req *http.Request, checkCode bool) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := n.client().Do(req.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("notifyx: %s 发送失败（网络错误）", provider)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notifyx: %s 发送失败（HTTP %d）", provider, resp.StatusCode)
	}
	if checkCode {
		var ack struct {
			ErrCode *int `json:"errcode"`
			Code    *int `json:"code"`
		}
		if json.Unmarshal(body, &ack) == nil {
			if ack.ErrCode != nil && *ack.ErrCode != 0 {
				return fmt.Errorf("notifyx: %s 发送失败（errcode=%d）", provider, *ack.ErrCode)
			}
			if ack.Code != nil && *ack.Code != 0 && *ack.Code != 200 {
				return fmt.Errorf("notifyx: %s 发送失败（code=%d）", provider, *ack.Code)
			}
		}
	}
	return nil
}

func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// truncateBytes caps s at limit bytes on a rune boundary, marking
// the cut with an ellipsis.
func truncateBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := s[:limit-len("…")]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}
