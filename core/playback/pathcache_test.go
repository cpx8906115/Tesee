package playback

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/testdb"
)

func TestPGPathCacheRoundTrip(t *testing.T) {
	dsn := testdb.DSN(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	cache := newPGPathCache(pool, nil)
	now := time.Now()
	entries := []drives.CachedPath{
		{Path: "media/电影/A/a.mkv", ExpiresAt: now.Add(time.Hour),
			Entry: drives.Entry{ID: "f-a", Name: "a.mkv", Size: 10}},
		{Path: "media/电影", ExpiresAt: now.Add(time.Hour),
			Entry: drives.Entry{ID: "d-movie", Name: "电影", IsDir: true}},
		{Path: "media/old.mkv", ExpiresAt: now.Add(-time.Hour),
			Entry: drives.Entry{ID: "f-old", Name: "old.mkv"}},
	}
	if err := cache.PutPaths(ctx, entries); err != nil {
		t.Fatal(err)
	}
	got, err := cache.GetPaths(ctx, "guangya", []string{"media/电影/A/a.mkv", "media/电影", "media/old.mkv", "media/none"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["media/电影/A/a.mkv"].Entry.ID != "f-a" ||
		!got["media/电影"].Entry.IsDir {
		t.Fatalf("get = %+v (expired row must be filtered)", got)
	}
	// Upsert overwrites.
	entries[0].Entry.ID = "f-a2"
	if err := cache.PutPaths(ctx, entries[:1]); err != nil {
		t.Fatal(err)
	}
	got, _ = cache.GetPaths(ctx, "guangya", []string{"media/电影/A/a.mkv"})
	if got["media/电影/A/a.mkv"].Entry.ID != "f-a2" {
		t.Fatalf("upsert = %+v", got)
	}
	if err := cache.DeletePaths(ctx, "guangya", []string{"media/电影/A/a.mkv"}); err != nil {
		t.Fatal(err)
	}
	got, _ = cache.GetPaths(ctx, "guangya", []string{"media/电影/A/a.mkv"})
	if len(got) != 0 {
		t.Fatalf("after delete = %+v", got)
	}
}

// fakePathCache records invalidations for the self-heal test.
type fakePathCache struct {
	mu   sync.Mutex
	rows map[string]drives.CachedPath
}

func (f *fakePathCache) GetPaths(_ context.Context, drive string, paths []string) (map[string]drives.CachedPath, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]drives.CachedPath{}
	for _, p := range paths {
		if row, ok := f.rows[drive+"|"+p]; ok {
			out[p] = row
		}
	}
	return out, nil
}

func (f *fakePathCache) PutPaths(_ context.Context, entries []drives.CachedPath) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range entries {
		drive := e.Drive
		if drive == "" {
			drive = "guangya"
		}
		f.rows[drive+"|"+e.Path] = e
	}
	return nil
}

func (f *fakePathCache) DeletePaths(_ context.Context, drive string, paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range paths {
		delete(f.rows, drive+"|"+p)
	}
	return nil
}

// A stale persistent file_id fails DirectURL as invalid; the
// adapter must invalidate, re-resolve to the replacement file,
// and retry the fetch once (Tesee self-heal口径).
func TestGuangyaAdapterSelfHeal(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"total":1,"list":[
				{"fileId":"new1","fileName":"movie.mkv","resType":1,"fileSize":10}]}}`)
		case "/nd.bizuserres.s/v1/get_res_download_url":
			if req["fileId"] == "old1" {
				_, _ = io.WriteString(w, `{"code":1234,"msg":"文件不存在"}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"signedURL":"https://cdn.example/new1.mkv","urlDuration":3600}}`)
		default:
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer mock.Close()

	store := &fakePathCache{rows: map[string]drives.CachedPath{
		"guangya|movie.mkv": {Drive: "guangya", Path: "movie.mkv", ExpiresAt: time.Now().Add(time.Hour),
			Entry: drives.Entry{ID: "old1", Name: "movie.mkv"}},
	}}
	adapter := guangyaAdapter{client: drives.NewGuangya(drives.GuangyaConfig{
		Config: drives.Config{
			BaseURL: mock.URL, MinInterval: -1, PlaybackInterval: -1,
			RetryBackoffs: []time.Duration{},
		},
		AccessToken: "fake-access", DeviceID: "fakedevice", SMID: "fakesmid",
		PathCache: store,
	})}
	direct, err := adapter.ResolveURL(context.Background(), "movie.mkv", "", false)
	if err != nil || direct.URL != "https://cdn.example/new1.mkv" {
		t.Fatalf("self-heal = %+v, %v", direct, err)
	}
	store.mu.Lock()
	row := store.rows["guangya|movie.mkv"]
	store.mu.Unlock()
	if row.Entry.ID != "new1" {
		t.Fatalf("persistent cache after heal = %+v, want new1", row)
	}
}

// Drive isolation + direct-link fields + legacy table migration:
// a pre-drive guangya_path_cache (path PK, no pickcode columns)
// upgrades in place, old rows read back as guangya, and the same
// path under 115/123 coexists with its pickcode/etag intact.
func TestPGPathCacheDriveIsolationAndLegacyMigration(t *testing.T) {
	dsn := testdb.DSN(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Legacy schema exactly as shipped before drive scoping.
	if _, err := pool.Exec(ctx, `
