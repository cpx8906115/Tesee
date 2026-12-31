package mediaweb

// Subsonic/Navidrome-compatible REST API on :8360 /rest/*
// (2026-12-22 用户: DS One 音乐页只认 AudioStation/Navidrome,
// Emby 音乐进不去). Core endpoints for DS One-class clients.
// Auth: Tesea account via u/p (plain or enc:<hex>) or t/s
// token+salt. t/s is verified against a per-user random music
// token issued at password login (music_auth.go), never the
// stored account password; clients holding a pre-tokenization
// subsonicToken must log in once more.
import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

type subCtx struct {
	user *store.User
	lib  int64
}

// subsonicAuth: password attempts share the web/Emby login
// limiter and refuse TOTP accounts; t/s verifies against the
// music token. Returns (ctx, subsonicErrorCode, message).
func (d Deps) subsonicAuth(r *http.Request) (*subCtx, int, string) {
	q := subParams(r)
	username := q.Get("u")
	if username == "" {
		return nil, 10, "缺少用户名"
	}
	pw := q.Get("p")
	if strings.HasPrefix(pw, "enc:") {
		if b, e := hex.DecodeString(strings.TrimPrefix(pw, "enc:")); e == nil {
			pw = string(b)
		}
	}
	if pw != "" {
		u, res, _ := d.verifyMusicPassword(r, username, pw)
		switch res {
		case musicAuthOK:
			// Issue/refresh the music token so a following
			// t/s (from a Navidrome login) verifies.
			_, _ = d.musicToken(r.Context(), u)
			return &subCtx{user: u, lib: d.musicLibraryID(r)}, 0, ""
		case musicAuthLocked:
			return nil, 40, "尝试过多，请稍后再试"
		case musicAuthTOTP:
			return nil, 40, "该账号已开启二次验证，音乐客户端不支持验证码登录，请改用未开启二次验证的账号"
		default:
			return nil, 40, "用户名或密码错误"
		}
	}
	if t, s := q.Get("t"), q.Get("s"); t != "" && s != "" {
		u, err := d.Store.UserByName(r.Context(), username)
		if err == nil && d.verifyMusicTokenTS(r.Context(), u, t, s) {
			return &subCtx{user: u, lib: d.musicLibraryID(r)}, 0, ""
		}
		return nil, 40, "用户名或密码错误（token 认证需先用密码登录一次）"
	}
	return nil, 10, "缺少密码或 token"
}

// versionOrDev is the injected build version (Deps.Version
// from server.Version); dev builds report "dev".
func (d Deps) versionOrDev() string {
	if d.Version == "" {
		return "dev"
	}
	return d.Version
}

func (d Deps) subWrite(w http.ResponseWriter, r *http.Request, payload map[string]any) {
	resp := map[string]any{
		"status": "ok", "version": "1.16.1", "type": "Tesea",
		"serverVersion": d.versionOrDev(), "openSubsonic": true,
	}
	for k, v := range payload {
		resp[k] = v
	}
	if subParams(r).Get("f") == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": resp})
		return
	}
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(xml.Header))
	writeXML(w, "subsonic-response", resp)
}

func (d Deps) subError(w http.ResponseWriter, r *http.Request, code int, msg string) {
	resp := map[string]any{
		"status": "failed", "version": "1.16.1", "type": "Tesea",
		"serverVersion": d.versionOrDev(), "openSubsonic": true,
		"error": map[string]any{"code": code, "message": msg},
	}
	if subParams(r).Get("f") == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": resp})
		return
	}
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(xml.Header))
	writeXML(w, "subsonic-response", resp)
}

// writeXML renders nested maps/slices; scalar map entries become
// attributes (Subsonic XML style), slices repeat singular tags.
func writeXML(w http.ResponseWriter, tag string, v any) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintf(w, "<%s", tag)
		var children []string
		for _, k := range keys {
			switch t[k].(type) {
			case map[string]any, []any:
				children = append(children, k)
			default:
				fmt.Fprintf(w, ` %s="%s"`, k, xmlEscape(fmt.Sprint(t[k])))
			}
		}
		if len(children) == 0 {
			fmt.Fprintf(w, "/>")
			return
		}
		fmt.Fprintf(w, ">")
		for _, k := range children {
			writeXML(w, k, t[k])
		}
		fmt.Fprintf(w, "</%s>", tag)
	case []any:
		singular := strings.TrimSuffix(tag, "s")
		if tag == "indices" {
			singular = "index"
		}
		if tag == "children" {
			singular = "child"
		}
		for _, e := range t {
			writeXML(w, singular, e)
		}
	default:
		fmt.Fprintf(w, "<%s>%s</%s>", tag, xmlEscape(fmt.Sprint(v)), tag)
	}
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return strings.ReplaceAll(b.String(), `"`, "&quot;")
}

func artistID(name string) string {
	return "ar-" + base64.RawURLEncoding.EncodeToString([]byte(name))
}
func parseArtistID(id string) (string, bool) {
	if !strings.HasPrefix(id, "ar-") {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "ar-"))
	return string(b), err == nil && len(b) > 0
}
func albumID(id int64) string { return "al-" + strconv.FormatInt(id, 10) }
func songID(id int64) string  { return "so-" + strconv.FormatInt(id, 10) }
func parsePrefixed(id, prefix string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimPrefix(id, prefix), 10, 64)
	return n, err == nil && n > 0 && strings.HasPrefix(id, prefix)
}

