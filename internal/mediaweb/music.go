package mediaweb

// MusicHandler builds the :8360 music web (2026-12-21 用户:
// 单独音乐端口). Same container, same account/cookie (host-scoped,
// port-independent), audio streams 302 via Media.StreamItem.
import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

type musicTrack struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Artist    string    `json:"artist,omitempty"`
	AlbumID   int64     `json:"album_id,omitempty"`
	AlbumName string    `json:"album_name,omitempty"`
	Favorite  bool      `json:"favorite,omitempty"`
	AddedAt   time.Time `json:"added_at"`
}

func (d Deps) musicLibraryID(r *http.Request) int64 {
	var id int64
	_ = d.Store.Pool().QueryRow(r.Context(),
		`SELECT id FROM libraries WHERE type='music' ORDER BY id LIMIT 1`).Scan(&id)
	return id
}

func musicPageParams(r *http.Request) (int, int) {
	limit, offset := 60, 0
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, 200)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
		offset = n
	}
	return limit, offset
}

func (d Deps) musicTracks(r *http.Request, where string, args []any, limit, offset int) ([]musicTrack, int, error) {
	return d.musicTracksOrdered(r, where, args, limit, offset, "i.name")
}

func (d Deps) musicTracksOrdered(r *http.Request, where string, args []any, limit, offset int, order string) ([]musicTrack, int, error) {
	pool := d.Store.Pool()
	var total int
	if err := pool.QueryRow(r.Context(),
		`SELECT count(*) FROM items i WHERE i.type='audio' AND i.missing_rounds=0 `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, uid(r), limit, offset)
	rows, err := pool.Query(r.Context(), `
		SELECT i.id,i.name,coalesce(i.parent_id,0),coalesce(p.name,''),
		       coalesce(ps.favorite,false),i.added_at
		FROM items i
		LEFT JOIN items p ON p.id=i.parent_id
		LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$`+strconv.Itoa(len(args)-2)+`
		WHERE i.type='audio' AND i.missing_rounds=0 `+where+`
		ORDER BY `+order+` LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []musicTrack{}
	for rows.Next() {
		var t musicTrack
		if err := rows.Scan(&t.ID, &t.Name, &t.AlbumID, &t.AlbumName, &t.Favorite, &t.AddedAt); err != nil {
			return nil, 0, err
		}
		if i := strings.Index(t.Name, " - "); i > 0 {
			t.Artist = strings.TrimSpace(t.Name[:i])
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// markCompilations flags 合辑 albums and gives coverless ones
// a poster_url anyway (ServeItemPoster renders the mosaic).
func (d Deps) markCompilations(r *http.Request, items []mediaserver.Item) {
	if len(items) == 0 {
		return
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		if it.Type == "album" {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	rows, err := d.Store.Pool().Query(r.Context(), `
		SELECT i.id FROM items i WHERE i.id=ANY($1) AND `+mediaserver.CompilationSQL(), ids)
	if err != nil {
		return
	}
	comp := map[int64]bool{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			comp[id] = true
		}
	}
	rows.Close()
	for i := range items {
		if comp[items[i].ID] {
			items[i].Compilation = true
			if items[i].PosterURL == "" {
				items[i].PosterURL = "/api/media/items/" +
					strconv.FormatInt(items[i].ID, 10) + "/poster?w=342"
			}
		}
	}
}

func MusicHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	reg := func(p string, fn http.HandlerFunc) { mux.Handle(p, d.Auth.RequireAuth(fn)) }
	regGuestRO := func(p string, fn http.HandlerFunc) {
		mux.Handle(p, d.Auth.RequireAuth(auth.GuestReadOnly(d.Settings, fn)))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "name": "Tesea", "version": d.Version, "surface": "music"})
	})
	mux.HandleFunc("GET /api/auth/status", d.Auth.HandleStatus)
	mux.HandleFunc("POST /api/auth/login", d.Auth.HandleLogin)
	mux.HandleFunc("POST /api/auth/logout", d.Auth.HandleLogout)
	reg("GET /api/auth/me", d.Auth.HandleMe)
	// Appearance theme follows :8320/:8220 (same saved settings;
	// localStorage cannot cross ports). Not sensitive.
	mux.HandleFunc("GET /api/theme", func(w http.ResponseWriter, r *http.Request) {
		mode, darkStyle, colorStyle := d.themeSettings(r.Context())
		httpx.WriteJSON(w, 200, map[string]string{
			"mode": mode, "darkStyle": darkStyle, "colorStyle": colorStyle,
		})
	})

	reg("GET /api/music/overview", func(w http.ResponseWriter, r *http.Request) {
		lib := d.musicLibraryID(r)
		var albums, tracks, artists int
		pool := d.Store.Pool()
		_ = pool.QueryRow(r.Context(), `SELECT count(*) FROM items WHERE type='album' AND missing_rounds=0 AND library_id=$1`, lib).Scan(&albums)
		_ = pool.QueryRow(r.Context(), `SELECT count(*) FROM items WHERE type='audio' AND missing_rounds=0 AND library_id=$1`, lib).Scan(&tracks)
		_ = pool.QueryRow(r.Context(), `SELECT count(DISTINCT split_part(name,' - ',1)) FROM items WHERE type='audio' AND missing_rounds=0 AND library_id=$1 AND name LIKE '% - %' AND split_part(name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')`, lib).Scan(&artists)
		recent, _, _ := d.Media.ListItems(r.Context(), mediaserver.ItemFilter{
			LibraryID: lib, Types: []string{"album"}, Sort: "added_desc", Limit: 24, UserID: uid(r)})
		fillURLs(recent)
		d.markCompilations(r, recent)
		mediaserver.SlimListItems(recent, false)
		if recent == nil {
			recent = []mediaserver.Item{}
		}
		httpx.WriteJSON(w, 200, map[string]any{"albums": albums, "tracks": tracks,
			"artists": artists, "recent_albums": recent,
			"scrape": d.Media.MusicScrapeStats(r.Context())})
	})
	reg("GET /api/music/albums", func(w http.ResponseWriter, r *http.Request) {
		limit, offset := musicPageParams(r)
		var comp *bool
		switch r.URL.Query().Get("compilation") {
		case "1":
			v := true
			comp = &v
		case "0":
			v := false
			comp = &v
		}
		items, total, err := d.Media.ListItems(r.Context(), mediaserver.ItemFilter{
			LibraryID: d.musicLibraryID(r), Types: []string{"album"},
			Search:      strings.TrimSpace(r.URL.Query().Get("q")),
			Compilation: comp,
			Sort:        "name", Limit: limit, Offset: offset, UserID: uid(r)})
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		fillURLs(items)
		d.markCompilations(r, items)
		mediaserver.SlimListItems(items, false)
		if items == nil {
			items = []mediaserver.Item{}
		}
		httpx.WriteJSON(w, 200, map[string]any{"items": items, "total": total})
	})
	reg("GET /api/music/albums/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		it, err := d.Media.GetItem(r.Context(), id, uid(r))
		if err != nil || it.Type != "album" {
			httpx.WriteJSON(w, 404, map[string]string{"error": "专辑不存在"})
			return
		}
		items := []mediaserver.Item{*it}
		fillURLs(items)
		d.markCompilations(r, items)
		tracks, total, err := d.musicTracks(r, `AND i.parent_id=$1`, []any{id}, 500, 0)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]any{"album": items[0], "tracks": tracks, "total": total})
	})
	reg("GET /api/music/artists", func(w http.ResponseWriter, r *http.Request) {
		limit, offset := musicPageParams(r)
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if isASCIIletters(q) {
			sc := &subCtx{lib: d.musicLibraryID(r)}
			matched := d.pinyinArtists(r.Context(), sc, q)
			type artist struct {
				Name      string `json:"name"`
				Count     int    `json:"count"`
				AvatarURL string `json:"avatar_url,omitempty"`
			}
			out := []artist{}
			page := matched
			if offset < len(page) {
				page = page[offset:min(offset+limit, len(page))]
			} else {
				page = nil
			}
			for _, a := range page {
				av, _ := a["artistImageUrl"].(string)
				out = append(out, artist{Name: a["name"].(string),
					Count: a["albumCount"].(int), AvatarURL: av})
			}
			httpx.WriteJSON(w, 200, map[string]any{"items": out, "total": len(matched)})
			return
		}
		// Escaped LIKE + name_chars pre-filter (141k tracks:
		// the raw query made "%" match every artist and a CJK
		// substring seq-scanned; album search via ListItems
		// already had both guards).
		charsCond, charsArg, hasChars := mediaserver.NameCharsCond(q, 5)
		args := []any{d.musicLibraryID(r), mediaserver.EscapeLike(q), limit, offset}
		if hasChars {
			args = append(args, charsArg)
		}
		// Total for the truncation note (artists used to return
		// none, so a capped list looked complete).
		var artistTotal int
		countCond, _, _ := mediaserver.NameCharsCond(q, 3)
		countArgs := args[:2]
		if hasChars {
			countArgs = append(append([]any{}, args[:2]...), charsArg)
		}
		_ = d.Store.Pool().QueryRow(r.Context(), `
			SELECT count(*) FROM (
			  SELECT 1 FROM items i
			  WHERE i.type='audio' AND i.missing_rounds=0 AND i.library_id=$1
			    AND i.name LIKE '% - %'
			    AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')
			    AND ($2='' OR split_part(i.name,' - ',1) ILIKE '%'||$2||'%' ESCAPE '\' OR i.sort_name ILIKE $2||'%' ESCAPE '\')`+countCond+`
			  GROUP BY split_part(i.name,' - ',1)) t`, countArgs...).Scan(&artistTotal)
		rows, err := d.Store.Pool().Query(r.Context(), `
			SELECT split_part(i.name,' - ',1) AS artist, count(*) AS c,
			       coalesce(max(ma.avatar_url),'')
			FROM items i
			LEFT JOIN music_artists ma ON ma.name=split_part(i.name,' - ',1)
			WHERE i.type='audio' AND i.missing_rounds=0 AND i.library_id=$1
			  AND i.name LIKE '% - %'
			  AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')
			  AND ($2='' OR split_part(i.name,' - ',1) ILIKE '%'||$2||'%' ESCAPE '\' OR i.sort_name ILIKE $2||'%' ESCAPE '\')`+charsCond+`
			GROUP BY 1 ORDER BY c DESC, artist LIMIT $3 OFFSET $4`, args...)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		defer rows.Close()
		type artist struct {
			Name        string `json:"name"`
			Count       int    `json:"count"`
			AvatarURL   string `json:"avatar_url,omitempty"`
			Compilation bool   `json:"compilation,omitempty"`
		}
		out := []artist{}
		// 合辑归「群星/合辑」入口，不污染歌手列表；曲目歌手逐首保留。
		if q == "" && offset == 0 {
			var compCount int
			_ = d.Store.Pool().QueryRow(r.Context(), `
				SELECT count(*) FROM items i
				WHERE i.type='album' AND i.missing_rounds=0 AND i.library_id=$1
				  AND `+mediaserver.CompilationSQL(), d.musicLibraryID(r)).Scan(&compCount)
			if compCount > 0 {
				out = append(out, artist{Name: "群星/合辑", Count: compCount, Compilation: true})
			}
		}
		for rows.Next() {
			var a artist
			if err := rows.Scan(&a.Name, &a.Count, &a.AvatarURL); err == nil && a.Name != "" {
				out = append(out, a)
			}
		}
		httpx.WriteJSON(w, 200, map[string]any{"items": out, "total": artistTotal})
	})
	reg("GET /api/music/tracks", func(w http.ResponseWriter, r *http.Request) {
		limit, offset := musicPageParams(r)
		where, args := `AND i.library_id=$1`, []any{d.musicLibraryID(r)}
		if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
			// Escaped + sort_name (pinyin) + name_chars
			// pre-filter, same as album/ListItems search:
			// raw ILIKE made "%" match all 141k tracks,
			// pinyin queries found albums but never tracks,
			// and CJK substrings seq-scanned twice (count+page).
			args = append(args, mediaserver.EscapeLike(q))
			n := strconv.Itoa(len(args))
			where += ` AND (i.name ILIKE '%'||$` + n + `||'%' ESCAPE '\' OR i.sort_name ILIKE '%'||$` + n + `||'%' ESCAPE '\')`
			if cond, arg, ok := mediaserver.NameCharsCond(q, len(args)+1); ok {
				args = append(args, arg)
				where += cond
			}
			if names := d.pinyinArtistNames(r.Context(),
				&subCtx{lib: d.musicLibraryID(r)}, q); len(names) > 0 {
				args = append(args, names)
				where = strings.Replace(where,
					"AND (i.name ILIKE", "AND (split_part(i.name,' - ',1) = ANY($"+
						strconv.Itoa(len(args))+") OR i.name ILIKE", 1)
			}
		}
		if a := strings.TrimSpace(r.URL.Query().Get("artist")); a != "" {
			args = append(args, a)
			where += ` AND split_part(i.name,' - ',1)=$` + strconv.Itoa(len(args))
		}
		if r.URL.Query().Get("fav") == "1" {
			args = append(args, uid(r))
			where += ` AND EXISTS (SELECT 1 FROM play_states pf WHERE pf.item_id=i.id AND pf.user_id=$` +
				strconv.Itoa(len(args)) + ` AND pf.favorite)`
		}
		order := "i.name"
		if r.URL.Query().Get("random") == "1" {
			order = "random()"
			if len(args) == 1 && offset == 0 {
				// Full-library shuffle: page sampling instead
				// of sorting ~141k rows (B组3). Filtered
				// random keeps ORDER BY random() on the
				// already-narrowed set.
				tracks, total, err := d.musicTracksRandom(r, limit)
				if err != nil {
					httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
					return
				}
				httpx.WriteJSON(w, 200, map[string]any{"items": tracks, "total": total})
				return
			}
		}
		tracks, total, err := d.musicTracksOrdered(r, where, args, limit, offset, order)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]any{"items": tracks, "total": total})
	})
	regGuestRO("POST /api/media/items/{id}/favorite", d.favorite)
	reg("GET /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id, uid(r))
	})
	reg("HEAD /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id, 0)
	})
	reg("GET /api/media/items/{id}/poster", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.ServeItemPoster(w, r, id)
	})
	reg("GET /api/music/tracks/{id}/lyrics", d.musicLyrics)
	reg("GET /api/music/settings", d.adminOnly(d.handleMusicSettingsGet))
	reg("POST /api/music/settings", d.adminOnly(d.handleMusicSettingsPost))
	reg("POST /api/music/settings/retry-covers", d.adminOnly(d.handleMusicRetryCovers))
	reg("POST /api/music/settings/retry-lyrics", d.adminOnly(d.handleMusicRetryLyrics))
	reg("GET /api/music/settings/scrape-status", d.adminOnly(d.handleMusicScrapeStatus))
	reg("POST /api/music/settings/scrape-now", d.adminOnly(d.handleMusicScrapeNow))
	reg("POST /api/music/settings/scrape-stop", d.adminOnly(d.handleMusicScrapeStop))
	reg("POST /api/music/settings/cache-clear", d.adminOnly(d.handleMusicCacheClear))
	// Subsonic/Navidrome 兼容 (DS One): /rest/<endpoint>[.view]
	mux.HandleFunc("GET /rest/{ep}", d.navidromeGate(d.subsonic))
	mux.HandleFunc("POST /rest/{ep}", d.navidromeGate(d.subsonic))
	// Navidrome native API (DS One login: POST /auth/login)
	mux.HandleFunc("POST /auth/login", d.navidromeGate(d.navidromeLogin))
	mux.HandleFunc("GET /api/keepalive", d.navidromeGate(d.navidromeAPIKeepalive))
	mux.HandleFunc("GET /api/{res}", d.navidromeGate(d.navidromeAPI))
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.HandleFunc(m+" /api/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	}
	page, _ := staticFS.ReadFile("static/music.html")
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		// Inject the saved appearance theme into the first frame,
		// same placeholder/mechanism as the :8320 shell.
		mode, darkStyle, colorStyle := d.themeSettings(r.Context())
		html := strings.Replace(string(page), "/*__TESEA_THEME__*/",
			`window.__teseaTheme={mode:"`+mode+`",darkStyle:"`+darkStyle+`",colorStyle:"`+colorStyle+`"};`, 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(html))
	})
	return httpx.Chain(d.Log, httpx.CSRFGuard(auth.CookieName, mux))
}

