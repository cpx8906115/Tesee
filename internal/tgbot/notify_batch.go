package tgbot

// Notification batching + custom template (A组 2026-12-18):
//
//   - Archive notices are exempt (2026-12-19): NotifyArchive
//     always sends one poster message per title immediately;
//     only generic Notify kinds batch/template below.
//   - Notify enqueues into a fixed 5-second window
//     (notify_batch_enabled, default ON in the settings UI) instead
//     of sending immediately: same-kind notices arriving inside one
//     window merge into a single Telegram message, so an archive
//     burst no longer刷屏s the admin chat. The window starts at the
//     first queued notice and is not extended by later ones, so the
//     worst-case delay for any single notice is one window.
//   - Enqueue never blocks the caller on the network and never
//     waits for the window; the flush runs on a timer goroutine
//     with its own background context. A send failure at flush
//     time requeues the group with bounded attempts + backoff
//     (A4 2026-12-26 — it used to be logged and lost); after
//     the cap it is dropped with a warning naming the titles.
//     Config errors (no token / no admin chat) are still
//     returned synchronously at enqueue time, preserving
//     ErrNotConfigured.
//   - notify_template, when set, replaces the built-in layout for
//     every batched message (archive and generic alike), rendered
//     once per merged batch. Placeholders: {title} {titles}
//     {count} {file_count} {time} {kind} {items} {text} {size}
//     {storage} {category} {season_episode} {year} {rating}.
//     Unknown placeholders are left untouched so a typo stays
//     visible instead of silently blanking. A literal "\n" in the
//     stored template becomes a newline (the settings field is
//     single-line). With a template set, archive notices go as
//     plain text — no poster photo.
//   - Without a template a single archive notice keeps the exact
//     rich FormatArchiveNotice layout (+poster); a merged batch
//     renders a compact per-title list, truncated to Telegram's
//     4096-rune message limit with an omitted-count note.
//
// Degradation: a Bot without Settings (LoadConfig-injected tests)
// cannot read notify_batch_enabled / notify_template, so batching
// degrades to the legacy immediate send — the same degradation the
// offset persistence / advisory lock already apply when Settings
// is nil. Production wiring always sets Settings.

import (
	"context"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/internal/notifyx"
)

// Setting keys for notification batching / template. Both are
// whitelisted in settingsapi (notify_batch_enabled bool01,
// notify_template maxLen 1024) and exposed in the settings UI.
const (
	KeyNotifyBatchEnabled = "notify_batch_enabled"
	KeyNotifyTemplate     = "notify_template"
)

// DefaultNotifyBatchWindow is the merge window: notices of the
// same kind queued within it go out as one message.
const DefaultNotifyBatchWindow = 5 * time.Second

const (
	// notifyBatchMaxItems bounds one kind's queue; reaching it
	// flushes early (async) instead of growing without limit
	// during a huge archive burst.
	notifyBatchMaxItems = 50
	// notifyTextLimit is Telegram's sendMessage text limit.
	notifyTextLimit = 4096
	// notifyFlushTimeout bounds one flush's sends.
	notifyFlushTimeout = 30 * time.Second
	// notifyMaxAttempts bounds one notice's total send tries
	// (initial flush + requeued retries) before it is dropped.
	notifyMaxAttempts = 4
	// notifyRetryBase is the first requeue delay; it doubles
	// per attempt (30s, 60s, 120s).
	notifyRetryBase = 30 * time.Second
)

// NotifyKindArchive is the batching kind for archive notices.
// Generic Notify callers pass their own kind label; notices only
// merge within the same kind.
const NotifyKindArchive = "archive"

// notifyItem is one queued notice.
type notifyItem struct {
	kind    string
	title   string
	text    string         // generic body (archive items leave it empty)
	archive *ArchiveNotice // non-nil for NotifyKindArchive
	at      time.Time
	// attempts counts failed sends so far (requeue bound).
	attempts int
}

// notifyBatcher accumulates notices per kind and flushes them as
// one message per kind when the window expires. Window, clock and
// timer are injectable for tests; the zero-value fields fall back
// to DefaultNotifyBatchWindow / Bot.now / time.AfterFunc.
type notifyBatcher struct {
	bot    *Bot
	window time.Duration
	now    func() time.Time
	// after schedules fn after d and returns a stop func
	// (time.AfterFunc's Timer.Stop shape).
	after func(d time.Duration, fn func()) (stop func() bool)
	// enabledOverride / templateOverride bypass the settings
	// reads when set (tests; nil in production).
	enabledOverride  *bool
	templateOverride *string

	mu        sync.Mutex
	pending   map[string][]notifyItem
	order     []string // kinds in first-queued order
	timerStop func() bool
	timerGen  int // invalidates a timer callback racing a manual flush
}