type subAlbum struct {
	ID        int64
	Name      string
	Artist    string
	Year      int
	SongCount int
	Duration  int64
	AddedAt   time.Time
	Favorite  bool
	// FavoriteAt is the real starred time (play_states
	// .favorite_at, schema v45); nil falls back to AddedAt.
	FavoriteAt *time.Time
}

func (a subAlbum) dto() map[string]any {
	m := map[string]any{
		"id": albumID(a.ID), "name": a.Name, "title": a.Name,
		"artist": a.Artist, "artistId": artistID(a.Artist),
		"coverArt": albumID(a.ID), "coverArtId": albumID(a.ID), "songCount": a.SongCount,
		"duration": a.Duration, "created": a.AddedAt.UTC().Format(time.RFC3339),
		"isDir": true, "parent": artistID(a.Artist),
	}
	if a.Year > 0 {
		m["year"] = a.Year
	}
	if a.Favorite {
		m["starred"] = starredTime(a.FavoriteAt, a.AddedAt)
	}
	return m
}

type subSong struct {
	Source     string
	ID         int64
	Name       string
	Path       string
	AlbumID    int64
	Album      string
	Size       int64
	Duration   int64
	Year       int
	AddedAt    time.Time
	Favorite   bool
	FavoriteAt *time.Time
	PlayCnt    int
}

// starredTime renders the real favorite time, falling back
// to the item's added time for rows predating favorite_at.
func starredTime(favAt *time.Time, added time.Time) string {
	if favAt != nil && !favAt.IsZero() {
		return favAt.UTC().Format(time.RFC3339)
	}
	return added.UTC().Format(time.RFC3339)
}

func (s subSong) dto() map[string]any {
	artist, title, _ := mediaserver.ParseTrackArtistTitle(s.Name)
	if title == "" {
		title = s.Name
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(s.Source)), ".")
	if ext == "" || ext == "strm" {
		ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(s.Path)), ".")
	}
	if ext == "" || ext == "strm" {
		ext = "mp3"
	}
	ct := "audio/" + ext
	if ext == "mp3" {
		ct = "audio/mpeg"
	}
	if ext == "wav" {
		ct = "audio/wav"
	}
	if ext == "m4a" {
		ct = "audio/mp4"
	}
	m := map[string]any{
		"id": songID(s.ID), "parent": albumID(s.AlbumID),
		"title": title, "album": s.Album, "albumId": albumID(s.AlbumID),
		"artist": artist, "artistId": artistID(artist),
		"coverArt": albumID(s.AlbumID), "coverArtId": albumID(s.AlbumID), "isDir": false,
		"duration": s.Duration, "size": s.Size, "suffix": ext,
		"contentType": ct, "bitRate": 320, "type": "music",
		"created":   s.AddedAt.UTC().Format(time.RFC3339),
		"playCount": s.PlayCnt,
	}
	if s.Year > 0 {
		m["year"] = s.Year
	}
	if s.Favorite {
		m["starred"] = starredTime(s.FavoriteAt, s.AddedAt)
	}
	return m
}

// subAlbums pages albums first, then LEFT JOIN LATERAL one
// aggregate pass per returned album (songCount/duration/
// dominant artist) instead of three correlated subqueries per
// row. Alphabetical-by-artist must aggregate before paging, so
// that one order keeps the lateral inside the page query.
func (d Deps) subAlbums(ctx context.Context, sc *subCtx, where string, args []any, order string, limit, offset int) []subAlbum {
	return d.subAlbumsSample(ctx, sc, where, args, order, limit, offset, 100)
}

