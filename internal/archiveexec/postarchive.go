package archiveexec

// Post-archive follow-up: after a file archives successfully the
// library must learn about it promptly (a debounced local scan of
// the owning library, instead of waiting for the daily auto-scan)
// and the operator gets Tesee's rich TG notification (poster photo,
// title/year/season-episode/rating/category/quality/size/storage/
// TMDB ID, text fallback when the photo send fails).
//
// Shape: executors emit one ArchivedEvent per archived file via a
// hook; the PostArchive coordinator debounces and merges a burst
// (a season landing episode by episode, a qB torrent's files) into
// one scan per affected library and one notice per title/season.
// Enqueue never blocks the archiver: it only records the event and
// (re)arms a timer; scanning/notifying happens on the coordinator's
// own goroutine with its own context, so archive throughput and the
// monitor's failure accounting are untouched. A hook panic is
// recovered at the emit site for the same reason.
//
// Only real successes emit. Dry-run/conflict/unmatched/failed emit
// nothing. AlreadyInCloud (idempotent re-run: the file was already
// at the target) emits with AlreadyInCloud=true: it still triggers
// the scan (a previous run may have crashed before scanning) but
// never a second notification. Notifications additionally dedupe
// per target path across flushes, so a re-archive of the same file
// inside the dedupe window does not re-notify; new episodes of an
// already-notified season notify on their own.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/imagex"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// ArchivedEvent is one successfully archived file.
type ArchivedEvent struct {
	Title     string
	Year      int
	MediaType string // "tv" / "movie"
	Season    int    // tv only, 0 = unknown
	Episode   int    // tv only, 0 = unknown
	Rating    float64
	Category  string // plan subdir, e.g. 国产剧 / 电影
	Quality   string // e.g. "HDR 2160p"; "" when unknown
	Is4K      bool
	Size      int64
	Storage   string // "115" / "光鸭" / "本地"
	TMDBID    int64
	PosterURL string // https poster URL, "" when unknown
	Synopsis  string
	Elapsed   time.Duration
	// TargetPath/StrmPath locate the owning library root for the
	// follow-up scan (either may be empty; StrmPath preferred).
	TargetPath string
	StrmPath   string
	// AlreadyInCloud: idempotent success, scan but do not notify.
	AlreadyInCloud bool
	At             time.Time // zero = coordinator stamps on enqueue
}

// PostArchiveHook receives archived events. It must not block:
// executors call it inline after a successful archive.
type PostArchiveHook func(ctx context.Context, ev ArchivedEvent)

var (
	hookMu          sync.RWMutex
	postArchiveHook PostArchiveHook
)

// SetPostArchiveHook installs the process-wide hook (cmd wiring at
// startup; nil disables). PollSources/QBArchiver snapshot it per
// run, so replacing it takes effect on the next archive run.
func SetPostArchiveHook(h PostArchiveHook) {
	hookMu.Lock()
	postArchiveHook = h
	hookMu.Unlock()
}

func currentHook() PostArchiveHook {
	hookMu.RLock()
	defer hookMu.RUnlock()
	return postArchiveHook
}

// emit delivers one event to the run's hook, if any. A panicking
// hook must never fail an archive that already succeeded.
func (c *config) emit(ctx context.Context, ev ArchivedEvent) {
	if c == nil || c.hook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			c.log().Warn("post-archive hook panicked", "title", ev.Title,
				"panic", fmt.Sprint(r))
		}
	}()
	c.hook(ctx, ev)
}

// eventFor builds the event for one successful archive from the
// recognition outcome and the executor result.
func eventFor(task Task, kind string, out Outcome, res archive.Result,
	sourcePath string, size int64, elapsed time.Duration) ArchivedEvent {
	ev := ArchivedEvent{
		Category:       res.Plan.Subdir,
		Size:           size,
		Storage:        storageLabel(kind),
		TargetPath:     res.TargetPath,
		StrmPath:       res.StrmPath,
		AlreadyInCloud: res.AlreadyInCloud,
		Elapsed:        elapsed,
	}
	ev.Quality, ev.Is4K = qualityOf(sourcePath)
	if m := out.Recognition.Match; m != nil {
		ev.Title, ev.Year, ev.MediaType = m.Title, m.Year, m.MediaType
		ev.TMDBID, ev.Rating, ev.Synopsis = m.ID, m.Rating, m.Overview
		if strings.HasPrefix(m.PosterPath, "/") {
			ev.PosterURL = imagex.TMDBImageURL("w500", m.PosterPath)
		}
	}
	if ev.Title == "" {
		ev.Title = out.Parsed.Title
		ev.Year = out.Parsed.Year
	}
	if out.Recognition.Season != nil {
		ev.Season = *out.Recognition.Season
	}
	if out.Recognition.Episode != nil {
		ev.Episode = *out.Recognition.Episode
	}
	if ev.MediaType == "" {
		if ev.Episode > 0 || out.Parsed.IsEpisode {
			ev.MediaType = "tv"
		} else {
			ev.MediaType = "movie"
		}
	}
	if ev.MediaType == "tv" && ev.Season == 0 {
		ev.Season = 1
	}
	return ev
}

