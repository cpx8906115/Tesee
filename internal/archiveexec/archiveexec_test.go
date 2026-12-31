package archiveexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

// --- mock cloud drive -------------------------------------------------

type mockNode struct {
	entry  drives.Entry
	parent string
}

type mockDrive struct {
	mu        sync.Mutex
	nodes     map[string]*mockNode
	nextID    int
	moves     int
	renames   int
	deletes   int
	uploads   int
	uploadErr error
}

func newMockDrive() *mockDrive {
	m := &mockDrive{nodes: map[string]*mockNode{}, nextID: 1}
	m.nodes["root"] = &mockNode{entry: drives.Entry{ID: "root", IsDir: true}}
	return m
}

func (m *mockDrive) RootID() string { return "root" }

func (m *mockDrive) addNode(parent, name string, isDir bool, size int64) string {
	m.nextID++
	id := fmt.Sprintf("id-%d", m.nextID)
	m.nodes[id] = &mockNode{
		entry:  drives.Entry{ID: id, Name: name, IsDir: isDir, Size: size, ParentID: parent},
		parent: parent,
	}
	return id
}

// addPath creates parents and the final node; returns its id.
func (m *mockDrive) addPath(apiPath string, isDir bool, size int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := "root"
	segs := splitSegs(apiPath)
	for i, seg := range segs {
		last := i == len(segs)-1
		found := ""
		for id, n := range m.nodes {
			if n.parent == current && n.entry.Name == seg {
				found = id
			}
		}
		if found == "" {
			found = m.addNode(current, seg, !last || isDir, 0)
			if last && !isDir {
				m.nodes[found].entry.Size = size
			}
		}
		current = found
	}
	return current
}

func (m *mockDrive) pathOf(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var parts []string
	for cur := id; cur != "root" && cur != ""; {
		n := m.nodes[cur]
		if n == nil {
			break
		}
		parts = append([]string{n.entry.Name}, parts...)
		cur = n.parent
	}
	return strings.Join(parts, "/")
}

func (m *mockDrive) hasPath(apiPath string) bool {
	_, err := m.ResolveDirPath(context.Background(), apiPath)
	if err == nil {
		return true
	}
	// file check: resolve parent and look for the name
	dir, name := "", apiPath
	if i := strings.LastIndex(apiPath, "/"); i >= 0 {
		dir, name = apiPath[:i], apiPath[i+1:]
	}
	dirID, err := m.ResolveDirPath(context.Background(), dir)
	if err != nil {
		return false
	}
	entries, _ := m.ListDir(context.Background(), dirID)
	for _, e := range entries {
		if e.Name == name {
			return true
		}
	}
	return false
}