// notifyBatchers holds one batcher per Bot. Bot has no field for
// it (the struct lives in tgbot.go, outside this change's scope);
// bots are process-lifetime singletons, so the registry holds one
// entry in practice. FlushNotifications drains on shutdown.
var notifyBatchers sync.Map // map[*Bot]*notifyBatcher

func (b *Bot) batcher() *notifyBatcher {
	if v, ok := notifyBatchers.Load(b); ok {
		return v.(*notifyBatcher)
	}
	nb := &notifyBatcher{bot: b}
	actual, _ := notifyBatchers.LoadOrStore(b, nb)
	return actual.(*notifyBatcher)
}

func (nb *notifyBatcher) windowDur() time.Duration {
	if nb.window > 0 {
		return nb.window
	}
	return DefaultNotifyBatchWindow
}

func (nb *notifyBatcher) clock() time.Time {
	if nb.now != nil {
		return nb.now()
	}
	return nb.bot.now()
}

func (nb *notifyBatcher) afterFunc(d time.Duration, fn func()) func() bool {
	if nb.after != nil {
		return nb.after(d, fn)
	}
	t := time.AfterFunc(d, fn)
	return t.Stop
}

// batchingEnabled reports whether notices queue instead of sending
// immediately: explicit override, else notify_batch_enabled
// (default ON, matching the settings UI), else — no Settings to
// read it from — legacy immediate send.
func (b *Bot) batchingEnabled(ctx context.Context) bool {
	if ov := b.batcher().enabledOverride; ov != nil {
		return *ov
	}
	if b.Settings == nil {
		return false
	}
	raw, err := b.Settings.Get(ctx, KeyNotifyBatchEnabled, "")
	if err != nil {
		// A settings read failure must not silently re-enable
		//刷屏; the flush reloads config and logs if that fails.
		return true
	}
	return boolx.Parse(raw, true)
}

// notifyTemplate reads notify_template ("" = built-in layout).
func (b *Bot) notifyTemplate(ctx context.Context) string {
	if ov := b.batcher().templateOverride; ov != nil {
		return *ov
	}
	if b.Settings == nil {
		return ""
	}
	raw, err := b.Settings.Get(ctx, KeyNotifyTemplate, "")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(raw)
}

// add queues one notice and arms the window timer on the first
// queued item. It never blocks on the network.
func (nb *notifyBatcher) add(item notifyItem) {
	if item.at.IsZero() {
		item.at = nb.clock()
	}
	nb.mu.Lock()
	if nb.pending == nil {
		nb.pending = map[string][]notifyItem{}
	}
	if _, seen := nb.pending[item.kind]; !seen {
		nb.order = append(nb.order, item.kind)
	}
	nb.pending[item.kind] = append(nb.pending[item.kind], item)
	full := len(nb.pending[item.kind]) >= notifyBatchMaxItems
	if nb.timerStop == nil && !full {
		nb.armTimerLocked(nb.windowDur())
	}
	nb.mu.Unlock()
	if full {
		// Bound memory during bursts: flush now, still async so
		// the caller never waits on Telegram.
		go func() {
			defer logx.Recover(nil, "notify-batch-flush")
			ctx, cancel := context.WithTimeout(context.Background(), notifyFlushTimeout)
			defer cancel()
			if err := nb.bot.FlushNotifications(ctx); err != nil {
				nb.bot.log().Warn("tgbot: 聚批通知发送失败（满批提前发送）", "error", err.Error())
			}
		}()
	}
}

// armTimerLocked schedules a flush after d, invalidating any
// previous timer callback. Caller holds nb.mu.
func (nb *notifyBatcher) armTimerLocked(d time.Duration) {
	if nb.timerStop != nil {
		nb.timerStop()
	}
	nb.timerGen++
	gen := nb.timerGen
	nb.timerStop = nb.afterFunc(d, func() {
		defer logx.Recover(nil, "notify-batch-timer")
		nb.mu.Lock()
		if gen != nb.timerGen {
			nb.mu.Unlock()
			return // superseded by a manual/early flush
		}
		nb.timerStop = nil
		nb.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), notifyFlushTimeout)
		defer cancel()
		if err := nb.bot.FlushNotifications(ctx); err != nil {
			nb.bot.log().Warn("tgbot: 聚批通知发送失败（已回队重试）", "error", err.Error())
		}
	})
}

