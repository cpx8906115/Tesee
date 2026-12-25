package mediaweb

// Subsonic completion round (prepared 2026-12-22, not yet
// deployed): endpoints DS One / Navidrome-class clients call
// after login that previously fell to "不支持的接口".
// Playlists, play queue and ratings are per-user JSON in the
// settings KV (same pattern as starred artists); genres come
// from items.genres JSONB and stay empty when unpopulated —
// nothing is fabricated. Guest writes are rejected (50).
import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// subKV is the settings slice these endpoints need; *store.Settings
// satisfies it, tests use an in-memory fake.
type subKV interface {
	Get(ctx context.Context, key, def string) (string, error)
	Set(ctx context.Context, key, value string) error
}

func (d Deps) subKV() subKV {
	if d.subKVOverride != nil {
		return d.subKVOverride
	}
	if d.Store != nil {
		// Table-backed state (schema v45, B6); the settings
		// key is dual-written as the rollback copy.
		return subStateKV{d: d}
	}
	if d.Settings == nil {
		return nil
	}
	return d.Settings
}

// subSaveErr reports a state-save failure to the client
// instead of the old fake success (B6: eight save sites
// swallowed errors with `_ =`).
func (d Deps) subSaveErr(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	if d.Log != nil {
		d.Log.Warn("subsonic state save failed", "err", err)
	}
	d.subError(w, r, 0, "保存失败，请重试")
	return true
}

func subUserKey(prefix string, uid int64) string {
	return prefix + strconv.FormatInt(uid, 10)
}

// ---- playlists ----

type subPlaylist struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Comment string  `json:"comment,omitempty"`
	Public  bool    `json:"public"`
	Owner   string  `json:"owner"`
	SongIDs []int64 `json:"songIds"`
	Created string  `json:"created"`
	Changed string  `json:"changed"`
}

