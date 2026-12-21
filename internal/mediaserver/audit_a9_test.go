package mediaserver

// A9 backend gaps (2026-12-20): library+root creation is
// atomic with duplicate-name 409, async scan failures land in
// scan_runs (missing library is a synchronous 404), and the
// person page reports a real total decoupled from limit.
// DB-backed: they skip without TESEA_TEST_DATABASE_URL
// (`make test-pg` provides a throwaway PostgreSQL).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

type a9Fixture struct {
	svc *Service
	st  *store.Store
	mux *http.ServeMux
}

func newA9Fixture(t *testing.T) *a9Fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.SetPlaybackResolver(nil)
	mux := http.NewServeMux()
	pass := func(h http.Handler) http.Handler { return h }
	svc.RegisterAdmin(mux, pass, pass)
	return &a9Fixture{svc: svc, st: st, mux: mux}
}

func (f *a9Fixture) do(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (f *a9Fixture) libraryCount(t *testing.T, name string) int {
	t.Helper()
	var n int
	if err := f.st.Pool().QueryRow(context.Background(),
		`SELECT COUNT(*) FROM libraries WHERE name=$1`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateLibraryWithRootAtomicAndDuplicate(t *testing.T) {
	f := newA9Fixture(t)
	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "movies")

	lib, err := f.svc.CreateLibraryWithRoot(ctx, "电影", LibraryMovies, rootDir+"/")
	if err != nil {
		t.Fatal(err)
	}
	if len(lib.Roots) != 1 || lib.Roots[0].Path != rootDir {
		t.Fatalf("created library roots = %+v, want cleaned %q", lib.Roots, rootDir)
	}

	// Duplicate name (trimmed comparison): sentinel error, no
	// second row, and the root of the failed attempt is not
	// added anywhere.
	if _, err := f.svc.CreateLibraryWithRoot(ctx, " 电影 ", LibraryMovies,
		filepath.Join(t.TempDir(), "other")); !errors.Is(err, ErrLibraryNameExists) {
		t.Fatalf("duplicate create err = %v, want ErrLibraryNameExists", err)
	}
	if n := f.libraryCount(t, "电影"); n != 1 {
		t.Fatalf("libraries named 电影 = %d, want 1", n)
	}
	var roots int
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT COUNT(*) FROM library_roots`).Scan(&roots); err != nil {
		t.Fatal(err)
	}
	if roots != 1 {
		t.Fatalf("library_roots = %d, want 1 (failed create left a root)", roots)
	}

	// Bad root rolls the library back too (previously the
	// empty library stayed).
	if _, err := f.svc.CreateLibraryWithRoot(ctx, "剧集", LibraryTVShows, "   "); err == nil {
		t.Fatal("whitespace root must fail")
	}
	if n := f.libraryCount(t, "剧集"); n != 0 {
		t.Fatalf("libraries named 剧集 = %d after bad root, want 0", n)
	}
	// Bad type likewise creates nothing.
	if _, err := f.svc.CreateLibraryWithRoot(ctx, "剧集", "bogus", rootDir); err == nil {
		t.Fatal("invalid type must fail")
	}
	if n := f.libraryCount(t, "剧集"); n != 0 {
		t.Fatalf("libraries named 剧集 = %d after bad type, want 0", n)
	}

	// Rename into an existing name is the same hole: blocked.
	tv, err := f.svc.CreateLibrary(ctx, "剧集", LibraryTVShows)
	if err != nil {
		t.Fatal(err)
	}
	movieName := "电影"
	if _, err := f.svc.UpdateLibrary(ctx, tv.ID, &movieName, nil); !errors.Is(err, ErrLibraryNameExists) {
		t.Fatalf("rename to existing err = %v, want ErrLibraryNameExists", err)
	}
	// Re-saving the same name / changing only the type works,
	// even with a legacy duplicate row present (stock DBs may
	// already hold duplicates; there is no unique index).
	if _, err := f.st.Pool().Exec(ctx,
		`INSERT INTO libraries(name,type) VALUES('电影','movies')`); err != nil {
		t.Fatal(err)
	}
	sameName, mixed := "电影", LibraryMixed
	if _, err := f.svc.UpdateLibrary(ctx, lib.ID, &sameName, &mixed); err != nil {
		t.Fatalf("re-save same name with legacy duplicate: %v", err)
	}
	// But creating yet another duplicate is still refused.
	if _, err := f.svc.CreateLibrary(ctx, "电影", LibraryMovies); !errors.Is(err, ErrLibraryNameExists) {
		t.Fatalf("create over legacy duplicate err = %v, want ErrLibraryNameExists", err)
	}
}

func TestLibraryAdminHTTPDuplicate409(t *testing.T) {
	f := newA9Fixture(t)
	rootDir := filepath.Join(t.TempDir(), "movies")

	code, body := f.do(t, "POST", "/api/libraries",
		fmt.Sprintf(`{"name":"电影","type":"movies","root":%q}`, rootDir))
	if code != 201 {
		t.Fatalf("create = %d (%s), want 201", code, body)
	}
	var lib Library
	if err := json.Unmarshal(body, &lib); err != nil || len(lib.Roots) != 1 {
		t.Fatalf("create body = %s, want library with 1 root", body)
	}

	code, body = f.do(t, "POST", "/api/libraries",
		`{"name":"电影","type":"movies"}`)
	if code != 409 || !strings.Contains(string(body), "已存在") {
		t.Fatalf("duplicate create = %d (%s), want 409 已存在", code, body)
	}

	// Bad root: 400 and no half-created library.
	code, body = f.do(t, "POST", "/api/libraries",
		`{"name":"剧集","type":"tvshows","root":"   "}`)
	if code != 400 {
		t.Fatalf("bad root create = %d (%s), want 400", code, body)
	}
	if n := f.libraryCount(t, "剧集"); n != 0 {
		t.Fatalf("libraries named 剧集 = %d after bad root, want 0", n)
	}
}

func (f *a9Fixture) waitScanRun(t *testing.T, libraryID int64, status string) ScanRun {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := f.svc.ListScanRuns(context.Background(), 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range runs {
			if r.LibraryID == libraryID && r.Status == status {
				return r
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no %s scan run for library %d within 10s", status, libraryID)
	return ScanRun{}
}

func TestAsyncScanFeedback(t *testing.T) {
	f := newA9Fixture(t)
	ctx := context.Background()

	// Missing library: synchronous 404, not 202-then-vanish.
	code, body := f.do(t, "POST", "/api/libraries/999999/scan",
		`{"async":true}`)
	if code != 404 {
		t.Fatalf("async scan missing library = %d (%s), want 404", code, body)
	}

	// No enabled roots: 202, then a failed scan_runs row
	// explains why nothing scanned.
	empty, err := f.svc.CreateLibrary(ctx, "空库", LibraryMixed)
	if err != nil {
		t.Fatal(err)
	}
	code, body = f.do(t, "POST",
		fmt.Sprintf("/api/libraries/%d/scan", empty.ID), `{"async":true}`)
	if code != 202 {
		t.Fatalf("async scan empty library = %d (%s), want 202", code, body)
	}
	run := f.waitScanRun(t, empty.ID, "failed")
	if run.RootID != 0 || !strings.Contains(run.Error, "没有启用的根目录") {
		t.Fatalf("empty-library run = %+v, want library-level failed row", run)
	}
	if run.FinishedAt == nil {
		t.Fatalf("failed run has no finished_at: %+v", run)
	}

	// Unreachable root: the per-root failed row carries the
	// error (existing scanRoot path, now asserted end to end
	// through the async handler + scan-runs query).
	broken, err := f.svc.CreateLibraryWithRoot(ctx, "坏根库", LibraryMixed,
		filepath.Join(t.TempDir(), "does-not-exist"))
	if err != nil {
		t.Fatal(err)
	}
	code, body = f.do(t, "POST",
		fmt.Sprintf("/api/libraries/%d/scan", broken.ID), `{"async":true}`)
	if code != 202 {
		t.Fatalf("async scan broken root = %d (%s), want 202", code, body)
	}
	run = f.waitScanRun(t, broken.ID, "failed")
	if run.RootID == 0 || !strings.Contains(run.Error, "不可访问") {
		t.Fatalf("broken-root run = %+v, want per-root failed row", run)
	}

	// The history endpoint surfaces both failures.
	code, body = f.do(t, "GET", "/api/scan-runs", "")
	if code != 200 || !strings.Contains(string(body), `"status":"failed"`) {
		t.Fatalf("scan-runs = %d (%s), want failed rows", code, body)
	}
}

func TestPersonDetailTotal(t *testing.T) {
	f := newA9Fixture(t)
	ctx := context.Background()
	pool := f.st.Pool()

	lib, err := f.svc.CreateLibrary(ctx, "电影", LibraryMovies)
	if err != nil {
		t.Fatal(err)
	}
	var personID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO people(name) VALUES('多产演员') RETURNING id`).
		Scan(&personID); err != nil {
		t.Fatal(err)
	}
	insert := func(typ, name string, missing int) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `
INSERT INTO items(library_id,type,name,path,missing_rounds)
VALUES($1,$2,$3,$4,$5) RETURNING id`,
			lib.ID, typ, name, "/nas/"+name+".mkv", missing).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO item_people(item_id,person_id,role,kind)
			 VALUES($1,$2,'主角','Actor')`, id, personID); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := 0; i < 5; i++ {
		insert("movie", fmt.Sprintf("影片%d", i), 0)
	}
	insert("movie", "已缺失影片", 1) // missing: not counted, no limit slot
	insert("episode", "某一集", 0) // episodes are not person-page works

	// limit caps items, never total.
	_, works, total, err := f.svc.PersonDetail(ctx, personID, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(works) != 2 || total != 5 {
		t.Fatalf("limit=2: works=%d total=%d, want 2/5", len(works), total)
	}
	_, works, total, err = f.svc.PersonDetail(ctx, personID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(works) != 5 || total != 5 {
		t.Fatalf("default limit: works=%d total=%d, want 5/5", len(works), total)
	}

	// HTTP response carries the total field alongside items.
	code, body := f.do(t, "GET",
		fmt.Sprintf("/api/people/%d?limit=2", personID), "")
	if code != 200 {
		t.Fatalf("person page = %d (%s)", code, body)
	}
	var resp struct {
		Items []json.RawMessage `json:"items"`
		Total int               `json:"total"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("person page JSON: %v (%s)", err, body)
	}
	if len(resp.Items) != 2 || resp.Total != 5 {
		t.Fatalf("person page items=%d total=%d, want 2/5", len(resp.Items), resp.Total)
	}

	if _, _, _, err := f.svc.PersonDetail(ctx, 999999, 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing person err = %v, want ErrNotFound", err)
	}
}