func (d Deps) subAlbumsSample(ctx context.Context, sc *subCtx, where string, args []any, order string, limit, offset int, sample float64) []subAlbum {
	if d.Store == nil {
		return nil
	}
	args = append([]any{sc.lib, sc.user.ID}, args...)
	const agg = `LEFT JOIN LATERAL (
		SELECT count(*) FILTER (WHERE t.missing_rounds=0) AS cnt,
		       coalesce((sum(t.runtime_ticks)/10000000)::bigint,0) AS dur,
		       (SELECT split_part(x.name,' - ',1) FROM items x
		        WHERE x.parent_id=i.id AND x.type='audio' AND x.name LIKE '% - %'
		        GROUP BY 1 ORDER BY count(*) DESC LIMIT 1) AS artist
		FROM items t WHERE t.parent_id=i.id AND t.type='audio') agg ON true`
	var query string
	if order == "3, i.name" {
		query = `
		SELECT i.id,i.name,coalesce(agg.artist,'群星'),i.year,
		       coalesce(agg.cnt,0),coalesce(agg.dur,0),i.added_at,coalesce(ps.favorite,false),ps.favorite_at
		FROM items i` + sampleClause(sample) + `
		LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$2
		` + agg + `
		WHERE i.type='album' AND i.missing_rounds=0 AND i.library_id=$1 ` + where + `
		ORDER BY coalesce(agg.artist,'群星'), i.name LIMIT ` + strconv.Itoa(limit) + ` OFFSET ` + strconv.Itoa(offset)
	} else {
		query = `
		SELECT i.id,i.name,coalesce(agg.artist,'群星'),i.year,
		       coalesce(agg.cnt,0),coalesce(agg.dur,0),i.added_at,i.favorite,i.favorite_at
		FROM (SELECT i.id,i.name,i.year,i.added_at,coalesce(ps.favorite,false) AS favorite,ps.favorite_at AS favorite_at,
		             row_number() OVER (ORDER BY ` + order + `) AS seq
		      FROM items i` + sampleClause(sample) + `
		      LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$2
		      WHERE i.type='album' AND i.missing_rounds=0 AND i.library_id=$1 ` + where + `
		      ORDER BY ` + order + ` LIMIT ` + strconv.Itoa(limit) + ` OFFSET ` + strconv.Itoa(offset) + `) i
		` + agg + `
		ORDER BY i.seq`
	}
	rows, err := d.Store.Pool().Query(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []subAlbum
	for rows.Next() {
		var a subAlbum
		if rows.Scan(&a.ID, &a.Name, &a.Artist, &a.Year, &a.SongCount,
			&a.Duration, &a.AddedAt, &a.Favorite, &a.FavoriteAt) == nil {
			out = append(out, a)
		}
	}
	return out
}

// subAlbumsRandom / subSongsRandom: full-library shuffle via
// page sampling (see music_query.go), widening the sample and
// finally falling back to a full ORDER BY random() only when
// sampling cannot fill the request (tiny library).
func (d Deps) subAlbumsRandom(ctx context.Context, sc *subCtx, size int) []subAlbum {
	count := d.subCount(ctx, sc, "album")
	pct := samplePct(count, size)
	for {
		out := d.subAlbumsSample(ctx, sc, "", nil, "random()", size, 0, pct)
		if len(out) >= size || pct >= 100 {
			return out
		}
		pct = min(pct*4, 100)
	}
}

func (d Deps) subSongsRandom(ctx context.Context, sc *subCtx, size int) []subSong {
	count := d.subCount(ctx, sc, "audio")
	pct := samplePct(count, size)
	for {
		out := d.subSongsSample(ctx, sc, "", nil, "random()", size, 0, pct)
		if len(out) >= size || pct >= 100 {
			return out
		}
		pct = min(pct*4, 100)
	}
}

func (d Deps) subCount(ctx context.Context, sc *subCtx, typ string) int {
	if d.Store == nil {
		return 0
	}
	var n int
	_ = d.Store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM items WHERE type=$1 AND missing_rounds=0 AND library_id=$2`,
		typ, sc.lib).Scan(&n)
	return n
}

const subSongCols = `i.id,i.name,i.path,coalesce(i.source_path,''),coalesce(i.parent_id,0),coalesce(p.name,''),
	i.file_size,(i.runtime_ticks/10000000)::bigint,i.year,i.added_at,
	coalesce(ps.favorite,false),coalesce(ps.play_count,0),ps.favorite_at`

func (d Deps) subSongs(ctx context.Context, sc *subCtx, where string, args []any, order string, limit, offset int) []subSong {
	return d.subSongsSample(ctx, sc, where, args, order, limit, offset, 100)
}

func (d Deps) subSongsSample(ctx context.Context, sc *subCtx, where string, args []any, order string, limit, offset int, sample float64) []subSong {
	if d.Store == nil {
		return nil
	}
	args = append([]any{sc.lib, sc.user.ID}, args...)
	rows, err := d.Store.Pool().Query(ctx, `
		SELECT `+subSongCols+`
		FROM items i`+sampleClause(sample)+`
		LEFT JOIN items p ON p.id=i.parent_id
		LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$2
		WHERE i.type='audio' AND i.missing_rounds=0 AND i.library_id=$1 `+where+`
		ORDER BY `+order+` LIMIT `+strconv.Itoa(limit)+` OFFSET `+strconv.Itoa(offset), args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []subSong
	for rows.Next() {
		var s subSong
		if rows.Scan(&s.ID, &s.Name, &s.Path, &s.Source, &s.AlbumID, &s.Album, &s.Size,
			&s.Duration, &s.Year, &s.AddedAt, &s.Favorite, &s.PlayCnt, &s.FavoriteAt) == nil {
			out = append(out, s)
		}
	}
	return out
}

func albumDTOs(in []subAlbum) []any {
	out := []any{}
	for _, a := range in {
		out = append(out, a.dto())
	}
	return out
}
func songDTOs(in []subSong) []any {
	out := []any{}
	for _, s := range in {
		out = append(out, s.dto())
	}
	return out
}

func (d Deps) subArtists(ctx context.Context, sc *subCtx, q string, limit, offset int) []map[string]any {
	if isASCIIletters(q) {
		matched := d.pinyinArtists(ctx, sc, q)
		if offset >= len(matched) {
			return nil
		}
		return matched[offset:min(offset+limit, len(matched))]
	}
	return d.subArtistsSQL(ctx, sc, q, limit, offset)
}

func (d Deps) subArtistsSQL(ctx context.Context, sc *subCtx, q string, limit, offset int) []map[string]any {
	if d.Store == nil {
		return nil
	}
	if q == "" && d.Media != nil {
		// D4: shared aggregation cache (name-asc order).
		all := d.Media.MusicArtists(ctx, sc.lib)
		if offset >= len(all) {
			return nil
		}
		var out []map[string]any
		for _, a := range all[offset:min(offset+limit, len(all))] {
			m := map[string]any{"id": artistID(a.Name), "name": a.Name,
				"albumCount": a.AlbumCount, "coverArt": artistID(a.Name)}
			if a.AvatarURL != "" {
				m["artistImageUrl"] = a.AvatarURL
			}
			out = append(out, m)
		}
		return out
	}
	cond, condArgs := artistSearchCond(q, 2)
	args := append([]any{sc.lib}, condArgs...)
	args = append(args, limit, offset)
	rows, err := d.Store.Pool().Query(ctx, `
		SELECT split_part(i.name,' - ',1) AS artist,
		       count(DISTINCT i.parent_id), coalesce(max(ma.avatar_url),'')
		FROM items i
		LEFT JOIN music_artists ma ON ma.name=split_part(i.name,' - ',1)
		WHERE i.type='audio' AND i.missing_rounds=0 AND i.library_id=$1
		  AND i.name LIKE '% - %'
		  AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')`+cond+`
		GROUP BY 1 ORDER BY artist LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var name, avatar string
		var albums int
		if rows.Scan(&name, &albums, &avatar) == nil && name != "" {
			m := map[string]any{"id": artistID(name), "name": name,
				"albumCount": albums, "coverArt": artistID(name)}
			if avatar != "" {
				m["artistImageUrl"] = avatar
			}
			out = append(out, m)
		}
	}
	return out
}