CREATE TABLE guangya_path_cache (
    path TEXT PRIMARY KEY, file_id TEXT NOT NULL,
    name TEXT NOT NULL DEFAULT '', size BIGINT NOT NULL DEFAULT 0,
    is_dir BOOLEAN NOT NULL DEFAULT FALSE,
    expires_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now());
INSERT INTO guangya_path_cache(path,file_id,name,size,is_dir,expires_at)
VALUES ('电影/a.mkv','gy-1','a.mkv',10,FALSE,now()+interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	cache := newPGPathCache(pool, nil)
	now := time.Now()
	err = cache.PutPaths(ctx, []drives.CachedPath{
		{Drive: "115", Path: "电影/a.mkv", ExpiresAt: now.Add(time.Hour),
			Entry: drives.Entry{ID: "115-1", Name: "a.mkv", Size: 10, Pickcode: "pick-1"}},
		{Drive: "123", Path: "电影/a.mkv", ExpiresAt: now.Add(time.Hour),
			Entry: drives.Entry{ID: "123-1", Name: "a.mkv", Size: 10, Etag: "etag-1", S3KeyFlag: "flag-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gy, _ := cache.GetPaths(ctx, "guangya", []string{"电影/a.mkv"})
	if gy["电影/a.mkv"].Entry.ID != "gy-1" {
		t.Fatalf("legacy guangya row = %+v", gy)
	}
	p115, _ := cache.GetPaths(ctx, "115", []string{"电影/a.mkv"})
	if p115["电影/a.mkv"].Entry.Pickcode != "pick-1" || p115["电影/a.mkv"].Entry.ID != "115-1" {
		t.Fatalf("115 row = %+v", p115)
	}
	p123, _ := cache.GetPaths(ctx, "123", []string{"电影/a.mkv"})
	if p123["电影/a.mkv"].Entry.Etag != "etag-1" || p123["电影/a.mkv"].Entry.S3KeyFlag != "flag-1" {
		t.Fatalf("123 row = %+v", p123)
	}
	// Delete is drive-scoped.
	if err := cache.DeletePaths(ctx, "115", []string{"电影/a.mkv"}); err != nil {
		t.Fatal(err)
	}
	p115, _ = cache.GetPaths(ctx, "115", []string{"电影/a.mkv"})
	gy, _ = cache.GetPaths(ctx, "guangya", []string{"电影/a.mkv"})
	if len(p115) != 0 || len(gy) != 1 {
		t.Fatalf("scoped delete: 115=%+v guangya=%+v", p115, gy)
	}
}

// Regression: settings-backed 115/光鸭 clients built by the
// Resolver must carry the persistent path cache, so a restart's
// first play does not re-walk cloud directories.
func TestResolverInjectsPersistentPathCache(t *testing.T) {
	store := &fakePathCache{rows: map[string]drives.CachedPath{}}
	settings := &fakeSettings{kv: map[string]string{
		KeyP115Cookie:         "UID=1_x; CID=y; SEID=z",
		KeyGuangyaAccessToken: "fake-access",
	}}
	r := NewWithOptions(Options{Settings: settings, PathCache: store})
	ctx := context.Background()
	d115, err := r.drive(ctx, Drive115)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := d115.(p115Adapter); !ok || !a.client.PathCacheEnabled() {
		t.Fatalf("115 client missing persistent path cache: %T", d115)
	}
	dgy, err := r.drive(ctx, DriveGuangya)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := dgy.(guangyaAdapter); !ok || !a.client.PathCacheEnabled() {
		t.Fatalf("guangya client missing persistent path cache: %T", dgy)
	}
	if NewPathCacheStore(nil, nil) != nil {
		t.Fatal("nil pool must yield nil store")
	}
}

// CacheEntries/ClearCache back the admin cache page.
func TestResolverCacheEntriesAndClear(t *testing.T) {
	now := time.Now()
	r := NewWithOptions(Options{Now: func() time.Time { return now }})
	r.cache["115|a.mkv|x"] = cacheEntry{url: "https://cdn/a", expiresAt: now.Add(time.Hour)}
	r.cache["guangya|b.mkv|"] = cacheEntry{url: "https://cdn/b", expiresAt: now.Add(2 * time.Hour), prefetched: true}
	r.cache["115|old.mkv|x"] = cacheEntry{url: "https://cdn/old", expiresAt: now.Add(-time.Minute)}
	if r.CacheLen() != 2 {
		t.Fatalf("CacheLen = %d, want 2", r.CacheLen())
	}
	entries := r.CacheEntries()
	if len(entries) != 2 || !entries[0].Prefetched {
		t.Fatalf("entries = %+v", entries)
	}
	if n := r.ClearCache(); n != 2 || r.CacheLen() != 0 {
		t.Fatalf("ClearCache = %d, len after = %d", n, r.CacheLen())
	}
}
