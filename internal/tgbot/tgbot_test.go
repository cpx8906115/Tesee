package tgbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

const testToken = "123456:AAEtesttokenfortests0000000000000"

func TestDetectLinks(t *testing.T) {
	cases := []struct {
		text, kind, id, code string
	}{
		{"看这个 https://hdhaven.com/resources/0123456789abcdef0123456789abcdef 好",
			KindHDHaven, "0123456789abcdef0123456789abcdef", ""},
		{"https://www.jying.top/movie/12345", KindJying, "12345", ""},
		{"https://115.com/s/swabc123?password=xy12", Kind115, "swabc123", "xy12"},
		{"115.com/s/swxyz789 提取码：ab34", Kind115, "swxyz789", "ab34"},
		{"https://www.guangyapan.com/s/abc123XYZ?code=zz99", KindGuangya, "abc123XYZ", "zz99"},
		{"guangyapan.com/s/def456，提取码 qwer", KindGuangya, "def456", "qwer"},
	}
	for _, tc := range cases {
		link, ok := DetectLink(tc.text)
		if !ok || link.Kind != tc.kind || link.ID != tc.id || link.Code != tc.code {
			t.Errorf("DetectLink(%q)=%+v ok=%v, want kind=%s id=%s code=%s",
				tc.text, link, ok, tc.kind, tc.id, tc.code)
		}
		if !strings.HasPrefix(link.URL, "https://") {
			t.Errorf("url not normalized: %q", link.URL)
		}
	}
	// Non-links and bare homepages are not links.
	for _, text := range []string{
		"你好", "https://example.com/s/abc", "https://115.com/",
		"https://www.guangyapan.com/", "/status",
	} {
		if links := DetectLinks(text); len(links) != 0 {
			t.Errorf("DetectLinks(%q)=%+v, want none", text, links)
		}
	}
	// Multiple links, deduped, in order.
	links := DetectLinks("https://115.com/s/aaa111 和 https://115.com/s/aaa111 以及 https://hdhaven.com/resources/abcdef0123456789abcdef0123456789")
	if len(links) != 2 || links[0].Kind != Kind115 || links[1].Kind != KindHDHaven {
		t.Errorf("multi links=%+v", links)
	}
}

// fakeTG is a Telegram Bot API double recording calls.
type fakeTG struct {
	mu        sync.Mutex
	calls     []string
	messages  []map[string]any
	photos    []map[string]any
	updates   []Update
	photoFail bool
	msgFail   int           // sendMessage failures remaining
	block     chan struct{} // when set, getUpdates blocks until closed/ctx done
	entered   chan struct{}
}

