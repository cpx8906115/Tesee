package mediaweb

// Backend A-group audit fixes (2026-12-20): audio/video
// progress, collection path redaction, guest guards,
// guest read-only writes, actor/album/audiobook search,
// home audio shelves, 404s and empty-shelf JSON. Pure tests
// run anywhere; the HTTP tests need PostgreSQL (testdb skips
// without TESEA_TEST_DATABASE_URL, `make test-pg` provides it).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestProgressPlayableTypes(t *testing.T) {
	for _, typ := range []string{
		mediaserver.ItemMovie, mediaserver.ItemEpisode,
		mediaserver.ItemVideo, mediaserver.ItemAudio,
	} {
		it := mediaserver.Item{Type: typ}
		if !it.Playable() {
			t.Errorf("%s must accept progress reports", typ)
		}
	}
	for _, typ := range []string{
		mediaserver.ItemSeries, mediaserver.ItemSeason,
		mediaserver.ItemAlbum, mediaserver.ItemAudiobook,
		mediaserver.ItemFolder,
	} {
		it := mediaserver.Item{Type: typ}
		if it.Playable() {
			t.Errorf("%s must reject progress reports", typ)
		}
	}
}

func TestRedactCollectionItems(t *testing.T) {
	mk := func() []mediaserver.Item {
		return []mediaserver.Item{{
			Path:       "/nas/movies/星际漫游.mkv",
			SourcePath: "/cloud/secret/星际漫游.mkv",
		}}
	}
	for _, u := range []*store.User{
		nil,
		{Username: "guest"},
		{Username: "someone"},
	} {
		items := mk()
		redactCollectionItems(items, u)
		if items[0].Path != "星际漫游.mkv" || items[0].SourcePath != "" {
			t.Errorf("user %+v: got path=%q source=%q", u, items[0].Path, items[0].SourcePath)
		}
	}
	items := mk()
	redactCollectionItems(items, &store.User{Username: "admin", IsAdmin: true})
	if items[0].Path != "/nas/movies/星际漫游.mkv" || items[0].SourcePath == "" {
		t.Errorf("admin must keep detail paths, got %+v", items[0])
	}
}

func TestNonNilItemsJSON(t *testing.T) {
	b, err := json.Marshal(map[string]any{"shelf": nonNilItems(nil)})
	if err != nil || string(b) != `{"shelf":[]}` {
		t.Fatalf("empty shelf JSON = %s, %v", b, err)
	}
}

func TestSearchTypesCoverAudio(t *testing.T) {
	for _, want := range []string{
		mediaserver.ItemAlbum, mediaserver.ItemAudiobook, mediaserver.ItemAudio,
	} {
		found := false
		for _, typ := range searchTypes {
			found = found || typ == want
		}
		if !found {
			t.Errorf("searchTypes missing %s", want)
		}
	}
}

// --- DB-backed HTTP fixture ---

type auditFixture struct {
	handler   http.Handler
	store     *store.Store
	settings  *store.Settings
	adminTok  string
	userTok   string
	guestTok  string
	movieID   int64
	albumID   int64
	bookID    int64
	trackID   int64
	videoID   int64
	collectID int64
}

