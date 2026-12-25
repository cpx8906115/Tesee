package mediaweb

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// B组 2026-12-25 regression tests: Subsonic empty-list
// endpoints, save-error propagation, per-user state table +
// dual-write, starred-artist time stability/legacy migration,
// real similar artists, favorite_at in album/song DTOs.

func TestSubEmptyListEndpoints(t *testing.T) {
	d, sc := subTestDeps()
	cases := []struct {
		ep, outer, inner string
	}{
		{"getInternetRadioStations", "internetRadioStations", "internetRadioStation"},
		{"getShares", "shares", "share"},
		{"getPodcasts", "podcasts", "channel"},
	}
	for _, c := range cases {
		resp := callExtra(t, d, sc, false, c.ep, "")
		if resp["status"] != "ok" {
			t.Fatalf("%s status = %v, want ok empty list", c.ep, resp)
		}
		outer, _ := resp[c.outer].(map[string]any)
		inner, _ := outer[c.inner].([]any)
		if inner == nil || len(inner) != 0 {
			t.Fatalf("%s shape = %v, want empty %s.%s", c.ep, resp, c.outer, c.inner)
		}
	}
}

type failingSubKV struct{ memSubKV }

func (f *failingSubKV) Set(context.Context, string, string) error {
	return errors.New("disk full")
}

func TestSubSaveErrorPropagates(t *testing.T) {
	d := Deps{subKVOverride: &failingSubKV{memSubKV{kv: map[string]string{}}}}
	sc := &subCtx{user: &store.User{ID: 7, Username: "alice"}, lib: 1}
	for ep, q := range map[string]string{
		"createPlaylist": "name=x&songId=so-1",
		"savePlayQueue":  "id=so-1",
		"setRating":      "id=so-1&rating=5",
		"createBookmark": "id=so-1&position=1",
	} {
		resp := callExtra(t, d, sc, false, ep, q)
		if resp["status"] != "failed" {
			t.Fatalf("%s with failing KV = %v, want failed (no fake success)", ep, resp)
		}
	}
}

func TestParseSubStateKeyAndLock(t *testing.T) {
	for key, wantKind := range map[string]string{
		"subsonic_playlists_56":    "playlists",
		"subsonic_playqueue_56":    "playqueue",
		"subsonic_ratings_56":      "ratings",
		"subsonic_bookmarks_56":    "bookmarks",
		"subsonic_star_artists_56": "star_artists",
	} {
		kind, uid, ok := parseSubStateKey(key)
		if !ok || kind != wantKind || uid != 56 {
			t.Fatalf("parse %q = %q/%d/%v", key, kind, uid, ok)
		}
	}
	for _, key := range []string{
		"subsonic_playlists_", "subsonic_playlists_0",
		"subsonic_playlists_x", "other_56", "subsonic_unknown_56",
	} {
		if _, _, ok := parseSubStateKey(key); ok {
			t.Fatalf("parse %q must fail", key)
		}
	}

	// Same-user lock serializes; a different user is unaffected.
	unlock := lockSubUser(910001)
	acquired := make(chan struct{})
	go func() {
		u := lockSubUser(910001)
		close(acquired)
		u()
	}()
	select {
	case <-acquired:
		t.Fatal("same-user lock did not serialize")
	case <-time.After(50 * time.Millisecond):
	}
	other := lockSubUser(910002)
	other()
	unlock()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("same-user lock never released to waiter")
	}
}