func (m *mockDrive) ListDir(_ context.Context, dirID string) ([]drives.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if dirID == "" {
		dirID = "root"
	}
	if _, ok := m.nodes[dirID]; !ok {
		return nil, &drives.Error{Kind: drives.KindNotFound, Message: "no dir"}
	}
	var out []drives.Entry
	for _, n := range m.nodes {
		if n.parent == dirID {
			out = append(out, n.entry)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *mockDrive) walk(apiPath string, create bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := "root"
	for _, seg := range splitSegs(apiPath) {
		found := ""
		for id, n := range m.nodes {
			if n.parent == current && n.entry.Name == seg && n.entry.IsDir {
				found = id
			}
		}
		if found == "" {
			if !create {
				return "", &drives.Error{Kind: drives.KindNotFound,
					Message: "dir not found: " + seg}
			}
			found = m.addNode(current, seg, true, 0)
		}
		current = found
	}
	return current, nil
}

func (m *mockDrive) EnsureDirPath(_ context.Context, apiPath string) (string, error) {
	return m.walk(apiPath, true)
}

func (m *mockDrive) ResolveDirPath(_ context.Context, apiPath string) (string, error) {
	return m.walk(apiPath, false)
}

func (m *mockDrive) EnsureDirUnder(_ context.Context, parentID, relPath string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := parentID
	if current == "" {
		current = "root"
	}
	for _, seg := range splitSegs(relPath) {
		found := ""
		for id, n := range m.nodes {
			if n.parent == current && n.entry.Name == seg && n.entry.IsDir {
				found = id
			}
		}
		if found == "" {
			found = m.addNode(current, seg, true, 0)
		}
		current = found
	}
	return current, nil
}

func (m *mockDrive) Move(_ context.Context, fileID, targetDirID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[fileID]
	if !ok {
		return fmt.Errorf("no such file")
	}
	n.parent = targetDirID
	n.entry.ParentID = targetDirID
	m.moves++
	return nil
}

func (m *mockDrive) Rename(_ context.Context, fileID, newName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[fileID]
	if !ok {
		return fmt.Errorf("no such file")
	}
	n.entry.Name = newName
	m.renames++
	return nil
}

func (m *mockDrive) Delete(_ context.Context, fileID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.nodes, fileID)
	m.deletes++
	return nil
}

func (m *mockDrive) Upload(_ context.Context, _, dirID, name string, size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploads++
	if m.uploadErr != nil {
		return m.uploadErr
	}
	m.addNode(dirID, name, false, size)
	return nil
}

// --- fake TMDB --------------------------------------------------------

type fakeTMDB struct {
	mu       sync.Mutex
	byTitle  map[string][]mediaserver.TMDBCandidate
	byID     map[int64]mediaserver.TMDBCandidate
	searches int
}

func (f *fakeTMDB) SearchCandidates(_ context.Context, mediaType, title string, _ int) ([]mediaserver.TMDBCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	var out []mediaserver.TMDBCandidate
	for _, c := range f.byTitle[title] {
		if c.MediaType == mediaType {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeTMDB) CandidateDetails(_ context.Context, mediaType string, id int64) (*mediaserver.TMDBCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.byID[id]; ok && c.MediaType == mediaType {
		return &c, nil
	}
	return nil, fmt.Errorf("not found")
}

func testConfig(drivesMap map[string]cloudDrive, tmdb tmdbSearcher) *config {
	return &config{
		archiveAPI: true, p115Cookie: "test", gyAccess: "test",
		p115Prefixes: []string{"/media/115open", "/CloudNAS/115open"},
		p115Bases:    map[string]string{"/media/115open": "媒体", "/CloudNAS/115open": ""},
		gyPrefixes:   []string{"/media/光鸭云盘", "/CloudNAS/光鸭云盘"},
		gyBases:      map[string]string{"/media/光鸭云盘": "media", "/CloudNAS/光鸭云盘": ""},
		threshold:    DefaultThreshold,
		drives:       drivesMap,
		recognizer:   NewRecognizer(tmdb, DefaultThreshold),
		verifyDelay:  time.Millisecond,
	}
}

func showTMDB() *fakeTMDB {
	return &fakeTMDB{
		byTitle: map[string][]mediaserver.TMDBCandidate{
			"示例剧": {{ID: 101, Title: "示例剧", Year: 2024, MediaType: "tv",
				GenreIDs: []int{18}, OriginCountry: []string{"CN"}, Popularity: 10}},
			"示例电影": {{ID: 202, Title: "示例电影", Year: 2023, MediaType: "movie",
				GenreIDs: []int{28}, Popularity: 5}},
		},
		byID: map[int64]mediaserver.TMDBCandidate{
			101: {ID: 101, Title: "示例剧", Year: 2024, MediaType: "tv", GenreIDs: []int{18}},
		},
	}
}

// --- recognizer -------------------------------------------------------

func TestRecognizerThresholdHintAndCache(t *testing.T) {
	ctx := context.Background()
	fake := showTMDB()
	r := NewRecognizer(fake, 0)

	out := r.Recognize(ctx, "/CloudNAS/115open/sylink/示例剧 S01E05 1080p.mkv")
	if out.Recognition.Match == nil || out.Recognition.Match.ID != 101 {
		t.Fatalf("match = %+v note=%s", out.Recognition.Match, out.Recognition.Note)
	}
	if out.Recognition.Season == nil || *out.Recognition.Season != 1 ||
		out.Recognition.Episode == nil || *out.Recognition.Episode != 5 {
		t.Fatalf("season/episode = %+v", out.Recognition)
	}
	if out.Confidence < DefaultThreshold {
		t.Fatalf("confidence %v", out.Confidence)
	}
	// Same title again: cached, no new searches (tv+movie = 2).
	_ = r.Recognize(ctx, "/x/示例剧 S01E06.mkv")
	if fake.searches != 2 {
		t.Fatalf("searches = %d, want 2 (cached)", fake.searches)
	}
	// Unknown title: unmatched, no match to archive by.
	out = r.Recognize(ctx, "/x/完全不存在的片子 XYZ.mkv")
	if out.Recognition.Match != nil {
		t.Fatalf("unknown should be unmatched: %+v", out.Recognition)
	}
	// Path hint direct (title must agree with the hinted entry;
	// a mismatched hint no longer direct-matches, see
	// recognize_test.go).
	out = r.Recognize(ctx, "/x/示例剧 {tmdb-101}/E03.mkv")
	if out.Recognition.Match == nil || out.Confidence != 1.0 {
		t.Fatalf("hint = %+v conf=%v", out.Recognition, out.Confidence)
	}
	// No TMDB key.
	out = NewRecognizer(nil, 0).Recognize(ctx, "/x/示例剧 S01E01.mkv")
	if out.Recognition.Match != nil || !strings.Contains(out.Recognition.Note, "未配置") {
		t.Fatalf("no-key = %+v", out.Recognition)
	}
	// Correct year wins among same-title candidates.
	fake2 := &fakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"重拍片": {
			{ID: 1, Title: "重拍片", Year: 1990, MediaType: "movie", Popularity: 99},
			{ID: 2, Title: "重拍片", Year: 2024, MediaType: "movie", Popularity: 1},
		},
	}}
	out = NewRecognizer(fake2, 0).Recognize(ctx, "/x/重拍片 (2024).mkv")
	if out.Recognition.Match == nil || out.Recognition.Match.ID != 2 {
		t.Fatalf("year pick = %+v", out.Recognition.Match)
	}
}

// --- poll: cloud 115 --------------------------------------------------

func TestPollCloud115ArchiveAndSTRM(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	fileID := mock.addPath("sylink/示例剧 S01E01.mkv", false, 1000)
	strmRoot := t.TempDir()
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	task := Task{ID: 1, Name: "115归档", WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", StrmRoot: strmRoot,
		Enabled: true, DeleteEmptyDir: true}
	sources := buildSources(cfg, []Task{task})
	if len(sources) != 1 {
		t.Fatalf("sources = %d", len(sources))
	}
	obs, err := sources[0].List(ctx)
	if err != nil || len(obs) != 1 {
		t.Fatalf("list obs=%v err=%v", obs, err)
	}
	res, err := sources[0].Archive(ctx, obs[0])
	if err != nil || res.Status != archive.StatusSuccess {
		t.Fatalf("archive = %+v err=%v", res, err)
	}
	wantCloud := "媒体/国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E01.mkv"
	if got := mock.pathOf(fileID); got != wantCloud {
		t.Fatalf("cloud path = %q, want %q", got, wantCloud)
	}
	wantTarget := "/CloudNAS/115open/" + wantCloud
	if res.TargetPath != wantTarget {
		t.Fatalf("target = %q, want %q", res.TargetPath, wantTarget)
	}
	raw, err := os.ReadFile(res.StrmPath)
	if err != nil || string(raw) != wantTarget {
		t.Fatalf("strm = %q err=%v, want %q", raw, err, wantTarget)
	}
	if mock.hasPath("sylink/示例剧 S01E01.mkv") {
		t.Fatal("source still in sylink")
	}
}

func TestPollCloudDryRunConflictUnmatched(t *testing.T) {
	ctx := context.Background()

	// Dry-run: zero writes.
	mock := newMockDrive()
	mock.addPath("sylink/示例剧 S01E01.mkv", false, 1000)
	strmRoot := t.TempDir()
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	task := Task{ID: 1, WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", StrmRoot: strmRoot,
		Enabled: true, DryRun: true}
	src := buildSources(cfg, []Task{task})[0]
	obs, _ := src.List(ctx)
	nodesBefore := len(mock.nodes)
	res, _ := src.Archive(ctx, obs[0])
	if res.Status != archive.StatusDryRun || mock.moves != 0 ||
		len(mock.nodes) != nodesBefore {
		t.Fatalf("dry-run = %+v moves=%d nodes %d->%d", res, mock.moves, nodesBefore, len(mock.nodes))
	}
	if entries, _ := os.ReadDir(strmRoot); len(entries) != 0 {
		t.Fatalf("dry-run wrote STRM: %v", entries)
	}

	// Conflict: existing target (different file) never overwritten.
	mock2 := newMockDrive()
	srcID := mock2.addPath("sylink/示例剧 S01E01.mkv", false, 1000)
	mock2.addPath("媒体/国产剧/示例剧 (2024) {tmdb-101}/Season 1/示例剧.S01E01.mkv", false, 2000)
	cfg2 := testConfig(map[string]cloudDrive{DriveP115: mock2}, showTMDB())
	task.DryRun = false
	src2 := buildSources(cfg2, []Task{task})[0]
	obs, _ = src2.List(ctx)
	res, _ = src2.Archive(ctx, obs[0])
	if res.Status != archive.StatusSkippedConflict || mock2.moves != 0 {
		t.Fatalf("conflict = %+v moves=%d", res, mock2.moves)
	}
	if got := mock2.pathOf(srcID); got != "sylink/示例剧 S01E01.mkv" {
		t.Fatalf("source moved on conflict: %q", got)
	}

	// Unmatched: stays put.
	mock3 := newMockDrive()
	mock3.addPath("sylink/查无此片 QQQ.mkv", false, 10)
	cfg3 := testConfig(map[string]cloudDrive{DriveP115: mock3}, showTMDB())
	src3 := buildSources(cfg3, []Task{task})[0]
	obs, _ = src3.List(ctx)
	res, _ = src3.Archive(ctx, obs[0])
	if res.Status != archive.StatusUnmatched || mock3.moves != 0 {
		t.Fatalf("unmatched = %+v moves=%d", res, mock3.moves)
	}
}

// --- poll: 光鸭 + local ------------------------------------------------

func TestPollGuangyaArchiveAndBaseGuard(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	mock.addPath("media", true, 0) // API base must pre-exist
	fileID := mock.addPath("来自：分享/示例电影 (2023).mkv", false, 500)
	strmRoot := t.TempDir()
	cfg := testConfig(map[string]cloudDrive{DriveGuangya: mock}, showTMDB())
	task := Task{ID: 2, Name: "光鸭归档", WatchDir: "/CloudNAS/光鸭云盘/来自：分享",
		TargetRoot: "/media/光鸭云盘", StrmRoot: strmRoot, Enabled: true}
	src := buildSources(cfg, []Task{task})[0]
	obs, err := src.List(ctx)
	if err != nil || len(obs) != 1 {
		t.Fatalf("list obs=%v err=%v", obs, err)
	}
	res, _ := src.Archive(ctx, obs[0])
	if res.Status != archive.StatusSuccess {
		t.Fatalf("archive = %+v", res)
	}
	want := "media/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv"
	if got := mock.pathOf(fileID); got != want {
		t.Fatalf("cloud path = %q, want %q", got, want)
	}
	raw, _ := os.ReadFile(res.StrmPath)
	if string(raw) != "/media/光鸭云盘/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv" {
		t.Fatalf("strm content = %q", raw)
	}

	// Base missing: fail, and never create a parallel media tree.
	mock2 := newMockDrive()
	mock2.addPath("来自：分享/示例电影 (2023).mkv", false, 500)
	cfg2 := testConfig(map[string]cloudDrive{DriveGuangya: mock2}, showTMDB())
	src2 := buildSources(cfg2, []Task{task})[0]
	obs, _ = src2.List(ctx)
	res, _ = src2.Archive(ctx, obs[0])
	if res.Status != archive.StatusFailed || mock2.moves != 0 || mock2.hasPath("media") {
		t.Fatalf("base guard = %+v moves=%d mediaExists=%v",
			res, mock2.moves, mock2.hasPath("media"))
	}
}

func TestPollLocalArchive(t *testing.T) {
	ctx := context.Background()
	watch := t.TempDir()
	target := t.TempDir()
	strm := t.TempDir()
	src := filepath.Join(watch, "示例电影 (2023).mkv")
	if err := os.WriteFile(src, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(nil, showTMDB())
	task := Task{ID: 3, WatchDir: watch, TargetRoot: target,
		StrmRoot: strm, Enabled: true, DeleteEmptyDir: true}
	source := buildSources(cfg, []Task{task})[0]
	obs, err := source.List(ctx)
	if err != nil || len(obs) != 1 {
		t.Fatalf("list obs=%v err=%v", obs, err)
	}
	res, _ := source.Archive(ctx, obs[0])
	if res.Status != archive.StatusSuccess {
		t.Fatalf("archive = %+v", res)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("local source should have moved")
	}
	if _, err := os.Stat(res.TargetPath); err != nil {
		t.Fatalf("target missing: %v", err)
	}
	raw, _ := os.ReadFile(res.StrmPath)
	if string(raw) != res.TargetPath {
		t.Fatalf("strm = %q, want %q", raw, res.TargetPath)
	}
}

// --- qB ---------------------------------------------------------------

type fakeRetries struct {
	mu sync.Mutex
	m  map[string]archive.RetryRecord
}

func (f *fakeRetries) GetRetry(_ context.Context, key string) (archive.RetryRecord, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.m[key]
	return rec, ok, nil
}
func (f *fakeRetries) PutRetry(_ context.Context, rec archive.RetryRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]archive.RetryRecord{}
	}
	f.m[rec.Key] = rec
	return nil
}
func (f *fakeRetries) ClearRetry(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, key)
	return nil
}