func (f *fakeTG) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Path is /bot<token>/<method>; never record the token.
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		f.mu.Lock()
		f.calls = append(f.calls, method)
		switch method {
		case "sendMessage":
			f.messages = append(f.messages, payload)
		case "sendPhoto":
			f.photos = append(f.photos, payload)
		}
		updates := f.updates
		f.updates = nil
		photoFail := f.photoFail
		msgFail := false
		if method == "sendMessage" && f.msgFail > 0 {
			f.msgFail--
			msgFail = true
			// Failed sends are not recorded as delivered.
			f.messages = f.messages[:len(f.messages)-1]
		}
		block, entered := f.block, f.entered
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getUpdates":
			if entered != nil {
				select {
				case entered <- struct{}{}:
				default:
				}
			}
			if block != nil {
				select {
				case <-block:
				case <-r.Context().Done():
					return
				}
			}
			if updates == nil {
				updates = []Update{}
			}
			raw, _ := json.Marshal(updates)
			fmt.Fprintf(w, `{"ok":true,"result":%s}`, raw)
		case "sendMessage":
			if msgFail {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`)
				return
			}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
		case "sendPhoto":
			if photoFail {
				fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)
				return
			}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
		}
	})
}

func (f *fakeTG) snapshot() (calls []string, messages, photos []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...),
		append([]map[string]any{}, f.messages...),
		append([]map[string]any{}, f.photos...)
}

func testBot(srv *httptest.Server, poll bool) *Bot {
	return &Bot{
		BaseURL: srv.URL,
		LoadConfig: func(context.Context) (Config, error) {
			return Config{Token: testToken, AdminIDs: []int64{42}, PollEnabled: poll}, nil
		},
	}
}

func adminUpdate(text string) Update {
	return Update{ID: 1, Message: &Message{
		ID: 1, From: &User{ID: 42}, Chat: Chat{ID: 42, Type: "private"}, Text: text}}
}

func TestHandleUpdateAdminOnlyAndLinks(t *testing.T) {
	fake := &fakeTG{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot := testBot(srv, false)
	var handled []Link
	bot.Handler = func(_ context.Context, _ int64, link Link) (string, error) {
		handled = append(handled, link)
		return "已转存：" + link.Kind, nil
	}
	cfg, _ := bot.Config(context.Background())
	ctx := context.Background()

	// Non-admin: silently ignored, no reply, no handler call.
	stranger := adminUpdate("https://115.com/s/aaa111")
	stranger.Message.From.ID = 999
	stranger.Message.Chat.ID = 999
	if err := bot.HandleUpdate(ctx, cfg, stranger); err != nil {
		t.Fatal(err)
	}
	// Group chat from admin: ignored too.
	group := adminUpdate("https://115.com/s/aaa111")
	group.Message.Chat = Chat{ID: -100, Type: "supergroup"}
	if err := bot.HandleUpdate(ctx, cfg, group); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := fake.snapshot(); len(calls) != 0 || len(handled) != 0 {
		t.Fatalf("ignored messages produced calls=%v handled=%v", calls, handled)
	}

	// Admin link: handler runs, result replied.
	if err := bot.HandleUpdate(ctx, cfg, adminUpdate("https://115.com/s/aaa111?password=ab12")); err != nil {
		t.Fatal(err)
	}
	if len(handled) != 1 || handled[0].Kind != Kind115 || handled[0].Code != "ab12" {
		t.Fatalf("handled=%+v", handled)
	}
	_, messages, _ := fake.snapshot()
	if len(messages) != 2 ||
		messages[0]["text"] != "已识别 115 链接，解锁转存中…" ||
		messages[1]["text"] != "已转存：115" {
		t.Fatalf("messages=%v", messages)
	}

	// Admin unknown text: help.
	if err := bot.HandleUpdate(ctx, cfg, adminUpdate("在吗")); err != nil {
		t.Fatal(err)
	}
	_, messages, _ = fake.snapshot()
	if len(messages) != 3 || messages[2]["text"] != HelpText {
		t.Fatalf("help messages=%v", messages)
	}
}

func TestNotifyArchiveFormatAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.Local)
	notice := ArchiveNotice{
		Title: "某剧", Year: 2026, SeasonEpisode: "S01E03-E05",
		Rating: 8.54, Category: "国产剧", Quality: "HDR 2160p",
		TotalSize: 45_500_000_000, Storage: "115", FileCount: 3,
		TMDBID: 12345, Elapsed: 95 * time.Second,
		Synopsis: "简介内容", Is4K: true,
		PosterURL: "https://image.tmdb.org/t/p/w500/poster.jpg",
	}
	text := FormatArchiveNotice(notice, now)
	wantLines := []string{
		"🎬 某剧 (2026) S01E03-E05 已归档",
		"━━━━━━━━━━",
		"⭐️ 评分：8.5",
		"🏷 归类：国产剧",
		"✨ 质量：HDR 2160p",
		"📺 类型：电视  ·  💾 大小：42.38G",
		"💽 存储：115  ·  📂 文件数：3",
		"🍿 TMDB ID：12345",
		"⚡️ 用时：1分35秒 ",
		"🕒 时间：2026-12-14 16:00:00",
		"📝 简介：简介内容",
		"✨🤔 检测到4K内容！具体规格品质待细品，超清细腻的视觉体验可期！",
	}
	for _, line := range wantLines {
		if !strings.Contains(text, line) {
			t.Errorf("notice missing line %q\n---\n%s", line, text)
		}
	}

	fake := &fakeTG{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot := testBot(srv, false)
	bot.Now = func() time.Time { return now }
	if err := bot.NotifyArchive(context.Background(), notice); err != nil {
		t.Fatal(err)
	}
	_, messages, photos := fake.snapshot()
	if len(photos) != 1 || len(messages) != 0 {
		t.Fatalf("photo path: photos=%v messages=%v", photos, messages)
	}
	if photos[0]["photo"] != notice.PosterURL ||
		!strings.Contains(photos[0]["caption"].(string), "已归档") {
		t.Errorf("photo payload=%v", photos[0])
	}

	// Photo failure degrades to plain text.
	fake.photoFail = true
	if err := bot.NotifyArchive(context.Background(), notice); err != nil {
		t.Fatal(err)
	}
	_, messages, _ = fake.snapshot()
	if len(messages) != 1 || !strings.Contains(messages[0]["text"].(string), "已归档") {
		t.Fatalf("fallback messages=%v", messages)
	}

	// Long synopsis: caption fits 1024 runes, synopsis cut first.
	notice.Synopsis = strings.Repeat("长", 2000)
	fitted := captionFit(FormatArchiveNotice(notice, now), 1024)
	if len([]rune(fitted)) > 1024 || !strings.Contains(fitted, "🎬 某剧") ||
		!strings.Contains(fitted, "📝 简介：") {
		t.Errorf("captionFit len=%d", len([]rune(fitted)))
	}
}

func TestPollDefaultOffAndBrief(t *testing.T) {
	fake := &fakeTG{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot := testBot(srv, false) // tg_poll_enabled off
	if err := bot.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, err := bot.PollOnce(context.Background()); n != 0 || err != nil {
		t.Fatalf("PollOnce off: n=%d err=%v", n, err)
	}
	if calls, _, _ := fake.snapshot(); len(calls) != 0 {
		t.Fatalf("poll-off touched Telegram: %v", calls)
	}
	// Brief goes to the admin chat.
	if err := bot.SendBrief(context.Background(), "今日简报"); err != nil {
		t.Fatal(err)
	}
	_, messages, _ := fake.snapshot()
	if len(messages) != 1 || messages[0]["chat_id"] != float64(42) ||
		messages[0]["text"] != "今日简报" {
		t.Fatalf("brief=%v", messages)
	}
}

func TestTokenNeverInErrors(t *testing.T) {
	// Unreachable API: http errors would echo the token URL; ours must not.
	bot := &Bot{
		BaseURL: "http://127.0.0.1:1",
		LoadConfig: func(context.Context) (Config, error) {
			return Config{Token: testToken, AdminIDs: []int64{42}}, nil
		},
	}
	err := bot.SendBrief(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaks token or nil: %v", err)
	}
}

func openTestBot(t *testing.T, srv *httptest.Server) (*Bot, *store.Settings) {
	t.Helper()
	dsn := testdb.DSN(t)
	ctx := context.Background()
	st, err := store.Open(ctx, dsn, 5)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, KeyToken, testToken); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, KeyAdminID, "42"); err != nil {
		t.Fatal(err)
	}
	bot := New(st, settings)
	bot.BaseURL = srv.URL
	bot.PollTimeoutSec = 1
	return bot, settings
}

func TestPollOnceOffsetPersisted(t *testing.T) {
	fake := &fakeTG{updates: []Update{
		{ID: 100, Message: &Message{ID: 1, From: &User{ID: 42},
			Chat: Chat{ID: 42, Type: "private"}, Text: "https://115.com/s/aaa111"}},
	}}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot, settings := openTestBot(t, srv)
	ctx := context.Background()

	// Default off in settings: PollOnce is a no-op.
	if n, err := bot.PollOnce(ctx); n != 0 || err != nil {
		t.Fatalf("off PollOnce n=%d err=%v", n, err)
	}
	if err := settings.Set(ctx, KeyPollEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	var handled []Link
	bot.Handler = func(_ context.Context, _ int64, link Link) (string, error) {
		handled = append(handled, link)
		return "ok", nil
	}
	n, err := bot.PollOnce(ctx)
	if err != nil || n != 1 || len(handled) != 1 {
		t.Fatalf("PollOnce n=%d handled=%v err=%v", n, handled, err)
	}
	if v, _ := settings.Get(ctx, KeyOffset, ""); v != "101" {
		t.Errorf("persisted offset=%q want 101", v)
	}
	// Token stored encrypted.
	var raw string
	var secret bool
	if err := bot.Store.Pool().QueryRow(ctx,
		"SELECT value, secret FROM settings WHERE key=$1", KeyToken).Scan(&raw, &secret); err != nil {
		t.Fatal(err)
	}
	if !secret || strings.Contains(raw, testToken) {
		t.Errorf("token not encrypted at rest")
	}
}

func TestPollAdvisoryLockSingleInstance(t *testing.T) {
	fake := &fakeTG{block: make(chan struct{}), entered: make(chan struct{}, 1)}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot, settings := openTestBot(t, srv)
	ctx := context.Background()
	if err := settings.Set(ctx, KeyPollEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- bot.Poll(pollCtx) }()
	select {
	case <-fake.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first poller never reached getUpdates")
	}
	// Second instance on the same DB must be refused by the lock.
	second := New(bot.Store, settings)
	second.BaseURL = srv.URL
	if err := second.Poll(ctx); !errors.Is(err, ErrPollLocked) {
		t.Fatalf("second Poll err=%v, want ErrPollLocked", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first Poll err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Poll did not stop on cancel")
	}
}

// Bot API 10.5: getMe returns BotFullInfo (not User), with
// active_usernames and bot-only capability fields.
func TestGetMeBotFullInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getMe") {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":42,"is_bot":true,"first_name":"Tesea","active_usernames":["tesea_bot","tesea_agent"],"can_join_groups":true,"can_read_all_group_messages":false,"supports_inline_queries":true,"inline_query_placeholder":"search","needs_inline_query_location":true,"has_main_web_app":true,"has_topic_sidebar":true}}`))
	}))
	defer srv.Close()
	b := &Bot{BaseURL: srv.URL, LoadConfig: func(context.Context) (Config, error) {
		return Config{Token: "test-token"}, nil
	}}
	me, err := b.GetMe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if me.ID != 42 || !me.IsBot || me.PrimaryUsername() != "tesea_bot" ||
		!me.CanJoinGroups || !me.SupportsInlineQueries || !me.NeedsInlineQueryLocation ||
		me.InlineQueryPlaceholder != "search" || !me.HasTopicSidebar {
		t.Fatalf("me = %+v", me)
	}
}
