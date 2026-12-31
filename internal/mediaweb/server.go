// Package mediaweb wires the :8320 watch web (UI + JSON API,
// cookie auth), the :8360 music web and the Emby-compatible
// media handler (served on :8240 via internal/server).
// Standard library net/http only.
package mediaweb

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/imagex"
	"github.com/cpx8906115/Tesee/core/loginlimit"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/accountadmin"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pinyin"
	"github.com/cpx8906115/Tesee/internal/settingsapi"
	"github.com/cpx8906115/Tesee/internal/store"
)

//go:embed static
var staticFS embed.FS

// webStaticFingerprint / webStaticPrecompress configure the
// :8320 static layer (core/httpx StaticAssets). Fingerprint
// order is historical (app.js, app.css, index.html) with
// music.html appended (B组): /static/music.html is reachable
// on this port too, and its ETag/immutable validator must
// cover its own content, not just the other three files.
// Both shells are precompressed so a direct /static/*.html
// hit gets the same gzip+ETag treatment as app.js/app.css
// instead of a per-request middleware compression pass.
var (
	webStaticFingerprint = []string{
		"static/app.js", "static/app.css",
		"static/index.html", "static/music.html",
		// C3: PWA icons shared with 8220/8360; an icon change
		// must bust the 8320 shell/static validators too.
		"static/icons/favicon-32.png", "static/icons/apple-touch-icon.png",
		"static/icons/icon-192.png", "static/icons/icon-512.png",
		"static/icons/icon-maskable-512.png",
	}
	webStaticPrecompress = []string{
		"app.js", "app.css", "index.html", "music.html",
	}
)

type Deps struct {
	Version  string
	Store    *store.Store
	Settings *store.Settings
	Auth     *auth.Service
	Media    *mediaserver.Service
	Log      *slog.Logger
	// LoginLimiter is the shared failed-login budget (same
	// instance as web + Emby) for the music password paths.
	LoginLimiter *loginlimit.Limiter
	// OnLoginSuccess, when set, fires after a successful
	// Navidrome /auth/login (new-IP TG reminder, wired in
	// main). Must not block. Nil = no hook. Subsonic
	// per-request password auth deliberately does not fire
	// it: that is not a login event and would write per
	// request.
	OnLoginSuccess func(r *http.Request, u *store.User, surface string)
	// subKVOverride is a test seam for Subsonic playlist/queue
	// storage; nil in production (Settings is used).
	subKVOverride subKV
}

// logRowsClose closes rows and logs a mid-iteration error.
func logRowsClose(what string, rows pgx.Rows) {
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Default().Warn("rows iteration incomplete", "what", what, "err", err)
	}
}

func fillURLs(items []mediaserver.Item) {
	mediaserver.FillImageURLs(items)
}

// notFound is the B4 unified 404 for this package's ends.
func (d Deps) notFound(surface string, port int) http.HandlerFunc {
	return httpx.NotFound(surface, port, func(r *http.Request) string {
		return d.adminURLSetting(r.Context())
	})
}

func uid(r *http.Request) int64 {
	if u := auth.UserFromContext(r.Context()); u != nil {
		return u.ID
	}
	return 0
}

// themeSettings reads the appearance choices saved on the
// :8220 settings page (ui_theme / ui_dark_style /
// ui_color_style) so the 8320 media web follows them —
// localStorage is per-origin, so it cannot carry the choice
// across ports. Values are enum-validated; anything else
// falls back to the dark/amber defaults.
func (d Deps) themeSettings(ctx context.Context) (mode, darkStyle, colorStyle string) {
	mode, darkStyle, colorStyle = "dark", "deepblack", "amber"
	if d.Settings == nil {
		return
	}
	vals, err := d.Settings.GetMany(ctx, []string{"ui_theme", "ui_dark_style", "ui_color_style"})
	if err != nil {
		return
	}
	switch vals["ui_theme"] {
	case "light", "dark", "system":
		mode = vals["ui_theme"]
	}
	if vals["ui_dark_style"] == "deepblue" {
		darkStyle = "deepblue"
	}
	if vals["ui_color_style"] == "vivid" {
		colorStyle = "vivid"
	}
	return
}