func loadPlaylists(ctx context.Context, kv subKV, uid int64) []subPlaylist {
	if kv == nil {
		return nil
	}
	v, _ := kv.Get(ctx, subUserKey("subsonic_playlists_", uid), "[]")
	var out []subPlaylist
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

func savePlaylists(ctx context.Context, kv subKV, uid int64, pls []subPlaylist) error {
	if kv == nil {
		return nil
	}
	if pls == nil {
		pls = []subPlaylist{}
	}
	b, _ := json.Marshal(pls)
	return kv.Set(ctx, subUserKey("subsonic_playlists_", uid), string(b))
}

func findPlaylist(pls []subPlaylist, id string) int {
	for i, p := range pls {
		if p.ID == id {
			return i
		}
	}
	return -1
}

// playlistDTO renders spec fields; songs may be nil for list view
// (songCount/duration then reflect stored ids only).
func playlistDTO(p subPlaylist, songs []subSong, withEntries bool) map[string]any {
	var dur int64
	for _, s := range songs {
		dur += s.Duration
	}
	m := map[string]any{
		"id": p.ID, "name": p.Name, "comment": p.Comment,
		"owner": p.Owner, "public": p.Public,
		"songCount": len(p.SongIDs), "duration": dur,
		"created": p.Created, "changed": p.Changed,
		"coverArt": p.ID,
	}
	if withEntries {
		m["entry"] = songDTOs(songs)
	}
	return m
}

func parseSongIDs(vals []string) []int64 {
	var out []int64
	for _, v := range vals {
		if id, ok := parsePrefixed(v, "so-"); ok {
			out = append(out, id)
		}
	}
	return out
}

// subSongsByIDs resolves ids preserving playlist order; missing
// ids are skipped (deleted tracks drop out of entries but stay
// counted in songCount until the playlist is edited).
func (d Deps) subSongsByIDs(ctx context.Context, sc *subCtx, ids []int64) []subSong {
	if len(ids) == 0 {
		return nil
	}
	songs := d.subSongs(ctx, sc, `AND i.id = ANY($3)`, []any{ids}, "i.id", len(ids), 0)
	byID := map[int64]subSong{}
	for _, s := range songs {
		byID[s.ID] = s
	}
	out := make([]subSong, 0, len(ids))
	for _, id := range ids {
		if s, ok := byID[id]; ok {
			out = append(out, s)
		}
	}
	return out
}

// ---- play queue / ratings ----

type subPlayQueue struct {
	IDs       []int64 `json:"ids"`
	Current   int64   `json:"current,omitempty"`
	Position  int64   `json:"position"`
	Changed   string  `json:"changed"`
	ChangedBy string  `json:"changedBy"`
}

func loadPlayQueue(ctx context.Context, kv subKV, uid int64) subPlayQueue {
	var pq subPlayQueue
	if kv == nil {
		return pq
	}
	v, _ := kv.Get(ctx, subUserKey("subsonic_playqueue_", uid), "{}")
	_ = json.Unmarshal([]byte(v), &pq)
	return pq
}

func savePlayQueueKV(ctx context.Context, kv subKV, uid int64, pq subPlayQueue) error {
	if kv == nil {
		return nil
	}
	b, _ := json.Marshal(pq)
	return kv.Set(ctx, subUserKey("subsonic_playqueue_", uid), string(b))
}

func loadRatings(ctx context.Context, kv subKV, uid int64) map[string]int {
	out := map[string]int{}
	if kv == nil {
		return out
	}
	v, _ := kv.Get(ctx, subUserKey("subsonic_ratings_", uid), "{}")
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

// ---- lyrics (shared lookup + OpenSubsonic structured form) ----

// subLyricsText resolves artist/title/raw text for a track id:
// sidecar .lrc, then music_lyrics, then LRCLIB (cached), exactly
// as the original getLyrics did. found=false: no such track.
func (d Deps) subLyricsText(ctx context.Context, id int64) (artist, title, text string, found bool) {
	var name, path string
	if err := d.Store.Pool().QueryRow(ctx,
		`SELECT name,path FROM items WHERE id=$1 AND type='audio'`, id).Scan(&name, &path); err != nil {
		return "", "", "", false
	}
	artist, title, _ = mediaserver.ParseTrackArtistTitle(name)
	for _, cand := range []string{
		strings.TrimSuffix(path, filepath.Ext(path)) + ".lrc",
		filepath.Join(filepath.Dir(path), "lyrics.lrc"),
	} {
		if b, err := os.ReadFile(cand); err == nil && len(b) > 0 {
			text = string(b)
			break
		}
	}
	if text == "" {
		var synced, plain string
		err := d.Store.Pool().QueryRow(ctx,
			`SELECT synced,plain FROM music_lyrics WHERE item_id=$1`, id).Scan(&synced, &plain)
		if err == nil {
			text = synced
			if text == "" {
				text = plain
			}
		} else if fs, fp, ferr := mediaserver.FetchLyricsMode(ctx, artist, title, d.Media.MusicSettings(ctx)); ferr == nil {
			text = fs
			if text == "" {
				text = fp
			}
			source := "lrclib"
			if text == "" {
				source = "lrclib-miss"
			}
			_, _ = d.Store.Pool().Exec(ctx, `
				INSERT INTO music_lyrics (item_id,synced,plain,source) VALUES ($1,$2,$3,$4)
				ON CONFLICT (item_id) DO UPDATE SET synced=$2,plain=$3,source=$4,updated_at=now()`,
				id, fs, fp, source)
		}
	}
	return artist, title, text, true
}

// parseStructuredLyrics turns raw .lrc/plain text into OpenSubsonic
// lines. synced=true when any [mm:ss.xx] timestamp parsed.
func parseStructuredLyrics(text string) (lines []map[string]any, synced bool) {
	lines = []map[string]any{}
	for _, raw := range strings.Split(text, "\n") {
		raw = strings.TrimRight(raw, "\r")
		var starts []int64
		rest := raw
		for strings.HasPrefix(rest, "[") {
			end := strings.Index(rest, "]")
			if end < 0 {
				break
			}
			if ms, ok := parseLRCTime(rest[1:end]); ok {
				starts = append(starts, ms)
			}
			rest = rest[end+1:]
		}
		value := strings.TrimSpace(rest)
		if len(starts) == 0 {
			// Metadata tags ([ti:...]) and blank lines drop out
			// only in synced files; keep plain text lines.
			if value == "" || (strings.HasPrefix(raw, "[") && strings.Contains(raw, ":")) {
				continue
			}
			lines = append(lines, map[string]any{"value": value})
			continue
		}
		synced = true
		for _, ms := range starts {
			lines = append(lines, map[string]any{"start": ms, "value": value})
		}
	}
	if synced {
		sort.SliceStable(lines, func(i, j int) bool {
			si, _ := lines[i]["start"].(int64)
			sj, _ := lines[j]["start"].(int64)
			return si < sj
		})
		// Drop untimed lines mixed into a synced file.
		kept := lines[:0]
		for _, l := range lines {
			if _, ok := l["start"]; ok {
				kept = append(kept, l)
			}
		}
		lines = kept
	}
	return lines, synced
}

func parseLRCTime(s string) (int64, bool) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, false
	}
	mins, err1 := strconv.ParseInt(parts[0], 10, 64)
	secParts := strings.SplitN(parts[1], ".", 2)
	secs, err2 := strconv.ParseInt(secParts[0], 10, 64)
	if err1 != nil || err2 != nil || mins < 0 || secs < 0 || secs > 59 {
		return 0, false
	}
	ms := (mins*60 + secs) * 1000
	if len(secParts) == 2 {
		frac := secParts[1]
		for len(frac) < 3 {
			frac += "0"
		}
		if len(frac) > 3 {
			frac = frac[:3]
		}
		f, err := strconv.ParseInt(frac, 10, 64)
		if err != nil {
			return 0, false
		}
		ms += f
	}
	return ms, true
}

