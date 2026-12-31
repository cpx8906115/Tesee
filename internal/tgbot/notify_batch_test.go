package tgbot

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeTimer captures the batch window callback instead of running
// it, so tests drive the 5s window deterministically.
type fakeTimer struct {
	d       time.Duration
	fn      func()
	stopped bool
	armed   int
}

func (f *fakeTimer) after(d time.Duration, fn func()) func() bool {
	f.d, f.fn, f.stopped = d, fn, false
	f.armed++
	return func() bool { f.stopped = true; return true }
}

func (f *fakeTimer) fire() {
	if f.fn != nil && !f.stopped {
		f.fn()
	}
}

// batchBot builds a bot with batching forced on and an injected
// timer/clock (production reads notify_batch_enabled from
// Settings; the override is the test seam).
func batchBot(t *testing.T, fake *fakeTG) (*Bot, *fakeTimer) {
	t.Helper()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bot := testBot(srv, false)
	timer := &fakeTimer{}
	enabled := true
	now := time.Date(2026, 12, 18, 21, 0, 0, 0, time.Local)
	bot.Now = func() time.Time { return now }
	notifyBatchers.Store(bot, &notifyBatcher{
		bot: bot, after: timer.after,
		now:             func() time.Time { return now },
		enabledOverride: &enabled,
	})
	t.Cleanup(func() { notifyBatchers.Delete(bot) })
	return bot, timer
}

func archiveNotice(title string) ArchiveNotice {
	return ArchiveNotice{
		Title: title, Year: 2026, SeasonEpisode: "S01E01",
		Category: "国产剧", Storage: "115", FileCount: 1,
		TotalSize: 1024 * 1024,
	}
}

func TestNotifyArchiveAlwaysSinglePoster(t *testing.T) {
	fake := &fakeTG{}
	bot, timer := batchBot(t, fake)
	ctx := context.Background()
	// Even with batching on and a template set, archive notices
	// go out immediately, one poster message per title.
	tmpl := "已归档 {count} 组：{titles}"
	bot.batcher().templateOverride = &tmpl
	for _, title := range []string{"甲剧", "乙剧", "丙剧"} {
		notice := archiveNotice(title)
		notice.PosterURL = "https://image.tmdb.org/t/p/w500/p.jpg"
		if err := bot.NotifyArchive(ctx, notice); err != nil {
			t.Fatal(err)
		}
	}
	_, messages, photos := fake.snapshot()
	if len(photos) != 3 || len(messages) != 0 {
		t.Fatalf("archive notices: photos=%v messages=%v", photos, messages)
	}
	for i, title := range []string{"甲剧", "乙剧", "丙剧"} {
		if !strings.Contains(photos[i]["caption"].(string), title+" (2026) S01E01 已归档") {
			t.Errorf("caption[%d]=%v", i, photos[i]["caption"])
		}
	}
	if timer.armed != 0 {
		t.Fatalf("archive notices armed the batch timer: %d", timer.armed)
	}
}

func TestNotifyBatchSingleKeepsRichPosterNotice(t *testing.T) {
	fake := &fakeTG{}
	bot, timer := batchBot(t, fake)
	notice := archiveNotice("单剧")
	notice.PosterURL = "https://image.tmdb.org/t/p/w500/p.jpg"
	if err := bot.NotifyArchive(context.Background(), notice); err != nil {
		t.Fatal(err)
	}
	_, messages, photos := fake.snapshot()
	if len(photos) != 1 || len(messages) != 0 {
		t.Fatalf("single notice: photos=%v messages=%v", photos, messages)
	}
	if timer.armed != 0 {
		t.Fatalf("archive notice armed the batch timer")
	}
	if !strings.Contains(photos[0]["caption"].(string), "单剧 (2026) S01E01 已归档") {
		t.Errorf("caption=%v", photos[0]["caption"])
	}
}

func TestNotifyBatchKindsDoNotMerge(t *testing.T) {
	fake := &fakeTG{}
	bot, timer := batchBot(t, fake)
	ctx := context.Background()
	if err := bot.NotifyArchive(ctx, archiveNotice("甲剧")); err != nil {
		t.Fatal(err)
	}
	if err := bot.Notify(ctx, "雷达", "", "命中订阅 A"); err != nil {
		t.Fatal(err)
	}
	if err := bot.Notify(ctx, "雷达", "", "命中订阅 B"); err != nil {
		t.Fatal(err)
	}
	if _, messages, _ := fake.snapshot(); len(messages) != 1 {
		t.Fatalf("archive notice must send immediately: %v", messages)
	}
	timer.fire()
	_, messages, _ := fake.snapshot()
	if len(messages) != 2 {
		t.Fatalf("kind groups sent %d messages: %v", len(messages), messages)
	}
	radar := messages[1]["text"].(string)
	if !strings.Contains(radar, "雷达（2 条）") ||
		!strings.Contains(radar, "命中订阅 A") ||
		!strings.Contains(radar, "命中订阅 B") {
		t.Errorf("radar batch=%q", radar)
	}
}