// WebHandler builds the web UI + API mux (port 8320 default).
// Since the FBZ A+B核心 round (2026-12-21) :8320 carries
// management again — library admin, rule-library editor,
// settings, users/API keys, logs — with the guest account
// true read-only and cloud-drive binding still :8220-only
// (cloudsvc is not mounted here; collection auto-generate
// also stays :8220). Unmounted /api/ paths 404 via the
// catch-alls below.
func WebHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAuth(fn))
	}
	// regGuestRO is reg plus the guest read-only guard for the
	// per-user write endpoints: the guest account may browse
	// and play but never persists favorite/progress/played
	// state (访客真只读）.
	regGuestRO := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAuth(
			auth.GuestReadOnly(d.Settings, fn)))
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "name": "Tesea", "version": d.Version})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := d.Store.Ping(ctx); err != nil {
			httpx.WriteJSON(w, 503, map[string]any{"ok": false})
			return
		}
		v, _ := d.Store.SchemaVersion(ctx)
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "schema": v})
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]string{"name": "Tesea", "version": d.Version})
	})
	// Appearance theme (not sensitive): lets an open 8320 tab
	// pick up a theme change made on :8220 when it regains
	// focus. ETag/304 revalidation in serveTheme (shell.go).
	mux.HandleFunc("GET /api/theme", d.serveTheme)
	mux.HandleFunc("GET /api/auth/status", d.Auth.HandleStatus)
	mux.HandleFunc("POST /api/auth/setup", d.Auth.HandleSetup)
	mux.HandleFunc("POST /api/auth/login", d.Auth.HandleLogin)
	mux.HandleFunc("POST /api/auth/logout", d.Auth.HandleLogout)
	reg("GET /api/auth/me", d.Auth.HandleMe)
	// Shared guest guard (auth.ChangeCredentialsHandler): the
	// guest account cannot rename itself / rotate its password
	// on either port.
	reg("POST /api/auth/credentials", auth.ChangeCredentialsHandler(d.Settings, d.Auth))

	// Media core API: library read+admin, rule libraries
	// (per-viewer permissions), item read+admin scrape,
	// versions, runtime/people backfill admin.
	d.Media.RegisterWeb(mux, d.Auth.RequireAuth, d.Auth.RequireAdmin)

	// 通用设置 (admin; same handlers + guest-disabler
	// reconciliation as :8220).
	mux.Handle("GET /api/settings",
		d.Auth.RequireAdmin(settingsapi.ListHandler(d.Settings)))
	mux.Handle("PUT /api/settings/{key}", d.Auth.RequireAdmin(
		settingsapi.PutHandler(d.Settings, auth.GuestDisabler(d.Auth))))
	// 用户 / API 密钥 (admin).
	if d.Store != nil {
		accountadmin.Deps{Store: d.Store}.Register(mux, d.Auth.RequireAdmin)
	}
	// 日志合并 + 清空 (admin, same semantics as :8220).
	mux.Handle("GET /api/logs", d.Auth.RequireAdmin(http.HandlerFunc(d.logs)))
	mux.Handle("POST /api/logs/clear", d.Auth.RequireAdmin(http.HandlerFunc(d.clearLogs)))

	reg("GET /api/home", d.home)
	reg("GET /api/stats", d.stats)
	reg("GET /api/prefs", d.getPrefs)
	reg("PUT /api/prefs", d.putPrefs)
	reg("GET /api/history", d.history)
	reg("GET /api/missing", d.missing)
	reg("GET /api/favorites", d.favorites)
	reg("GET /api/search", d.search)
	reg("GET /api/search/hot", d.searchHot)
	regGuestRO("POST /api/media/items/{id}/favorite", d.favorite)
	reg("GET /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id, uid(r))
	})
	reg("HEAD /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id, 0)
	})
	regGuestRO("POST /api/media/items/{id}/progress", d.progress)
	regGuestRO("POST /api/media/items/{id}/played", d.played)
	// Collections: reads only on :8320. Auto-generate stays on
	// :8220 (internal/server, same path); manual CRUD had no UI
	// and was removed 2026-12-16 B组， existing manual rows stay
	// readable here.
	reg("GET /api/collections", d.listCollections)
	reg("GET /api/collections/{id}", d.getCollection)
	// The per-method catch-alls keep every
	// unmounted /api/ path a plain 404 (ServeMux would
	// otherwise answer 405 where a read pattern shares the
	// path, e.g. POST /api/libraries; a method-less "/api/"
	// pattern would conflict with the SPA's "GET /").
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.Handle(method+" /api/", d.notFound("媒体 8320", 8320))
	}

	// Static SPA: shared static layer (core/httpx, same as the
	// admin UI) — content-hash fingerprint (not the version
	// string — a JS-only fix between versions must bust caches
	// too), precompressed gzip variants built once at startup,
	// immutable caching for fingerprinted requests and ETag/304
	// revalidation for unversioned ones.
	staticAssets := httpx.NewStaticAssets(staticFS,
		webStaticFingerprint, webStaticPrecompress)
	assetV := staticAssets.Version
	mux.Handle("GET /static/", staticAssets.Handler())
	indexHTML, _ := staticFS.ReadFile("static/index.html")
	indexHTML = []byte(strings.NewReplacer(
		`"/static/app.css"`, `"/static/app.css?v=`+assetV+`"`,
		`"/static/app.js"`, `"/static/app.js?v=`+assetV+`"`,
	).Replace(string(indexHTML)))
	// Themed shell variants (shell.go): rendered+precompressed
	// once per theme combination, ETag/304 on revalidation.
	// The fingerprint covers app.js/app.css/index.html, so an
	// asset-only change also busts the shell validator.
	var shell *themedShell
	if indexHTML != nil {
		shell = newThemedShell("8320", assetV, indexHTML)
		shell.version = d.Version
	}
	mux.HandleFunc("GET /manifest.webmanifest",
		d.pwaManifest("Tesea 媒体", "电影、剧集与合集观看"))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		// B4: the SPA shell lives at / only (hash routing);
		// any other path is the unified 404, not a silent
		// shell that boots to home and hides the bad link.
		if r.URL.Path != "/" {
			d.notFound("媒体 8320", 8320)(w, r)
			return
		}
		if shell == nil {
			http.Error(w, "ui not built", 500)
			return
		}
		shell.serve(w, r, d)
	})
	return httpx.Chain(d.Log, httpx.CSRFGuard(auth.CookieName, mux))
}