func TestQBCloudFirstSuccessKeepsSource(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	strmRoot := t.TempDir()
	dl := t.TempDir()
	file := filepath.Join(dl, "示例电影 (2023).mkv")
	if err := os.WriteFile(file, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	task := Task{ID: 1, WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: "/CloudNAS/115open/媒体", StrmRoot: strmRoot, Enabled: true}
	res := archiveQBFile(ctx, cfg, &fakeRetries{}, []Task{task},
		archive.Torrent{Name: "示例电影"}, file)
	if res.Status != archive.StatusSuccess {
		t.Fatalf("qb archive = %+v", res)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("qB source must be kept for seeding")
	}
	wantCloud := "媒体/电影/示例电影 (2023) {tmdb-202}/示例电影(2023).mkv"
	if !mock.hasPath(wantCloud) {
		t.Fatalf("cloud target missing: %s", wantCloud)
	}
	raw, _ := os.ReadFile(res.StrmPath)
	if string(raw) != "/CloudNAS/115open/"+wantCloud {
		t.Fatalf("strm = %q", raw)
	}
	// Idempotent re-run: already in cloud, no second upload.
	res = archiveQBFile(ctx, cfg, &fakeRetries{}, []Task{task},
		archive.Torrent{Name: "示例电影"}, file)
	if res.Status != archive.StatusSuccess || !res.AlreadyInCloud || mock.uploads != 1 {
		t.Fatalf("rerun = %+v uploads=%d", res, mock.uploads)
	}
}

func TestQBCloudFailureFallbackThrottleRetry(t *testing.T) {
	ctx := context.Background()
	mock := newMockDrive()
	mock.uploadErr = fmt.Errorf("115 秒传失败（mock）")
	strmRoot := t.TempDir()
	targetRoot := t.TempDir() // local fallback lands here in test
	dl := t.TempDir()
	file := filepath.Join(dl, "示例电影 (2023).mkv")
	if err := os.WriteFile(file, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(map[string]cloudDrive{DriveP115: mock}, showTMDB())
	task := Task{ID: 1, WatchDir: "/CloudNAS/115open/sylink",
		TargetRoot: targetRoot, StrmRoot: strmRoot, Enabled: true}
	retries := &fakeRetries{}
	torrent := archive.Torrent{Name: "示例电影"}

	res := archiveQBFile(ctx, cfg, retries, []Task{task}, torrent, file)
	if res.Status != archive.StatusFailed || res.FallbackPath == "" {
		t.Fatalf("failed archive = %+v", res)
	}
	if _, err := os.Stat(res.FallbackPath); err != nil {
		t.Fatalf("fallback copy missing: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("qB source must be kept")
	}
	// Within the 1h throttle: no new upload attempt.
	res2 := archiveQBFile(ctx, cfg, retries, []Task{task}, torrent, file)
	if res2.Status != archive.StatusThrottled || mock.uploads != 1 {
		t.Fatalf("throttled = %+v uploads=%d", res2, mock.uploads)
	}
	// After the window, upload succeeds and the fallback is deleted.
	for k, rec := range retries.m {
		rec.LastFailedAt = time.Now().Add(-2 * time.Hour)
		retries.m[k] = rec
	}
	mock.uploadErr = nil
	res3 := archiveQBFile(ctx, cfg, retries, []Task{task}, torrent, file)
	if res3.Status != archive.StatusSuccess {
		t.Fatalf("retry = %+v", res3)
	}
	if _, err := os.Stat(res.FallbackPath); !os.IsNotExist(err) {
		t.Fatal("fallback copy should be deleted after cloud success")
	}
	if len(retries.m) != 0 {
		t.Fatalf("retry ledger not cleared: %v", retries.m)
	}
}

func TestChooseTaskAndMode(t *testing.T) {
	cfg := testConfig(nil, nil)
	tasks := []Task{
		{ID: 1, WatchDir: "/downloads", Enabled: false},
		{ID: 2, WatchDir: "/CloudNAS/115open/sylink", Enabled: true},
	}
	// Disabled tasks never archive, even on a watch-dir match.
	if got := chooseTask(tasks, cfg, "/downloads/x", "/downloads/x/f.mkv"); got.ID != 2 {
		t.Fatalf("prefix choose = %d, want enabled fallback 2", got.ID)
	}
	if got := chooseTask([]Task{{ID: 9, WatchDir: "/downloads", Enabled: false}},
		cfg, "/downloads/x", "/downloads/x/f.mkv"); got != nil {
		t.Fatalf("all-disabled choose = %+v, want nil", got)
	}
	if got := chooseTask(tasks, cfg, "/elsewhere", "/elsewhere/f.mkv"); got.ID != 2 {
		t.Fatalf("enabled choose = %d", got.ID)
	}
	// Explicit qb_archive_task_id naming a non-115 task is
	// refused (qB archives cloud-first to 115 only).
	cfg.qbTaskID = 1
	if got := chooseTask(tasks, cfg, "/elsewhere", "/elsewhere/f.mkv"); got.ID != 2 {
		t.Fatalf("explicit non-115 choose = %d, want fallback 2", got.ID)
	}
	cfg.qbTaskID = 2
	if got := chooseTask(tasks, cfg, "/downloads/x", "/downloads/x/f.mkv"); got.ID != 2 {
		t.Fatalf("explicit 115 choose = %d", got.ID)
	}
	if kind, prefix := cfg.mode(tasks[1]); kind != DriveP115 || prefix != "/CloudNAS/115open" {
		t.Fatalf("mode = %s %s", kind, prefix)
	}
	gy := Task{WatchDir: "/media/光鸭云盘/来自：分享"}
	if kind, prefix := cfg.mode(gy); kind != DriveGuangya || prefix != "/media/光鸭云盘" {
		t.Fatalf("gy mode = %s %s", kind, prefix)
	}
	if got := cfg.apiPath(DriveGuangya, "/media/光鸭云盘",
		"/media/光鸭云盘/电影/x.mkv"); got != "media/电影/x.mkv" {
		t.Fatalf("gy apiPath = %q", got)
	}
	if got := cfg.apiPath(DriveP115, "/media/115open",
		"/media/115open/媒体/电影/x.mkv"); got != "媒体/电影/x.mkv" {
		t.Fatalf("115 apiPath dedupe = %q", got)
	}
}

// --- PG wiring --------------------------------------------------------

func TestPollSourcesFromPG(t *testing.T) {
	dsn := testdb.DSN(t)
	ctx := context.Background()
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO archive_tasks(name,drive,watch_dir,target_root,enabled,dry_run)
		 VALUES('启用任务','p115','/CloudNAS/115open/sylink','/CloudNAS/115open/媒体',true,true)`,
		`INSERT INTO archive_tasks(name,drive,watch_dir,target_root,enabled)
		 VALUES('禁用任务','local','/downloads','/media',false)`,
	} {
		if _, err := st.Pool().Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sources := PollSources(ctx, st, settings)
	if len(sources) != 1 || !strings.Contains(sources[0].Name, "启用任务") {
		t.Fatalf("sources = %+v", sources)
	}
	// qB archiver with tasks present but file unmatched (no TMDB
	// key): failed/unmatched result, never a panic or fake success.
	archiver := QBArchiver(ctx, st, settings)
	file := filepath.Join(t.TempDir(), "示例电影.mkv")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := archiver(ctx, archive.Torrent{Name: "示例电影"}, file)
	if err != nil || res.Status == archive.StatusSuccess {
		t.Fatalf("qb no-key = %+v err=%v", res, err)
	}
}

// Landing validation is fail-closed: a failed/empty library-root
// load refuses plans instead of disabling validation.
func TestPlanCoveredFailClosed(t *testing.T) {
	plan := archive.Plan{StrmPath: "/vol1/media/剧集/某剧/某剧 S01E01.strm"}
	// No pool (unit tests): validation off.
	if !(&config{}).planCoveredByRoot(plan) {
		t.Fatal("no-pool config must keep validation off")
	}
	// Root load failed: refuse.
	if (&config{rootsLoaded: true, rootsErr: true}).planCoveredByRoot(plan) {
		t.Fatal("rootsErr must refuse landing plans")
	}
	// Roots loaded, plan inside: covered; outside: refused.
	c := &config{rootsLoaded: true, libraryRoots: []string{"/vol1/media/剧集"}}
	if !c.planCoveredByRoot(plan) {
		t.Fatal("plan under root refused")
	}
	outside := archive.Plan{StrmPath: "/vol1/elsewhere/x.strm"}
	if c.planCoveredByRoot(outside) {
		t.Fatal("plan outside roots covered")
	}
	// Nothing lands: covered even when roots failed.
	if !(&config{rootsErr: true}).planCoveredByRoot(archive.Plan{}) {
		t.Fatal("empty plan must be covered")
	}
}
