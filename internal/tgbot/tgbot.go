// Package tgbot is Tesea's Telegram bot: a Bot API
// client (getUpdates long polling with a persisted offset,
// sendMessage, sendPhoto by URL), an admin-only link inbox
// (HDHaven/聚影/115/光鸭 share links handed to an injected
// handler), rich archive notifications in Tesee's exact format,
// and daily-brief sending.
//
// Polling is gated by tg_poll_enabled: a second getUpdates
// poller on the same token would fight with HTTP 409
// conflicts. Poll
// returns immediately while disabled, and when enabled it holds a
// PostgreSQL advisory lock so only one Tesea instance polls.
package tgbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Setting keys. The token is stored encrypted (secret).
const (
	KeyToken       = "tg_bot_token"
	KeyAdminID     = "tg_admin_id"
	KeyPollEnabled = "tg_poll_enabled"
	KeyOffset      = "tg_update_offset"
	KeyHeartbeat   = "tg_poll_heartbeat"
)

// ErrNotConfigured: token or admin id missing.
var ErrNotConfigured = errors.New("tgbot: tg_bot_token / tg_admin_id 未配置")

// ErrPollLocked: another instance already polls this bot.
var ErrPollLocked = errors.New("tgbot: 已有实例在轮询（advisory lock 被占用）")

// ErrConflict: Telegram reports another getUpdates consumer (409)
// repeatedly — the live Tesee bot is probably still polling.
var ErrConflict = errors.New("tgbot: getUpdates 冲突（409），可能仍有其他实例/Tesee 在轮询")

const defaultBaseURL = "https://api.telegram.org"

// Config is the bot's runtime configuration.
type Config struct {
	Token    string
	AdminIDs []int64 // first is the notify target
	// AllowedIDs (tg_allowed_user_ids) may also command the bot
	// but never receive notifications. Empty = admins only.
	AllowedIDs  []int64
	PollEnabled bool
}

// IsAdmin reports whether userID may command the bot (admins
// plus the tg_allowed_user_ids allowlist).
func (c Config) IsAdmin(userID int64) bool {
	if userID == 0 {
		return false
	}
	for _, ids := range [][]int64{c.AdminIDs, c.AllowedIDs} {
		for _, id := range ids {
			if id == userID {
				return true
			}
		}
	}
	return false
}

// NotifyTarget is the chat archive notices / briefs go to.
func (c Config) NotifyTarget() int64 {
	if len(c.AdminIDs) == 0 {
		return 0
	}
	return c.AdminIDs[0]
}

// LinkHandler processes one detected link and returns the reply
// text. Injected by the wiring layer (unlock/transfer/archive
// live outside this package).
// LinkHandler processes one detected link from a chat; chatID
// binds any pending-confirmation stash to that chat (P3-12).
type LinkHandler func(ctx context.Context, chatID int64, link Link) (string, error)

// Bot is the Telegram bot. Store/Settings may be nil when
// LoadConfig is injected (tests); offset persistence and the
// advisory lock then degrade to in-memory / heartbeat behaviour.
type Bot struct {
	Store    *store.Store
	Settings *store.Settings

	// BaseURL overrides the Bot API root (tests); default
	// https://api.telegram.org.
	BaseURL string
	// HTTPClient may be injected; nil uses a default client. The
	// request context bounds each call (long-poll aware).
	HTTPClient *http.Client
	// Handler processes detected links; nil replies 未配置.
	Handler LinkHandler
	// Confirm processes an admin 确认/取消 reply (pending unlock
	// confirmation flow). Nil = such replies get the help text.
	Confirm func(ctx context.Context, chatID int64, text string) (string, error)
	// LoadConfig overrides settings-based configuration.
	LoadConfig func(ctx context.Context) (Config, error)
	// PollTimeoutSec is the getUpdates long-poll wait (default 25).
	PollTimeoutSec int
	Logger         *slog.Logger
	Now            func() time.Time

	offset int64 // in-memory fallback when Settings is nil
	owner  string
	links  *linkWiring // shared TG/manual link chain, set by New
}

// LinkService returns the manual-transfer facade over the same
// link chain the bot uses, or nil when the bot was built without
// store/settings.
func (b *Bot) LinkService() *LinkService {
	if b.links == nil {
		return nil
	}
	return &LinkService{w: b.links}
}