// musicLyrics: 同目录 .lrc 优先，其次缓存表，缺失查 LRCLIB
// 并缓存（含负缓存）。返回 {synced, plain, source}。
func (d Deps) musicLyrics(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var name, path string
	if err := d.Store.Pool().QueryRow(r.Context(),
		`SELECT name,path FROM items WHERE id=$1 AND type='audio'`, id).Scan(&name, &path); err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "单曲不存在"})
		return
	}
	// 同目录 .lrc（STRM 同名或同目录 lyrics.lrc）。
	for _, cand := range []string{
		strings.TrimSuffix(path, filepath.Ext(path)) + ".lrc",
		filepath.Join(filepath.Dir(path), "lyrics.lrc"),
	} {
		if b, err := os.ReadFile(cand); err == nil && len(b) > 0 {
			httpx.WriteJSON(w, 200, map[string]string{
				"synced": string(b), "plain": "", "source": "local-lrc"})
			return
		}
	}
	var synced, plain, source string
	err := d.Store.Pool().QueryRow(r.Context(),
		`SELECT synced,plain,source FROM music_lyrics WHERE item_id=$1`, id).
		Scan(&synced, &plain, &source)
	if err == nil {
		httpx.WriteJSON(w, 200, map[string]string{
			"synced": synced, "plain": plain, "source": source})
		return
	}
	artist, title, _ := mediaserver.ParseTrackArtistTitle(name)
	if fetchedSynced, fetchedPlain, ferr := mediaserver.FetchLyricsMode(r.Context(), artist, title, d.Media.MusicSettings(r.Context())); ferr == nil {
		synced, plain, source = fetchedSynced, fetchedPlain, "lrclib"
		if synced == "" && plain == "" {
			source = "lrclib-miss"
		}
	}
	_, _ = d.Store.Pool().Exec(r.Context(), `
		INSERT INTO music_lyrics (item_id,synced,plain,source)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (item_id) DO UPDATE SET synced=$2,plain=$3,source=$4,updated_at=now()`,
		id, synced, plain, source)
	httpx.WriteJSON(w, 200, map[string]string{
		"synced": synced, "plain": plain, "source": source})
}

