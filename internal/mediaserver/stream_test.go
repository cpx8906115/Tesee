package mediaserver_test

// Batch-6 stream hook: stock cloud STRMs (/CloudNAS/...) resolve to
// signed direct URLs and 302; next episode is prefetched; a failed
// resolution with no local mount is a 502, not a misleading 404.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/playback"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

type mockDrive struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (m *mockDrive) ResolveURL(_ context.Context, cloudPath, ua string, _ bool) (drives.DirectURL, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, cloudPath+"|"+ua)
	if m.err != nil {
		return drives.DirectURL{}, m.err
	}
	return drives.DirectURL{URL: "https://cdn.example.com/" + cloudPath + "?sig=1", TTL: time.Hour}, nil
}

func (m *mockDrive) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestStreamCloudStrmRedirectAndPrefetch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := mediaserver.New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))

	p115 := &mockDrive{}
	svc.SetPlaybackResolver(playback.NewWithOptions(playback.Options{
		Settings: settings,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Drives:   map[string]playback.DriveResolver{playback.Drive115: p115},
	}))

	root := filepath.Join(dir, "tv")
	writeFile(t, filepath.Join(root, "金关 (2026)", "Season 1", "金关 S01E01.strm"),
		"/CloudNAS/115open/媒体/国产剧/金关/S01E01.mkv\n")
	writeFile(t, filepath.Join(root, "金关 (2026)", "Season 1", "金关 S01E02.strm"),
		"/CloudNAS/115open/媒体/国产剧/金关/S01E02.mkv\n")
	lib, err := svc.CreateLibrary(ctx, "国产剧", mediaserver.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddRoot(ctx, lib.ID, root); err != nil {
		t.Fatal(err)
	}
	if runs, err := svc.ScanLibrary(ctx, lib.ID, mediaserver.ScanOptions{}); err != nil || runs[0].Status != "done" {
		t.Fatalf("scan: runs=%+v err=%v", runs, err)
	}
	items, _, err := svc.ListItems(ctx, mediaserver.ItemFilter{
		Types: []string{mediaserver.ItemEpisode}, Limit: 10})
	if err != nil || len(items) != 2 {
		t.Fatalf("episodes: %+v err=%v", items, err)
	}
	var ep1 *mediaserver.Item
	for i := range items {
		if items[i].EpisodeNo == 1 {
			ep1 = &items[i]
		}
	}
	if ep1 == nil || !strings.HasPrefix(ep1.SourcePath, "/CloudNAS/115open/") {
		t.Fatalf("ep1 source: %+v", ep1)
	}

	hash, _ := auth.HashPassword("correct horse")
	if _, err := st.CreateUser(ctx, "admin", hash); err != nil {
		t.Fatal(err)
	}
	emby := httptest.NewServer(svc.EmbyHandler())
	t.Cleanup(emby.Close)
	f := &fixture{svc: svc, store: st, admin: emby}
	f.token = f.authenticate(t)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, _ := http.NewRequest(http.MethodGet,
		emby.URL+"/Videos/"+strconv.FormatInt(ep1.ID, 10)+"/stream.mkv", nil)
	req.Header.Set("X-Emby-Token", f.token)
	req.Header.Set("User-Agent", "SenPlayer/1.0")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("stream status=%d want 302", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	// http.Redirect percent-encodes the Chinese path segments.
	if !strings.HasPrefix(loc, "https://cdn.example.com/") ||
		!strings.HasSuffix(loc, "/S01E01.mkv?sig=1") {
		t.Fatalf("redirect location=%q", loc)
	}

	// Next episode prefetched in background with the client UA.
	deadline := time.Now().Add(3 * time.Second)
	for p115.callCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if p115.callCount() != 2 {
		t.Fatalf("prefetch calls=%d (%v)", p115.callCount(), p115.calls)
	}
	if !strings.Contains(p115.calls[1], "S01E02.mkv|SenPlayer/1.0") {
		t.Fatalf("prefetch call=%q", p115.calls[1])
	}

	// Resolution failure + no local mount => 502 with the drive error.
	p115.mu.Lock()
	p115.err = errors.New("115 登录已失效")
	p115.mu.Unlock()
	svc.PlaybackResolver().Invalidate(ctx, ep1.SourcePath, "SenPlayer/1.0")
	req2, _ := http.NewRequest(http.MethodGet,
		emby.URL+"/Videos/"+strconv.FormatInt(ep1.ID, 10)+"/stream.mkv", nil)
	req2.Header.Set("X-Emby-Token", f.token)
	req2.Header.Set("User-Agent", "SenPlayer/1.0")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "115 登录已失效") {
		t.Fatalf("failed resolve: status=%d body=%s", resp2.StatusCode, body)
	}
}

// Play write amplification: repeated start (Range/session pair) and
// 10s progress ticks must not each write a play_records row.
func TestPlayRecordDedupeAndProgressThrottle(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		f.svc.RecordPlayStart(ctx, f.userID, f.movie.ID, "test")
	}
	for i := 0; i < 5; i++ {
		if err := f.svc.UpdateProgress(ctx, f.userID, f.movie, int64(i+1)*1000, "progress", "test"); err != nil {
			t.Fatal(err)
		}
	}
	// Progress writes throttle to one per interval: the resume
	// point holds the first tick, not the fifth.
	var pos int64
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT position_ticks FROM play_states WHERE user_id=$1 AND item_id=$2`,
		f.userID, f.movie.ID).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 1000 {
		t.Fatalf("position after throttled progress = %d, want 1000", pos)
	}
	// start via UpdateProgress must not double-log; stop always logs
	// and always lands the final position.
	_ = f.svc.UpdateProgress(ctx, f.userID, f.movie, 9000, "start", "test")
	_ = f.svc.UpdateProgress(ctx, f.userID, f.movie, 9000, "stop", "test")
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT position_ticks FROM play_states WHERE user_id=$1 AND item_id=$2`,
		f.userID, f.movie.ID).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 9000 {
		t.Fatalf("position after stop = %d, want 9000", pos)
	}
	counts := map[string]int{}
	rows, err := f.store.Pool().Query(ctx,
		`SELECT event, count(*) FROM play_records WHERE item_id=$1 GROUP BY event`, f.movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ev string
		var n int
		if err := rows.Scan(&ev, &n); err != nil {
			t.Fatal(err)
		}
		counts[ev] = n
	}
	if counts["start"] != 1 || counts["progress"] != 1 || counts["stop"] != 1 {
		t.Fatalf("record counts = %v, want start/progress/stop = 1 each", counts)
	}
	var playCount int
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT play_count FROM play_states WHERE user_id=$1 AND item_id=$2`,
		f.userID, f.movie.ID).Scan(&playCount); err != nil {
		t.Fatal(err)
	}
	if playCount != 1 {
		t.Fatalf("play_count = %d, want 1 (deduped)", playCount)
	}
}