// MediaHandler builds the Emby-compatible mux.
func MediaHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "name": "Tesea", "version": d.Version})
	})
	mux.Handle("/", d.Media.EmbyHandler())
	// Media port gets the same content-type-aware gzip as
	// Tesea (2026-12-15 A组): Emby Items JSON compresses,
	// poster/stream bytes (image/*, Range) pass through.
	return httpx.Chain(d.Log, mux)
}

type libraryCard struct {
	mediaserver.Library
	CoverURL string   `json:"cover_url,omitempty"`
	Covers   []string `json:"covers,omitempty"`
}

// nonNilItems keeps empty home shelves as [] in JSON, never
// null (a failed section query leaves the slice nil).
func nonNilItems(items []mediaserver.Item) []mediaserver.Item {
	if items == nil {
		return []mediaserver.Item{}
	}
	return items
}

// homeCacheEntry is the cacheable part of the 8320 home
// payload: library cards, hero, recent and shelves. These
// only move when a scan/archive lands, but building them
// costs ~15 list queries (~1s wall on the 0.95-core cap,
// B组 2026-12-25), so they are cached per user for 30s.
// Resume is never cached: continue-watching must reflect a
// just-stopped playback immediately. Played badges inside
// cached shelves may lag one TTL, same口径 as the 45s
// library-stats cache.
type homeCacheEntry struct {
	cards   []libraryCard
	hero    []mediaserver.Item
	recent  []mediaserver.Item
	shelves []homeShelf
	stats   homeStats
	at      time.Time
}

var homeCache = struct {
	sync.Mutex
	byKey map[string]*homeCacheEntry
}{byKey: map[string]*homeCacheEntry{}}

const homeCacheTTL = 30 * time.Second

func cloneItems(in []mediaserver.Item) []mediaserver.Item {
	if in == nil {
		return nil
	}
	return append([]mediaserver.Item(nil), in...)
}

func (e *homeCacheEntry) clone() *homeCacheEntry {
	out := *e
	out.cards = append([]libraryCard(nil), e.cards...)
	out.hero = cloneItems(e.hero)
	out.recent = cloneItems(e.recent)
	out.shelves = make([]homeShelf, len(e.shelves))
	for i, sh := range e.shelves {
		sh.Items = cloneItems(sh.Items)
		out.shelves[i] = sh
	}
	return &out
}