func newAuditFixture(t *testing.T) *auditFixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	// The pinyin index is a package-level cache; a previous
	// test's database must not leak ids into this one.
	pinyinMu.Lock()
	pinyinIndex, pinyinAt = nil, time.Time{}
	pinyinMu.Unlock()

	hash, err := auth.HashPassword("password-123")
	if err != nil {
		t.Fatal(err)
	}
	mkUser := func(name string, admin bool) string {
		u, err := st.CreateUserWithRole(ctx, name, hash, admin)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	f := &auditFixture{store: st, settings: settings}
	f.adminTok = mkUser("admin", true)
	f.userTok = mkUser("someone", false)
	f.guestTok = mkUser("guest", false)
	if err := settings.Set(ctx, "guest_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "guest_username", "guest"); err != nil {
		t.Fatal(err)
	}

	pool := st.Pool()
	var libID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO libraries(name,type) VALUES('库','mixed') RETURNING id`).
		Scan(&libID); err != nil {
		t.Fatal(err)
	}
	insert := func(typ, name, path, source string, parent int64) int64 {
		var id int64
		var parentArg any
		if parent > 0 {
			parentArg = parent
		}
		err := pool.QueryRow(ctx, `
INSERT INTO items(library_id,parent_id,type,name,path,source_path,runtime_ticks)
VALUES($1,$2,$3,$4,$5,$6,36000000000) RETURNING id`,
			libID, parentArg, typ, name, path, source).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.movieID = insert("movie", "星际漫游", "/nas/movies/星际漫游.mkv", "/cloud/secret/星际漫游.mkv", 0)
	f.albumID = insert("album", "蓝色专辑", "/nas/music/蓝色专辑", "", 0)
	f.trackID = insert("audio", "第一首", "/nas/music/蓝色专辑/第一首.flac", "", f.albumID)
	f.bookID = insert("audiobook", "夜航有声书", "/nas/books/夜航有声书", "", 0)
	insert("audio", "第一章", "/nas/books/夜航有声书/第一章.mp3", "", f.bookID)
	f.videoID = insert("video", "家庭录像", "/nas/videos/家庭录像.mp4", "", 0)

	var personID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO people(name) VALUES('张演员') RETURNING id`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO item_people(item_id,person_id,role,kind) VALUES($1,$2,'主角','Actor')`,
		f.movieID, personID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO collections(name,source) VALUES('漫游合集','manual') RETURNING id`).
		Scan(&f.collectID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO collection_items(collection_id,item_id) VALUES($1,$2)`,
		f.collectID, f.movieID); err != nil {
		t.Fatal(err)
	}

	f.handler = WebHandler(Deps{
		Version: "test", Store: st, Settings: settings,
		Auth: auth.New(st, false), Media: mediaserver.New(st, settings, slog.Default()),
		Log: slog.Default(),
	})
	return f
}

func (f *auditFixture) do(t *testing.T, method, path, token, body string) (int, []byte) {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("X-Tesea-Request", "1")
	if token != "" {
		req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: token})
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func homeShelfIDs(t *testing.T, body []byte, key string) []int64 {
	t.Helper()
	var home map[string]json.RawMessage
	if err := json.Unmarshal(body, &home); err != nil {
		t.Fatalf("home JSON: %v (%s)", err, body)
	}
	raw, ok := home[key]
	if !ok {
		t.Fatalf("home missing %q shelf: %s", key, body)
	}
	if string(raw) == "null" {
		t.Fatalf("home shelf %q is null, want []", key)
	}
	var items []struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("home shelf %q: %v", key, err)
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

func containsID(ids []int64, want int64) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func TestAuditProgressAudioVideoAndHomeShelves(t *testing.T) {
	f := newAuditFixture(t)

	// Empty shelves are [], not null (guest has no state).
	code, body := f.do(t, "GET", "/api/home", f.guestTok, "")
	if code != 200 {
		t.Fatalf("home = %d (%s)", code, body)
	}
	if ids := homeShelfIDs(t, body, "resume"); len(ids) != 0 {
		t.Fatalf("guest resume = %v, want empty", ids)
	}
	// B组 home slimming: no favorites shelves in the payload
	// (the favorites page reads GET /api/favorites instead).
	var homeKeys map[string]json.RawMessage
	if err := json.Unmarshal(body, &homeKeys); err != nil {
		t.Fatalf("home JSON: %v", err)
	}
	for _, key := range []string{"favorites", "audio_favorites"} {
		if _, ok := homeKeys[key]; ok {
			t.Fatalf("home still carries %q shelf: %s", key, body)
		}
	}
	// 8320 home is film/TV only: no audio on any shelf.
	if ids := homeShelfIDs(t, body, "recent_audio"); len(ids) != 0 {
		t.Fatalf("recent_audio = %v, want empty", ids)
	}
	if ids := homeShelfIDs(t, body, "recent"); containsID(ids, f.albumID) || containsID(ids, f.bookID) {
		t.Fatalf("recent = %v, want no audio", ids)
	}

	// Audio + video progress reports are accepted (were 400);
	// the album parent is not playable.
	for _, id := range []int64{f.trackID, f.videoID} {
		code, body = f.do(t, "POST",
			fmt.Sprintf("/api/media/items/%d/progress", id), f.userTok,
			`{"position_ticks":100000000,"duration_ticks":36000000000,"event":"pause"}`)
		if code != 200 {
			t.Fatalf("progress item %d = %d (%s)", id, code, body)
		}
	}
	code, _ = f.do(t, "POST",
		fmt.Sprintf("/api/media/items/%d/progress", f.albumID), f.userTok,
		`{"position_ticks":100000000,"event":"pause"}`)
	if code != 400 {
		t.Fatalf("album progress = %d, want 400", code)
	}

	// Favorite the album, then home resume carries video only
	// and the favorites page filters music out (0.10.54:
	// 8320 收藏不显示音乐).
	code, body = f.do(t, "POST",
		fmt.Sprintf("/api/media/items/%d/favorite", f.albumID), f.userTok,
		`{"favorite":true}`)
	if code != 200 {
		t.Fatalf("favorite album = %d (%s)", code, body)
	}
	code, body = f.do(t, "GET", "/api/home", f.userTok, "")
	if code != 200 {
		t.Fatalf("home = %d (%s)", code, body)
	}
	if ids := homeShelfIDs(t, body, "resume"); containsID(ids, f.trackID) || !containsID(ids, f.videoID) {
		t.Fatalf("resume = %v, want video only, no audio", ids)
	}
	code, body = f.do(t, "GET", "/api/favorites", f.userTok, "")
	if code != 200 {
		t.Fatalf("favorites = %d (%s)", code, body)
	}
	var favs struct {
		Items []struct {
			ID int64 `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &favs); err != nil {
		t.Fatalf("favorites JSON: %v (%s)", err, body)
	}
	for _, it := range favs.Items {
		if it.ID == f.albumID {
			t.Fatalf("favorites = %s, album %d must be filtered out", body, f.albumID)
		}
	}
}