// musicTracksRandom is the 8360 full-library shuffle: count
// once, TABLESAMPLE SYSTEM a page slice, shuffle the sample.
// Widens until the page fills; 100% = plain ORDER BY random().
func (d Deps) musicTracksRandom(r *http.Request, limit int) ([]musicTrack, int, error) {
	lib := d.musicLibraryID(r)
	var total int
	if err := d.Store.Pool().QueryRow(r.Context(),
		`SELECT count(*) FROM items WHERE type='audio' AND missing_rounds=0 AND library_id=$1`,
		lib).Scan(&total); err != nil {
		return nil, 0, err
	}
	pct := samplePct(total, limit)
	for {
		rows, err := d.Store.Pool().Query(r.Context(), `
			SELECT i.id,i.name,coalesce(i.parent_id,0),coalesce(p.name,''),
			       coalesce(ps.favorite,false),i.added_at
			FROM items i`+sampleClause(pct)+`
			LEFT JOIN items p ON p.id=i.parent_id
			LEFT JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$2
			WHERE i.type='audio' AND i.missing_rounds=0 AND i.library_id=$1
			ORDER BY random() LIMIT $3`, lib, uid(r), limit)
		if err != nil {
			return nil, 0, err
		}
		out := []musicTrack{}
		for rows.Next() {
			var t musicTrack
			if err := rows.Scan(&t.ID, &t.Name, &t.AlbumID, &t.AlbumName, &t.Favorite, &t.AddedAt); err == nil {
				if i := strings.Index(t.Name, " - "); i > 0 {
					t.Artist = strings.TrimSpace(t.Name[:i])
				}
				out = append(out, t)
			}
		}
		rows.Close()
		if len(out) >= limit || pct >= 100 {
			return out, total, nil
		}
		pct = min(pct*4, 100)
	}
}