func TestStarredArtistLegacyMigrationStable(t *testing.T) {
	kv := &memSubKV{kv: map[string]string{
		"subsonic_star_artists_7": `["周杰伦","林俊杰"]`,
	}}
	d := Deps{subKVOverride: kv}
	sc := &subCtx{user: &store.User{ID: 7, Username: "alice"}, lib: 1}
	ctx := context.Background()

	first := d.subStarredArtistTimes(ctx, sc)
	if len(first) != 2 || first["周杰伦"] == "" || first["林俊杰"] == "" {
		t.Fatalf("legacy starred times = %v", first)
	}
	// Persisted as a map, so the next read returns the same
	// times instead of a fresh "now" (the old getStarred2 bug).
	var stored map[string]string
	if err := json.Unmarshal([]byte(kv.kv["subsonic_star_artists_7"]), &stored); err != nil {
		t.Fatalf("legacy format not migrated to map: %q (%v)",
			kv.kv["subsonic_star_artists_7"], err)
	}
	second := d.subStarredArtistTimes(ctx, sc)
	if first["周杰伦"] != second["周杰伦"] || first["林俊杰"] != second["林俊杰"] {
		t.Fatalf("starred times unstable: %v -> %v", first, second)
	}

	// Re-starring keeps the original time; unstar removes.
	unlock := lockSubUser(sc.user.ID)
	if err := d.subStarArtist(ctx, sc, "周杰伦", true); err != nil {
		t.Fatal(err)
	}
	unlock()
	if got := d.subStarredArtistTimes(ctx, sc)["周杰伦"]; got != first["周杰伦"] {
		t.Fatalf("re-star refreshed time: %q -> %q", first["周杰伦"], got)
	}
	unlock = lockSubUser(sc.user.ID)
	if err := d.subStarArtist(ctx, sc, "周杰伦", false); err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, ok := d.subStarredArtistTimes(ctx, sc)["周杰伦"]; ok {
		t.Fatal("unstarred artist still present")
	}
}

func TestStarredTimeFallback(t *testing.T) {
	added := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	fav := time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC)
	if got := starredTime(&fav, added); got != "2026-12-25T21:00:00Z" {
		t.Fatalf("starredTime(fav) = %q", got)
	}
	if got := starredTime(nil, added); got != "2026-01-02T03:04:05Z" {
		t.Fatalf("starredTime(nil) = %q, want added_at fallback", got)
	}
	album := subAlbum{ID: 1, Name: "专辑", AddedAt: added,
		Favorite: true, FavoriteAt: &fav}
	if got := album.dto()["starred"]; got != "2026-12-25T21:00:00Z" {
		t.Fatalf("album starred = %v", got)
	}
	song := subSong{ID: 2, Name: "歌手 - 歌", AddedAt: added,
		Favorite: true, FavoriteAt: &fav}
	if got := song.dto()["starred"]; got != "2026-12-25T21:00:00Z" {
		t.Fatalf("song starred = %v", got)
	}
}

// DB-backed: subsonic_state dual-write/fallback, similar
// artists from shared genres, favorite_at through subAlbums /
// subSongs.
func TestSubStateTableAndSimilarArtistsDB(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	user, err := st.CreateUserWithRole(ctx, "alice", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	var libID int64
	if err := st.Pool().QueryRow(ctx,
		`INSERT INTO libraries(name,type) VALUES('音乐','music') RETURNING id`).
		Scan(&libID); err != nil {
		t.Fatal(err)
	}
	d := Deps{Store: st, Settings: settings, Log: slog.Default()}
	sc := &subCtx{user: user, lib: libID}
	kv := d.subKV()
	if _, isTable := kv.(subStateKV); !isTable {
		t.Fatalf("subKV = %T, want table-backed subStateKV", kv)
	}

	// Set lands in the table AND dual-writes the settings
	// rollback copy.
	key := subUserKey("subsonic_playlists_", user.ID)
	if err := kv.Set(ctx, key, `[{"id":"pl-1","name":"单"}]`); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := st.Pool().QueryRow(ctx,
		`SELECT payload::text FROM subsonic_state WHERE user_id=$1 AND kind='playlists'`,
		user.ID).Scan(&payload); err != nil || !strings.Contains(payload, "pl-1") {
		t.Fatalf("subsonic_state payload = %q err %v", payload, err)
	}
	if got, err := settings.Get(ctx, key, ""); err != nil ||
		!strings.Contains(got, "pl-1") {
		t.Fatalf("settings dual-write = %q err %v", got, err)
	}
	if got, err := kv.Get(ctx, key, "[]"); err != nil ||
		!strings.Contains(got, "pl-1") {
		t.Fatalf("table Get = %q err %v", got, err)
	}

	// No table row: legacy settings blob is read (rolled-back
	// binary wrote it), next Set promotes it into the table.
	legacyKey := subUserKey("subsonic_ratings_", user.ID)
	if err := settings.Set(ctx, legacyKey, `{"so-9":4}`); err != nil {
		t.Fatal(err)
	}
	if got, err := kv.Get(ctx, legacyKey, "{}"); err != nil ||
		!strings.Contains(got, "so-9") {
		t.Fatalf("legacy fallback Get = %q err %v", got, err)
	}

	// Unknown keys pass through to settings unchanged.
	if err := kv.Set(ctx, "some_other_key", "v1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := settings.Get(ctx, "some_other_key", ""); got != "v1" {
		t.Fatalf("unknown key not in settings: %q", got)
	}

	// Concurrent playlist creates for one user must not lose
	// each other's entries (per-user lock around
	// load-modify-save).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := callExtra(t, d, sc, false, "createPlaylist",
				"name=pl"+string(rune('a'+i)))
			if resp["status"] != "ok" {
				t.Errorf("concurrent createPlaylist = %v", resp)
			}
		}(i)
	}
	wg.Wait()
	if pls := loadPlaylists(ctx, kv, user.ID); len(pls) != 9 {
		t.Fatalf("playlists after concurrent creates = %d, want 9 (1 seeded + 8)", len(pls))
	}

	// Similar artists: shared album genre, pseudo-artists and
	// unrelated genres excluded, self excluded.
	insertAlbum := func(name string, year int, genres string) int64 {
		t.Helper()
		var id int64
		if err := st.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,type,name,path,year,genres)