func (d Deps) home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := uid(r)
	viewer := d.viewerOf(r)

	// Resume runs fresh on every load, concurrently with a
	// possible cold cache build.
	var resume []mediaserver.Item
	resumeDone := make(chan struct{})
	go func() {
		defer logx.Recover(d.Log, "home-resume")
		defer close(resumeDone)
		resume, _, _ = d.Media.ListItems(ctx, mediaserver.ItemFilter{
			Resume: true, Types: []string{mediaserver.ItemMovie, mediaserver.ItemEpisode, mediaserver.ItemVideo},
			Sort: "played_desc", Limit: 24, UserID: userID, SkipTotal: true,
		})
	}()

	// The cache key carries the store identity (never serve
	// one database's home from another's cache) plus a
	// library signature: ListLibraries is itself cached and
	// invalidated on library edits/scans, so hiding a library
	// or landing new items changes the signature and rebuilds
	// immediately instead of lagging the full 30s TTL.
	libs, err := d.Media.ListLibraries(ctx)
	if err != nil {
		<-resumeDone
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	var sig strings.Builder
	for _, lib := range libs {
		fmt.Fprintf(&sig, "%d:%s:%s:%v:%d:%d:%d;",
			lib.ID, lib.Name, lib.Type, lib.HomeHidden,
			lib.SortOrder, lib.ItemCount, lib.UpdatedAt.UnixNano())
	}
	key := fmt.Sprintf("%p|%d|%v|%v|%s",
		d.Store, userID, viewer.IsAdmin, viewer.IsGuest, sig.String())

	homeCache.Lock()
	entry, ok := homeCache.byKey[key]
	if ok && time.Since(entry.at) < homeCacheTTL {
		entry = entry.clone()
		homeCache.Unlock()
	} else {
		// Cold build under the lock (singleflight, like
		// libsMu): concurrent home loads queue once, then
		// hit the fresh cache instead of stampeding PG.
		built, err := d.buildHomeCache(ctx, userID, viewer, libs)
		if err != nil {
			homeCache.Unlock()
			<-resumeDone
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		if len(homeCache.byKey) >= 32 {
			homeCache.byKey = map[string]*homeCacheEntry{}
		}
		homeCache.byKey[key] = built
		entry = built.clone()
		homeCache.Unlock()
	}
	<-resumeDone
	fillURLs(resume)
	d.Media.AttachQualityBadges(ctx, resume)
	mediaserver.SlimListItems(resume, false)
	httpx.WriteJSON(w, 200, map[string]any{
		"libraries": entry.cards, "hero": nonNilItems(entry.hero),
		"resume": nonNilItems(resume), "recent": nonNilItems(entry.recent),
		"recent_audio": []mediaserver.Item{},
		"shelves":      entry.shelves,
		"stats":        entry.stats,
	})
}

// buildHomeCache builds the cacheable home sections. Cards,
// hero, recent and shelves query concurrently (shelves used
// to run as a second serial phase after the sections).
func (d Deps) buildHomeCache(ctx context.Context, userID int64, viewer mediaserver.RuleViewer, libs []mediaserver.Library) (*homeCacheEntry, error) {
	zero := int64(0)
	top := []string{mediaserver.ItemMovie, mediaserver.ItemSeries, mediaserver.ItemVideo}
	// 8320 home is film/TV only (用户 2026-12-22): music and
	// audiobooks live on the 8360 music end, so no audio types
	// in any home shelf (resume/recent/covers).
	cards := make([]libraryCard, len(libs))
	var hero, recent []mediaserver.Item
	var shelves []homeShelf
	var wg sync.WaitGroup
	for i, lib := range libs {
		wg.Add(1)
		go func(i int, lib mediaserver.Library) {
			defer logx.Recover(d.Log, "home-library-card")
			defer wg.Done()
			card := libraryCard{Library: lib}
			items, _, err := d.Media.ListItems(ctx, mediaserver.ItemFilter{
				LibraryID: lib.ID, ParentID: &zero, Types: top,
				Sort: "rating_desc", Limit: 4, UserID: userID, SkipTotal: true,
			})
			if err == nil {
				for _, it := range items {
					card.Covers = append(card.Covers, fmt.Sprintf("/api/media/items/%d/poster?w=342", it.ID))
				}
				if len(items) > 0 {
					card.CoverURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=780", items[0].ID)
				}
			}
			cards[i] = card
		}(i, lib)
	}
	section := func(dst *[]mediaserver.Item, f mediaserver.ItemFilter) {
		wg.Add(1)
		go func() {
			defer logx.Recover(d.Log, "home-section")
			defer wg.Done()
			*dst, _, _ = d.Media.ListItems(ctx, f)
		}()
	}
	// Shelf collapse: marked two-part sets are one card on
	// hero/recent/shelves, same口径 as Emby/8320 library.
	section(&hero, mediaserver.ItemFilter{
		ParentID: &zero, Types: top, Sort: "rating_desc", Limit: 24, UserID: userID, SkipTotal: true,
		ExcludeBoxSetMembers: mediaserver.CollapseMarked,
		InjectBoxSets:        mediaserver.CollapseMarked,
	})
	section(&recent, mediaserver.ItemFilter{
		ParentID: &zero, Types: top, Sort: "added_desc", Limit: 24, UserID: userID, SkipTotal: true,
		ExcludeBoxSetMembers: mediaserver.CollapseMarked,
		InjectBoxSets:        mediaserver.CollapseMarked,
	})
	wg.Add(1)
	go func() {
		defer logx.Recover(d.Log, "home-shelves")
		defer wg.Done()
		shelves = d.homeShelves(ctx, libs, viewer)
	}()
	wg.Wait()
	// Identity invariant: one card per TMDB identity across
	// libraries, canonical shell wins — a same-identity small
	// wrong-art shell never fronts hero/recent.
	hero = d.Media.DedupeIdentityCards(ctx, hero)
	recent = d.Media.DedupeIdentityCards(ctx, recent)
	// Hero needs a backdrop + overview; keep the best few.
	heroOut := hero[:0]
	for _, it := range hero {
		if it.BackdropPath != "" && it.Overview != "" {
			heroOut = append(heroOut, it)
		}
		if len(heroOut) >= 6 {
			break
		}
	}
	// Poster prewarm (B4): hero backdrops + recent posters
	// into the image cache in the background, so the poster
	// wall does not pay thumbnail generation on first paint.
	d.warmHomeImages(heroOut, recent)
	for _, list := range [][]mediaserver.Item{heroOut, recent} {
		fillURLs(list)
		d.Media.AttachQualityBadges(ctx, list)
	}
	// Hero backdrop at w1280 (FillImageURLs gives the w780
	// shelf size): the hero is a near-fullscreen cover crop,
	// w780 upscales ~3x on a retina phone and reads as blur.
	// The frontend srcset upgrades further via w=1920.
	for i := range heroOut {
		if heroOut[i].BackdropURL != "" {
			artID := heroOut[i].ID
			if heroOut[i].Type == mediaserver.ItemBoxSet {
				artID = heroOut[i].CoverItemID
			}
			heroOut[i].BackdropURL = fmt.Sprintf(
				"/api/media/items/%d/backdrop?w=1280", artID)
		}
	}
	mediaserver.SlimListItems(heroOut, true)
	mediaserver.SlimListItems(recent, false)
	return &homeCacheEntry{
		cards: cards, hero: heroOut, recent: recent,
		shelves: shelves, stats: statsFromLibraries(libs),
		at: time.Now(),
	}, nil
}

// warmHomeImages prewarms the image cache for the home
// hero backdrops (w1280) and recent posters (w342) in the
// background at bounded concurrency (thumbnail decode on the
// 1.05-core cap must not starve playback): the first poster
// wall paint then serves from cache instead of generating
// ~20 thumbnails inline (B4, 2026-12-25). Already-cached
// variants are a stat inside imagex.Warm.
func (d Deps) warmHomeImages(hero, recent []mediaserver.Item) {
	type job struct {
		path string
		w    int
	}
	var jobs []job
	for _, it := range hero {
		if it.BackdropPath != "" {
			jobs = append(jobs, job{it.BackdropPath, 1280})
		}
	}
	for _, it := range recent {
		if it.PosterPath != "" && len(jobs) < 24 {
			jobs = append(jobs, job{it.PosterPath, 342})
		}
	}
	if len(jobs) == 0 {
		return
	}
	logx.Go(d.Log, "home-image-warm", func() {
		sem := make(chan struct{}, 2)
		var wg sync.WaitGroup
		for _, j := range jobs {
			wg.Add(1)
			sem <- struct{}{}
			go func(j job) {
				defer logx.Recover(d.Log, "home-image-warm-one")
				defer wg.Done()
				defer func() { <-sem }()
				ctx, cancel := context.WithTimeout(
					context.Background(), 30*time.Second)
				defer cancel()
				imagex.Warm(ctx, j.path,
					imagex.SizeReq{W: j.w, Quality: 82, Format: "jpg"}, d.Log)
			}(j)
		}
		wg.Wait()
	})
}

// favorites pages the user's favorites (the home favorites
// shelf was dropped in B组）: limit/offset with real total.
// Film/TV only, same口径 as watch history (0.10.52/0.10.53):
// music favorited on 8360 stays on 8360. Display filter
// only, favorite rows are untouched.
func (d Deps) favorites(w http.ResponseWriter, r *http.Request) {
	limit, offset := 60, 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, 200)
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	items, total, err := d.Media.ListItems(r.Context(), mediaserver.ItemFilter{
		Favorite: true, Sort: "added_desc", Limit: limit, Offset: offset,
		Cursor:              r.URL.Query().Get("cursor"),
		UserID:              uid(r),
		ExcludeTypes:        []string{"audio", "album", "audiobook"},
		ExcludeLibraryTypes: []string{"music", "audiobooks"},
		// A favorited part presents its set as one card.
		ExcludeBoxSetMembers: mediaserver.CollapseMarked,
		InjectBoxSets:        mediaserver.CollapseMarked,
	})
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if items == nil {
		items = []mediaserver.Item{}
	}
	fillURLs(items)
	d.Media.AttachQualityBadges(r.Context(), items)
	mediaserver.SlimListItems(items, false)
	nextCursor := ""
	if len(items) > 0 && len(items) >= limit {
		nextCursor = mediaserver.CursorFor("added_desc", &items[len(items)-1])
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset,
		"next_cursor": nextCursor,
	})
}

