package mediaweb

// Navidrome native API compatibility (2026-12-22 用户 DS One
// returned HTTP 405: DS One logs in via POST /auth/login, the
// Navidrome native API, not Subsonic /rest). Login returns a JWT
// plus subsonicToken/subsonicSalt for subsequent /rest calls.
// Minimal native list endpoints (/api/song|album|artist|playlist)
// for clients that browse via the native API.
import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/store"
)

// subParams merges URL query and POST form parameters
// (Subsonic clients may POST form-encoded params).
func subParams(r *http.Request) url.Values {
	_ = r.ParseForm()
	if r.Form != nil {
		return r.Form
	}
	return r.URL.Query()
}

// navidromeKey returns the JWT signing key, atomically
// creating it on first use (INSERT ON CONFLICT DO NOTHING +
// read back, so concurrent first logins cannot mint two keys
// and invalidate each other's tokens). No hardcoded fallback:
// a settings failure is an error, never a known key.
func (d Deps) navidromeKey(r *http.Request) ([]byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	v, err := d.getOrCreateSecret(r.Context(), "navidrome_jwt_key", hex.EncodeToString(b))
	if err != nil {
		return nil, err
	}
	return []byte(v), nil
}

func (d Deps) navidromeJWT(r *http.Request, u *store.User) (string, error) {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	now := time.Now().Unix()
	head := enc(map[string]any{"alg": "HS256", "typ": "JWT"})
	body := enc(map[string]any{
		"sub": u.Username, "uid": strconv.FormatInt(u.ID, 10),
		"adm": u.IsAdmin, "iat": now, "exp": now + 30*24*3600,
	})
	key, err := d.navidromeKey(r)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(head + "." + body))
	return head + "." + body + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (d Deps) navidromeAuth(r *http.Request) *subCtx {
	tok := r.Header.Get("x-nd-authorization")
	if tok == "" {
		tok = r.Header.Get("Authorization")
	}
	tok = strings.TrimSpace(strings.TrimPrefix(tok, "Bearer "))
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil
	}
	key, err := d.navidromeKey(r)
	if err != nil {
		return nil
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(parts[2]), []byte(want)) != 1 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		UID string `json:"uid"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp < time.Now().Unix() {
		return nil
	}
	id, err := strconv.ParseInt(claims.UID, 10, 64)
	if err != nil {
		return nil
	}
	u, err := d.Store.UserByID(r.Context(), id)
	if err != nil {
		return nil
	}
	return &subCtx{user: u, lib: d.musicLibraryID(r)}
}

func ndWriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// navidromeLogin: POST /auth/login {username,password}.
// Shares the web/Emby login limiter, refuses TOTP accounts,
// and issues a token-based subsonicToken (md5(musicToken+salt))
// — the account password is never stored (A组 2026-12-25).
func (d Deps) navidromeLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	if body.Username == "" {
		// Form-encoded fallback.
		body.Username = r.FormValue("username")
		body.Password = r.FormValue("password")
	}
	u, res, retryAfter := d.verifyMusicPassword(r, body.Username, body.Password)
	switch res {
	case musicAuthLocked:
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		ndWriteJSON(w, http.StatusTooManyRequests,
			map[string]string{"error": "尝试过多，请稍后再试"})
		return
	case musicAuthTOTP:
		ndWriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "该账号已开启二次验证，音乐客户端不支持验证码登录，请改用未开启二次验证的账号"})
		return
	case musicAuthOK:
	default:
		ndWriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "Invalid username or password"})
		return
	}
	musicTok, err := d.musicToken(r.Context(), u)
	if err != nil {
		ndWriteJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "internal"})
		return
	}
	saltBytes := make([]byte, 8)
	_, _ = rand.Read(saltBytes)
	salt := hex.EncodeToString(saltBytes)
	sum := md5.Sum([]byte(musicTok + salt))
	token, err := d.navidromeJWT(r, u)
	if err != nil {
		ndWriteJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "internal"})
		return
	}
	if d.OnLoginSuccess != nil {
		d.OnLoginSuccess(r, u, "音乐端（Navidrome）")
	}
	w.Header().Set("x-nd-authorization", "Bearer "+token)
	now := time.Now().UTC().Format(time.RFC3339)
	ndWriteJSON(w, 200, map[string]any{
		"id": strconv.FormatInt(u.ID, 10), "name": u.Username,
		"username": u.Username, "email": "", "isAdmin": u.IsAdmin,
		"lastLoginAt": now, "lastAccessAt": now,
		"createdAt": u.CreatedAt.UTC().Format(time.RFC3339),
		"updatedAt": now, "token": token,
		"subsonicToken": hex.EncodeToString(sum[:]),
		"subsonicSalt":  salt,
	})
}

func ndRange(r *http.Request) (limit, offset int) {
	q := r.URL.Query()
	start, _ := strconv.Atoi(q.Get("_start"))
	end, _ := strconv.Atoi(q.Get("_end"))
	if end > start {
		return min(end-start, 1000), start
	}
	return 100, start
}

func ndList(w http.ResponseWriter, items []any, total, offset int) {
	if items == nil {
		items = []any{}
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	if total > 0 {
		w.Header().Set("Content-Range",
			fmt.Sprintf("items %d-%d/%d", offset, offset+len(items)-1, total))
	}
	ndWriteJSON(w, 200, items)
}

// navidromeCountWhere is the real filtered total for
// X-Total-Count (search pages previously reported len(page),
// so clients stopped paging after the first search page).
func (d Deps) navidromeCountWhere(r *http.Request, sc *subCtx, typ, where string, args []any) int {
	var n int
	_ = d.Store.Pool().QueryRow(r.Context(),
		`SELECT count(*) FROM items i WHERE i.type=$1 AND i.missing_rounds=0 AND i.library_id=$2 `+where,
		append([]any{typ, sc.lib}, args...)...).Scan(&n)
	return n
}

// navidromeAPI: GET /api/{song,album,artist,playlist,genre,user}
func (d Deps) navidromeAPI(w http.ResponseWriter, r *http.Request) {
	sc := d.navidromeAuth(r)
	if sc == nil {
		ndWriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "Unauthorized"})
		return
	}
	ctx := r.Context()
	limit, offset := ndRange(r)
	search := strings.TrimSpace(r.URL.Query().Get("title"))
	if search == "" {
		search = strings.TrimSpace(r.URL.Query().Get("name"))
	}
	if search == "" {
		search = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	switch r.PathValue("res") {
	case "keepalive":
		ndWriteJSON(w, 200, map[string]any{"response": "ok"})
	case "song":
		where, args := "", []any(nil)
		if search != "" {
			where, args = searchCond(search, 3)
			if names := d.pinyinArtistNames(ctx, sc, search); len(names) > 0 {
				// Pinyin initials via matched artists.
				where = `AND (split_part(i.name,' - ',1) = ANY($3) OR i.name ILIKE '%'||$4||'%' ESCAPE '\')`
				args = []any{names, mediaserver.EscapeLike(search)}
			}
		}
		if aid := r.URL.Query().Get("album_id"); aid != "" {
			if id, ok := parsePrefixed(aid, "al-"); ok {
				where, args = `AND i.parent_id=$3`, []any{id}
			}
		}
		if gid := r.URL.Query().Get("genre_id"); gid != "" {
			where = `AND (i.genres ? $3 OR EXISTS (SELECT 1 FROM items p2 WHERE p2.id=i.parent_id AND p2.genres ? $3))`
			args = []any{gid}
		}
		songs := d.subSongs(ctx, sc, where, args, "i.name", limit, offset)
		items := []any{}
		for _, s := range songs {
			m := s.dto()
			m["id"] = songID(s.ID)
			m["albumId"] = albumID(s.AlbumID)
			m["createdAt"] = s.AddedAt.UTC().Format(time.RFC3339)
			m["updatedAt"] = m["createdAt"]
			items = append(items, m)
		}
		ndList(w, items, d.navidromeCountWhere(r, sc, "audio", where, args), offset)
	case "album":
		where, args := "", []any(nil)
		if search != "" {
			where, args = searchCond(search, 3)
			if isASCIIletters(search) {
				if ids := d.pinyinSearch(ctx, strings.ToLower(search), 500); len(ids) > 0 {
					where = `AND (i.id = ANY($3) OR i.name ILIKE '%'||$4||'%' ESCAPE '\')`
					args = []any{ids, mediaserver.EscapeLike(search)}
				}
			}
		}
		if gid := r.URL.Query().Get("genre_id"); gid != "" {
			where = `AND (i.genres ? $3 OR EXISTS (SELECT 1 FROM items t WHERE t.parent_id=i.id AND t.type='audio' AND t.genres ? $3))`
			args = []any{gid}
		}
		albums := d.subAlbums(ctx, sc, where, args, "i.name", limit, offset)
		items := []any{}
		for _, a := range albums {
			m := a.dto()
			m["coverArtId"] = albumID(a.ID)
			m["albumArtist"] = a.Artist
			m["albumArtistId"] = artistID(a.Artist)
			m["createdAt"] = a.AddedAt.UTC().Format(time.RFC3339)
			m["updatedAt"] = m["createdAt"]
			m["maxYear"] = a.Year
			m["minYear"] = a.Year
			items = append(items, m)
		}
		ndList(w, items, d.navidromeCountWhere(r, sc, "album", where, args), offset)
	case "artist":
		artists := d.subArtists(ctx, sc, search, limit, offset)
		items := []any{}
		for _, a := range artists {
			items = append(items, a)
		}
		ndList(w, items, d.subArtistCount(ctx, sc, search), offset)
	case "playlist":
		// Same per-user playlists Subsonic serves (KV store),
		// Navidrome native field names.
		pls := loadPlaylists(ctx, d.subKV(), sc.user.ID)
		items := []any{}
		for _, p := range pls {
			if search != "" && !strings.Contains(strings.ToLower(p.Name), strings.ToLower(search)) {
				continue
			}
			songs := d.subSongsByIDs(ctx, sc, p.SongIDs)
			var dur int64
			for _, sg := range songs {
				dur += sg.Duration
			}
			items = append(items, map[string]any{
				"id": p.ID, "name": p.Name, "comment": p.Comment,
				"ownerId": strconv.FormatInt(sc.user.ID, 10), "ownerName": p.Owner,
				"public": p.Public, "songCount": len(p.SongIDs),
				"duration": dur, "createdAt": p.Created, "updatedAt": p.Changed,
			})
		}
		total := len(items)
		if offset < len(items) {
			items = items[offset:min(offset+limit, len(items))]
		} else {
			items = []any{}
		}
		ndList(w, items, total, offset)
	case "genre":
		genres := d.subGenres(ctx, sc)
		items := []any{}
		for _, g := range genres {
			if search != "" && !strings.Contains(strings.ToLower(g["value"].(string)), strings.ToLower(search)) {
				continue
			}
			items = append(items, map[string]any{
				"id": g["value"], "name": g["value"],
				"songCount": g["songCount"], "albumCount": g["albumCount"],
			})
		}
		total := len(items)
		if offset < len(items) {
			items = items[offset:min(offset+limit, len(items))]
		} else {
			items = []any{}
		}
		ndList(w, items, total, offset)
	case "radio", "share":
		ndList(w, []any{}, 0, 0)
	case "user":
		ndList(w, []any{map[string]any{
			"id":   strconv.FormatInt(sc.user.ID, 10),
			"name": sc.user.Username, "userName": sc.user.Username,
			"isAdmin": sc.user.IsAdmin}}, 1, 0)
	default:
		ndWriteJSON(w, 404, map[string]string{"error": "not found"})
	}
}

func (d Deps) navidromeAPIKeepalive(w http.ResponseWriter, r *http.Request) {
	if d.navidromeAuth(r) == nil {
		ndWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthorized"})
		return
	}
	ndWriteJSON(w, 200, map[string]any{"response": "ok"})
}