VALUES($1,'album',$2,$3,$4,$5::jsonb) RETURNING id`,
			libID, name, "/music/"+name, year, genres).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	insertTrack := func(albumID int64, name string, year int) int64 {
		t.Helper()
		var id int64
		if err := st.Pool().QueryRow(ctx, `
INSERT INTO items(library_id,parent_id,type,name,path,year)
VALUES($1,$2,'audio',$3,$4,$5) RETURNING id`,
			libID, albumID, name, "/music/"+name, year).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := insertAlbum("甲专辑", 2003, `["流行","摇滚"]`)
	songID := insertTrack(a1, "甲歌手 - 甲歌", 2003)
	a2 := insertAlbum("乙专辑", 2004, `["流行"]`)
	insertTrack(a2, "乙歌手 - 乙歌", 2004)
	a3 := insertAlbum("丙专辑", 2005, `["爵士"]`)
	insertTrack(a3, "丙歌手 - 丙歌", 2005)
	a4 := insertAlbum("合辑专辑", 2003, `["流行","摇滚"]`)
	insertTrack(a4, "群星 - 合唱", 2003)

	similar := d.subSimilarArtists(ctx, sc, "甲歌手", 20)
	if len(similar) != 1 {
		t.Fatalf("similar artists = %v, want only 乙歌手", similar)
	}
	if m, _ := similar[0].(map[string]any); m["name"] != "乙歌手" ||
		m["albumCount"] != 1 {
		t.Fatalf("similar artist = %v", similar[0])
	}
	if got := d.subSimilarArtists(ctx, sc, "无流派歌手", 20); len(got) != 0 {
		t.Fatalf("unknown artist similar = %v, want honest empty", got)
	}

	// favorite_at flows into album/song DTO starred times.
	favAt := time.Date(2026, 12, 20, 8, 30, 0, 0, time.UTC)
	for _, itemID := range []int64{a1, songID} {
		if _, err := st.Pool().Exec(ctx, `
INSERT INTO play_states(user_id,item_id,favorite,favorite_at)
VALUES($1,$2,true,$3)`, user.ID, itemID, favAt); err != nil {
			t.Fatal(err)
		}
	}
	albums := d.subAlbums(ctx, sc, `AND ps.favorite`, nil, "i.name", 10, 0)
	if len(albums) != 1 || albums[0].dto()["starred"] != "2026-12-20T08:30:00Z" {
		t.Fatalf("starred albums = %+v", albums)
	}
	songs := d.subSongs(ctx, sc, `AND ps.favorite`, nil, "i.name", 10, 0)
	if len(songs) != 1 || songs[0].dto()["starred"] != "2026-12-20T08:30:00Z" {
		t.Fatalf("starred songs = %+v", songs)
	}
}
