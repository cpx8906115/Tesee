package archiveexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// --- mocks ------------------------------------------------------------

type mockScanner struct {
	mu     sync.Mutex
	libs   []mediaserver.Library
	scans  []int64
	opts   []mediaserver.ScanOptions
	block  chan struct{} // when set, ScanLibrary waits on it
	called chan int64
}

func (m *mockScanner) ListLibraries(context.Context) ([]mediaserver.Library, error) {
	return m.libs, nil
}

func (m *mockScanner) ScanLibrary(_ context.Context, id int64,
	opts mediaserver.ScanOptions) ([]mediaserver.ScanRun, error) {
	m.mu.Lock()
	m.scans = append(m.scans, id)
	m.opts = append(m.opts, opts)
	block := m.block
	m.mu.Unlock()
	if m.called != nil {
		m.called <- id
	}
	if block != nil {
		<-block
	}
	return []mediaserver.ScanRun{{LibraryID: id, Status: "done", Seen: 10, Added: 1}}, nil
}

func (m *mockScanner) setBlock(ch chan struct{}) {
	m.mu.Lock()
	m.block = ch
	m.mu.Unlock()
}

func (m *mockScanner) scanCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.scans)
}

type mockNotifier struct {
	mu      sync.Mutex
	notices []tgbot.ArchiveNotice
	err     error
}

func (m *mockNotifier) NotifyArchive(_ context.Context, n tgbot.ArchiveNotice) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.notices = append(m.notices, n)
	return nil
}

func (m *mockNotifier) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.notices)
}

func tvLib() []mediaserver.Library {
	return []mediaserver.Library{{
		ID: 7, Name: "国产剧", Type: mediaserver.LibraryTVShows,
		Roots: []mediaserver.Root{
			{ID: 1, LibraryID: 7, Path: "/media/光鸭云盘/剧集", Enabled: true},
			{ID: 2, LibraryID: 7, Path: "/strm/国产剧", Enabled: true},
		},
	}, {
		ID: 8, Name: "电影", Type: mediaserver.LibraryMovies,
		Roots: []mediaserver.Root{
			{ID: 3, LibraryID: 8, Path: "/strm/电影", Enabled: true},
		},
	}}
}

func epEvent(ep int) ArchivedEvent {
	return ArchivedEvent{
		Title: "示例剧", Year: 2024, MediaType: "tv", Season: 1,
		Episode: ep, Rating: 8.1, Category: "国产剧",
		Quality: "HDR 2160p", Is4K: true, Size: 1000, Storage: "光鸭",
		TMDBID: 101, PosterURL: "https://image.tmdb.org/t/p/w500/x.jpg",
		Synopsis:   "简介",
		TargetPath: fmt.Sprintf("/CloudNAS/光鸭云盘/剧集/示例剧/Season 1/示例剧.S01E%02d.mkv", ep),
		StrmPath:   fmt.Sprintf("/strm/国产剧/示例剧/Season 1/示例剧.S01E%02d.strm", ep),
		Elapsed:    time.Second,
	}
}

// --- coordinator ------------------------------------------------------

func TestPostArchiveDebounceMergeGroupAndScanOnce(t *testing.T) {
	scanner := &mockScanner{libs: tvLib()}
	notifier := &mockNotifier{}
	p := &PostArchive{Scanner: scanner, Notifier: notifier,
		Debounce: time.Hour} // manual Flush drives the batch
	ctx := context.Background()
	for _, ep := range []int{3, 4, 5} {
		p.Enqueue(ctx, epEvent(ep))
	}
	movie := ArchivedEvent{
		Title: "示例电影", Year: 2023, MediaType: "movie",
		Category: "电影", Size: 500, Storage: "115", TMDBID: 202,
		TargetPath: "/CloudNAS/115open/媒体/电影/示例电影.mkv",
		StrmPath:   "/strm/电影/示例电影.strm",
	}
	p.Enqueue(ctx, movie)
	if scanner.scanCount() != 0 || notifier.count() != 0 {
		t.Fatal("enqueue must not scan/notify synchronously")
	}
	p.Flush(ctx)

	if notifier.count() != 2 {
		t.Fatalf("notices = %d, want 2 (season group + movie)", notifier.count())
	}
	season := notifier.notices[0]
	if season.SeasonEpisode != "S01E03-E05" || season.FileCount != 3 ||
		season.TotalSize != 3000 || season.Elapsed != 3*time.Second {
		t.Fatalf("season notice = %+v", season)
	}
	if season.Title != "示例剧" || season.Year != 2024 ||
		season.Rating != 8.1 || season.Category != "国产剧" ||
		season.Quality != "HDR 2160p" || !season.Is4K ||
		season.Storage != "光鸭" || season.TMDBID != 101 ||
		season.PosterURL == "" || season.Synopsis != "简介" {
		t.Fatalf("season notice fields = %+v", season)
	}
	// One scan per affected library, queueing (Wait) + scrape on.
	if scanner.scanCount() != 2 {
		t.Fatalf("scans = %v, want one per library", scanner.scans)
	}
	for _, opts := range scanner.opts {
		if !opts.Wait || !opts.Scrape {
			t.Fatalf("scan opts = %+v, want Wait+Scrape", opts)
		}
	}
}

