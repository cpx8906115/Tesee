// Package server wires Tesea's two HTTP servers: web (web UI
// + JSON API, cookie auth) and media (Emby-compatible API for
// SenPlayer/Infuse-class clients). Standard library net/http only.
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
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pinyin"
	"github.com/cpx8906115/Tesee/internal/settingsapi"
	"github.com/cpx8906115/Tesee/internal/store"
)

//go:embed static
var staticFS embed.FS

type Deps struct {
	Version  string
	Store    *store.Store
	Settings *store.Settings
	Auth     *auth.Service
	Media    *mediaserver.Service
	Log      *slog.Logger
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

func uid(r *http.Request) int64 {
	if u := auth.UserFromContext(r.Context()); u != nil {
		return u.ID
	}
	return 0
}

// WebHandler builds the web UI + API mux (port 8320 default).
func WebHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAuth(fn))
	}
	regAdmin := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAdmin(fn))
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
	mux.HandleFunc("GET /api/auth/status", d.Auth.HandleStatus)
	mux.HandleFunc("POST /api/auth/setup", d.Auth.HandleSetup)
	mux.HandleFunc("POST /api/auth/login", d.Auth.HandleLogin)
	mux.HandleFunc("POST /api/auth/logout", d.Auth.HandleLogout)
	reg("GET /api/auth/me", d.Auth.HandleMe)
	reg("POST /api/auth/credentials", d.Auth.HandleChangeCredentials)

	// Media core admin API: libraries/roots/scan/items/poster/backdrop.
	d.Media.RegisterAdmin(mux, d.Auth.RequireAuth, d.Auth.RequireAdmin)

	reg("GET /api/home", d.home)
	reg("GET /api/favorites", d.favorites)
	reg("GET /api/search", d.search)
	reg("POST /api/media/items/{id}/favorite", d.favorite)
	reg("GET /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id, uid(r))
	})
	reg("HEAD /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id, 0)
	})
	reg("POST /api/media/items/{id}/progress", d.progress)
	reg("POST /api/media/items/{id}/played", d.played)
	// Collections: reads for every account; auto-generate is the
	// only write (manual CRUD had no UI and was removed 2026-12-16
	// B组; existing manual rows stay readable).
	reg("GET /api/collections", d.listCollections)
	regAdmin("POST /api/collections/auto-generate", d.autoGenerateCollections)
	reg("GET /api/collections/{id}", d.getCollection)
	// Settings + user management: admin-only. Settings is the
	// shared whitelist surface (internal/settingsapi), identical
	// to :8220.
	regAdmin("GET /api/settings", settingsapi.ListHandler(d.Settings))
	regAdmin("PUT /api/settings/{key}", settingsapi.PutHandler(d.Settings))
	regAdmin("GET /api/users", d.listUsers)
	regAdmin("POST /api/users", d.createUser)
	regAdmin("PUT /api/users/{id}", d.updateUser)
	regAdmin("DELETE /api/users/{id}", d.deleteUser)
	regAdmin("GET /api/api-keys", d.listAPIKeys)
	regAdmin("POST /api/api-keys", d.createAPIKey)
	regAdmin("DELETE /api/api-keys/{id}", d.deleteAPIKey)

	// Static SPA: shared static layer (core/httpx, same as the
	// admin UI) — content-hash fingerprint (not the version
	// string — a JS-only fix between versions must bust caches
	// too), precompressed gzip variants built once at startup,
	// immutable caching for fingerprinted requests and ETag/304
	// revalidation for unversioned ones.
	staticAssets := httpx.NewStaticAssets(staticFS,
		[]string{"static/app.js", "static/app.css", "static/index.html"},
		[]string{"app.js", "app.css"})
	assetV := staticAssets.Version
	mux.Handle("GET /static/", staticAssets.Handler())
	indexHTML, _ := staticFS.ReadFile("static/index.html")
	indexHTML = []byte(strings.NewReplacer(
		`"/static/app.css"`, `"/static/app.css?v=`+assetV+`"`,
		`"/static/app.js"`, `"/static/app.js?v=`+assetV+`"`,
	).Replace(string(indexHTML)))
	indexETag := staticAssets.ETag("index")
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if indexHTML == nil {
			http.Error(w, "ui not built", 500)
			return
		}
		httpx.ServeETagged(w, r, indexETag,
			"text/html; charset=utf-8", "no-cache", indexHTML)
	})
	return httpx.Chain(d.Log, mux)
}

