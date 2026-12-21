package tgbot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/notifyx"
)

// ArchiveNotice is one archived title/season group, rendered in
// Tesee's rich archive-notification format (watcher.py
// _archive_notify_text, the layout the operator specified).
type ArchiveNotice struct {
	Title         string
	Year          int
	SeasonEpisode string // e.g. "S01E03-E05"; empty for movies
	MediaType     string // "tv" / "movie"; derived from SeasonEpisode when empty
	Rating        float64
	Category      string // 归类， e.g. 国产剧 / 电影
	Quality       string // e.g. "HDR 2160p"
	TotalSize     int64  // bytes
	Storage       string // e.g. "115" / "光鸭"
	FileCount     int
	TMDBID        int64
	Elapsed       time.Duration
	Synopsis      string
	Is4K          bool
	PosterURL     string
	// Ingest is the post-archive scan outcome line
	// (入库：新增 N 集 / 扫描失败待每日扫描), empty = unknown.
	Ingest string
}

func humanSize(total int64) string {
	size := float64(total)
	if size < 0 {
		size = 0
	}
	switch {
	case size >= 1024*1024*1024:
		return fmt.Sprintf("%.2fG", size/(1024*1024*1024))
	case size >= 1024*1024:
		return fmt.Sprintf("%.1fM", size/(1024*1024))
	case size >= 1024:
		return fmt.Sprintf("%.1fK", size/1024)
	default:
		return fmt.Sprintf("%dB", int64(size))
	}
}

func humanElapsed(d time.Duration) string {
	total := int64(d.Round(time.Second) / time.Second)
	if total < 0 {
		total = 0
	}
	if total < 60 {
		return fmt.Sprintf("%d秒", total)
	}
	return fmt.Sprintf("%d分%d秒", total/60, total%60)
}

// FormatArchiveNotice renders the notice text exactly in Tesee's
// layout. now supplies the 时间 line (local time).
func FormatArchiveNotice(n ArchiveNotice, now time.Time) string {
	mediaType := n.MediaType
	if mediaType == "" {
		if n.SeasonEpisode != "" {
			mediaType = "tv"
		} else {
			mediaType = "movie"
		}
	}
	yearPart := ""
	if n.Year > 0 {
		yearPart = fmt.Sprintf(" (%d)", n.Year)
	}
	head := fmt.Sprintf("🎬 %s%s", n.Title, yearPart)
	if mediaType == "tv" && n.SeasonEpisode != "" {
		head += " " + n.SeasonEpisode
	}
	head += " 已归档"
	ratingText := "暂无"
	if n.Rating > 0 {
		ratingText = fmt.Sprintf("%.1f", n.Rating)
	}
	category := n.Category
	if category == "" {
		if mediaType == "tv" {
			category = "电视剧"
		} else {
			category = "电影"
		}
	}
	typeLabel := "电影"
	if mediaType == "tv" {
		typeLabel = "电视"
	}
	lines := []string{
		head,
		"━━━━━━━━━━",
		"⭐️ 评分：" + ratingText,
		"🏷 归类：" + category,
	}
	if n.Quality != "" {
		lines = append(lines, "✨ 质量："+n.Quality)
	}
	lines = append(lines,
		"━━━━━━━━━━",
		fmt.Sprintf("📺 类型：%s  ·  💾 大小：%s", typeLabel, humanSize(n.TotalSize)),
		fmt.Sprintf("💽 存储：%s  ·  📂 文件数：%d", n.Storage, n.FileCount),
	)
	if n.TMDBID > 0 {
		lines = append(lines, fmt.Sprintf("🍿 TMDB ID：%d", n.TMDBID))
	}
	if n.Ingest != "" {
		lines = append(lines, "📥 入库："+n.Ingest)
	}
	lines = append(lines,
		"⚡️ 用时："+humanElapsed(n.Elapsed)+" ",
		"🕒 时间："+now.Format("2006-01-02 15:04:05"),
	)
	if overview := strings.TrimSpace(n.Synopsis); overview != "" {
		if r := []rune(overview); len(r) > 500 {
			overview = string(r[:500])
		}
		lines = append(lines, "", "📝 简介："+overview)
	}
	if n.Is4K || strings.Contains(n.Quality, "2160p") {
		lines = append(lines, "", "✨🤔 检测到4K内容！具体规格品质待细品，超清细腻的视觉体验可期！")
	}
	return strings.Join(lines, "\n")
}