// subArtistCount is the real total behind subArtists paging
// (Navidrome native X-Total-Count).
func (d Deps) subArtistCount(ctx context.Context, sc *subCtx, q string) int {
	if d.Store == nil {
		return 0
	}
	if isASCIIletters(q) {
		return len(d.pinyinArtists(ctx, sc, q))
	}
	if q == "" && d.Media != nil {
		return len(d.Media.MusicArtists(ctx, sc.lib)) // D4 cache
	}
	cond, condArgs := artistSearchCond(q, 2)
	args := append([]any{sc.lib}, condArgs...)
	var n int
	_ = d.Store.Pool().QueryRow(ctx, `
		SELECT count(*) FROM (
		  SELECT 1 FROM items i
		  WHERE i.type='audio' AND i.missing_rounds=0 AND i.library_id=$1
		    AND i.name LIKE '% - %'
		    AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')`+cond+`
		  GROUP BY split_part(i.name,' - ',1)) t`, args...).Scan(&n)
	return n
}

func intParam(r *http.Request, key string, def, max int) int {
	n, err := strconv.Atoi(subParams(r).Get(key))
	if err != nil || n < 0 {
		return def
	}
	if max > 0 && n > max {
		return max
	}
	return n
}

func (d Deps) subsonic(w http.ResponseWriter, r *http.Request) {
	ep := strings.TrimSuffix(r.PathValue("ep"), ".view")
	sc, code, msg := d.subsonicAuth(r)
	if sc == nil {
		d.subError(w, r, code, msg)
		return
	}
	ctx := r.Context()
	q := subParams(r)
	guest := false
	if d.Settings != nil {
		vals, _ := d.Settings.GetMany(ctx, []string{"guest_enabled", "guest_username"})
		guest = auth.IsGuestAccount(sc.user, vals["guest_enabled"], vals["guest_username"])
	}
	switch ep {
	case "ping":
		d.subWrite(w, r, nil)
	case "getLicense":
		d.subWrite(w, r, map[string]any{"license": map[string]any{
			"valid": true, "email": "", "licenseExpires": "2099-01-01T00:00:00.000Z"}})
	case "getMusicFolders":
		d.subWrite(w, r, map[string]any{"musicFolders": map[string]any{
			"musicFolder": []any{map[string]any{"id": 1, "name": "音乐"}}}})
	case "getIndexes", "getArtists":
		artists := d.subArtists(ctx, sc, "", 100000, 0)
		groups := map[string][]any{}
		var letters []string
		for _, a := range artists {
			name := a["name"].(string)
			letter := "#"
			for _, ch := range name {
				if ch >= 'a' && ch <= 'z' {
					letter = strings.ToUpper(string(ch))
				} else if ch >= 'A' && ch <= 'Z' {
					letter = string(ch)
				}
				break
			}
			if _, ok := groups[letter]; !ok {
				letters = append(letters, letter)
			}
			groups[letter] = append(groups[letter], a)
		}
		sort.Strings(letters)
		idx := []any{}
		for _, l := range letters {
			idx = append(idx, map[string]any{"name": l, "artist": groups[l]})
		}
		key := "indexes"
		if ep == "getArtists" {
			key = "artists"
		}
		d.subWrite(w, r, map[string]any{key: map[string]any{
			"ignoredArticles": "The El La Los Las Le Les", "index": idx}})
	case "getArtist":
		name, ok := parseArtistID(q.Get("id"))
		if !ok {
			d.subError(w, r, 70, "歌手不存在")
			return
		}
		albums := d.subAlbums(ctx, sc,
			`AND EXISTS (SELECT 1 FROM items t WHERE t.parent_id=i.id AND t.type='audio' AND split_part(t.name,' - ',1)=$3)`,
			[]any{name}, "i.name", 500, 0)
		d.subWrite(w, r, map[string]any{"artist": map[string]any{
			"id": artistID(name), "name": name, "albumCount": len(albums),
			"coverArt": artistID(name), "album": albumDTOs(albums)}})
	case "getAlbum":
		id, ok := parsePrefixed(q.Get("id"), "al-")
		if !ok {
			d.subError(w, r, 70, "专辑不存在")
			return
		}
		albums := d.subAlbums(ctx, sc, `AND i.id=$3`, []any{id}, "i.id", 1, 0)
		if len(albums) == 0 {
			d.subError(w, r, 70, "专辑不存在")
			return
		}
		songs := d.subSongs(ctx, sc, `AND i.parent_id=$3`, []any{id}, "i.name", 1000, 0)
		m := albums[0].dto()
		m["song"] = songDTOs(songs)
		d.subWrite(w, r, map[string]any{"album": m})
	case "getSong":
		id, ok := parsePrefixed(q.Get("id"), "so-")
		if !ok {
			d.subError(w, r, 70, "单曲不存在")
			return
		}
		songs := d.subSongs(ctx, sc, `AND i.id=$3`, []any{id}, "i.id", 1, 0)
		if len(songs) == 0 {
			d.subError(w, r, 70, "单曲不存在")
			return
		}
		d.subWrite(w, r, map[string]any{"song": songs[0].dto()})
	case "getMusicDirectory":
		id := q.Get("id")
		if name, ok := parseArtistID(id); ok {
			albums := d.subAlbums(ctx, sc,
				`AND EXISTS (SELECT 1 FROM items t WHERE t.parent_id=i.id AND t.type='audio' AND split_part(t.name,' - ',1)=$3)`,
				[]any{name}, "i.name", 500, 0)
			d.subWrite(w, r, map[string]any{"directory": map[string]any{
				"id": id, "name": name, "child": albumDTOs(albums)}})
			return
		}
		if aid, ok := parsePrefixed(id, "al-"); ok {
			albums := d.subAlbums(ctx, sc, `AND i.id=$3`, []any{aid}, "i.id", 1, 0)
			if len(albums) == 0 {
				d.subError(w, r, 70, "专辑不存在")
				return
			}
			songs := d.subSongs(ctx, sc, `AND i.parent_id=$3`, []any{aid}, "i.name", 1000, 0)
			d.subWrite(w, r, map[string]any{"directory": map[string]any{
				"id": id, "name": albums[0].Name, "parent": artistID(albums[0].Artist),
				"child": songDTOs(songs)}})
			return
		}
		// Root: artists as directories.
		artists := d.subArtists(ctx, sc, "", 100000, 0)
		children := []any{}
		for _, a := range artists {
			children = append(children, map[string]any{
				"id": a["id"], "title": a["name"], "isDir": true,
				"coverArt": a["id"]})
		}
		d.subWrite(w, r, map[string]any{"directory": map[string]any{
			"id": "1", "name": "音乐", "child": children}})
	case "getAlbumList2", "getAlbumList":
		size := intParam(r, "size", 10, 500)
		offset := intParam(r, "offset", 0, 0)
		order := "i.added_at DESC, i.id DESC"
		switch q.Get("type") {
		case "alphabeticalByName":
			order = "i.name"
		case "alphabeticalByArtist":
			order = "3, i.name"
		case "random":
			albums := d.subAlbumsRandom(ctx, sc, size)
			d.subWrite(w, r, map[string]any{"albumList2": map[string]any{"album": albumDTOs(albums)}, "albumList": map[string]any{"album": albumDTOs(albums)}})
			return
		case "byGenre":
			albums := d.subAlbums(ctx, sc,
				`AND (i.genres ? $3 OR EXISTS (SELECT 1 FROM items t
					WHERE t.parent_id=i.id AND t.type='audio' AND t.genres ? $3))`,
				[]any{q.Get("genre")}, "i.name", size, offset)
			d.subWrite(w, r, map[string]any{"albumList2": map[string]any{"album": albumDTOs(albums)}, "albumList": map[string]any{"album": albumDTOs(albums)}})
			return
		case "frequent", "recent":
			order = "coalesce((SELECT max(ps2.last_played_at) FROM play_states ps2 JOIN items t ON t.id=ps2.item_id WHERE t.parent_id=i.id AND ps2.user_id=$2),'epoch') DESC"
		case "starred":
			albums := d.subAlbums(ctx, sc, `AND ps.favorite`, nil, "i.added_at DESC", size, offset)
			d.subWrite(w, r, map[string]any{"albumList2": map[string]any{"album": albumDTOs(albums)}, "albumList": map[string]any{"album": albumDTOs(albums)}})
			return
		case "byYear":
			from, to := intParam(r, "fromYear", 0, 0), intParam(r, "toYear", 9999, 0)
			albums := d.subAlbums(ctx, sc, `AND i.year BETWEEN $3 AND $4`,
				[]any{from, to}, "i.year, i.name", size, offset)
			d.subWrite(w, r, map[string]any{"albumList2": map[string]any{"album": albumDTOs(albums)}, "albumList": map[string]any{"album": albumDTOs(albums)}})
			return
		}
		albums := d.subAlbums(ctx, sc, "", nil, order, size, offset)
		d.subWrite(w, r, map[string]any{"albumList2": map[string]any{"album": albumDTOs(albums)}, "albumList": map[string]any{"album": albumDTOs(albums)}})
	case "getRandomSongs":
		size := intParam(r, "size", 10, 500)
		songs := d.subSongsRandom(ctx, sc, size)
		d.subWrite(w, r, map[string]any{"randomSongs": map[string]any{"song": songDTOs(songs)}})
	case "search3", "search2":
		query := strings.TrimSpace(q.Get("query"))
		artistCount := intParam(r, "artistCount", 20, 100)
		albumCount := intParam(r, "albumCount", 20, 100)
		songCount := intParam(r, "songCount", 20, 100)
		artists := d.subArtists(ctx, sc, query, artistCount, intParam(r, "artistOffset", 0, 0))
		artistDTOs := []any{}
		for _, a := range artists {
			artistDTOs = append(artistDTOs, a)
		}
		cond, condArgs := searchCond(query, 3)
		albums := d.subAlbums(ctx, sc, cond, condArgs,
			"i.name", albumCount, intParam(r, "albumOffset", 0, 0))
		songs := d.subSongs(ctx, sc, cond, condArgs,
			"i.name", songCount, intParam(r, "songOffset", 0, 0))
		if isASCIIletters(query) {
			// Pinyin initials: albums via the shared 8320
			// initials index, songs via matched artists.
			seen := map[int64]bool{}
			for _, a := range albums {
				seen[a.ID] = true
			}
			if ids := d.pinyinSearch(ctx, strings.ToLower(query), 500); len(ids) > 0 {
				for _, a := range d.subAlbums(ctx, sc, `AND i.id = ANY($3)`,
					[]any{ids}, "i.name", albumCount, 0) {
					if !seen[a.ID] && len(albums) < albumCount {
						albums = append(albums, a)
					}
				}
			}
			if names := d.pinyinArtistNames(ctx, sc, query); len(names) > 0 && len(songs) < songCount {
				seenSong := map[int64]bool{}
				for _, sg := range songs {
					seenSong[sg.ID] = true
				}
				for _, sg := range d.subSongs(ctx, sc,
					`AND split_part(i.name,' - ',1) = ANY($3)`,
					[]any{names}, "i.name", songCount, 0) {
					if !seenSong[sg.ID] && len(songs) < songCount {
						songs = append(songs, sg)
					}
				}
			}
		}
		d.subWrite(w, r, map[string]any{"searchResult2": map[string]any{"artist": artistDTOs, "album": albumDTOs(albums), "song": songDTOs(songs)}, "searchResult3": map[string]any{
			"artist": artistDTOs, "album": albumDTOs(albums), "song": songDTOs(songs)}})
	case "stream", "download":
		id, ok := parsePrefixed(q.Get("id"), "so-")
		if !ok {
			d.subError(w, r, 70, "单曲不存在")
			return
		}
		// StreamItem records play start for GET with userID>0;
		// scrobble is the Subsonic play-count signal, so pass 0
		// to avoid double counting / probe records.
		if ep == "stream" {
			noteNowPlaying(sc, id, q.Get("c"))
		}
		d.Media.StreamItemProxy(w, r, id)
	case "getCoverArt":
		if size := intParam(r, "size", 0, 2048); size > 0 {
			qq := r.URL.Query()
			qq.Set("w", strconv.Itoa(size))
			r.URL.RawQuery = qq.Encode()
		}
		id := normalizeCoverID(q.Get("id"))
		if name, ok := parseArtistID(id); ok {
			var avatar string
			_ = d.Store.Pool().QueryRow(ctx,
				`SELECT avatar_url FROM music_artists WHERE name=$1`, name).Scan(&avatar)
			if avatar != "" && d.serveRemoteCover(w, r, avatar) {
				return
			}
			writeCoverPlaceholder(w)
			return
		}
		if aid, ok := parsePrefixed(id, "al-"); ok {
			d.subCover(w, r, aid)
			return
		}
		if sid, ok := parsePrefixed(id, "so-"); ok {
			d.subCover(w, r, sid)
			return
		}
		if strings.HasPrefix(id, "pl-") {
			// Playlist cover = first entry's cover, else placeholder.
			pls := loadPlaylists(ctx, d.subKV(), sc.user.ID)
			if i := findPlaylist(pls, id); i >= 0 && len(pls[i].SongIDs) > 0 {
				d.subCover(w, r, pls[i].SongIDs[0])
				return
			}
			writeCoverPlaceholder(w)
			return
		}
		if nid, err := strconv.ParseInt(id, 10, 64); err == nil && nid > 0 {
			d.subCover(w, r, nid)
			return
		}
		writeCoverPlaceholder(w)
	case "getLyrics":
		d.subLyrics(w, r, sc)
	case "star", "unstar":
		if guest {
			d.subError(w, r, 50, "访客只读")
			return
		}
		// Serialize with the other per-user state writes and
		// surface save failures instead of fake success (B6).
		unlock := lockSubUser(sc.user.ID)
		fav := ep == "star"
		var saveErr error
		for _, id := range q["id"] {
			if sid, ok := parsePrefixed(id, "so-"); ok {
				if err := d.Media.SetFavorite(ctx, sc.user.ID, sid, fav); err != nil {
					saveErr = err
				}
			} else if aid, ok := parsePrefixed(id, "al-"); ok {
				if err := d.Media.SetFavorite(ctx, sc.user.ID, aid, fav); err != nil {
					saveErr = err
				}
			} else if name, ok := parseArtistID(id); ok {
				if err := d.subStarArtist(ctx, sc, name, fav); err != nil {
					saveErr = err
				}
			}
		}
		for _, id := range q["albumId"] {
			if aid, ok := parsePrefixed(id, "al-"); ok {
				if err := d.Media.SetFavorite(ctx, sc.user.ID, aid, fav); err != nil {
					saveErr = err
				}
			}
		}
		for _, id := range q["artistId"] {
			if name, ok := parseArtistID(id); ok {
				if err := d.subStarArtist(ctx, sc, name, fav); err != nil {
					saveErr = err
				}
			}
		}
		unlock()
		if d.subSaveErr(w, r, saveErr) {
			return
		}
		d.subWrite(w, r, nil)
	case "getStarred2", "getStarred":
		albums := d.subAlbums(ctx, sc, `AND ps.favorite`, nil, "i.name", 500, 0)
		songs := d.subSongs(ctx, sc, `AND ps.favorite`, nil, "i.name", 1000, 0)
		artistDTOs := []any{}
		for name, at := range d.subStarredArtistTimes(ctx, sc) {
			artistDTOs = append(artistDTOs, map[string]any{
				"id": artistID(name), "name": name, "coverArt": artistID(name),
				"starred": at})
		}
		sort.Slice(artistDTOs, func(i, j int) bool {
			return artistDTOs[i].(map[string]any)["name"].(string) <
				artistDTOs[j].(map[string]any)["name"].(string)
		})
		d.subWrite(w, r, map[string]any{"starred": map[string]any{"artist": artistDTOs, "album": albumDTOs(albums), "song": songDTOs(songs)}, "starred2": map[string]any{
			"artist": artistDTOs, "album": albumDTOs(albums), "song": songDTOs(songs)}})
	case "scrobble":
		if guest {
			d.subError(w, r, 50, "访客只读")
			return
		}
		if q.Get("submission") == "false" {
			for _, id := range q["id"] {
				if sid, ok := parsePrefixed(id, "so-"); ok {
					noteNowPlaying(sc, sid, q.Get("c"))
				}
			}
		} else {
			for _, id := range q["id"] {
				if sid, ok := parsePrefixed(id, "so-"); ok {
					d.Media.RecordPlayStart(ctx, sc.user.ID, sid, "subsonic:"+q.Get("c"))
				}
			}
		}
		d.subWrite(w, r, nil)
	default:
		if d.subsonicExtra(w, r, sc, guest, ep) {
			return
		}
		d.subError(w, r, 0, "不支持的接口: "+ep)
	}
}