func storageLabel(kind string) string {
	switch kind {
	case DriveP115:
		return "115"
	case DriveGuangya:
		return "光鸭"
	default:
		return "本地"
	}
}

var (
	reResolution = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd)\b`)
	// No trailing \b: "HDR10+" ends in a non-word character.
	reHDR = regexp.MustCompile(`(?i)(?:^|[ ._-])(hdr10\+|hdr10|hdr|dv|dolby[ ._-]?vision)(?:[ ._-]|$)`)
)

// qualityOf extracts the display quality from a source filename,
// Tesee style ("HDR 2160p", "1080p"). 4K/UHD normalize to 2160p.
func qualityOf(sourcePath string) (quality string, is4K bool) {
	name := path.Base(strings.ReplaceAll(sourcePath, "\\", "/"))
	var parts []string
	if m := reHDR.FindStringSubmatch(name); m != nil {
		switch strings.ToLower(m[1]) {
		case "dv":
			parts = append(parts, "DV")
		default:
			if strings.HasPrefix(strings.ToLower(m[1]), "dolby") {
				parts = append(parts, "DV")
			} else {
				parts = append(parts, strings.ToUpper(m[1]))
			}
		}
	}
	if m := reResolution.FindString(name); m != "" {
		res := strings.ToLower(m)
		if res == "4k" || res == "uhd" {
			res = "2160p"
		}
		if res == "2160p" {
			is4K = true
		}
		parts = append(parts, res)
	}
	return strings.Join(parts, " "), is4K
}

// --- coordinator ------------------------------------------------------

// LibraryScanner is the mediaserver surface the coordinator needs
// (*mediaserver.Service satisfies it).
type LibraryScanner interface {
	ListLibraries(ctx context.Context) ([]mediaserver.Library, error)
	ScanLibrary(ctx context.Context, libraryID int64,
		opts mediaserver.ScanOptions) ([]mediaserver.ScanRun, error)
}

// ArchiveNotifier sends one rich archive notice
// (*tgbot.Bot satisfies it; tests inject a mock — never a real send).
type ArchiveNotifier interface {
	NotifyArchive(ctx context.Context, n tgbot.ArchiveNotice) error
}

// Defaults: a poll run archives up to 20 files back to back, so the
// debounce window must outlast the gaps between episodes while the
// max-wait cap keeps a long season from delaying the scan/notice
// indefinitely.
const (
	DefaultPostArchiveDebounce = 30 * time.Second
	DefaultPostArchiveMaxWait  = 5 * time.Minute
	// DedupeWindow suppresses re-notification of the same target
	// path; entries older than this are pruned.
	DedupeWindow = 24 * time.Hour
)

// PostArchive is the debouncing coordinator. The zero value is not
// usable; set Scanner (nil = notices only) and/or Notifier (nil =
// scan only). Safe for concurrent Enqueue.
type PostArchive struct {
	Scanner  LibraryScanner
	Notifier ArchiveNotifier
	// NotifyEnabled gates notifications per flush (cmd wires
	// tg_notify_enabled, default on). Nil means enabled.
	NotifyEnabled func(ctx context.Context) bool
	Debounce      time.Duration // 0 = DefaultPostArchiveDebounce
	MaxWait       time.Duration // 0 = DefaultPostArchiveMaxWait
	// ScanTimeout bounds one flush's scans (queueing behind a
	// running scan included). 0 = 1h.
	ScanTimeout time.Duration
	Logger      *slog.Logger
	Now         func() time.Time

	mu       sync.Mutex
	pending  []ArchivedEvent
	firstAt  time.Time
	timer    *time.Timer
	flushing bool
	closed   bool
	notified map[string]time.Time // target path -> notified at
	flushWG  sync.WaitGroup
}

func (p *PostArchive) log() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

func (p *PostArchive) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *PostArchive) debounce() time.Duration {
	if p.Debounce > 0 {
		return p.Debounce
	}
	return DefaultPostArchiveDebounce
}

func (p *PostArchive) maxWait() time.Duration {
	if p.MaxWait > 0 {
		return p.MaxWait
	}
	return DefaultPostArchiveMaxWait
}

// Enqueue records one archived file and (re)arms the debounce
// timer. It never blocks on scanning or notifying.
func (p *PostArchive) Enqueue(_ context.Context, ev ArchivedEvent) {
	if ev.At.IsZero() {
		ev.At = p.now()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if len(p.pending) == 0 {
		p.firstAt = ev.At
	}
	p.pending = append(p.pending, ev)
	delay := p.debounce()
	if maxDelay := p.maxWait() - p.now().Sub(p.firstAt); maxDelay < delay {
		delay = maxDelay
	}
	if delay < 0 {
		delay = 0
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	p.timer = time.AfterFunc(delay, func() {
		p.flushAsync(context.Background())
	})
}

// Flush synchronously processes everything pending (tests,
// shutdown). A flush already running on the timer goroutine is
// awaited first so notices/scans never double-run.
func (p *PostArchive) Flush(ctx context.Context) {
	p.mu.Lock()
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.mu.Unlock()
	p.flushWG.Wait()
	p.flush(ctx)
}

// Close stops the timer and drops pending events (shutdown; the
// daily scan still converges the library).
func (p *PostArchive) Close() {
	p.mu.Lock()
	p.closed = true
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.pending = nil
	p.mu.Unlock()
}

func (p *PostArchive) flushAsync(ctx context.Context) {
	p.flushWG.Add(1)
	go func() {
		defer logx.Recover(p.log(), "post-archive-flush")
		defer p.flushWG.Done()
		p.flush(ctx)
	}()
}

// flush drains the pending batch: notify grouped notices first
// (timely), then scan each affected library once. Events arriving
// during the flush form the next batch under a fresh timer.
func (p *PostArchive) flush(ctx context.Context) {
	p.mu.Lock()
	if p.flushing {
		// A batch arrived mid-flush and its timer fired early:
		// re-arm so it is not stranded until the next enqueue.
		if len(p.pending) > 0 && !p.closed {
			if p.timer != nil {
				p.timer.Stop()
			}
			p.timer = time.AfterFunc(p.debounce(), func() {
				p.flushAsync(context.Background())
			})
		}
		p.mu.Unlock()
		return
	}
	if len(p.pending) == 0 {
		p.mu.Unlock()
		return
	}
	p.flushing = true
	batch := p.pending
	p.pending = nil
	p.firstAt = time.Time{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.flushing = false
		p.mu.Unlock()
	}()

	timeout := p.ScanTimeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Scan first, then notify with the ingest outcome: a
	// notice claiming 已归档 before the library scan ran (or
	// after it failed) told the operator the episode was
	// watchable when it was not in the library yet.
	added, libs := p.scan(ctx, batch)
	p.notify(ctx, batch, added, libs)
}

// notify groups the batch per title/season and sends one rich
// notice per group, skipping AlreadyInCloud events and target
// paths already notified inside the dedupe window.
func (p *PostArchive) notify(ctx context.Context, batch []ArchivedEvent, addedByLib map[int64]int, libs []mediaserver.Library) {
	if p.Notifier == nil {
		return
	}
	if p.NotifyEnabled != nil && !p.NotifyEnabled(ctx) {
		return
	}
	now := p.now()
	p.mu.Lock()
	if p.notified == nil {
		p.notified = map[string]time.Time{}
	}
	for path, at := range p.notified {
		if now.Sub(at) > DedupeWindow {
			delete(p.notified, path)
		}
	}
	seen := map[string]bool{}
	var fresh []ArchivedEvent
	for _, ev := range batch {
		if ev.AlreadyInCloud {
			continue
		}
		key := dedupeKey(ev)
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, dup := p.notified[key]; dup {
			continue
		}
		fresh = append(fresh, ev)
	}
	p.mu.Unlock()
	if len(fresh) == 0 {
		return
	}
	for _, group := range groupEvents(fresh) {
		notice := noticeOf(group)
		if len(libs) > 0 && len(group) > 0 {
			if libID, ok := libraryForEvent(libs, group[0]); ok {
				if added, scanned := addedByLib[libID]; scanned {
					if added > 0 {
						notice.Ingest = fmt.Sprintf("已入库（本轮扫描新增 %d 条）", added)
					} else {
						notice.Ingest = "扫描完成，本轮无新增（可能已在库）"
					}
				} else {
					notice.Ingest = "扫描未完成，待每日扫描入库"
				}
			} else {
				notice.Ingest = "未找到所属媒体库，待每日扫描入库"
			}
		}
		if err := p.Notifier.NotifyArchive(ctx, notice); err != nil {
			if errors.Is(err, tgbot.ErrNotConfigured) {
				p.log().Info("归档通知跳过：TG 未配置", "title", notice.Title)
			} else {
				// Best-effort: the archive itself succeeded; a
				// failed notice (photo failure already degraded
				// to text inside NotifyArchive) is logged, not
				// retried into a duplicate later.
				p.log().Warn("归档通知发送失败", "title", notice.Title,
					"err", err)
			}
			continue
		}
		p.mu.Lock()
		for _, ev := range group {
			p.notified[dedupeKey(ev)] = now
		}
		p.mu.Unlock()
	}
}

func dedupeKey(ev ArchivedEvent) string {
	if ev.TargetPath != "" {
		return ev.TargetPath
	}
	return fmt.Sprintf("%s|%d|S%02dE%02d", ev.Title, ev.TMDBID,
		ev.Season, ev.Episode)
}

// groupEvents buckets events by (media type, TMDB id or title,
// season) preserving first-seen order.
func groupEvents(events []ArchivedEvent) [][]ArchivedEvent {
	var order []string
	groups := map[string][]ArchivedEvent{}
	for _, ev := range events {
		key := groupKey(ev)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], ev)
	}
	out := make([][]ArchivedEvent, 0, len(order))
	for _, key := range order {
		out = append(out, groups[key])
	}
	return out
}

func groupKey(ev ArchivedEvent) string {
	id := ev.Title
	if ev.TMDBID > 0 {
		id = fmt.Sprintf("tmdb-%d", ev.TMDBID)
	}
	if ev.MediaType == "tv" {
		return fmt.Sprintf("tv|%s|S%02d", id, ev.Season)
	}
	return "movie|" + id
}

// noticeOf renders one group as a tgbot.ArchiveNotice.
func noticeOf(group []ArchivedEvent) tgbot.ArchiveNotice {
	first := group[0]
	n := tgbot.ArchiveNotice{
		Title: first.Title, Year: first.Year, MediaType: first.MediaType,
		Rating: first.Rating, Category: first.Category,
		Storage: first.Storage, TMDBID: first.TMDBID,
		PosterURL: first.PosterURL, Synopsis: first.Synopsis,
		FileCount: len(group),
	}
	episodes := map[int]bool{}
	for _, ev := range group {
		n.TotalSize += ev.Size
		n.Elapsed += ev.Elapsed
		if ev.Quality != "" && n.Quality == "" {
			n.Quality = ev.Quality
		}
		if ev.Is4K {
			n.Is4K = true
		}
		if n.PosterURL == "" {
			n.PosterURL = ev.PosterURL
		}
		if n.Synopsis == "" {
			n.Synopsis = ev.Synopsis
		}
		if n.Rating == 0 {
			n.Rating = ev.Rating
		}
		if ev.Episode > 0 {
			episodes[ev.Episode] = true
		}
	}
	if first.MediaType == "tv" && len(episodes) > 0 {
		eps := make([]int, 0, len(episodes))
		for ep := range episodes {
			eps = append(eps, ep)
		}
		sort.Ints(eps)
		n.SeasonEpisode = seasonEpisodeLabel(first.Season, eps)
	}
	return n
}

// seasonEpisodeLabel: "S01E05", contiguous "S01E03-E05", gapped
// "S01E03,E05".
func seasonEpisodeLabel(season int, eps []int) string {
	if season <= 0 {
		season = 1
	}
	if len(eps) == 1 {
		return fmt.Sprintf("S%02dE%02d", season, eps[0])
	}
	contiguous := eps[len(eps)-1]-eps[0] == len(eps)-1
	if contiguous {
		return fmt.Sprintf("S%02dE%02d-E%02d", season, eps[0], eps[len(eps)-1])
	}
	parts := make([]string, len(eps))
	for i, ep := range eps {
		parts[i] = fmt.Sprintf("E%02d", ep)
	}
	return fmt.Sprintf("S%02d%s", season, strings.Join(parts, ","))
}

// scan resolves each event to its owning root (longest enabled
// root prefix over StrmPath/TargetPath, mount aliases normalized)
// and scans only the affected roots once (D3: a dual-root
// 115+光鸭 library no longer re-enumerates the untouched drive;
// each scanned root is scanned whole so missing accounting
// stays complete), queueing behind a running scan. Unmatched
// events are logged; the daily auto-scan remains the
// convergence fallback.
func (p *PostArchive) scan(ctx context.Context, batch []ArchivedEvent) (map[int64]int, []mediaserver.Library) {
	addedByLib := map[int64]int{}
	if p.Scanner == nil {
		return addedByLib, nil
	}
	libs, err := p.Scanner.ListLibraries(ctx)
	if err != nil {
		p.log().Warn("归档后扫描：列举媒体库失败", "err", err)
		return addedByLib, nil
	}
	targets := map[int64]string{}             // library id -> name
	targetRoots := map[int64]map[int64]bool{} // library id -> root ids
	for _, ev := range batch {
		libID, rootID, ok := rootForEvent(libs, ev)
		if !ok {
			p.log().Warn("归档后扫描：未找到所属媒体库，等待每日扫描收敛",
				"title", ev.Title, "strm", ev.StrmPath,
				"target", ev.TargetPath)
			continue
		}
		for _, lib := range libs {
			if lib.ID == libID {
				targets[libID] = lib.Name
			}
		}
		if targetRoots[libID] == nil {
			targetRoots[libID] = map[int64]bool{}
		}
		targetRoots[libID][rootID] = true
	}
	ids := make([]int64, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		var runs []mediaserver.ScanRun
		var err error
		// One retry: a transient scan failure must not strand
		// the archive until the daily scan.
		rootIDs := make([]int64, 0, len(targetRoots[id]))
		for rid := range targetRoots[id] {
			rootIDs = append(rootIDs, rid)
		}
		sort.Slice(rootIDs, func(i, j int) bool { return rootIDs[i] < rootIDs[j] })
		for attempt := 0; attempt < 2; attempt++ {
			runs, err = p.Scanner.ScanLibrary(ctx, id,
				mediaserver.ScanOptions{Scrape: true, Wait: true, RootIDs: rootIDs})
			if err == nil {
				break
			}
			p.log().Warn("归档后扫描失败", "library", targets[id],
				"attempt", attempt+1, "err", err)
			if attempt == 0 {
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
				}
			}
		}
		if err != nil {
			continue
		}
		added := 0
		for _, run := range runs {
			added += run.Added
			p.log().Info("归档后扫描完成", "library", targets[id],
				"seen", run.Seen, "added", run.Added,
				"updated", run.Updated, "removed", run.Removed,
				"missing", run.Missing, "status", run.Status)
		}
		addedByLib[id] = added
	}
	return addedByLib, libs
}

// mountAliases are the interchangeable logical prefixes for the
// two cloud drives (archive target form vs library root form).
var mountAliases = [][2]string{
	{"/CloudNAS/115open", "/media/115open"},
	{"/CloudNAS/光鸭云盘", "/media/光鸭云盘"},
}

// pathVariants returns p plus its mount-alias forms.
func pathVariants(p string) []string {
	p = "/" + strings.Trim(strings.TrimSpace(p), "/")
	out := []string{p}
	for _, pair := range mountAliases {
		for _, from := range pair {
			if p == from || strings.HasPrefix(p, from+"/") {
				to := pair[0]
				if from == pair[0] {
					to = pair[1]
				}
				out = append(out, to+strings.TrimPrefix(p, from))
			}
		}
	}
	return out
}

// libraryForEvent finds the library whose enabled root is the
// longest prefix of the event's StrmPath (preferred) or TargetPath.
func libraryForEvent(libs []mediaserver.Library, ev ArchivedEvent) (int64, bool) {
	libID, _, ok := rootForEvent(libs, ev)
	return libID, ok
}

// rootForEvent is libraryForEvent plus the matched root id (D3).
func rootForEvent(libs []mediaserver.Library, ev ArchivedEvent) (int64, int64, bool) {
	for _, candidate := range []string{ev.StrmPath, ev.TargetPath} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		bestLen := -1
		var bestID, bestRootID int64
		for _, variant := range pathVariants(candidate) {
			for _, lib := range libs {
				for _, root := range lib.Roots {
					if !root.Enabled {
						continue
					}
					rootPath := "/" + strings.Trim(root.Path, "/")
					if (variant == rootPath ||
						strings.HasPrefix(variant, rootPath+"/")) &&
						len(rootPath) > bestLen {
						bestLen, bestID, bestRootID = len(rootPath), lib.ID, root.ID
					}
				}
			}
		}
		if bestID != 0 {
			return bestID, bestRootID, true
		}
	}
	return 0, 0, false
}