// captionFit truncates text to Telegram's 1024-rune caption limit,
// cutting the synopsis first so title and key lines survive.
func captionFit(text string, limit int) string {
	if len([]rune(text)) <= limit {
		return text
	}
	const marker = "📝 简介："
	if idx := strings.Index(text, marker); idx >= 0 {
		head := text[:idx]
		budget := limit - len([]rune(head)) - len([]rune(marker)) - 1
		if budget > 20 {
			tail := []rune(text[idx+len(marker):])
			if len(tail) > budget {
				tail = tail[:budget]
			}
			return head + marker + string(tail) + "…"
		}
	}
	return truncateRunes(text, limit)
}

// NotifyArchive sends the archive notice immediately, one
// poster message per title (the screenshot template). Archive
// notices never enter the 5-second batcher and ignore
// notify_template: a merged plain-text list loses the poster
// layout (operator decision 2026-12-19). Batching/template
// still apply to generic Notify kinds.
func (b *Bot) NotifyArchive(ctx context.Context, n ArchiveNotice) error {
	// 企业微信/OnePush 额外分发（notifyx，归档事件开关在那边）：
	// 先于 Telegram 配置检查，TG 未配置时微信/OnePush 照常发；
	// 成功失败都不影响下面的 TG 逻辑。NotifyArchive 不经
	// Notify，不会双发。
	b.dispatchNotifyX(ctx, notifyx.EventArchive,
		strings.TrimSpace(n.Title+" 已归档"), FormatArchiveNotice(n, b.now()))
	cfg, err := b.Config(ctx)
	if err != nil {
		return err
	}
	if cfg.NotifyTarget() == 0 {
		return ErrNotConfigured
	}
	return b.sendArchiveNotice(ctx, cfg, n)
}

// appendPublicURL adds the Tesea link line (settings
// public_url, Symedia 公网地址 parity) at the end of a notice.
// Empty or non-http(s) values leave the text unchanged, so the
// stock template is byte-identical until the operator sets it.
func appendPublicURL(text, raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if !strings.HasPrefix(u, "http://") &&
		!strings.HasPrefix(u, "https://") {
		return text
	}
	return text + "\n🔗 Tesea：" + u
}

// sendArchiveNotice sends one archive notice immediately: poster
// photo with the formatted caption when a poster URL is present,
// degrading to plain text if the photo send fails (or no poster).
func (b *Bot) sendArchiveNotice(ctx context.Context, cfg Config, n ArchiveNotice) error {
	text := FormatArchiveNotice(n, b.now())
	if b.Settings != nil {
		if v, _ := b.Settings.Get(ctx, "public_url", ""); v != "" {
			text = appendPublicURL(text, v)
		}
	}
	if strings.TrimSpace(n.PosterURL) != "" {
		if err := b.sendPhoto(ctx, cfg, cfg.NotifyTarget(), n.PosterURL,
			captionFit(text, 1024)); err == nil {
			return nil
		} else {
			b.log().Warn("tgbot: 归档通知海报发送失败，降级纯文本", "error", err.Error())
		}
	}
	return b.sendMessage(ctx, cfg, cfg.NotifyTarget(), text)
}

// dispatchNotifyX fans one notice out to the 企业微信/OnePush
// channels (internal/notifyx) alongside Telegram. It is a no-op
// without Settings (LoadConfig-injected tests) and when no channel
// is enabled; failures only log Warn — they never change the
// Telegram outcome the caller sees.
func (b *Bot) dispatchNotifyX(ctx context.Context, event, title, text string) {
	if b.Settings == nil {
		return
	}
	if err := notifyx.New(b.Settings).Send(ctx, event, title, text); err != nil {
		b.log().Warn("tgbot: 微信/OnePush 通知发送失败",
			"event", event, "error", err.Error())
	}
}