func structuredLyricsDTO(artist, title, text string) map[string]any {
	lines, synced := parseStructuredLyrics(text)
	if len(lines) == 0 {
		return map[string]any{"lyricsList": map[string]any{
			"structuredLyrics": []any{}}}
	}
	lineDTOs := make([]any, len(lines))
	for i, l := range lines {
		lineDTOs[i] = l
	}
	return map[string]any{"lyricsList": map[string]any{
		"structuredLyrics": []any{map[string]any{
			"displayArtist": artist, "displayTitle": title,
			"lang": "und", "synced": synced, "line": lineDTOs,
		}}}}
}

// ---- dispatch ----

// subsonicExtra handles the completion-round endpoints; returns
// false for anything else so the caller emits the usual error.
func (d Deps) subsonicExtra(w http.ResponseWriter, r *http.Request, sc *subCtx, guest bool, ep string) bool {
	ctx := r.Context()
	q := subParams(r)
	kv := d.subKV()
	// Serialize per-user load-modify-save cycles (B6).
	switch ep {
	case "createPlaylist", "updatePlaylist", "deletePlaylist",
		"createBookmark", "deleteBookmark", "savePlayQueue",
		"setRating":
		defer lockSubUser(sc.user.ID)()
	}
	now := func() string { return time.Now().UTC().Format(time.RFC3339) }
	guestWrite := func() bool {
		if guest {
			d.subError(w, r, 50, "访客只读")
			return true
		}
		return false
	}

	switch ep {
	case "getPlaylists":
		pls := loadPlaylists(ctx, kv, sc.user.ID)
		out := []any{}
		for _, p := range pls {
			out = append(out, playlistDTO(p, d.subSongsByIDs(ctx, sc, p.SongIDs), false))
		}
		d.subWrite(w, r, map[string]any{"playlists": map[string]any{"playlist": out}})
	case "getPlaylist":
		pls := loadPlaylists(ctx, kv, sc.user.ID)
		i := findPlaylist(pls, q.Get("id"))
		if i < 0 {
			d.subError(w, r, 70, "播放列表不存在")
			return true
		}
		p := pls[i]
		d.subWrite(w, r, map[string]any{"playlist": playlistDTO(p, d.subSongsByIDs(ctx, sc, p.SongIDs), true)})
	case "createPlaylist":
		if guestWrite() {
			return true
		}
		pls := loadPlaylists(ctx, kv, sc.user.ID)
		songIDs := parseSongIDs(q["songId"])
		if pid := q.Get("playlistId"); pid != "" {
			// Spec: createPlaylist with playlistId replaces songs.
			i := findPlaylist(pls, pid)
			if i < 0 {
				d.subError(w, r, 70, "播放列表不存在")
				return true
			}
			pls[i].SongIDs = songIDs
			pls[i].Changed = now()
			if d.subSaveErr(w, r, savePlaylists(ctx, kv, sc.user.ID, pls)) {
				return true
			}
			d.subWrite(w, r, map[string]any{"playlist": playlistDTO(pls[i], d.subSongsByIDs(ctx, sc, songIDs), true)})
			return true
		}
		name := strings.TrimSpace(q.Get("name"))
		if name == "" {
			d.subError(w, r, 10, "缺少播放列表名称")
			return true
		}
		p := subPlaylist{
			ID:   "pl-" + strconv.FormatInt(time.Now().UnixNano(), 36),
			Name: name, Owner: sc.user.Username, SongIDs: songIDs,
			Created: now(), Changed: now(),
		}
		pls = append(pls, p)
		if d.subSaveErr(w, r, savePlaylists(ctx, kv, sc.user.ID, pls)) {
			return true
		}
		d.subWrite(w, r, map[string]any{"playlist": playlistDTO(p, d.subSongsByIDs(ctx, sc, songIDs), true)})
	case "updatePlaylist":
		if guestWrite() {
			return true
		}
		pls := loadPlaylists(ctx, kv, sc.user.ID)
		i := findPlaylist(pls, q.Get("playlistId"))
		if i < 0 {
			d.subError(w, r, 70, "播放列表不存在")
			return true
		}
		p := &pls[i]
		if v := strings.TrimSpace(q.Get("name")); v != "" {
			p.Name = v
		}
		if _, ok := q["comment"]; ok {
			p.Comment = q.Get("comment")
		}
		if _, ok := q["public"]; ok {
			p.Public = q.Get("public") == "true"
		}
		// Removals first (indexes into the pre-update list, spec
		// order), highest index first so positions stay valid.
		var remove []int
		for _, v := range q["songIndexToRemove"] {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(p.SongIDs) {
				remove = append(remove, n)
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(remove)))
		for _, n := range remove {
			p.SongIDs = append(p.SongIDs[:n], p.SongIDs[n+1:]...)
		}
		p.SongIDs = append(p.SongIDs, parseSongIDs(q["songIdToAdd"])...)
		p.Changed = now()
		if d.subSaveErr(w, r, savePlaylists(ctx, kv, sc.user.ID, pls)) {
			return true
		}
		d.subWrite(w, r, nil)
	case "deletePlaylist":
		if guestWrite() {
			return true
		}
		pls := loadPlaylists(ctx, kv, sc.user.ID)
		i := findPlaylist(pls, q.Get("id"))
		if i < 0 {
			d.subError(w, r, 70, "播放列表不存在")
			return true
		}
		pls = append(pls[:i], pls[i+1:]...)
		if d.subSaveErr(w, r, savePlaylists(ctx, kv, sc.user.ID, pls)) {
			return true
		}
		d.subWrite(w, r, nil)
	case "getGenres":
		out := []any{}
		for _, g := range d.subGenres(ctx, sc) {
			out = append(out, g)
		}
		d.subWrite(w, r, map[string]any{"genres": map[string]any{"genre": out}})
	case "getSongsByGenre":
		genre := q.Get("genre")
		count := intParam(r, "count", 10, 500)
		offset := intParam(r, "offset", 0, 0)
		songs := d.subSongs(ctx, sc,
			`AND (i.genres ? $3 OR EXISTS (SELECT 1 FROM items p2
				WHERE p2.id=i.parent_id AND p2.genres ? $3))`,
			[]any{genre}, "i.name", count, offset)
		d.subWrite(w, r, map[string]any{"songsByGenre": map[string]any{"song": songDTOs(songs)}})
	case "getTopSongs":
		artist := q.Get("artist")
		count := intParam(r, "count", 50, 500)
		songs := d.subSongs(ctx, sc,
			`AND split_part(i.name,' - ',1)=$3`, []any{artist},
			"coalesce(ps.play_count,0) DESC, i.name", count, 0)
		d.subWrite(w, r, map[string]any{"topSongs": map[string]any{"song": songDTOs(songs)}})
	case "getSimilarSongs", "getSimilarSongs2":
		count := intParam(r, "count", 50, 500)
		songs := d.subSimilarSongs(ctx, sc, q.Get("id"), count)
		key := "similarSongs"
		if ep == "getSimilarSongs2" {
			key = "similarSongs2"
		}
		d.subWrite(w, r, map[string]any{key: map[string]any{"song": songDTOs(songs)}})
	case "getArtistInfo", "getArtistInfo2":
		name, ok := parseArtistID(q.Get("id"))
		if !ok {
			d.subError(w, r, 70, "歌手不存在")
			return true
		}
		count := intParam(r, "count", 20, 100)
		var avatar string
		if d.Store != nil {
			_ = d.Store.Pool().QueryRow(ctx,
				`SELECT avatar_url FROM music_artists WHERE name=$1`, name).Scan(&avatar)
		}
		similar := d.subSimilarArtists(ctx, sc, name, count)
		info := map[string]any{
			"biography": "", "musicBrainzId": "",
			"lastFmUrl": "", "similarArtist": similar,
		}
		if avatar != "" {
			info["artistImageUrl"] = avatar
			info["smallImageUrl"] = avatar
			info["mediumImageUrl"] = avatar
			info["largeImageUrl"] = avatar
		}
		key := "artistInfo"
		if ep == "getArtistInfo2" {
			key = "artistInfo2"
		}
		d.subWrite(w, r, map[string]any{key: info})
	case "getAlbumInfo", "getAlbumInfo2":
		id, ok := parsePrefixed(q.Get("id"), "al-")
		if !ok {
			d.subError(w, r, 70, "专辑不存在")
			return true
		}
		albums := d.subAlbums(ctx, sc, `AND i.id=$3`, []any{id}, "i.id", 1, 0)
		if len(albums) == 0 {
			d.subError(w, r, 70, "专辑不存在")
			return true
		}
		var overview string
		if d.Store != nil {
			_ = d.Store.Pool().QueryRow(ctx,
				`SELECT overview FROM items WHERE id=$1`, id).Scan(&overview)
		}
		key := "albumInfo"
		if ep == "getAlbumInfo2" {
			key = "albumInfo2"
		}
		d.subWrite(w, r, map[string]any{key: map[string]any{
			"notes": overview, "musicBrainzId": "", "lastFmUrl": "",
			"coverArt": albumID(id),
		}})
	case "getNowPlaying":
		// Real registry: stream starts + scrobble
		// submission=false, entries expire after 15min.
		entries := []any{}
		for _, e := range nowPlayingEntries() {
			songs := d.subSongs(ctx, sc, `AND i.id=$3`, []any{e.songID}, "i.id", 1, 0)
			if len(songs) == 0 {
				continue
			}
			m := songs[0].dto()
			m["username"] = e.username
			m["minutesAgo"] = int(time.Since(e.at).Minutes())
			m["playerId"] = 1
			m["playerName"] = e.player
			entries = append(entries, m)
		}
		d.subWrite(w, r, map[string]any{"nowPlaying": map[string]any{"entry": entries}})
	case "getBookmarks":
		out := []any{}
		for _, bm := range loadBookmarks(ctx, kv, sc.user.ID) {
			songs := d.subSongsByIDs(ctx, sc, []int64{bm.SongID})
			if len(songs) == 0 {
				continue
			}
			out = append(out, map[string]any{
				"position": bm.Position, "username": sc.user.Username,
				"comment": bm.Comment, "created": bm.Created,
				"changed": bm.Changed, "entry": songs[0].dto(),
			})
		}
		d.subWrite(w, r, map[string]any{"bookmarks": map[string]any{"bookmark": out}})
	case "createBookmark":
		if guestWrite() {
			return true
		}
		sid, ok := parsePrefixed(q.Get("id"), "so-")
		if !ok {
			d.subError(w, r, 70, "单曲不存在")
			return true
		}
		bms := loadBookmarks(ctx, kv, sc.user.ID)
		found := false
		for i := range bms {
			if bms[i].SongID == sid {
				bms[i].Position = int64(intParam(r, "position", 0, 0))
				bms[i].Comment = q.Get("comment")
				bms[i].Changed = now()
				found = true
			}
		}
		if !found {
			bms = append(bms, subBookmark{
				SongID: sid, Position: int64(intParam(r, "position", 0, 0)),
				Comment: q.Get("comment"), Created: now(), Changed: now(),
			})
		}
		if d.subSaveErr(w, r, saveBookmarks(ctx, kv, sc.user.ID, bms)) {
			return true
		}
		d.subWrite(w, r, nil)
	case "deleteBookmark":
		if guestWrite() {
			return true
		}
		sid, ok := parsePrefixed(q.Get("id"), "so-")
		if !ok {
			d.subError(w, r, 70, "单曲不存在")
			return true
		}
		bms := loadBookmarks(ctx, kv, sc.user.ID)
		kept := bms[:0]
		for _, bm := range bms {
			if bm.SongID != sid {
				kept = append(kept, bm)
			}
		}
		if d.subSaveErr(w, r, saveBookmarks(ctx, kv, sc.user.ID, kept)) {
			return true
		}
		d.subWrite(w, r, nil)
	case "getUser":
		username := q.Get("username")
		if username != "" && username != sc.user.Username && !sc.user.IsAdmin {
			d.subError(w, r, 50, "无权查看其他用户")
			return true
		}
		admin := sc.user.IsAdmin
		d.subWrite(w, r, map[string]any{"user": map[string]any{
			"username": sc.user.Username, "email": "",
			"scrobblingEnabled": true, "adminRole": admin,
			"settingsRole": true, "downloadRole": true,
			"uploadRole": admin, "playlistRole": true,
			"coverArtRole": true, "commentRole": true,
			"podcastRole": false, "streamRole": true,
			"jukeboxRole": false, "shareRole": false,
			"videoConversionRole": false, "folder": []any{1},
		}})
	case "getScanStatus":
		var count int
		if d.Store != nil {
			_ = d.Store.Pool().QueryRow(ctx,
				`SELECT count(*) FROM items WHERE type='audio' AND missing_rounds=0 AND library_id=$1`,
				sc.lib).Scan(&count)
		}
		d.subWrite(w, r, map[string]any{"scanStatus": map[string]any{
			"scanning": false, "count": count}})
	case "getOpenSubsonicExtensions":
		// Advertise only what is actually implemented.
		d.subWrite(w, r, map[string]any{"openSubsonicExtensions": []any{
			map[string]any{"name": "songLyrics", "versions": []any{1}},
		}})
	case "getLyricsBySongId":
		id, ok := parsePrefixed(q.Get("id"), "so-")
		if !ok {
			d.subError(w, r, 70, "单曲不存在")
			return true
		}
		artist, title, text, found := d.subLyricsText(ctx, id)
		if !found {
			d.subError(w, r, 70, "单曲不存在")
			return true
		}
		d.subWrite(w, r, structuredLyricsDTO(artist, title, text))
	case "savePlayQueue":
		if guestWrite() {
			return true
		}
		pq := subPlayQueue{
			IDs:       parseSongIDs(q["id"]),
			Position:  int64(intParam(r, "position", 0, 0)),
			Changed:   now(),
			ChangedBy: q.Get("c"),
		}
		if cur, ok := parsePrefixed(q.Get("current"), "so-"); ok {
			pq.Current = cur
		}
		if d.subSaveErr(w, r, savePlayQueueKV(ctx, kv, sc.user.ID, pq)) {
			return true
		}
		d.subWrite(w, r, nil)
	case "getPlayQueue":
		pq := loadPlayQueue(ctx, kv, sc.user.ID)
		m := map[string]any{
			"position": pq.Position, "username": sc.user.Username,
			"changed": pq.Changed, "changedBy": pq.ChangedBy,
			"entry": songDTOs(d.subSongsByIDs(ctx, sc, pq.IDs)),
		}
		if pq.Current > 0 {
			m["current"] = songID(pq.Current)
		}
		d.subWrite(w, r, map[string]any{"playQueue": m})
	case "setRating":
		if guestWrite() {
			return true
		}
		id := q.Get("id")
		rating := intParam(r, "rating", 0, 5)
		if id == "" {
			d.subError(w, r, 10, "缺少 id")
			return true
		}
		ratings := loadRatings(ctx, kv, sc.user.ID)
		if rating == 0 {
			delete(ratings, id)
		} else {
			ratings[id] = rating
		}
		if kv != nil {
			b, _ := json.Marshal(ratings)
			if d.subSaveErr(w, r, kv.Set(ctx,
				subUserKey("subsonic_ratings_", sc.user.ID), string(b))) {
				return true
			}
		}
		d.subWrite(w, r, nil)
	case "getInternetRadioStations":
		// No radio stations are configured anywhere; answer
		// the honest empty list instead of error code 0,
		// which clients surface as a server failure (B7).
		d.subWrite(w, r, map[string]any{
			"internetRadioStations": map[string]any{
				"internetRadioStation": []any{}}})
	case "getShares":
		// Sharing is not implemented (shareRole=false in
		// getUser); empty list, not an error.
		d.subWrite(w, r, map[string]any{
			"shares": map[string]any{"share": []any{}}})
	case "getPodcasts":
		// No podcast subscriptions exist; empty channel
		// list (includeEpisodes has nothing to include).
		d.subWrite(w, r, map[string]any{
			"podcasts": map[string]any{"channel": []any{}}})
	default:
		return false
	}
	return true
}

