package mediaweb

// Subsonic completion round unit tests. No live DB: playlist /
// queue / rating storage runs on an in-memory subKV, DB-backed
// reads (genres/top/similar) exercise their empty-but-valid
// shapes via the nil-Store guards. Real-data paths need the
// testdb harness (TESEA_TEST_DATABASE_URL) and are not covered
// here — see README in the patch bundle.
import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/store"
)

type memSubKV struct{ kv map[string]string }

func (m *memSubKV) Get(_ context.Context, key, def string) (string, error) {
	if v, ok := m.kv[key]; ok {
		return v, nil
	}
	return def, nil
}
func (m *memSubKV) Set(_ context.Context, key, value string) error {
	m.kv[key] = value
	return nil
}

func subTestDeps() (Deps, *subCtx) {
	d := Deps{subKVOverride: &memSubKV{kv: map[string]string{}}}
	sc := &subCtx{user: &store.User{ID: 7, Username: "alice"}, lib: 1}
	return d, sc
}

// callExtra runs one endpoint with f=json and returns the
// decoded subsonic-response object.
func callExtra(t *testing.T, d Deps, sc *subCtx, guest bool, ep, query string) map[string]any {
	t.Helper()
	r := httptest.NewRequest("GET", "/rest/"+ep+"?f=json&"+query, nil)
	w := httptest.NewRecorder()
	if !d.subsonicExtra(w, r, sc, guest, ep) {
		t.Fatalf("%s: not handled", ep)
	}
	var body struct {
		Resp map[string]any `json:"subsonic-response"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: bad JSON %q: %v", ep, w.Body.String(), err)
	}
	return body.Resp
}

func TestSubPlaylistRoundTrip(t *testing.T) {
	d, sc := subTestDeps()
	resp := callExtra(t, d, sc, false, "createPlaylist",
		"name=%E6%88%91%E7%9A%84%E6%AD%8C%E5%8D%95&songId=so-11&songId=so-22")
	pl, _ := resp["playlist"].(map[string]any)
	id, _ := pl["id"].(string)
	if resp["status"] != "ok" || !strings.HasPrefix(id, "pl-") {
		t.Fatalf("create = %v", resp)
	}
	if pl["songCount"] != float64(2) || pl["owner"] != "alice" {
		t.Fatalf("create playlist fields = %v", pl)
	}

	resp = callExtra(t, d, sc, false, "getPlaylists", "")
	list, _ := resp["playlists"].(map[string]any)["playlist"].([]any)
	if len(list) != 1 {
		t.Fatalf("getPlaylists = %v", resp)
	}

	resp = callExtra(t, d, sc, false, "getPlaylist", "id="+id)
	pl, _ = resp["playlist"].(map[string]any)
	if _, ok := pl["entry"].([]any); !ok {
		t.Fatalf("getPlaylist missing entry: %v", pl)
	}

	// Update: rename, comment, public, remove index 0, add so-33.
	callExtra(t, d, sc, false, "updatePlaylist",
		"playlistId="+id+"&name=Renamed&comment=hi&public=true&songIndexToRemove=0&songIdToAdd=so-33")
	resp = callExtra(t, d, sc, false, "getPlaylist", "id="+id)
	pl, _ = resp["playlist"].(map[string]any)
	if pl["name"] != "Renamed" || pl["comment"] != "hi" ||
		pl["public"] != true || pl["songCount"] != float64(2) {
		t.Fatalf("after update = %v", pl)
	}
	// Stored ids: so-22 kept, so-33 appended (entries need DB).
	pls := loadPlaylists(context.Background(), d.subKV(), sc.user.ID)
	if len(pls) != 1 || len(pls[0].SongIDs) != 2 ||
		pls[0].SongIDs[0] != 22 || pls[0].SongIDs[1] != 33 {
		t.Fatalf("stored playlist = %+v", pls)
	}

	// createPlaylist with playlistId replaces songs (spec).
	callExtra(t, d, sc, false, "createPlaylist", "playlistId="+id+"&songId=so-44")
	pls = loadPlaylists(context.Background(), d.subKV(), sc.user.ID)
	if len(pls[0].SongIDs) != 1 || pls[0].SongIDs[0] != 44 {
		t.Fatalf("replace songs = %+v", pls[0])
	}

	callExtra(t, d, sc, false, "deletePlaylist", "id="+id)
	resp = callExtra(t, d, sc, false, "getPlaylists", "")
	if list, _ := resp["playlists"].(map[string]any)["playlist"].([]any); len(list) != 0 {
		t.Fatalf("after delete = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getPlaylist", "id="+id)
	if resp["status"] != "failed" {
		t.Fatalf("get deleted = %v", resp)
	}
}

func TestSubGuestWritesRejected(t *testing.T) {
	d, sc := subTestDeps()
	for ep, q := range map[string]string{
		"createPlaylist": "name=x",
		"updatePlaylist": "playlistId=pl-x&name=y",
		"deletePlaylist": "id=pl-x",
		"savePlayQueue":  "id=so-1",
		"setRating":      "id=so-1&rating=5",
	} {
		resp := callExtra(t, d, sc, true, ep, q)
		errObj, _ := resp["error"].(map[string]any)
		if resp["status"] != "failed" || errObj["code"] != float64(50) {
			t.Errorf("guest %s = %v, want error 50", ep, resp)
		}
	}
}

func TestSubGenresEmptyValid(t *testing.T) {
	d, sc := subTestDeps()
	resp := callExtra(t, d, sc, false, "getGenres", "")
	genres, _ := resp["genres"].(map[string]any)["genre"].([]any)
	if resp["status"] != "ok" || genres == nil || len(genres) != 0 {
		t.Fatalf("getGenres = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getSongsByGenre", "genre=Rock&count=5")
	if songs, _ := resp["songsByGenre"].(map[string]any)["song"].([]any); songs == nil {
		t.Fatalf("getSongsByGenre = %v", resp)
	}
}

func TestSubTopAndSimilarShape(t *testing.T) {
	d, sc := subTestDeps()
	resp := callExtra(t, d, sc, false, "getTopSongs", "artist=Nobody&count=5")
	if songs, _ := resp["topSongs"].(map[string]any)["song"].([]any); songs == nil {
		t.Fatalf("getTopSongs = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getSimilarSongs2",
		"id="+artistID("Nobody")+"&count=5")
	if songs, _ := resp["similarSongs2"].(map[string]any)["song"].([]any); songs == nil {
		t.Fatalf("getSimilarSongs2 = %v", resp)
	}
}

func TestSubLyricsBySongIdShape(t *testing.T) {
	// Synced .lrc -> structuredLyrics with start offsets.
	dto := structuredLyricsDTO("周杰伦", "晴天",
		"[ti:晴天]\n[00:01.50]故事的小黄花\n[00:05.00][00:09.25]从出生那年就飘着\n")
	sl := dto["lyricsList"].(map[string]any)["structuredLyrics"].([]any)
	if len(sl) != 1 {
		t.Fatalf("structuredLyrics = %v", dto)
	}
	one := sl[0].(map[string]any)
	lines := one["line"].([]any)
	if one["synced"] != true || one["displayArtist"] != "周杰伦" || len(lines) != 3 {
		t.Fatalf("synced lyrics = %v", one)
	}
	if lines[0].(map[string]any)["start"] != int64(1500) {
		t.Fatalf("first line = %v", lines[0])
	}
	// Plain text -> unsynced lines without start.
	dto = structuredLyricsDTO("A", "T", "line one\nline two\n")
	one = dto["lyricsList"].(map[string]any)["structuredLyrics"].([]any)[0].(map[string]any)
	if one["synced"] != false || len(one["line"].([]any)) != 2 {
		t.Fatalf("plain lyrics = %v", one)
	}
	// No lyrics -> empty-but-valid.
	dto = structuredLyricsDTO("A", "T", "")
	if sl := dto["lyricsList"].(map[string]any)["structuredLyrics"].([]any); len(sl) != 0 {
		t.Fatalf("empty lyrics = %v", dto)
	}
	// Bad id rejected before any DB access.
	d, sc := subTestDeps()
	resp := callExtra(t, d, sc, false, "getLyricsBySongId", "id=nope")
	if resp["status"] != "failed" {
		t.Fatalf("bad id = %v", resp)
	}
}

func TestSubPlayQueueRoundTrip(t *testing.T) {
	d, sc := subTestDeps()
	callExtra(t, d, sc, false, "savePlayQueue",
		"id=so-11&id=so-22&current=so-22&position=42000&c=DSOne")
	resp := callExtra(t, d, sc, false, "getPlayQueue", "")
	pq, _ := resp["playQueue"].(map[string]any)
	if pq["current"] != "so-22" || pq["position"] != float64(42000) ||
		pq["username"] != "alice" || pq["changedBy"] != "DSOne" {
		t.Fatalf("playQueue = %v", pq)
	}
	if _, ok := pq["entry"].([]any); !ok {
		t.Fatalf("playQueue missing entry: %v", pq)
	}
	stored := loadPlayQueue(context.Background(), d.subKV(), sc.user.ID)
	if len(stored.IDs) != 2 || stored.Current != 22 {
		t.Fatalf("stored queue = %+v", stored)
	}
}

func TestSubMiscEndpointsAndUnknown(t *testing.T) {
	d, sc := subTestDeps()
	resp := callExtra(t, d, sc, false, "getNowPlaying", "")
	if e, _ := resp["nowPlaying"].(map[string]any)["entry"].([]any); e == nil || len(e) != 0 {
		t.Fatalf("getNowPlaying = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getUser", "username=alice")
	u, _ := resp["user"].(map[string]any)
	if u["username"] != "alice" || u["streamRole"] != true {
		t.Fatalf("getUser = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getUser", "username=someoneelse")
	if resp["status"] != "failed" {
		t.Fatalf("getUser other = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getScanStatus", "")
	ss, _ := resp["scanStatus"].(map[string]any)
	if ss["scanning"] != false {
		t.Fatalf("getScanStatus = %v", resp)
	}
	resp = callExtra(t, d, sc, false, "getOpenSubsonicExtensions", "")
	ext, _ := resp["openSubsonicExtensions"].([]any)
	if len(ext) != 1 || ext[0].(map[string]any)["name"] != "songLyrics" {
		t.Fatalf("extensions = %v", resp)
	}
	// setRating stores, rating=0 clears.
	callExtra(t, d, sc, false, "setRating", "id=so-11&rating=4")
	if got := loadRatings(context.Background(), d.subKV(), sc.user.ID)["so-11"]; got != 4 {
		t.Fatalf("rating stored = %d", got)
	}
	callExtra(t, d, sc, false, "setRating", "id=so-11&rating=0")
	if _, ok := loadRatings(context.Background(), d.subKV(), sc.user.ID)["so-11"]; ok {
		t.Fatal("rating not cleared")
	}
	// Artist/album info shapes (no DB rows).
	resp = callExtra(t, d, sc, false, "getArtistInfo2", "id="+artistID("周杰伦"))
	info, _ := resp["artistInfo2"].(map[string]any)
	if _, ok := info["similarArtist"].([]any); !ok {
		t.Fatalf("artistInfo2 = %v", resp)
	}
	// Unknown endpoint still unhandled -> caller errors.
	// (getPodcasts is handled since B7; use a truly unknown name.)
	r := httptest.NewRequest("GET", "/rest/getNoSuchThing?f=json", nil)
	w := httptest.NewRecorder()
	if d.subsonicExtra(w, r, sc, false, "getNoSuchThing") {
		t.Fatal("unknown endpoint claimed handled")
	}
	// XML path must not break for a new endpoint.
	r = httptest.NewRequest("GET", "/rest/getPlaylists", nil)
	w = httptest.NewRecorder()
	if !d.subsonicExtra(w, r, sc, false, "getPlaylists") ||
		!strings.Contains(w.Body.String(), "<playlists") {
		t.Fatalf("xml getPlaylists = %q", w.Body.String())
	}
}