// search: name/sort_name substring (ListItems) over top-level
// movie/series/video/album/audiobook (plus orphan audio leaves),
// then works credited to a person whose name matches (演员名),
// then pinyin-initials matching over top-level titles (in-memory
// index, 5min cache; titles arrive via the 15min sync, and name
// search covers the gap). The UI placeholder promises all three;
// the backend used to only do the first for movie/series/video.
//
// searchTypes is the top-level type set search covers. It must
// stay in lockstep with mediaserver.TopLevelSearchIDs (the
// dedupe set) and the pinyin index query below.
var searchTypes = []string{
	mediaserver.ItemMovie, mediaserver.ItemSeries, mediaserver.ItemVideo,
	mediaserver.ItemAlbum, mediaserver.ItemAudiobook, mediaserver.ItemAudio,
}
var (
	pinyinMu    sync.RWMutex
	pinyinIndex []pinyinEntry
	pinyinAt    time.Time
	// pinyinBuildMu singleflights index rebuilds: a burst of
	// searches on a stale index previously each ran the full
	// titles query + Positions computation concurrently.
	pinyinBuildMu sync.Mutex
)

type pinyinEntry struct {
	id        int64
	positions []string // precomputed pinyin candidate initials
}

func (d Deps) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		httpx.WriteJSON(w, 200, map[string]any{"items": []mediaserver.Item{}, "total": 0})
		return
	}
	limit := 60
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 200 {
		limit = n
	}
	offset := 0
	if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
		offset = n
	}
	// quick=1 is the typeahead dropdown (renders 8 rows): it
	// must not pay the full search page's bill per keystroke —
	// COUNT, the all-matches dedupe scan (TopLevelSearchIDs
	// materialises every match) and quality badges. Name
	// matches still page from the DB and the actor/pinyin
	// tails still fill a short page; only the total is
	// approximate (len) and tail dedupe is page-local.
	quick := r.URL.Query().Get("quick") == "1"
	if quick && limit > 8 {
		limit = 8
	}
	zero := int64(0)
	// Shelf collapse: marked two-part sets search as one
	// BoxSet card (display/member names match), same口径 as
	// Emby search.
	items, total, err := d.Media.ListItems(r.Context(), mediaserver.ItemFilter{
		ParentID: &zero, Search: q, Sort: "added_desc", Limit: limit, Offset: offset, UserID: uid(r),
		Types: searchTypes, SkipTotal: quick,
		ExcludeBoxSetMembers: mediaserver.CollapseMarked,
		InjectBoxSets:        mediaserver.CollapseMarked,
	})
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	nameTotal := total
	seen := map[int64]bool{}
	for _, it := range items {
		seen[it.ID] = true
	}
	// Dedupe the actor/pinyin tails against ALL name matches,
	// not this page only: a name match on page 2 previously
	// reappeared as an extra (duplicate row + inflated total).
	if allIDs, err := d.Media.TopLevelSearchIDs(r.Context(), q, uid(r)); !quick && err == nil {
		for _, id := range allIDs {
			seen[id] = true
		}
		nameTotal = len(allIDs)
	} else {
		slog.Default().Warn("search dedupe ids failed", "err", err)
	}
	// The combined result is name matches first (paged by the
	// DB), then actor-only matches, then pinyin-only matches,
	// so limit/offset pages the whole set and results past the
	// first page stay reachable. Only the slice this page
	// needs is materialised.
	// Tails carry items, not just ids: a marked set's card is
	// a pseudo item (negative id) in the actor/pinyin tails
	// too, deduped against the name set by that id.
	var extra []mediaserver.Item
	appendExtra := func(tail []mediaserver.Item) {
		for _, it := range tail {
			if !seen[it.ID] {
				seen[it.ID] = true
				extra = append(extra, it)
			}
		}
	}
	appendExtra(d.actorSearchItems(r.Context(), q, uid(r)))
	if isASCIIletters(q) {
		// Cap the pinyin tail well past any real library's
		// initials collisions; the index scan itself is the
		// same either way.
		appendExtra(d.pinyinSearchItems(r.Context(), strings.ToLower(q), 10000, uid(r)))
	}
	total = nameTotal + len(extra)
	if len(items) < limit && len(extra) > 0 {
		start := 0
		if offset >= nameTotal {
			start = offset - nameTotal
		}
		if start < len(extra) {
			end := min(start+limit-len(items), len(extra))
			items = append(items, extra[start:end]...)
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	if items == nil {
		items = []mediaserver.Item{}
	}
	fillURLs(items)
	if !quick {
		d.Media.AttachQualityBadges(r.Context(), items)
	}
	mediaserver.SlimListItems(items, false)
	// 热搜/最近搜索 feed (async, never blocks the response).
	d.recordSearchTerm(uid(r), q)
	httpx.WriteJSON(w, 200, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset,
	})
}