// loadStarredArtistTimes reads the starred-artist map.
// legacy=true when storage still holds the old bare name
// array (times synthesized as now; the caller persists the
// migration when it holds the per-user lock).
func (d Deps) loadStarredArtistTimes(ctx context.Context, sc *subCtx) (map[string]string, bool) {
	out := map[string]string{}
	kv := d.subKV()
	if kv == nil {
		return out, false
	}
	v, err := kv.Get(ctx,
		subUserKey("subsonic_star_artists_", sc.user.ID), "{}")
	if err != nil {
		return out, false
	}
	if json.Unmarshal([]byte(v), &out) == nil && out != nil {
		return out, false
	}
	var legacy []string
	if json.Unmarshal([]byte(v), &legacy) != nil {
		return map[string]string{}, false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, name := range legacy {
		out[name] = now
	}
	return out, len(legacy) > 0
}

// subStarredArtistTimes returns starred artist -> starred
// time (RFC3339). Storage is a JSON object in subsonic_state
// (kind=star_artists, dual-written to the settings key). The
// legacy format was a bare name array with no times, so
// getStarred2 reported "now" on every call; a legacy array
// is migrated once with the current time as its starred
// time and persisted, after which the time is stable
// (B7, 2026-12-25).
func (d Deps) subStarredArtistTimes(ctx context.Context, sc *subCtx) map[string]string {
	out, legacy := d.loadStarredArtistTimes(ctx, sc)
	if legacy {
		unlock := lockSubUser(sc.user.ID)
		// Re-read under the lock: a concurrent star may
		// have migrated/written already.
		out, legacy = d.loadStarredArtistTimes(ctx, sc)
		if legacy {
			if kv := d.subKV(); kv != nil {
				if b, err := json.Marshal(out); err == nil {
					_ = kv.Set(ctx, subUserKey(
						"subsonic_star_artists_", sc.user.ID), string(b))
				}
			}
		}
		unlock()
	}
	return out
}

// subStarArtist stars/unstars one artist, stamping the real
// starred time on the false->true transition. Caller holds
// lockSubUser (star/unstar dispatch); the write itself
// migrates any legacy array to the map format.
func (d Deps) subStarArtist(ctx context.Context, sc *subCtx, name string, fav bool) error {
	kv := d.subKV()
	if kv == nil {
		return nil
	}
	cur, _ := d.loadStarredArtistTimes(ctx, sc)
	if fav {
		if _, ok := cur[name]; !ok {
			cur[name] = time.Now().UTC().Format(time.RFC3339)
		}
	} else {
		delete(cur, name)
	}
	b, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	return kv.Set(ctx, subUserKey("subsonic_star_artists_", sc.user.ID), string(b))
}

var lrcTimeRe = regexp.MustCompile(`\[[0-9:.]+\]`)

func (d Deps) subLyrics(w http.ResponseWriter, r *http.Request, sc *subCtx) {
	ctx := r.Context()
	q := subParams(r)
	artist, title := q.Get("artist"), q.Get("title")
	var id int64
	if sid, ok := parsePrefixed(q.Get("id"), "so-"); ok {
		id = sid
	} else if artist != "" && title != "" {
		_ = d.Store.Pool().QueryRow(ctx, `
			SELECT id FROM items WHERE type='audio' AND missing_rounds=0
			  AND library_id=$1 AND name ILIKE '%'||$2||'%' AND name ILIKE '%'||$3||'%'
			ORDER BY id LIMIT 1`, sc.lib, artist, title).Scan(&id)
	}
	if id == 0 {
		d.subWrite(w, r, map[string]any{"lyrics": map[string]any{
			"artist": artist, "title": title, "value": ""}})
		return
	}
	a, t, text, found := d.subLyricsText(ctx, id)
	if !found {
		d.subError(w, r, 70, "单曲不存在")
		return
	}
	if artist == "" {
		artist = a
	}
	if title == "" {
		title = t
	}
	// Subsonic getLyrics is plain text; strip LRC timestamps.
	plain := lrcTimeRe.ReplaceAllString(text, "")
	d.subWrite(w, r, map[string]any{"lyrics": map[string]any{
		"artist": artist, "title": title, "value": strings.TrimSpace(plain)}})
}

// subCover serves the poster, or a placeholder SVG when the
// album/track has no cover yet (DS One shows blank on 404).
func (d Deps) subCover(w http.ResponseWriter, r *http.Request, id int64) {
	var poster string
	_ = d.Store.Pool().QueryRow(r.Context(),
		`SELECT poster_path FROM items WHERE id=$1`, id).Scan(&poster)
	if poster == "" {
		// Compilation mosaic may still render; try poster first
		// only for albums is handled inside ServeItemPoster, so
		// check compilation quickly via poster attempt fallback:
		rec := &coverRecorder{header: http.Header{}}
		d.Media.ServeItemPoster(rec, r, id)
		if rec.status == 200 && len(rec.body) > 0 {
			for k, vs := range rec.header {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(200)
			_, _ = w.Write(rec.body)
			return
		}
		writeCoverPlaceholder(w)
		return
	}
	// DS One may not follow cover 302s: proxy external art
	// through the disk cache (imagex.ServeRemote: size-capped,
	// sniffed, negative-cached, fetch-concurrency-limited,
	// thumbnail size honoured). Failure = placeholder, never
	// a redirect the client drops.
	if strings.HasPrefix(poster, "http") {
		if !d.serveRemoteCover(w, r, poster) {
			writeCoverPlaceholder(w)
		}
		return
	}
	d.Media.ServeItemPoster(w, r, id)
}

type coverRecorder struct {
	header http.Header
	status int
	body   []byte
}

func (c *coverRecorder) Header() http.Header { return c.header }
func (c *coverRecorder) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}
func (c *coverRecorder) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = 200
	}
	c.body = append(c.body, b...)
	return len(b), nil
}

