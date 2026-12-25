package mediaweb

// Subsonic live state (2026-12-25 B组4/7): remote-cover proxy
// via imagex disk cache, the now-playing registry fed by
// stream starts and scrobble submission=false, and bookmarks
// (per-user JSON in the settings KV, same pattern as
// playlists/play queue).
import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/imagex"
)

// serveRemoteCover proxies an external cover/avatar URL
// same-origin through the imagex disk cache. DS One drops
// cover 302s, so artist avatars and external album art must
// arrive as bytes. Returns false when the fetch failed (the
// caller serves the placeholder).
func (d Deps) serveRemoteCover(w http.ResponseWriter, r *http.Request, url string) bool {
	return imagex.ServeRemote(w, r, url, d.Log)
}

// ---- now playing ----

type nowPlayingEntry struct {
	userID   int64
	username string
	songID   int64
	player   string
	at       time.Time
}

var nowPlayingReg = struct {
	sync.Mutex
	byUser map[int64]nowPlayingEntry
}{byUser: map[int64]nowPlayingEntry{}}

// noteNowPlaying records a real playback start signal
// (Subsonic stream request or scrobble submission=false).
// It writes no play record — scrobble submission=true is the
// play-count signal, exactly as before.
func noteNowPlaying(sc *subCtx, songID int64, player string) {
	if sc == nil || sc.user == nil || songID <= 0 {
		return
	}
	nowPlayingReg.Lock()
	nowPlayingReg.byUser[sc.user.ID] = nowPlayingEntry{
		userID: sc.user.ID, username: sc.user.Username,
		songID: songID, player: player, at: time.Now(),
	}
	nowPlayingReg.Unlock()
}

// nowPlayingEntries returns entries younger than 15 minutes
// (a paused client stops signalling; stale rows drop out
// rather than claiming playback forever), newest first.
func nowPlayingEntries() []nowPlayingEntry {
	cutoff := time.Now().Add(-15 * time.Minute)
	nowPlayingReg.Lock()
	defer nowPlayingReg.Unlock()
	out := []nowPlayingEntry{}
	for id, e := range nowPlayingReg.byUser {
		if e.at.Before(cutoff) {
			delete(nowPlayingReg.byUser, id)
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.After(out[j].at) })
	return out
}

// ---- bookmarks ----

type subBookmark struct {
	SongID   int64  `json:"songId"`
	Position int64  `json:"position"` // milliseconds, Subsonic spec
	Comment  string `json:"comment,omitempty"`
	Created  string `json:"created"`
	Changed  string `json:"changed"`
}

func loadBookmarks(ctx context.Context, kv subKV, uid int64) []subBookmark {
	if kv == nil {
		return nil
	}
	v, _ := kv.Get(ctx, subUserKey("subsonic_bookmarks_", uid), "[]")
	var out []subBookmark
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

func saveBookmarks(ctx context.Context, kv subKV, uid int64, bms []subBookmark) error {
	if kv == nil {
		return nil
	}
	if bms == nil {
		bms = []subBookmark{}
	}
	b, _ := json.Marshal(bms)
	return kv.Set(ctx, subUserKey("subsonic_bookmarks_", uid), string(b))
}