// subSimilarArtists returns artists sharing album genres
// with the named artist, ranked by shared-genre count, then
// era proximity (mean album year), then album count. The
// old implementation returned the first N artists in the
// library regardless of any relation — fabricated data a
// client renders as recommendations (B7, 2026-12-25). No
// genre data for the artist means an honest empty list.
func (d Deps) subSimilarArtists(ctx context.Context, sc *subCtx, name string, count int) []any {
	out := []any{}
	if d.Store == nil || count <= 0 {
		return out
	}
	rows, err := d.Store.Pool().Query(ctx, `
		WITH mine AS (
		  SELECT DISTINCT g
		  FROM items i
		  JOIN items p ON p.id = i.parent_id
		       CROSS JOIN LATERAL jsonb_array_elements_text(p.genres) AS g
		  WHERE i.type='audio' AND i.missing_rounds=0
		    AND i.library_id=$1
		    AND split_part(i.name,' - ',1)=$2
		    AND jsonb_typeof(p.genres)='array' AND btrim(g) <> ''
		), my_year AS (
		  SELECT avg(NULLIF(p.year,0)) AS y
		  FROM items i JOIN items p ON p.id = i.parent_id
		  WHERE i.type='audio' AND i.missing_rounds=0
		    AND i.library_id=$1
		    AND split_part(i.name,' - ',1)=$2
		)
		SELECT split_part(i.name,' - ',1) AS artist,
		       count(DISTINCT i.parent_id) AS albums,
		       coalesce(max(ma.avatar_url),'') AS avatar,
		       count(DISTINCT g) AS shared,
		       avg(NULLIF(p.year,0)) AS avg_year
		FROM items i
		JOIN items p ON p.id = i.parent_id
		     CROSS JOIN LATERAL jsonb_array_elements_text(p.genres) AS g
		LEFT JOIN music_artists ma
		       ON ma.name = split_part(i.name,' - ',1)
		WHERE i.type='audio' AND i.missing_rounds=0
		  AND i.library_id=$1 AND i.name LIKE '% - %'
		  AND split_part(i.name,' - ',1) <> $2
		  AND split_part(i.name,' - ',1) NOT IN
		      ('群星','合辑','合集','Various Artists')
		  AND g IN (SELECT g FROM mine)
		GROUP BY 1
		ORDER BY shared DESC,
		         abs(coalesce(avg(NULLIF(p.year,0)), (SELECT y FROM my_year))
		             - coalesce((SELECT y FROM my_year), avg(NULLIF(p.year,0)))) ASC NULLS LAST,
		         albums DESC, artist ASC
		LIMIT $3`, sc.lib, name, count)
	if err != nil {
		if d.Log != nil {
			d.Log.Warn("subsonic similar artists failed", "err", err)
		}
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var artist, avatar string
		var albums, shared int
		var avgYear *float64
		if rows.Scan(&artist, &albums, &avatar, &shared, &avgYear) == nil &&
			artist != "" {
			m := map[string]any{"id": artistID(artist), "name": artist,
				"albumCount": albums, "coverArt": artistID(artist)}
			if avatar != "" {
				m["artistImageUrl"] = avatar
			}
			out = append(out, m)
		}
	}
	return out
}

