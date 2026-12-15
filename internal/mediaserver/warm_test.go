package mediaserver_test

// Scan-time Guangya path-cache warming: after a scan, Guangya
// STRM paths are batch-resolved at batch priority into the
// persistent guangya_path_cache (one representative per parent
// directory; siblings ride along), so first play hits the cache
// instead of cold-walking huge roots. Failures never fail the
// scan, cached paths are skipped on re-scan (idempotent), the
// scan_warm_guangya_cache switch gates it, and warming never
// fetches a signed direct URL.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/playback"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

// mockGuangya serves get_file_list for a fixed tree and counts
// requests per parent id; any download-url fetch is counted
// separately (warming must never make one).
type mockGuangya struct {
	mu        sync.Mutex
	listCalls map[string]int
	urlCalls  int
	tree      map[string][]map[string]any
}

func gyEntry(id, name string, isDir bool) map[string]any {
	resType := 1
	if isDir {
		resType = 2
	}
	return map[string]any{"fileId": id, "fileName": name,
		"resType": resType, "fileSize": 1024}
}

func newMockGuangya() *mockGuangya {
	return &mockGuangya{
		listCalls: map[string]int{},
		tree: map[string][]map[string]any{
			"":        {gyEntry("d-media", "media", true)},
			"d-media": {gyEntry("d-tv", "剧集", true), gyEntry("d-movie", "电影", true)},
			"d-tv":    {gyEntry("d-show", "金关", true)},
			"d-show":  {gyEntry("d-s1", "Season 1", true)},
			"d-s1":    {gyEntry("f-ep1", "S01E01.mkv", false), gyEntry("f-ep2", "S01E02.mkv", false)},
			"d-movie": {gyEntry("d-good", "远程片", true), gyEntry("d-bad", "坏片", true)},
			"d-good":  {gyEntry("f-movie", "远程片.mkv", false)},
			"d-bad":   {}, // file gone: representative resolve = not found
		},
	}
}

func (m *mockGuangya) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			parent, _ := req["parentId"].(string)
			m.mu.Lock()
			m.listCalls[parent]++
			entries := m.tree[parent]
			m.mu.Unlock()
			list := make([]map[string]any, 0, len(entries))
			list = append(list, entries...)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"total": len(list), "list": list},
			})
		case "/nd.bizuserres.s/v1/get_res_download_url":
			m.mu.Lock()
			m.urlCalls++
			m.mu.Unlock()
			fmt.Fprint(w, `{"code":0,"data":{"signedURL":"https://cdn.example/x.mkv","urlDuration":3600}}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{}`)
		}
	})
}

func (m *mockGuangya) totalListCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.listCalls {
		n += c
	}
	return n
}