// requeue puts failed items back at the head of their kind
// queues (order preserved, ahead of newer notices) and arms
// the retry timer with backoff from the highest attempt count.
// Items that exhausted notifyMaxAttempts are dropped by the
// caller before requeue; requeue itself never drops.
func (nb *notifyBatcher) requeue(items []notifyItem) {
	if len(items) == 0 {
		return
	}
	nb.mu.Lock()
	defer nb.mu.Unlock()
	if nb.pending == nil {
		nb.pending = map[string][]notifyItem{}
	}
	maxAttempts := 0
	byKind := map[string][]notifyItem{}
	var kinds []string
	for _, it := range items {
		if _, seen := byKind[it.kind]; !seen {
			kinds = append(kinds, it.kind)
		}
		byKind[it.kind] = append(byKind[it.kind], it)
		if it.attempts > maxAttempts {
			maxAttempts = it.attempts
		}
	}
	for _, kind := range kinds {
		if _, seen := nb.pending[kind]; !seen {
			nb.order = append([]string{kind}, nb.order...)
		}
		nb.pending[kind] = append(byKind[kind], nb.pending[kind]...)
	}
	delay := notifyRetryBase << (maxAttempts - 1)
	if delay <= 0 || delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	nb.armTimerLocked(delay)
}

// drain atomically takes the queued notices (kind order preserved)
// and disarms the timer.
func (nb *notifyBatcher) drain() []notifyItem {
	nb.mu.Lock()
	defer nb.mu.Unlock()
	if len(nb.pending) == 0 {
		return nil
	}
	var items []notifyItem
	for _, kind := range nb.order {
		items = append(items, nb.pending[kind]...)
	}
	nb.pending = nil
	nb.order = nil
	nb.timerGen++
	if nb.timerStop != nil {
		nb.timerStop()
		nb.timerStop = nil
	}
	return items
}