// New builds a Bot wired to the store and settings. Batch-6
// wiring: the default link handler (HDHaven unlock via the
// gated unlock engine, 115/光鸭 share transfer, 确认/取消
// confirmation flow) is installed here; polling itself stays off
// until tg_poll_enabled=1 (409 protection),
// and every write path additionally requires cloud_write_enabled.
func New(st *store.Store, settings *store.Settings) *Bot {
	b := &Bot{Store: st, Settings: settings, PollTimeoutSec: 25}
	if st != nil && settings != nil {
		w := newLinkWiring(st, settings)
		b.links = w
		b.Handler = w.HandleLink
		b.Confirm = w.HandleConfirm
	}
	return b
}

func (b *Bot) log() *slog.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return slog.Default()
}

func (b *Bot) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bot) baseURL() string {
	if strings.TrimSpace(b.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(b.BaseURL), "/")
	}
	return defaultBaseURL
}

func (b *Bot) httpClient() *http.Client {
	if b.HTTPClient != nil {
		return b.HTTPClient
	}
	// Timeout must exceed the getUpdates long-poll (default
	// 25s) or every poll would abort client-side; without any
	// timeout a hung connection wedged polling/notify forever
	// (2026-12-15 A组). PollTimeoutSec is configurable, so
	// derive from it with headroom.
	poll := b.PollTimeoutSec
	if poll <= 0 {
		poll = 25
	}
	return httpx.NewClient(time.Duration(poll+15) * time.Second)
}

func parseAdminIDs(raw string) []int64 {
	var out []int64
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ' ' || r == '\t' || r == '\n' || r == ';'
	}) {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id != 0 {
			out = append(out, id)
		}
	}
	return out
}

// Config loads the bot configuration: token from the encrypted
// tg_bot_token setting, admin ids from tg_admin_id (comma list
// tolerated, first is the notify target), tg_poll_enabled default
// off.
func (b *Bot) Config(ctx context.Context) (Config, error) {
	if b.LoadConfig != nil {
		return b.LoadConfig(ctx)
	}
	if b.Settings == nil {
		return Config{}, ErrNotConfigured
	}
	token, err := b.Settings.Get(ctx, KeyToken, "")
	if err != nil {
		return Config{}, err
	}
	adminRaw, _ := b.Settings.Get(ctx, KeyAdminID, "")
	if adminRaw == "" {
		adminRaw, _ = b.Settings.Get(ctx, "tg_chat_id", "")
	}
	allowedRaw, _ := b.Settings.Get(ctx, "tg_allowed_user_ids", "")
	pollRaw, _ := b.Settings.Get(ctx, KeyPollEnabled, "0")
	return Config{
		Token:       strings.TrimSpace(token),
		AdminIDs:    parseAdminIDs(adminRaw),
		AllowedIDs:  parseAdminIDs(allowedRaw),
		PollEnabled: boolx.Parse(pollRaw, false),
	}, nil
}

// PollEnabled reports the tg_poll_enabled gate (default off).
func (b *Bot) PollEnabled(ctx context.Context) bool {
	cfg, err := b.Config(ctx)
	return err == nil && cfg.PollEnabled
}

// APIError is a Telegram Bot API failure. It never contains the
// bot token or the request URL.
type APIError struct {
	Method      string
	Code        int
	Description string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s 失败（%d）：%s", e.Method, e.Code, e.Description)
}