func TestPostArchiveTimerFiresAndEnqueueNonBlocking(t *testing.T) {
	scanner := &mockScanner{libs: tvLib(), called: make(chan int64, 4)}
	p := &PostArchive{Scanner: scanner, Debounce: 20 * time.Millisecond}
	defer p.Close()
	p.Enqueue(context.Background(), epEvent(1))
	select {
	case id := <-scanner.called:
		if id != 7 {
			t.Fatalf("scanned library %d, want 7", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("debounce timer never flushed")
	}

	// Enqueue while a scan is blocked must return immediately.
	block := make(chan struct{})
	scanner.setBlock(block)
	p2 := &PostArchive{Scanner: scanner, Debounce: time.Hour}
	p2.Enqueue(context.Background(), epEvent(2))
	flushed := make(chan struct{})
	go func() { p2.Flush(context.Background()); close(flushed) }()
	time.Sleep(50 * time.Millisecond) // flush is inside blocked scan
	done := make(chan struct{})
	go func() { p2.Enqueue(context.Background(), epEvent(3)); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("enqueue blocked behind running scan")
	}
	close(block)
	<-flushed
	p2.Flush(context.Background()) // drains ep3 batch
	if scanner.scanCount() < 3 {
		t.Fatalf("scans = %d, want >= 3", scanner.scanCount())
	}
}

func TestPostArchiveDedupeAlreadyInCloudAndNewEpisode(t *testing.T) {
	scanner := &mockScanner{libs: tvLib()}
	notifier := &mockNotifier{}
	p := &PostArchive{Scanner: scanner, Notifier: notifier, Debounce: time.Hour}
	ctx := context.Background()

	p.Enqueue(ctx, epEvent(3))
	p.Flush(ctx)
	if notifier.count() != 1 || scanner.scanCount() != 1 {
		t.Fatalf("first flush notices=%d scans=%d", notifier.count(), scanner.scanCount())
	}
	// Same file again: scan still runs, no second notice.
	p.Enqueue(ctx, epEvent(3))
	p.Flush(ctx)
	if notifier.count() != 1 || scanner.scanCount() != 2 {
		t.Fatalf("dedupe flush notices=%d scans=%d", notifier.count(), scanner.scanCount())
	}
	// AlreadyInCloud: scan only, never notify.
	ev := epEvent(4)
	ev.AlreadyInCloud = true
	p.Enqueue(ctx, ev)
	p.Flush(ctx)
	if notifier.count() != 1 || scanner.scanCount() != 3 {
		t.Fatalf("already-in-cloud notices=%d scans=%d", notifier.count(), scanner.scanCount())
	}
	// A genuinely new episode notifies on its own.
	p.Enqueue(ctx, epEvent(5))
	p.Flush(ctx)
	if notifier.count() != 2 ||
		notifier.notices[1].SeasonEpisode != "S01E05" ||
		notifier.notices[1].FileCount != 1 {
		t.Fatalf("new episode notice = %+v", notifier.notices)
	}
}

func TestPostArchiveNotifyGateAndFailureIsolation(t *testing.T) {
	scanner := &mockScanner{libs: tvLib()}
	notifier := &mockNotifier{err: errors.New("tg down")}
	p := &PostArchive{Scanner: scanner, Notifier: notifier, Debounce: time.Hour}
	ctx := context.Background()
	p.Enqueue(ctx, epEvent(1))
	p.Flush(ctx) // must not panic; scan still happens
	if scanner.scanCount() != 1 {
		t.Fatal("notify failure blocked the scan")
	}

	notifier.err = nil
	p.NotifyEnabled = func(context.Context) bool { return false }
	p.Enqueue(ctx, epEvent(2))
	p.Flush(ctx)
	if notifier.count() != 0 {
		t.Fatal("tg_notify_enabled=off still notified")
	}
	if scanner.scanCount() != 2 {
		t.Fatal("notify gate blocked the scan")
	}
}

func TestLibraryForEventAliasesLongestAndDisabled(t *testing.T) {
	libs := tvLib()
	// StrmPath under /strm/国产剧 -> lib 7.
	if id, ok := libraryForEvent(libs, epEvent(1)); !ok || id != 7 {
		t.Fatalf("strm match = %d %v", id, ok)
	}
	// TargetPath only, CloudNAS alias form vs /media root form.
	ev := epEvent(1)
	ev.StrmPath = ""
	if id, ok := libraryForEvent(libs, ev); !ok || id != 7 {
		t.Fatalf("alias match = %d %v", id, ok)
	}
	// Longest root wins.
	libs = append(libs, mediaserver.Library{ID: 9, Name: "子库",
		Roots: []mediaserver.Root{{ID: 9, Path: "/strm/国产剧/示例剧", Enabled: true}}})
	if id, _ := libraryForEvent(libs, epEvent(1)); id != 9 {
		t.Fatalf("longest prefix = %d, want 9", id)
	}
	// Disabled roots do not match; unmatched reports false.
	libs[2].Roots[0].Enabled = false
	libs[0].Roots[1].Enabled = false
	ev.StrmPath = "/strm/国产剧/示例剧/x.strm"
	ev.TargetPath = "/nowhere/x.mkv"
	if _, ok := libraryForEvent(libs, ev); ok {
		t.Fatal("disabled root matched")
	}
}

func TestQualityAndSeasonEpisodeLabel(t *testing.T) {
	cases := []struct {
		name    string
		quality string
		is4K    bool
	}{
		{"示例剧 S01E05 HDR 2160p.mkv", "HDR 2160p", true},
		{"Movie.2023.4K.DV.mkv", "DV 2160p", true},
		{"Movie 1080p WEB-DL.mkv", "1080p", false},
		{"Movie HDR10+ 720p.mkv", "HDR10+ 720p", false},
		{"Movie.mkv", "", false},
	}
	for _, c := range cases {
		q, is4K := qualityOf("/watch/" + c.name)
		if q != c.quality || is4K != c.is4K {
			t.Errorf("qualityOf(%q) = %q,%v want %q,%v", c.name, q, is4K, c.quality, c.is4K)
		}
	}
	if got := seasonEpisodeLabel(1, []int{5}); got != "S01E05" {
		t.Errorf("single = %s", got)
	}
	if got := seasonEpisodeLabel(2, []int{3, 4, 5}); got != "S02E03-E05" {
		t.Errorf("range = %s", got)
	}
	if got := seasonEpisodeLabel(1, []int{3, 5, 7}); got != "S01E03,E05,E07" {
		t.Errorf("gapped = %s", got)
	}
}

// --- emission from executors ------------------------------------------

func TestPollAndQBSuccessEmitHook(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var events []ArchivedEvent
	hook := func(_ context.Context, ev ArchivedEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	// Poll cloud success emits with recognition metadata.
	mock := newMockDrive()
	mock.addPath("sylink/示例剧 S01E01 HDR 2160p.mkv", false, 1234)
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	cfg.hook = hook
	task := Task{ID: 1, WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", StrmRoot: t.TempDir(), Enabled: true}
	src := buildSources(cfg, []Task{task})[0]
	obs, _ := src.List(ctx)
	res, _ := src.Archive(ctx, obs[0])
	if res.Status != archive.StatusSuccess {
		t.Fatalf("poll archive = %+v", res)
	}
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.Title != "示例剧" || ev.Season != 1 || ev.Episode != 1 ||
		ev.Size != 1234 || ev.Storage != "115" || ev.TMDBID != 101 ||
		ev.Quality != "HDR 2160p" || !ev.Is4K ||
		ev.StrmPath != res.StrmPath || ev.TargetPath != res.TargetPath {
		t.Fatalf("event = %+v", ev)
	}

	// Dry-run emits nothing.
	events = nil
	mock2 := newMockDrive()
	mock2.addPath("sylink/示例剧 S01E02.mkv", false, 10)
	cfg2 := testConfig(map[string]cloudDrive{DriveP115: mock2}, showTMDB())
	cfg2.hook = hook
	task.DryRun = true
	src2 := buildSources(cfg2, []Task{task})[0]
	obs, _ = src2.List(ctx)
	res, _ = src2.Archive(ctx, obs[0])
	if res.Status != archive.StatusDryRun || len(events) != 0 {
		t.Fatalf("dry-run res=%+v events=%d", res, len(events))
	}

	// qB cloud success emits; idempotent re-run emits AlreadyInCloud.
	events = nil
	mock3 := newMockDrive()
	dl := t.TempDir()
	file := filepath.Join(dl, "示例电影 (2023) 1080p.mkv")
	if err := os.WriteFile(file, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg3 := testConfig(map[string]cloudDrive{DriveP115: mock3}, showTMDB())
	cfg3.hook = hook
	qbTask := Task{ID: 1, WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", StrmRoot: t.TempDir(), Enabled: true}
	res = archiveQBFile(ctx, cfg3, &fakeRetries{}, []Task{qbTask},
		archive.Torrent{Name: "示例电影"}, file)
	if res.Status != archive.StatusSuccess || len(events) != 1 ||
		events[0].AlreadyInCloud || events[0].Quality != "1080p" ||
		events[0].Size != 5 {
		t.Fatalf("qb res=%+v events=%+v", res, events)
	}
	res = archiveQBFile(ctx, cfg3, &fakeRetries{}, []Task{qbTask},
		archive.Torrent{Name: "示例电影"}, file)
	if res.Status != archive.StatusSuccess || len(events) != 2 ||
		!events[1].AlreadyInCloud {
		t.Fatalf("qb rerun res=%+v events=%+v", res, events)
	}

	// A panicking hook never fails the archive.
	cfg3.hook = func(context.Context, ArchivedEvent) { panic("boom") }
	file2 := filepath.Join(dl, "示例剧 S01E09.mkv")
	_ = os.WriteFile(file2, []byte("xy"), 0o644)
	res = archiveQBFile(ctx, cfg3, &fakeRetries{}, []Task{qbTask},
		archive.Torrent{Name: "示例剧"}, file2)
	if res.Status != archive.StatusSuccess {
		t.Fatalf("panicking hook broke archive: %+v", res)
	}
	if !strings.Contains(res.TargetPath, "示例剧") {
		t.Fatalf("target = %s", res.TargetPath)
	}
}

// D3: post-archive scan touches only the root(s) the batch
// landed in — a dual-root library's other drive is not
// re-enumerated.
func TestPostArchiveScansOnlyLandedRoots(t *testing.T) {
	scanner := &mockScanner{libs: tvLib()}
	p := &PostArchive{Scanner: scanner, Debounce: time.Hour}
	ctx := context.Background()
	// StrmPath lands under root 2 (/strm/国产剧) only.
	p.Enqueue(ctx, epEvent(1))
	p.Flush(ctx)
	if len(scanner.opts) != 1 || len(scanner.opts[0].RootIDs) != 1 ||
		scanner.opts[0].RootIDs[0] != 2 {
		t.Fatalf("scan opts = %+v, want RootIDs=[2]", scanner.opts)
	}
	// Batch landing in both roots scans both, still one call.
	ev := epEvent(2)
	ev.StrmPath = ""
	ev.TargetPath = "/CloudNAS/光鸭云盘/剧集/示例剧/Season 1/x.mkv"
	p.Enqueue(ctx, epEvent(3))
	p.Enqueue(ctx, ev)
	p.Flush(ctx)
	if len(scanner.opts) != 2 || len(scanner.opts[1].RootIDs) != 2 {
		t.Fatalf("scan opts = %+v, want second call RootIDs len 2", scanner.opts)
	}
}