func TestScanWarmsGuangyaPathCache(t *testing.T) {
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
	if err := settings.SetSecret(ctx, playback.KeyGuangyaAccessToken, "fake-access"); err != nil {
		t.Fatal(err)
	}
	mock := newMockGuangya()
	mockSrv := httptest.NewServer(mock.handler())
	t.Cleanup(mockSrv.Close)

	svc := mediaserver.New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetPlaybackResolver(playback.NewWithOptions(playback.Options{
		Settings: settings,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Pool:     st.Pool(), // persistent guangya_path_cache in real PG
		GuangyaConfig: &drives.GuangyaConfig{
			Config: drives.Config{
				BaseURL: mockSrv.URL, MinInterval: -1, PlaybackInterval: -1,
				RetryBackoffs: []time.Duration{},
			},
			DeviceID: "fakedevice", SMID: "fakesmid",
		},
	}))

	root := filepath.Join(dir, "tv")
	writeFile(t, filepath.Join(root, "金关 (2026)", "Season 1", "金关 S01E01.strm"),
		"/media/光鸭云盘/剧集/金关/Season 1/S01E01.mkv\n")
	writeFile(t, filepath.Join(root, "金关 (2026)", "Season 1", "金关 S01E02.strm"),
		"/media/光鸭云盘/剧集/金关/Season 1/S01E02.mkv\n")
	writeFile(t, filepath.Join(root, "远程片 (2024).strm"),
		"/media/光鸭云盘/电影/远程片/远程片.mkv\n")
	writeFile(t, filepath.Join(root, "坏片 (2024).strm"),
		"/media/光鸭云盘/电影/坏片/坏片.mkv\n")
	writeFile(t, filepath.Join(root, "115片 (2024).strm"),
		"/CloudNAS/115open/媒体/电影/115片/115片.mkv\n")

	lib, err := svc.CreateLibrary(ctx, "剧集", mediaserver.LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddRoot(ctx, lib.ID, root); err != nil {
		t.Fatal(err)
	}
	runs, err := svc.ScanLibrary(ctx, lib.ID, mediaserver.ScanOptions{})
	if err != nil || len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("scan (bad Guangya path must not fail it): runs=%+v err=%v", runs, err)
	}
	svc.WaitScanWarm()

	// Persistent cache: representatives, siblings (S01E02 was
	// never resolved directly) and ancestor dirs are warmed;
	// the missing file is not.
	cached := map[string]string{}
	rows, err := st.Pool().Query(ctx,
		`SELECT path, file_id FROM guangya_path_cache WHERE expires_at > now()`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var path, id string
		if err := rows.Scan(&path, &id); err != nil {
			t.Fatal(err)
		}
		cached[path] = id
	}
	rows.Close()
	for path, want := range map[string]string{
		"media":    "d-media",
		"media/剧集": "d-tv",
		"media/剧集/金关/Season 1/S01E01.mkv": "f-ep1",
		"media/剧集/金关/Season 1/S01E02.mkv": "f-ep2", // sibling warming
		"media/电影/远程片/远程片.mkv":            "f-movie",
		"media/电影/坏片":                     "d-bad", // dir sibling persisted
	} {
		if cached[path] != want {
			t.Errorf("cache[%q] = %q, want %q (all: %v)", path, cached[path], want, cached)
		}
	}
	if _, ok := cached["media/电影/坏片/坏片.mkv"]; ok {
		t.Errorf("missing file must not be cached: %v", cached)
	}
	mock.mu.Lock()
	urlCalls := mock.urlCalls
	mock.mu.Unlock()
	if urlCalls != 0 {
		t.Fatalf("warming fetched %d signed URLs, want 0", urlCalls)
	}
	firstListCalls := mock.totalListCalls()
	if firstListCalls == 0 {
		t.Fatal("warming made no list requests")
	}

	// Idempotent re-scan: every good representative is cached and
	// skipped; only the known-bad directory is retried once.
	if runs, err := svc.ScanLibrary(ctx, lib.ID, mediaserver.ScanOptions{}); err != nil ||
		runs[0].Status != "done" {
		t.Fatalf("rescan: runs=%+v err=%v", runs, err)
	}
	svc.WaitScanWarm()
	if got := mock.totalListCalls(); got != firstListCalls+1 {
		t.Fatalf("rescan list calls = %d, want %d (only bad dir retried)",
			got, firstListCalls+1)
	}
	mock.mu.Lock()
	badCalls := mock.listCalls["d-bad"]
	mock.mu.Unlock()
	if badCalls != 2 {
		t.Fatalf("d-bad list calls = %d, want 2 (one per scan)", badCalls)
	}

	// Switch off: even with an empty cache, a scan warms nothing.
	if err := settings.Set(ctx, playback.KeyScanWarmGuangya, "0"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx, `DELETE FROM guangya_path_cache`); err != nil {
		t.Fatal(err)
	}
	before := mock.totalListCalls()
	if runs, err := svc.ScanLibrary(ctx, lib.ID, mediaserver.ScanOptions{}); err != nil ||
		runs[0].Status != "done" {
		t.Fatalf("switch-off scan: runs=%+v err=%v", runs, err)
	}
	svc.WaitScanWarm()
	if got := mock.totalListCalls(); got != before {
		t.Fatalf("switch off but list calls %d -> %d", before, got)
	}
	var n int
	if err := st.Pool().QueryRow(ctx,
		`SELECT COUNT(*) FROM guangya_path_cache`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("switch off but cache has %d rows", n)
	}
}