// call invokes one Bot API method. The token only ever appears in
// the request URL path; network errors are reported without the
// URL (http errors would otherwise echo it, token included), and
// descriptions pass through logx redaction.
func (b *Bot) call(ctx context.Context, cfg Config, method string, payload any) (json.RawMessage, error) {
	if cfg.Token == "" {
		return nil, ErrNotConfigured
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	url := b.baseURL() + "/bot" + cfg.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, &APIError{Method: method, Description: "请求构造失败"}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &APIError{Method: method, Description: "网络请求失败"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, &APIError{Method: method, Code: resp.StatusCode,
			Description: "返回了非 JSON 响应"}
	}
	if !envelope.OK {
		code := envelope.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return nil, &APIError{Method: method, Code: code,
			Description: logx.Redact(envelope.Description)}
	}
	return envelope.Result, nil
}

// SendMessage sends plain text to a chat.
func (b *Bot) SendMessage(ctx context.Context, chatID int64, text string) error {
	cfg, err := b.Config(ctx)
	if err != nil {
		return err
	}
	return b.sendMessage(ctx, cfg, chatID, text)
}

func (b *Bot) sendMessage(ctx context.Context, cfg Config, chatID int64, text string) error {
	if chatID == 0 {
		return ErrNotConfigured
	}
	_, err := b.call(ctx, cfg, "sendMessage", map[string]any{
		"chat_id": chatID, "text": text,
	})
	return err
}

func (b *Bot) sendPhoto(ctx context.Context, cfg Config, chatID int64, photoURL, caption string) error {
	if chatID == 0 || strings.TrimSpace(photoURL) == "" {
		return ErrNotConfigured
	}
	_, err := b.call(ctx, cfg, "sendPhoto", map[string]any{
		"chat_id": chatID, "photo": photoURL,
		"caption": truncateRunes(caption, 1024),
	})
	return err
}

// SendBrief sends the daily brief (or any admin notice) to the
// admin chat.
func (b *Bot) SendBrief(ctx context.Context, text string) error {
	cfg, err := b.Config(ctx)
	if err != nil {
		return err
	}
	if cfg.NotifyTarget() == 0 {
		return ErrNotConfigured
	}
	return b.sendMessage(ctx, cfg, cfg.NotifyTarget(), text)
}

func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-1]) + "…"
}

// Update / Message / User / Chat are the Bot API shapes we consume.
type Update struct {
	ID      int64    `json:"update_id"`
	Message *Message `json:"message"`
}