// MediaHandler builds the Emby-compatible mux (port 8340 default).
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

func (d Deps) home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := uid(r)
	zero := int64(0)
	top := []string{mediaserver.ItemMovie, mediaserver.ItemSeries, mediaserver.ItemVideo}

	libs, err := d.Media.ListLibraries(ctx)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	// The sections below are independent indexed queries; run them
	// concurrently (pool is 8) instead of serially stacking their
	// latencies on every home load.
	cards := make([]libraryCard, len(libs))
	var hero, resume, recent, favorites []mediaserver.Item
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
	section(&hero, mediaserver.ItemFilter{
		ParentID: &zero, Types: top, Sort: "rating_desc", Limit: 24, UserID: userID, SkipTotal: true,
	})
	section(&resume, mediaserver.ItemFilter{
		Resume: true, Sort: "played_desc", Limit: 24, UserID: userID, SkipTotal: true,
	})
	section(&recent, mediaserver.ItemFilter{
		ParentID: &zero, Types: top, Sort: "added_desc", Limit: 24, UserID: userID, SkipTotal: true,
	})
	section(&favorites, mediaserver.ItemFilter{
		Favorite: true, Sort: "added_desc", Limit: 24, UserID: userID, SkipTotal: true,
	})
	wg.Wait()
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
	for _, list := range [][]mediaserver.Item{heroOut, resume, recent, favorites} {
		fillURLs(list)
	}
	mediaserver.SlimListItems(heroOut, true)
	mediaserver.SlimListItems(resume, false)
	mediaserver.SlimListItems(recent, false)
	mediaserver.SlimListItems(favorites, false)
	httpx.WriteJSON(w, 200, map[string]any{
		"libraries": cards, "hero": heroOut, "resume": resume,
		"recent": recent, "favorites": favorites,
	})
}

// favorites pages the user's favorites independently of the
// home shelf (which caps at 24): limit/offset with real total.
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
		Cursor: r.URL.Query().Get("cursor"),
		UserID: uid(r),
	})
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if items == nil {
		items = []mediaserver.Item{}
	}
	fillURLs(items)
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

// search: name/sort_name substring (ListItems) + pinyin-initials
// matching over top-level titles (in-memory index, 5min cache;
// titles arrive via the 15min sync, and name search covers the gap).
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
	zero := int64(0)
	items, total, err := d.Media.ListItems(r.Context(), mediaserver.ItemFilter{
		ParentID: &zero, Search: q, Sort: "added_desc", Limit: limit, UserID: uid(r),
		Types: []string{mediaserver.ItemMovie, mediaserver.ItemSeries, mediaserver.ItemVideo},
	})
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	seen := map[int64]bool{}
	for _, it := range items {
		seen[it.ID] = true
	}
	// Pinyin initials: only for pure ASCII-letter queries.
	if isASCIIletters(q) && len(items) < limit {
		ids := d.pinyinSearch(r.Context(), strings.ToLower(q), limit)
		var extra []int64
		for _, id := range ids {
			if !seen[id] {
				extra = append(extra, id)
			}
		}
		if len(extra) > 0 {
			more, err := d.Media.GetItemsByIDs(r.Context(), extra, uid(r))
			if err == nil {
				items = append(items, more...)
				total += len(more)
			}
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	fillURLs(items)
	mediaserver.SlimListItems(items, false)
	httpx.WriteJSON(w, 200, map[string]any{"items": items, "total": total})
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
			rows, err := d.Store.Pool().Query(ctx,
				`SELECT id, name FROM items i WHERE i.parent_id IS NULL AND i.missing_rounds=0 AND i.type IN ('movie','series','video') AND `+
					mediaserver.CanonicalSeriesSQL("i"))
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
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true, "favorite": body.Favorite})
}