func TestAuditGuestGuards(t *testing.T) {
	f := newAuditFixture(t)

	// Guest self-service credential change: 403.
	code, body := f.do(t, "POST", "/api/auth/credentials", f.guestTok,
		`{"current_password":"password-123","new_password":"new-password-1","confirm_password":"new-password-1"}`)
	if code != 403 {
		t.Fatalf("guest credentials = %d (%s), want 403", code, body)
	}
	// Ordinary account passes the guard (wrong current
	// password is the shared handler's 401, not 403).
	code, _ = f.do(t, "POST", "/api/auth/credentials", f.userTok,
		`{"current_password":"wrong-password","new_password":"new-password-1","confirm_password":"new-password-1"}`)
	if code != 401 {
		t.Fatalf("user credentials = %d, want 401 from shared handler", code)
	}

	// Settings management is back on :8320 (FBZ B5), admin
	// only: admin reads/writes succeed, guest/user 403. The
	// guest_enabled write goes through the same guest-disabler
	// reconciliation as :8220 (value "1" keeps the guest).
	if code, body := f.do(t, "GET", "/api/settings", f.adminTok, ""); code != 200 {
		t.Fatalf("GET /api/settings on 8320 = %d (%s), want 200", code, body)
	}
	if code, body := f.do(t, "PUT", "/api/settings/ui_theme",
		f.adminTok, `{"value":"dark"}`); code != 200 {
		t.Fatalf("PUT ui_theme on 8320 = %d (%s), want 200", code, body)
	}
	for _, tok := range []string{f.guestTok, f.userTok} {
		if code, _ := f.do(t, "GET", "/api/settings", tok, ""); code != 403 {
			t.Fatalf("non-admin GET /api/settings = %d, want 403", code)
		}
		if code, _ := f.do(t, "PUT", "/api/settings/guest_enabled",
			tok, `{"value":"0"}`); code != 403 {
			t.Fatalf("non-admin PUT guest_enabled = %d, want 403", code)
		}
	}

	// 访客真只读 (auth.GuestReadOnly): favorite/progress/played
	// writes are 403 for the guest, while browsing still works
	// and ordinary accounts keep writing.
	for _, w := range []struct{ path, body string }{
		{fmt.Sprintf("/api/media/items/%d/favorite", f.movieID), `{"favorite":true}`},
		{fmt.Sprintf("/api/media/items/%d/progress", f.movieID),
			`{"position_ticks":100000000,"event":"pause"}`},
		{fmt.Sprintf("/api/media/items/%d/played", f.movieID), `{"played":true}`},
	} {
		code, body = f.do(t, "POST", w.path, f.guestTok, w.body)
		if code != 403 {
			t.Fatalf("guest POST %s = %d (%s), want 403", w.path, code, body)
		}
	}
	if code, _ := f.do(t, "GET", "/api/home", f.guestTok, ""); code != 200 {
		t.Fatalf("guest home = %d, want 200 (read-only, not locked out)", code)
	}
	if code, body := f.do(t, "POST",
		fmt.Sprintf("/api/media/items/%d/favorite", f.movieID), f.userTok,
		`{"favorite":true}`); code != 200 {
		t.Fatalf("user favorite = %d (%s), want 200", code, body)
	}
}

func TestAuditCollectionRedactionAnd404(t *testing.T) {
	f := newAuditFixture(t)
	path := fmt.Sprintf("/api/collections/%d", f.collectID)

	code, body := f.do(t, "GET", path, f.guestTok, "")
	if code != 200 {
		t.Fatalf("guest collection = %d (%s)", code, body)
	}
	if strings.Contains(string(body), "/nas/") || strings.Contains(string(body), "/cloud/") {
		t.Fatalf("guest collection leaks full paths: %s", body)
	}
	if !strings.Contains(string(body), "星际漫游.mkv") {
		t.Fatalf("guest collection missing file name: %s", body)
	}
	code, body = f.do(t, "GET", path, f.adminTok, "")
	if code != 200 || !strings.Contains(string(body), "/nas/movies/") {
		t.Fatalf("admin collection = %d (%s), want full path kept", code, body)
	}

	for _, p := range []string{
		"/api/media/items/999999/favorite",
		"/api/media/items/999999/played",
	} {
		code, body = f.do(t, "POST", p, f.userTok, `{"favorite":true,"played":true}`)
		if code != 404 {
			t.Fatalf("POST %s = %d (%s), want 404", p, code, body)
		}
	}
}