type Message struct {
	ID      int64  `json:"message_id"`
	From    *User  `json:"from"`
	Chat    Chat   `json:"chat"`
	Text    string `json:"text"`
	Caption string `json:"caption"`
	// Entities / CaptionEntities carry hidden text_link URLs —
	// a forwarded channel post's 「直达链接」 anchor has no visible
	// URL, the resource address lives only here.
	Entities        []MessageEntity       `json:"entities"`
	CaptionEntities []MessageEntity       `json:"caption_entities"`
	ReplyMarkup     *InlineKeyboardMarkup `json:"reply_markup"`
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// BotFullInfo is the Bot API 10.5+ getMe return type, split out
// from User on 2026-11-22. Bot-only capability fields live here,
// not on User; message senders still arrive as User above.
type BotFullInfo struct {
	ID                         int64    `json:"id"`
	IsBot                      bool     `json:"is_bot"`
	FirstName                  string   `json:"first_name"`
	Username                   string   `json:"username"`
	ActiveUsernames            []string `json:"active_usernames"`
	CanJoinGroups              bool     `json:"can_join_groups"`
	CanReadAllGroupMessages    bool     `json:"can_read_all_group_messages"`
	SupportsGuestQueries       bool     `json:"supports_guest_queries"`
	SupportsInlineQueries      bool     `json:"supports_inline_queries"`
	InlineQueryPlaceholder     string   `json:"inline_query_placeholder"`
	NeedsInlineQueryLocation   bool     `json:"needs_inline_query_location"`
	CanConnectToBusiness       bool     `json:"can_connect_to_business"`
	HasMainWebApp              bool     `json:"has_main_web_app"`
	HasTopicsEnabled           bool     `json:"has_topics_enabled"`
	AllowsUsersToCreateTopics  bool     `json:"allows_users_to_create_topics"`
	HasTopicSidebar            bool     `json:"has_topic_sidebar"`
	CanManageBots              bool     `json:"can_manage_bots"`
	SupportsJoinRequestQueries bool     `json:"supports_join_request_queries"`
}

// PrimaryUsername returns username, falling back to the first
// active username (Bot API 10.5) when username is omitted.
func (m BotFullInfo) PrimaryUsername() string {
	if m.Username != "" {
		return m.Username
	}
	if len(m.ActiveUsernames) > 0 {
		return m.ActiveUsernames[0]
	}
	return ""
}

// GetMe validates the configured token against getMe and parses
// the BotFullInfo response. It is not called by the poll loop, so
// polling/unlock behaviour is unchanged.
func (b *Bot) GetMe(ctx context.Context) (BotFullInfo, error) {
	cfg, err := b.Config(ctx)
	if err != nil {
		return BotFullInfo{}, err
	}
	result, err := b.call(ctx, cfg, "getMe", map[string]any{})
	if err != nil {
		return BotFullInfo{}, err
	}
	var me BotFullInfo
	if err := json.Unmarshal(result, &me); err != nil || me.ID == 0 || !me.IsBot {
		return BotFullInfo{}, &APIError{Method: "getMe", Description: "返回了非预期响应"}
	}
	return me, nil
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// HelpText is replied to admin messages without a recognized link
// (and to /start, /help), mirroring Tesee's link-bot help.
const HelpText = "Tesea 收链接转存\n" +
	"把 115 / 光鸭的分享链接发给我（可带提取码，一条消息可多条），我会自动转存并触发归档，完成后回复结果。\n" +
	"HDHaven 帖子链接或帖子文本也可以直接发：我会解锁并转存（需积分时会先请你回复「确认」）。\n" +
	"频道帖子直接转发给我也行：「直达链接」这类隐藏链接我会自动爬出来解锁转存。\n" +
	"聚影（jying.top）资源链接也可以直接发。"

// HandleUpdate processes one update: admin private messages only —
// everyone else (and group chats) is silently ignored, as in
// Tesee. Recognized links go to the injected Handler and its
// result text is replied; anything else gets the help text.
func (b *Bot) HandleUpdate(ctx context.Context, cfg Config, upd Update) error {
	msg := upd.Message
	if msg == nil {
		return nil
	}
	if msg.Chat.Type != "" && msg.Chat.Type != "private" {
		b.log().Info("tgbot: 忽略群聊消息", "chat", msg.Chat.ID)
		return nil
	}
	if msg.From == nil || !cfg.IsAdmin(msg.From.ID) {
		userID := int64(0)
		if msg.From != nil {
			userID = msg.From.ID
		}
		b.log().Info("tgbot: 忽略非管理员消息", "user", userID)
		return nil
	}
	rawText := msg.Text
	entities := msg.Entities
	if strings.TrimSpace(rawText) == "" {
		rawText = msg.Caption
		entities = msg.CaptionEntities
	}
	text := strings.TrimSpace(rawText)
	chatID := msg.Chat.ID
	if chatID == 0 {
		chatID = msg.From.ID
	}
	if strings.HasPrefix(text, "/") {
		// /start and /help get the help text; other commands are
		// not this package's surface yet — help as well so the
		// admin is never met with silence.
		return b.sendMessage(ctx, cfg, chatID, HelpText)
	}
	if b.Confirm != nil && isConfirmText(text) {
		reply, err := b.Confirm(ctx, chatID, text)
		if err != nil {
			reply = "处理失败：" + logx.Redact(err.Error())
		}
		if strings.TrimSpace(reply) == "" {
			reply = "已处理。"
		}
		return b.sendMessage(ctx, cfg, chatID, reply)
	}
	// Visible URLs plus hidden text_link entities / inline
	// buttons: a forwarded channel post's 「直达链接」 anchor
	// carries the resource URL only in the entities.
	links, hidden := DetectMessageLinks(rawText, entities, msg.ReplyMarkup)
	if len(links) == 0 {
		if hidden > 0 {
			return b.sendMessage(ctx, cfg, chatID,
				"这条消息里有隐藏链接，但不是我认识的资源站（HDHaven/聚影/115/光鸭），未做处理。")
		}
		return b.sendMessage(ctx, cfg, chatID, HelpText)
	}
	// Unlock + transfer can take a while; acknowledge first so a
	// forwarded post never looks ignored.
	kinds := make([]string, 0, len(links))
	for _, link := range links {
		kinds = append(kinds, kindLabel(link.Kind))
	}
	if err := b.sendMessage(ctx, cfg, chatID,
		"已识别 "+strings.Join(kinds, "、")+" 链接，解锁转存中…"); err != nil {
		return err
	}
	for _, link := range links {
		if b.Handler == nil {
			if err := b.sendMessage(ctx, cfg, chatID,
				"已识别链接（"+link.Kind+"），但链接处理未配置（接线待完成）。"); err != nil {
				return err
			}
			continue
		}
		reply, err := b.Handler(ctx, chatID, link)
		if err != nil {
			reply = "处理失败：" + logx.Redact(err.Error())
		}
		if strings.TrimSpace(reply) == "" {
			reply = "已处理。"
		}
		if err := b.sendMessage(ctx, cfg, chatID, reply); err != nil {
			return err
		}
	}
	return nil
}