// actorSearchItems returns top-level works credited to a person
// whose name/sort_name contains q (演员名 search). Person
// lookup is a direct people-table query (name trigram index);
// the works query reuses ListItems' PersonIDs predicate, which
// already handles credits held by a series/season row or a
// merge-group sibling shell. Failures degrade to no actor tail
// (name/pinyin results still serve) and log at Warn. The works
// list caps at ListItems' 1000-row page limit — past any real
// person's credited top-level works in this library.
func (d Deps) actorSearchItems(ctx context.Context, q string, userID int64) []mediaserver.Item {
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
	rows, err := d.Store.Pool().Query(ctx, `
SELECT id FROM people
WHERE (name ILIKE '%' || $1 || '%' ESCAPE '\'
    OR sort_name ILIKE '%' || $1 || '%' ESCAPE '\')
  AND EXISTS (SELECT 1 FROM item_people ip WHERE ip.person_id = people.id)
ORDER BY lower(name), id LIMIT 50`, esc)
	if err != nil {
		slog.Default().Warn("actor search people query failed", "err", err)
		return nil
	}
	var personIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			slog.Default().Warn("actor search people scan failed", "err", err)
			continue
		}
		personIDs = append(personIDs, id)
	}
	logRowsClose("actorSearchItems people", rows)
	if len(personIDs) == 0 {
		return nil
	}
	zero := int64(0)
	works, _, err := d.Media.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &zero, PersonIDs: personIDs, Types: searchTypes,
		Sort: "added_desc", Limit: 1000, UserID: userID, SkipTotal: true,
		ExcludeBoxSetMembers: mediaserver.CollapseMarked,
		InjectBoxSets:        mediaserver.CollapseMarked,
	})
	if err != nil {
		slog.Default().Warn("actor search works query failed", "err", err)
		return nil
	}
	return works
}