// FlushNotifications sends everything currently queued (one merged
// message per kind) and returns the first send error, if any.
// Callers: the window timer, shutdown, and tests. Flushing an
// empty queue is a no-op.
func (b *Bot) FlushNotifications(ctx context.Context) error {
	items := b.batcher().drain()
	if len(items) == 0 {
		return nil
	}
	cfg, err := b.Config(ctx)
	if err != nil {
		b.requeueFailed(items, err)
		return err
	}
	if cfg.NotifyTarget() == 0 {
		b.requeueFailed(items, ErrNotConfigured)
		return ErrNotConfigured
	}
	tmpl := b.notifyTemplate(ctx)
	now := b.batcher().clock()
	var firstErr error
	for _, group := range groupNotifyItems(items) {
		if err := b.sendNotifyGroup(ctx, cfg, group, tmpl, now); err != nil {
			b.log().Warn("tgbot: 聚批通知发送失败",
				"kind", group[0].kind, "count", len(group),
				"titles", notifyTitles(group), "error", err.Error())
			b.requeueFailed(group, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// requeueFailed increments attempt counts and requeues items
// still under the cap; exhausted items are dropped with a
// warning naming kind/titles so the loss is visible, never
// silent.
func (b *Bot) requeueFailed(items []notifyItem, cause error) {
	var retry []notifyItem
	for _, it := range items {
		it.attempts++
		if it.attempts >= notifyMaxAttempts {
			b.log().Warn("tgbot: 聚批通知多次发送失败，已丢弃",
				"kind", it.kind, "title", it.title,
				"attempts", it.attempts, "error", cause.Error())
			continue
		}
		retry = append(retry, it)
	}
	b.batcher().requeue(retry)
}

// groupNotifyItems splits drained items into per-kind groups,
// preserving first-seen kind order and queue order within a kind.
// (drain already emits kinds contiguously; grouping again keeps
// this correct for any item order.)
func groupNotifyItems(items []notifyItem) [][]notifyItem {
	var order []string
	byKind := map[string][]notifyItem{}
	for _, it := range items {
		if _, seen := byKind[it.kind]; !seen {
			order = append(order, it.kind)
		}
		byKind[it.kind] = append(byKind[it.kind], it)
	}
	groups := make([][]notifyItem, 0, len(order))
	for _, kind := range order {
		groups = append(groups, byKind[kind])
	}
	return groups
}

func notifyTitles(group []notifyItem) string {
	titles := make([]string, 0, len(group))
	for _, it := range group {
		if it.title != "" {
			titles = append(titles, it.title)
		}
	}
	return strings.Join(titles, "、")
}

// sendNotifyGroup renders and sends one merged kind group.
func (b *Bot) sendNotifyGroup(ctx context.Context, cfg Config, group []notifyItem, tmpl string, now time.Time) error {
	if tmpl != "" {
		text := renderNotifyTemplate(tmpl, group, now)
		return b.sendMessage(ctx, cfg, cfg.NotifyTarget(),
			truncateNotifyText(text, notifyTextLimit))
	}
	if group[0].kind == NotifyKindArchive {
		if len(group) == 1 && group[0].archive != nil {
			return b.sendArchiveNotice(ctx, cfg, *group[0].archive)
		}
		return b.sendMessage(ctx, cfg, cfg.NotifyTarget(),
			formatArchiveBatch(group, now))
	}
	return b.sendMessage(ctx, cfg, cfg.NotifyTarget(),
		formatGenericBatch(group, now))
}

// Notify queues a generic admin notice under kind (the merge key
// and, for merged batches, the header label; e.g. "雷达"). With
// batching on it returns as soon as the notice is queued; with
// batching off (or no Settings) it sends immediately. Title feeds
// the {title}/{titles} template placeholders and may be empty.
func (b *Bot) Notify(ctx context.Context, kind, title, text string) error {
	// 企业微信/OnePush 在入口即时分发（不进 5 秒聚批，文本
	// title+text）；先于 Telegram 配置检查，TG 未配置时照常
	// 发，失败只 log Warn 不影响 TG 结果。
	b.dispatchNotifyX(ctx, notifyXEvent(kind), title, text)
	cfg, err := b.Config(ctx)
	if err != nil {
		return err
	}
	if cfg.NotifyTarget() == 0 {
		return ErrNotConfigured
	}
	if strings.TrimSpace(kind) == "" {
		kind = "通知"
	}
	if !b.batchingEnabled(ctx) {
		if tmpl := b.notifyTemplate(ctx); tmpl != "" {
			text = renderNotifyTemplate(tmpl,
				[]notifyItem{{kind: kind, title: title, text: text}}, b.now())
		}
		return b.sendMessage(ctx, cfg, cfg.NotifyTarget(),
			truncateNotifyText(text, notifyTextLimit))
	}
	b.batcher().add(notifyItem{kind: kind, title: title, text: text})
	return nil
}

// notifyXEvent maps a generic Notify kind onto a notifyx event
// switch: sync kinds （含 sync/同步） use notify_event_sync;
// subs/subscription/radar/checkin/briefing kinds and everything
// else use notify_event_subs. Archive notices never pass through
// Notify (NotifyArchive dispatches EventArchive itself), so no
// notice is sent twice.
func notifyXEvent(kind string) string {
	if strings.Contains(strings.ToLower(kind), "sync") ||
		strings.Contains(kind, "同步") {
		return notifyx.EventSync
	}
	return notifyx.EventSubs
}

// archiveBatchLine is the compact one-line summary of one archive
// notice inside a merged batch / {items}.
func archiveBatchLine(n ArchiveNotice) string {
	line := "• " + n.Title
	if n.Year > 0 {
		line += fmt.Sprintf(" (%d)", n.Year)
	}
	if n.SeasonEpisode != "" {
		line += " " + n.SeasonEpisode
	}
	var meta []string
	if n.Category != "" {
		meta = append(meta, n.Category)
	}
	if n.Quality != "" {
		meta = append(meta, n.Quality)
	}
	if n.Storage != "" {
		meta = append(meta, n.Storage)
	}
	if n.TotalSize > 0 {
		meta = append(meta, humanSize(n.TotalSize))
	}
	if n.FileCount > 0 {
		meta = append(meta, fmt.Sprintf("%d 个文件", n.FileCount))
	}
	if len(meta) > 0 {
		line += " · " + strings.Join(meta, " · ")
	}
	return line
}

// formatArchiveBatch renders a merged archive batch (no template):
// header + compact lines, truncated to the message limit with the
// omitted groups counted, never silently dropped.
func formatArchiveBatch(group []notifyItem, now time.Time) string {
	files := 0
	lines := make([]string, 0, len(group))
	for _, it := range group {
		if it.archive == nil {
			continue
		}
		files += it.archive.FileCount
		lines = append(lines, archiveBatchLine(*it.archive))
	}
	head := fmt.Sprintf("🎬 已归档 %d 组", len(lines))
	if files > 0 {
		head += fmt.Sprintf("（%d 个文件）", files)
	}
	foot := "🕒 时间：" + now.Format("2006-01-02 15:04:05")
	return joinBatchLines(head, lines, foot)
}

// formatGenericBatch renders a merged generic batch (no template).
func formatGenericBatch(group []notifyItem, now time.Time) string {
	if len(group) == 1 {
		return truncateNotifyText(group[0].text, notifyTextLimit)
	}
	bodies := make([]string, 0, len(group))
	for _, it := range group {
		body := strings.TrimSpace(it.text)
		if it.title != "" && !strings.HasPrefix(body, it.title) {
			body = it.title + "\n" + body
		}
		bodies = append(bodies, body)
	}
	head := fmt.Sprintf("🔔 %s（%d 条）", group[0].kind, len(group))
	foot := "🕒 时间：" + now.Format("2006-01-02 15:04:05")
	return joinBatchLines(head, bodies, foot)
}

// joinBatchLines assembles head + lines + foot within the message
// limit, dropping trailing lines behind an explicit omitted note.
func joinBatchLines(head string, lines []string, foot string) string {
	sep := "\n"
	if len(lines) > 0 && strings.Contains(lines[0], "\n") {
		sep = "\n\n" // multi-line bodies read better spaced
	}
	full := head + "\n━━━━━━━━━━\n" + strings.Join(lines, sep) + "\n" + foot
	if len([]rune(full)) <= notifyTextLimit {
		return full
	}
	kept := make([]string, 0, len(lines))
	used := len([]rune(head)) + len([]rune(foot)) + 16
	for _, line := range lines {
		cost := len([]rune(line)) + len(sep)
		if used+cost > notifyTextLimit {
			break
		}
		kept = append(kept, line)
		used += cost
	}
	omitted := len(lines) - len(kept)
	out := head + "\n━━━━━━━━━━\n" + strings.Join(kept, sep)
	if omitted > 0 {
		out += fmt.Sprintf("\n…还有 %d 条未显示", omitted)
	}
	out += "\n" + foot
	return truncateNotifyText(out, notifyTextLimit)
}

// truncateNotifyText hard-caps text at limit runes with an
// ellipsis (template output / generic bodies have no structure to
// preserve beyond the head).
func truncateNotifyText(text string, limit int) string {
	r := []rune(text)
	if len(r) <= limit {
		return text
	}
	return string(r[:limit-1]) + "…"
}

// renderNotifyTemplate renders tmpl once for a merged group.
// Placeholders are documented at the top of this file; unknown
// ones pass through untouched.
func renderNotifyTemplate(tmpl string, group []notifyItem, now time.Time) string {
	if len(group) == 0 {
		return tmpl
	}
	first := group[0]
	titles := make([]string, 0, len(group))
	items := make([]string, 0, len(group))
	files, varSize := 0, int64(0)
	storages := []string{}
	seenStorage := map[string]bool{}
	for _, it := range group {
		if it.title != "" {
			titles = append(titles, it.title)
		}
		if it.archive != nil {
			items = append(items, archiveBatchLine(*it.archive))
			files += it.archive.FileCount
			varSize += it.archive.TotalSize
			if s := it.archive.Storage; s != "" && !seenStorage[s] {
				seenStorage[s] = true
				storages = append(storages, s)
			}
		} else {
			items = append(items, strings.TrimSpace(it.text))
		}
	}
	if files == 0 {
		files = len(group)
	}
	vars := map[string]string{
		"title":  first.title,
		"titles": strings.Join(titles, "\n"),
		"count":  strconv.Itoa(len(group)),
		// file_count: summed archive files; generic batches
		// have no file notion, so it falls back to count.
		"file_count":     strconv.Itoa(files),
		"time":           now.Format("2006-01-02 15:04:05"),
		"kind":           first.kind,
		"items":          strings.Join(items, "\n"),
		"text":           strings.Join(items, "\n"),
		"size":           humanSize(varSize),
		"storage":        strings.Join(storages, "、"),
		"category":       "",
		"season_episode": "",
		"year":           "",
		"rating":         "",
	}
	if first.archive != nil {
		n := first.archive
		vars["category"] = n.Category
		vars["season_episode"] = n.SeasonEpisode
		if n.Year > 0 {
			vars["year"] = strconv.Itoa(n.Year)
		}
		if n.Rating > 0 {
			vars["rating"] = fmt.Sprintf("%.1f", n.Rating)
		} else {
			vars["rating"] = "暂无"
		}
	}
	// The settings field is single-line; let operators write \n.
	out := strings.ReplaceAll(tmpl, `\n`, "\n")
	// Longest names first so {file_count} is never eaten by a
	// shorter overlapping placeholder.
	names := []string{"season_episode", "file_count", "category",
		"storage", "titles", "title", "count", "items", "text",
		"time", "kind", "size", "year", "rating"}
	pairs := make([]string, 0, len(names)*2)
	for _, name := range names {
		pairs = append(pairs, "{"+name+"}", vars[name])
	}
	return strings.NewReplacer(pairs...).Replace(out)
}