// normalizeCoverID accepts Navidrome-style ids clients may
// construct themselves: al-<id>, al-al-<id> (prefix added to an
// already-prefixed album id), mf-<songId>, <id>_0 / <id>_<hash>
// suffixes, and bare numeric ids. Returns canonical al-/so-/ar-.
func normalizeCoverID(id string) string {
	id = strings.TrimSpace(id)
	for {
		switch {
		case strings.HasPrefix(id, "al-al-"):
			id = strings.TrimPrefix(id, "al-")
		case strings.HasPrefix(id, "ar-ar-"):
			id = strings.TrimPrefix(id, "ar-")
		case strings.HasPrefix(id, "mf-"):
			id = "so-" + strings.TrimPrefix(id, "mf-")
		default:
			goto suffix
		}
	}
suffix:
	if i := strings.LastIndex(id, "_"); i > 0 {
		if _, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimPrefix(id[:i], "al-"), "so-"), 10, 64); err == nil {
			id = id[:i]
		}
	}
	return id
}

// 600x600 placeholder (a 1x1 transparent PNG renders as a blank
// cover in DS One's recommended-album carousel).
var coverPlaceholderPNG = func() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 600, 600))
	bg := color.RGBA{28, 37, 54, 255}
	circle := color.RGBA{43, 58, 84, 255}
	note := color.RGBA{120, 160, 220, 255}
	for y := 0; y < 600; y++ {
		for x := 0; x < 600; x++ {
			c := bg
			dx, dy := x-300, y-300
			if dx*dx+dy*dy < 150*150 {
				c = circle
			}
			// music note: stem + flag + head
			if x >= 320 && x < 338 && y >= 200 && y < 400 {
				c = note
			}
			if x >= 320 && x < 425 && y >= 200 && y < 265 && y-200 > (x-320)/3 {
				c = note
			}
			dx, dy = (x-285)*2, (y-395)*3
			if dx*dx+dy*dy < 95*95 {
				c = note
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}()

func writeCoverPlaceholder(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(coverPlaceholderPNG)
}