func (d Deps) progress(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		PositionTicks int64  `json:"position_ticks"`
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
	event := body.Event
	if event == "" {
		event = "progress"
	}
	if err := d.Media.UpdateProgress(r.Context(), uid(r), it, body.PositionTicks, event, r.UserAgent()); err != nil {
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
		httpx.WriteJSON(w, 500, map[string]string{"error": "服务器内部错误"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true, "played": body.Played})
}

// --- collections ---

type collection struct {
	ID               int64     `json:"id"`
	Name             string    `json:"name"`
	Overview         string    `json:"overview,omitempty"`
	Source           string    `json:"source"`
	TmdbCollectionID int64     `json:"tmdb_collection_id,omitempty"`
	ItemCount        int       `json:"item_count"`
	CoverURL         string    `json:"cover_url,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

func (d Deps) listCollections(w http.ResponseWriter, r *http.Request) {
	rows, err := d.Store.Pool().Query(r.Context(), `
SELECT c.id, c.name, c.overview, c.source, c.tmdb_collection_id, c.created_at,
       count(ci.item_id),
       COALESCE((SELECT ci2.item_id FROM collection_items ci2
                 WHERE ci2.collection_id=c.id ORDER BY ci2.sort, ci2.added_at LIMIT 1), 0)
FROM collections c LEFT JOIN collection_items ci ON ci.collection_id=c.id
GROUP BY c.id ORDER BY c.name`)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer logRowsClose("listCollections", rows)
	out := []collection{}
	for rows.Next() {
		var c collection
		var coverID int64
		if err := rows.Scan(&c.ID, &c.Name, &c.Overview, &c.Source, &c.TmdbCollectionID, &c.CreatedAt, &c.ItemCount, &coverID); err != nil {
			slog.Default().Warn("collection scan failed", "err", err)
			continue
		}
		if coverID > 0 {
			c.CoverURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", coverID)
		}
		out = append(out, c)
	}
	httpx.WriteJSON(w, 200, out)
}

// autoGenerateCollections backfills TMDB collection info for up to
// {limit} unchecked movies (default 200, max 1000) and syncs the
// tmdb-sourced collections. Synchronous; the TMDB rate limiter
// paces it (200 movies at the 250ms default ≈ 1 minute).
func (d Deps) autoGenerateCollections(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Limit int `json:"limit"`
	}
	if !httpx.DecodeJSONOptional(w, r, &body) {
		return
	}
	res, err := d.Media.AutoGenerateCollections(r.Context(), body.Limit)
	if err != nil {
		if err == mediaserver.ErrTMDBNotConfigured {
			httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, res)
}

func (d Deps) getCollection(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var c collection
	err := d.Store.Pool().QueryRow(r.Context(),
		`SELECT id, name, overview, source, tmdb_collection_id, created_at
		 FROM collections WHERE id=$1`, id).
		Scan(&c.ID, &c.Name, &c.Overview, &c.Source, &c.TmdbCollectionID, &c.CreatedAt)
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
		items, _ = d.Media.GetItemsByIDs(r.Context(), ids, uid(r))
		fillURLs(items)
	}
	c.ItemCount = len(items)
	httpx.WriteJSON(w, 200, map[string]any{
		"id": c.ID, "name": c.Name, "overview": c.Overview,
		"source": c.Source, "tmdb_collection_id": c.TmdbCollectionID,
		"item_count": c.ItemCount, "items": items,
	})
}