// pinyinSearchItems materialises pinyin tail ids (negative =
// collapsed BoxSet card) in match order.
func (d Deps) pinyinSearchItems(ctx context.Context, q string, limit int, userID int64) []mediaserver.Item {
	ids := d.pinyinSearch(ctx, q, limit)
	if len(ids) == 0 {
		return nil
	}
	var itemIDs, collIDs []int64
	for _, id := range ids {
		if id < 0 {
			collIDs = append(collIDs, -id)
		} else {
			itemIDs = append(itemIDs, id)
		}
	}
	byID := map[int64]mediaserver.Item{}
	if items, err := d.Media.GetItemsByIDs(ctx, itemIDs, userID); err == nil {
		for _, it := range items {
			byID[it.ID] = it
		}
	}
	if cards, err := d.Media.BoxSetPseudoItems(ctx, collIDs, userID); err == nil {
		for _, it := range cards {
			byID[it.ID] = it
		}
	}
	out := make([]mediaserver.Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	return out
}

func isASCIIletters(s string) bool {
	if len(s) < 2 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func (d Deps) pinyinSearch(ctx context.Context, q string, limit int) []int64 {
	pinyinMu.RLock()
	idx, stale := pinyinIndex, time.Since(pinyinAt) > 5*time.Minute
	pinyinMu.RUnlock()
	if idx == nil || stale {
		// Singleflight: one goroutine rebuilds, the rest wait
		// and reuse its result (double-checked under the lock).
		pinyinBuildMu.Lock()
		pinyinMu.RLock()
		idx, stale = pinyinIndex, time.Since(pinyinAt) > 5*time.Minute
		pinyinMu.RUnlock()
		if idx == nil || stale {
			// Shelf collapse: marked set members leave the
			// index; the set itself enters under its display
			// name with a negative pseudo id.
			rows, err := d.Store.Pool().Query(ctx,
				`SELECT id, name FROM items i WHERE i.parent_id IS NULL AND i.missing_rounds=0 AND i.type IN ('movie','series','video','album','audiobook','audio')
AND (i.type<>'series' OR EXISTS (SELECT 1 FROM items e WHERE e.series_id=i.id AND e.type='episode' AND e.missing_rounds=0)) AND `+
					mediaserver.CanonicalShellSQL("i")+
					` AND `+mediaserver.CollapseMemberExclusionSQL(mediaserver.CollapseMarked)+`
UNION ALL
SELECT -c.id, COALESCE(NULLIF(c.display_name,''), c.name)
FROM collections c WHERE c.collapse_shelf
  AND EXISTS (SELECT 1 FROM collection_items ci
    JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
    WHERE ci.collection_id=c.id)`)
			if err != nil {
				slog.Default().Warn("pinyin index query failed", "err", err)
			} else {
				fresh := make([]pinyinEntry, 0, len(idx))
				for rows.Next() {
					var id int64
					var title string
					if err := rows.Scan(&id, &title); err != nil {
						slog.Default().Warn("pinyin index scan failed", "err", err)
						continue
					}
					fresh = append(fresh, pinyinEntry{id, pinyin.Positions(title)})
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					slog.Default().Warn("pinyin index incomplete", "err", err)
				} else {
					pinyinMu.Lock()
					pinyinIndex, pinyinAt = fresh, time.Now()
					idx = pinyinIndex
					pinyinMu.Unlock()
				}
			}
		}
		pinyinBuildMu.Unlock()
	}

	var prefix, substr []int64
	for _, e := range idx {
		switch pinyin.MatchPositions(e.positions, q) {
		case 2:
			prefix = append(prefix, e.id)
		case 1:
			substr = append(substr, e.id)
		}
		if len(prefix) >= limit {
			break
		}
	}
	out := append(prefix, substr...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (d Deps) favorite(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Favorite bool `json:"favorite"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	if err := d.Media.SetFavorite(r.Context(), uid(r), id, body.Favorite); err != nil {
		if errors.Is(err, mediaserver.ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true, "favorite": body.Favorite})
}

func (d Deps) progress(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		PositionTicks int64  `json:"position_ticks"`
		DurationTicks int64  `json:"duration_ticks"`
		Event         string `json:"event"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	it, err := d.Media.GetItem(r.Context(), id, uid(r))
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	// Playable() is the item-type口径 (movie/episode/video/
	// audio); a movie/episode-only check here rejected every
	// audio/video progress report with 400, so they never
	// reached continue-watching.
	if !it.Playable() {
		httpx.WriteJSON(w, 400, map[string]string{"error": "该类型不可播放"})
		return
	}
	event := body.Event
	if event == "" {
		event = "progress"
	}
	if err := d.Media.UpdateProgressWithDuration(r.Context(), uid(r), it, body.PositionTicks, body.DurationTicks, event, r.UserAgent()); err != nil {
		if errors.Is(err, mediaserver.ErrInvalidProgress) {
			httpx.WriteJSON(w, 400, map[string]string{"error": "播放进度无效"})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true})
}

// played marks an item played/unplayed. The player calls it on
// 'ended' so runtime=0 items (no 90% crossing possible) still
// leave continue-watching.
func (d Deps) played(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Played bool `json:"played"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	if err := d.Media.SetPlayed(r.Context(), uid(r), id, body.Played); err != nil {
		if errors.Is(err, mediaserver.ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "服务器内部错误"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true, "played": body.Played})
}

// --- collections ---

type collection struct {
	ID               int64     `json:"id"`
	Name             string    `json:"name"` // effective display name
	Overview         string    `json:"overview,omitempty"`
	Source           string    `json:"source"`
	TmdbCollectionID int64     `json:"tmdb_collection_id,omitempty"`
	CollapseShelf    bool      `json:"collapse_shelf,omitempty"`
	ItemCount        int       `json:"item_count"`
	CoverURL         string    `json:"cover_url,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// listCollections pages like favorites/search (limit/offset +
// real total). It used to return every collection in one array:
// with 509 auto-generated collections the 8320 collections page
// rendered 509 poster cards at once and the home shelf fetched
// the whole list just to slice 14 — on the phone webview that
// page could fail to open at all (2026-12-20).
func (d Deps) listCollections(w http.ResponseWriter, r *http.Request) {
	// Legacy shape: a page loaded before the pagination change
	// (still open across a deploy restart) calls without
	// limit/offset and expects a plain array; answering the
	// paged object made it render 「暂无合集」 over 509 real
	// collections (2026-12-20). Serve those clients the old
	// array shape, capped at the default page size so the
	// stale page stays light; current clients always pass
	// limit and get {items,total,limit,offset}.
	legacy := r.URL.Query().Get("limit") == "" && r.URL.Query().Get("offset") == ""
	limit, offset := 60, 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, 200)
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	var total int
	if err := d.Store.Pool().QueryRow(r.Context(),
		`SELECT count(*) FROM collections`).Scan(&total); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT c.id, COALESCE(NULLIF(c.display_name,''), c.name), c.overview, c.source, c.tmdb_collection_id, c.collapse_shelf, c.created_at,
       count(DISTINCT CASE
         WHEN i.type IN ('series','movie')
           AND i.identity_key<>''
         THEN i.type || ':g:' || i.library_id || ':' || i.identity_key
         WHEN i.id IS NOT NULL THEN i.type || ':id:' || i.id END),
       COALESCE((SELECT ci2.item_id FROM collection_items ci2
                 JOIN items i2 ON i2.id=ci2.item_id AND i2.missing_rounds=0
                 WHERE ci2.collection_id=c.id ORDER BY ci2.sort, ci2.added_at LIMIT 1), 0)
FROM collections c
LEFT JOIN collection_items ci ON ci.collection_id=c.id
LEFT JOIN items i ON i.id=ci.item_id AND i.missing_rounds=0
GROUP BY c.id ORDER BY COALESCE(NULLIF(c.display_name,''), c.name), c.id LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer logRowsClose("listCollections", rows)
	out := []collection{}
	for rows.Next() {
		var c collection
		var coverID int64
		if err := rows.Scan(&c.ID, &c.Name, &c.Overview, &c.Source, &c.TmdbCollectionID, &c.CollapseShelf, &c.CreatedAt, &c.ItemCount, &coverID); err != nil {
			slog.Default().Warn("collection scan failed", "err", err)
			continue
		}
		if coverID > 0 {
			c.CoverURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", coverID)
		}
		out = append(out, c)
	}
	if legacy {
		httpx.WriteJSON(w, 200, out)
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"items": out, "total": total, "limit": limit, "offset": offset,
	})
}

// redactCollectionItems applies the item-detail redaction to
// collection members: ordinary/guest accounts get the file
// name only and never source_path (the full filesystem/cloud
// path is management detail). This endpoint previously
// returned both verbatim to every account.
func redactCollectionItems(items []mediaserver.Item, u *store.User) {
	if u != nil && u.IsAdmin {
		return
	}
	for i := range items {
		if j := strings.LastIndex(items[i].Path, "/"); j >= 0 {
			items[i].Path = items[i].Path[j+1:]
		}
		items[i].SourcePath = ""
	}
}

func (d Deps) getCollection(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var c collection
	err := d.Store.Pool().QueryRow(r.Context(),
		`SELECT id, COALESCE(NULLIF(display_name,''), name), overview, source, tmdb_collection_id, collapse_shelf, created_at
		 FROM collections WHERE id=$1`, id).
		Scan(&c.ID, &c.Name, &c.Overview, &c.Source, &c.TmdbCollectionID, &c.CollapseShelf, &c.CreatedAt)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "collection not found"})
		return
	}
	rows, err := d.Store.Pool().Query(r.Context(),
		`SELECT item_id FROM collection_items WHERE collection_id=$1 ORDER BY sort, added_at`, id)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	var ids []int64
	for rows.Next() {
		var itemID int64
		if err := rows.Scan(&itemID); err != nil {
			slog.Default().Warn("collection item scan failed", "err", err)
			continue
		}
		ids = append(ids, itemID)
	}
	logRowsClose("getCollection items", rows)
	items := []mediaserver.Item{}
	if len(ids) > 0 {
		ids = d.Media.CanonicalShellIDs(r.Context(), ids)
		items, _ = d.Media.GetItemsByIDs(r.Context(), ids, uid(r))
		fillURLs(items)
		d.Media.AttachQualityBadges(r.Context(), items)
		redactCollectionItems(items, auth.UserFromContext(r.Context()))
	}
	c.ItemCount = len(items)
	httpx.WriteJSON(w, 200, map[string]any{
		"id": c.ID, "name": c.Name, "overview": c.Overview,
		"source": c.Source, "tmdb_collection_id": c.TmdbCollectionID,
		"collapse_shelf": c.CollapseShelf,
		"item_count":     c.ItemCount, "items": items,
	})
}
