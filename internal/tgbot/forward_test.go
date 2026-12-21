package tgbot

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"
)

// entityFor builds a text_link entity over the first occurrence of
// anchor in text, with Telegram's UTF-16 offsets.
func entityFor(text, anchor, url string) MessageEntity {
	i := strings.Index(text, anchor)
	if i < 0 {
		panic("anchor not in text: " + anchor)
	}
	return MessageEntity{
		Type:   "text_link",
		Offset: len(utf16.Encode([]rune(text[:i]))),
		Length: len(utf16.Encode([]rune(anchor))),
		URL:    url,
	}
}

const hdURL = "https://hdhaven.com/resources/abcdef0123456789abcdef0123456789"

// A forwarded channel post: the visible caption has no URL;
// both 「热心网友」 and 「直达链接」 hide the same HDHaven
// resource link. It must resolve exactly once.
func TestDetectMessageLinksForwardedPost(t *testing.T) {
	caption := "[剧集·光鸭] 兄弟连 (2001)\n" +
		"S01 1080P蓝光原盘REMUX\n" +
		"分享：热心网友，TMDB: 4613，大小：176.91GB，直达链接\n" +
		"标签：#兄弟连 #REMUX"
	entities := []MessageEntity{
		entityFor(caption, "热心网友", hdURL),
		entityFor(caption, "4613", "https://www.themoviedb.org/tv/4613"),
		entityFor(caption, "直达链接", hdURL),
		{Type: "hashtag", Offset: 0, Length: 4},
	}
	links, hidden := DetectMessageLinks(caption, entities, nil)
	if len(links) != 1 || links[0].Kind != KindHDHaven ||
		links[0].ID != "abcdef0123456789abcdef0123456789" {
		t.Fatalf("links=%+v hidden=%d", links, hidden)
	}
	if hidden != 1 { // the TMDB link is present but unrecognized
		t.Errorf("hidden=%d want 1", hidden)
	}
}

// Hidden share link with the extraction code in the prose after
// the anchor (UTF-16 offsets past an emoji).
func TestDetectMessageLinksHiddenShareCode(t *testing.T) {
	text := "🎬 好片 点击下载 提取码：ab34"
	entities := []MessageEntity{
		entityFor(text, "点击下载", "https://115.com/s/swabc123"),
	}
	links, hidden := DetectMessageLinks(text, entities, nil)
	if len(links) != 1 || links[0].Kind != Kind115 || links[0].Code != "ab34" {
		t.Fatalf("links=%+v hidden=%d", links, hidden)
	}
}

// Inline-button URLs resolve too, deduped against visible links.
func TestDetectMessageLinksButtons(t *testing.T) {
	markup := &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{
		{{Text: "直达链接", URL: hdURL}, {Text: "频道", URL: "https://t.me/guangya_hdhive"}},
	}}
	links, hidden := DetectMessageLinks("兄弟连", nil, markup)
	if len(links) != 1 || links[0].Kind != KindHDHaven || hidden != 1 {
		t.Fatalf("links=%+v hidden=%d", links, hidden)
	}
}

// End to end: an admin forwarding the channel post (photo caption
// + entities) gets an acknowledgement, then the handler result —
// the handler runs once despite two anchors to the same resource.
func TestHandleUpdateForwardedPost(t *testing.T) {
	fake := &fakeTG{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot := testBot(srv, false)
	var handled []Link
	bot.Handler = func(_ context.Context, _ int64, link Link) (string, error) {
		handled = append(handled, link)
		return "✅ 已解锁《兄弟连》", nil
	}
	cfg, _ := bot.Config(context.Background())
	caption := "[剧集·光鸭] 兄弟连 (2001)\n分享：热心网友，直达链接"
	upd := Update{ID: 2, Message: &Message{
		ID: 2, From: &User{ID: 42}, Chat: Chat{ID: 42, Type: "private"},
		Caption: caption,
		CaptionEntities: []MessageEntity{
			entityFor(caption, "热心网友", hdURL),
			entityFor(caption, "直达链接", hdURL),
		},
	}}
	if err := bot.HandleUpdate(context.Background(), cfg, upd); err != nil {
		t.Fatal(err)
	}
	if len(handled) != 1 || handled[0].Kind != KindHDHaven {
		t.Fatalf("handled=%+v", handled)
	}
	_, messages, _ := fake.snapshot()
	if len(messages) != 2 ||
		messages[0]["text"] != "已识别 HDHaven 链接，解锁转存中…" ||
		messages[1]["text"] != "✅ 已解锁《兄弟连》" {
		t.Fatalf("messages=%v", messages)
	}
}

// A forwarded post whose hidden links are all unrecognized gets an
// honest reply, not the generic help text.
func TestHandleUpdateUnknownHiddenLink(t *testing.T) {
	fake := &fakeTG{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	bot := testBot(srv, false)
	bot.Handler = func(_ context.Context, _ int64, link Link) (string, error) {
		t.Fatalf("handler must not run: %+v", link)
		return "", nil
	}
	cfg, _ := bot.Config(context.Background())
	text := "看看这个 直达链接"
	upd := Update{ID: 3, Message: &Message{
		ID: 3, From: &User{ID: 42}, Chat: Chat{ID: 42, Type: "private"},
		Text:     text,
		Entities: []MessageEntity{entityFor(text, "直达链接", "https://example.com/x")},
	}}
	if err := bot.HandleUpdate(context.Background(), cfg, upd); err != nil {
		t.Fatal(err)
	}
	_, messages, _ := fake.snapshot()
	if len(messages) != 1 ||
		!strings.Contains(messages[0]["text"].(string), "不是我认识的资源站") {
		t.Fatalf("messages=%v", messages)
	}
}