// subSimilarSongs: same artist first, then same album, then
// same-genre tracks; seed excluded. id may be so-/ar-/al-.
func (d Deps) subSimilarSongs(ctx context.Context, sc *subCtx, id string, count int) []subSong {
	var artist string
	var seedID, albumIDv int64
	if sid, ok := parsePrefixed(id, "so-"); ok {
		seedID = sid
		seed := d.subSongs(ctx, sc, `AND i.id=$3`, []any{sid}, "i.id", 1, 0)
		if len(seed) == 0 {
			return nil
		}
		artist, _, _ = mediaserver.ParseTrackArtistTitle(seed[0].Name)
		albumIDv = seed[0].AlbumID
	} else if name, ok := parseArtistID(id); ok {
		artist = name
	} else if aid, ok := parsePrefixed(id, "al-"); ok {
		albumIDv = aid
		albums := d.subAlbums(ctx, sc, `AND i.id=$3`, []any{aid}, "i.id", 1, 0)
		if len(albums) > 0 {
			artist = albums[0].Artist
		}
	} else {
		return nil
	}
	seen := map[int64]bool{seedID: true}
	var out []subSong
	add := func(songs []subSong) {
		for _, s := range songs {
			if !seen[s.ID] && len(out) < count {
				seen[s.ID] = true
				out = append(out, s)
			}
		}
	}
	if artist != "" {
		add(d.subSongs(ctx, sc, `AND split_part(i.name,' - ',1)=$3 AND i.id<>$4`,
			[]any{artist, seedID}, "coalesce(ps.play_count,0) DESC, i.name", count, 0))
	}
	if len(out) < count && albumIDv > 0 {
		add(d.subSongs(ctx, sc, `AND i.parent_id=$3 AND i.id<>$4`,
			[]any{albumIDv, seedID}, "i.name", count, 0))
	}
	if len(out) < count && seedID > 0 {
		// Same-genre fallback via the seed's (or its album's) genres.
		add(d.subSongs(ctx, sc, `AND i.id<>$3 AND EXISTS (
			SELECT 1 FROM items seed
			LEFT JOIN items salb ON salb.id=seed.parent_id
			WHERE seed.id=$3 AND (
			  i.genres ?| ARRAY(SELECT jsonb_array_elements_text(
			    CASE WHEN jsonb_typeof(seed.genres)='array' THEN seed.genres ELSE '[]'::jsonb END))
			  OR i.genres ?| ARRAY(SELECT jsonb_array_elements_text(
			    CASE WHEN jsonb_typeof(salb.genres)='array' THEN salb.genres ELSE '[]'::jsonb END))
			))`, []any{seedID}, "i.name", count, 0))
	}
	return out
}

// subGenres aggregates items.genres for the music library
// (album genres backfilled from scrape + persisted on scrape
// since v42; track genres count too). Shared by Subsonic
// getGenres and the Navidrome native /api/genre list.
func (d Deps) subGenres(ctx context.Context, sc *subCtx) []map[string]any {
	out := []map[string]any{}
	if d.Store == nil {
		return out
	}
	rows, err := d.Store.Pool().Query(ctx, `
		SELECT g,
		  count(DISTINCT i.id) FILTER (WHERE i.type='audio'),
		  count(DISTINCT CASE WHEN i.type='album' THEN i.id ELSE i.parent_id END)
		FROM items i, jsonb_array_elements_text(i.genres) AS g
		WHERE i.library_id=$1 AND i.missing_rounds=0
		  AND i.type IN ('audio','album')
		  AND jsonb_typeof(i.genres)='array' AND btrim(g) <> ''
		GROUP BY g ORDER BY g`, sc.lib)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var songCount, albumCount int
		if rows.Scan(&name, &songCount, &albumCount) == nil && name != "" {
			out = append(out, map[string]any{
				"value": name, "songCount": songCount, "albumCount": albumCount})
		}
	}
	return out
}