func TestAuditSearchActorAlbumAudiobook(t *testing.T) {
	f := newAuditFixture(t)
	search := func(q string) []int64 {
		code, body := f.do(t, "GET",
			"/api/search?q="+url.QueryEscape(q), f.userTok, "")
		if code != 200 {
			t.Fatalf("search %q = %d (%s)", q, code, body)
		}
		var res struct {
			Items []struct {
				ID int64 `json:"id"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("search %q JSON: %v", q, err)
		}
		if res.Total != len(res.Items) {
			t.Fatalf("search %q total=%d items=%d", q, res.Total, len(res.Items))
		}
		ids := make([]int64, 0, len(res.Items))
		for _, it := range res.Items {
			ids = append(ids, it.ID)
		}
		return ids
	}
	// Actor name appears in no title: the credited movie must
	// still be found.
	if ids := search("张演员"); !containsID(ids, f.movieID) {
		t.Fatalf("actor search = %v, want movie %d", ids, f.movieID)
	}
	if ids := search("蓝色专辑"); !containsID(ids, f.albumID) {
		t.Fatalf("album search = %v, want album %d", ids, f.albumID)
	}
	if ids := search("夜航有声书"); !containsID(ids, f.bookID) {
		t.Fatalf("audiobook search = %v, want audiobook %d", ids, f.bookID)
	}
}

// Poster quality badges (quality_badges) ride every :8320
// list surface (B组): home shelves, favorites, search and
// collection detail — not just the :8220 item list.
func TestAuditQualityBadgesWatchLists(t *testing.T) {
	f := newAuditFixture(t)
	ctx := context.Background()
	var libID, movieID int64
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT id FROM libraries ORDER BY id LIMIT 1`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,type,name,path,runtime_ticks)
VALUES($1,'movie','徽章片','/nas/movies/徽章片.2024.2160p.HDR.DDP5.1.mkv',36000000000)
RETURNING id`, libID).Scan(&movieID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO collection_items(collection_id,item_id) VALUES($1,$2)`,
		f.collectID, movieID); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(t, "POST",
		fmt.Sprintf("/api/media/items/%d/favorite", movieID), f.userTok,
		`{"favorite":true}`); code != 200 {
		t.Fatalf("favorite badge movie = %d (%s)", code, body)
	}

	badgesOf := func(body []byte, key string) []string {
		t.Helper()
		var wrap map[string]json.RawMessage
		if err := json.Unmarshal(body, &wrap); err != nil {
			t.Fatalf("JSON: %v (%s)", err, body)
		}
		var items []struct {
			ID     int64    `json:"id"`
			Badges []string `json:"quality_badges"`
		}
		if err := json.Unmarshal(wrap[key], &items); err != nil {
			t.Fatalf("%s items: %v (%s)", key, err, body)
		}
		for _, it := range items {
			if it.ID == movieID {
				return it.Badges
			}
		}
		t.Fatalf("movie %d missing from %s: %s", movieID, key, body)
		return nil
	}
	want := []string{"4K", "HDR", "DD+"}
	check := func(surface string, body []byte, key string) {
		t.Helper()
		got := badgesOf(body, key)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s quality_badges = %v, want %v", surface, got, want)
		}
	}

	code, body := f.do(t, "GET", "/api/home", f.userTok, "")
	if code != 200 {
		t.Fatalf("home = %d (%s)", code, body)
	}
	check("home recent", body, "recent")
	code, body = f.do(t, "GET", "/api/favorites", f.userTok, "")
	if code != 200 {
		t.Fatalf("favorites = %d (%s)", code, body)
	}
	check("favorites", body, "items")
	code, body = f.do(t, "GET", "/api/search?q="+url.QueryEscape("徽章片"), f.userTok, "")
	if code != 200 {
		t.Fatalf("search = %d (%s)", code, body)
	}
	check("search", body, "items")
	code, body = f.do(t, "GET", fmt.Sprintf("/api/collections/%d", f.collectID), f.userTok, "")
	if code != 200 {
		t.Fatalf("collection = %d (%s)", code, body)
	}
	check("collection detail", body, "items")
}