func TestNotifyTemplateRenderingAndBatchUse(t *testing.T) {
	now := time.Date(2026, 12, 18, 21, 30, 0, 0, time.Local)
	a, b := archiveNotice("甲剧"), archiveNotice("乙剧")
	a.FileCount, b.FileCount = 2, 3
	group := []notifyItem{
		{kind: NotifyKindArchive, title: a.Title, archive: &a},
		{kind: NotifyKindArchive, title: b.Title, archive: &b},
	}
	got := renderNotifyTemplate(
		`归档 {title} 等 {count} 组/{file_count} 文件 {time}\n{titles}\n{unknown}`,
		group, now)
	want := "归档 甲剧 等 2 组/5 文件 2026-12-18 21:30:00\n甲剧\n乙剧\n{unknown}"
	if got != want {
		t.Errorf("template render:\n got %q\nwant %q", got, want)
	}

	// Archive notices ignore the template: single poster sends.
	fake := &fakeTG{}
	bot, _ := batchBot(t, fake)
	tmpl := "已归档 {count} 组：{titles}（{time}）"
	bot.batcher().templateOverride = &tmpl
	notice := archiveNotice("甲剧")
	notice.PosterURL = "https://image.tmdb.org/t/p/w500/p.jpg"
	if err := bot.NotifyArchive(context.Background(), notice); err != nil {
		t.Fatal(err)
	}
	if err := bot.NotifyArchive(context.Background(), archiveNotice("乙剧")); err != nil {
		t.Fatal(err)
	}
	_, messages, photos := fake.snapshot()
	if len(photos) != 1 || len(messages) != 1 {
		t.Fatalf("archive must ignore template: messages=%v photos=%v", messages, photos)
	}
}

func TestNotifyBatchDisabledSendsImmediately(t *testing.T) {
	fake := &fakeTG{}
	bot, timer := batchBot(t, fake)
	disabled := false
	bot.batcher().enabledOverride = &disabled
	if err := bot.NotifyArchive(context.Background(), archiveNotice("甲剧")); err != nil {
		t.Fatal(err)
	}
	if _, messages, _ := fake.snapshot(); len(messages) != 1 {
		t.Fatalf("batching off must send immediately: %v", messages)
	}
	if timer.armed != 0 {
		t.Fatalf("timer armed while batching off")
	}
}

func TestNotifyBatchNotConfiguredIsSynchronous(t *testing.T) {
	fake := &fakeTG{}
	bot, _ := batchBot(t, fake)
	bot.LoadConfig = func(context.Context) (Config, error) {
		return Config{Token: testToken}, nil // no admin chat
	}
	if err := bot.NotifyArchive(context.Background(), archiveNotice("甲剧")); err != ErrNotConfigured {
		t.Fatalf("NotifyArchive err=%v, want ErrNotConfigured at enqueue", err)
	}
	if err := bot.Notify(context.Background(), "雷达", "", "x"); err != ErrNotConfigured {
		t.Fatalf("Notify err=%v, want ErrNotConfigured at enqueue", err)
	}
}

func TestNotifyBatchTruncatesOverlong(t *testing.T) {
	fake := &fakeTG{}
	bot, timer := batchBot(t, fake)
	ctx := context.Background()
	for i := 0; i < 40; i++ {
		title := fmt.Sprintf("很长的剧名%02d%s", i, strings.Repeat("长", 120))
		if err := bot.Notify(ctx, "雷达", title, title); err != nil {
			t.Fatal(err)
		}
	}
	timer.fire()
	_, messages, _ := fake.snapshot()
	if len(messages) != 1 {
		t.Fatalf("messages=%v", messages)
	}
	text := messages[0]["text"].(string)
	if len([]rune(text)) > notifyTextLimit {
		t.Fatalf("merged text %d runes > %d", len([]rune(text)), notifyTextLimit)
	}
	if !strings.Contains(text, "未显示") {
		t.Errorf("truncation must count omitted groups:\n%s", text)
	}
}

// A4: a failed flush requeues with bounded attempts; the
// retry timer then delivers. Exhaustion drops (no infinite
// loop) — verified by attempt count stopping at the cap.
func TestNotifyBatchRequeueOnFailure(t *testing.T) {
	fake := &fakeTG{msgFail: 1}
	bot, timer := batchBot(t, fake)
	ctx := context.Background()
	if err := bot.Notify(ctx, "雷达", "", "命中订阅 A"); err != nil {
		t.Fatal(err)
	}
	timer.fire() // first flush fails (msgFail)
	if got := len(bot.batcher().pending["雷达"]); got != 1 {
		t.Fatalf("pending after failed flush = %d, want 1 (requeued)", got)
	}
	if timer.d != notifyRetryBase {
		t.Fatalf("retry delay = %v, want %v", timer.d, notifyRetryBase)
	}
	timer.fire() // retry succeeds
	_, messages, _ := fake.snapshot()
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1 delivered on retry", len(messages))
	}
	if got := len(bot.batcher().pending["雷达"]); got != 0 {
		t.Fatalf("pending after retry = %d, want 0", got)
	}

	// Exhaustion: always-failing send stops at the cap.
	fake2 := &fakeTG{msgFail: 100}
	bot2, timer2 := batchBot(t, fake2)
	if err := bot2.Notify(ctx, "雷达", "", "命中订阅 B"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < notifyMaxAttempts+2; i++ {
		timer2.fire()
	}
	if got := len(bot2.batcher().pending["雷达"]); got != 0 {
		t.Fatalf("pending after exhaustion = %d, want 0 (dropped)", got)
	}
	_, messages2, _ := fake2.snapshot()
	if len(messages2) != 0 {
		t.Fatalf("messages2 = %d, want 0", len(messages2))
	}
	fake2.mu.Lock()
	calls := 0
	for _, c := range fake2.calls {
		if c == "sendMessage" {
			calls++
		}
	}
	fake2.mu.Unlock()
	if calls != notifyMaxAttempts {
		t.Fatalf("sendMessage calls = %d, want cap %d", calls, notifyMaxAttempts)
	}
}
