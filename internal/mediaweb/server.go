// Package server wires Tesea's two HTTP servers: web (web UI
// + JSON API, cookie auth) and media (Emby-compatible API for
// SenPlayer/Infuse-class clients). Standard library net/http only.
package mediaweb

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"github.com/jackc/pgx/v5"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/httpx"
	"github.com/cpx8906115/Tesee/internal/logx"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pinyin"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Version is stamped at build time via -ldflags.
var Version = "0.8.0-dev"

//go:embed static
var staticFS embed.FS

type Deps struct {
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
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "name": "Tesea", "version": Version})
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
		httpx.WriteJSON(w, 200, map[string]string{"name": "Tesea", "version": Version})
	})
	mux.HandleFunc("GET /api/auth/status", d.Auth.HandleStatus)
	mux.HandleFunc("POST /api/auth/setup", d.Auth.HandleSetup)
	mux.HandleFunc("POST /api/auth/login", d.Auth.HandleLogin)
	mux.HandleFunc("POST /api/auth/logout", d.Auth.HandleLogout)
	reg("GET /api/auth/me", d.Auth.HandleMe)
	// SSO one-time tokens: mint for Tesea, consume Tesea's.
	reg("POST /api/auth/sso-token", d.Auth.HandleSSOToken)
	mux.HandleFunc("GET /sso", d.Auth.HandleSSOConsume)
	reg("POST /api/auth/credentials", d.Auth.HandleChangeCredentials)

	// Media core admin API: libraries/roots/scan/items/poster/backdrop.
	d.Media.RegisterAdmin(mux, d.Auth.RequireAuth, d.Auth.RequireAdmin)

	reg("GET /api/home", d.home)
	reg("GET /api/search", d.search)
	reg("POST /api/media/items/{id}/favorite", d.favorite)
	reg("GET /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if it, err := d.Media.GetItem(r.Context(), id, uid(r)); err == nil && it.Playable() {
			d.Media.RecordPlayStart(r.Context(), uid(r), id, r.UserAgent())
		}
		d.Media.StreamItem(w, r, id)
	})
	reg("HEAD /api/media/items/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		d.Media.StreamItem(w, r, id)
	})
	reg("POST /api/media/items/{id}/progress", d.progress)
	// Collections: reads for every account; auto-generate is the
	// only write (manual CRUD had no UI and was removed 2026-12-16
	// B组; existing manual rows stay readable).
	reg("GET /api/collections", d.listCollections)
	regAdmin("POST /api/collections/auto-generate", d.autoGenerateCollections)
	reg("GET /api/collections/{id}", d.getCollection)
	// Settings + user management: admin-only.
	regAdmin("GET /api/settings", d.listSettings)
	regAdmin("PUT /api/settings/{key}", d.putSetting)
	regAdmin("GET /api/users", d.listUsers)
	regAdmin("POST /api/users", d.createUser)
	regAdmin("PUT /api/users/{id}", d.updateUser)
	regAdmin("DELETE /api/users/{id}", d.deleteUser)
	regAdmin("GET /api/api-keys", d.listAPIKeys)
	regAdmin("POST /api/api-keys", d.createAPIKey)
	regAdmin("DELETE /api/api-keys/{id}", d.deleteAPIKey)

	// Static SPA (2026-12-15 A组): content-hash fingerprint
	// (not the version string — a JS-only fix between versions
	// must bust caches too), precompressed gzip variants built
	// once at startup (the gzipper no longer recompresses
	// ~112KB JS/CSS per load on the 0.4-core container), and
	// ETag/304 revalidation for unversioned requests.
	assetV, precompressed, rawAssets := staticAssets()
	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/static/")
		if r.URL.Query().Get("v") == assetV {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if raw, ok := rawAssets[name]; ok {
			etag := `"` + assetV + "-" + name + `"`
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			if strings.HasSuffix(name, ".js") {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			} else {
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
			}
			if gz, ok := precompressed[name]; ok &&
				strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Add("Vary", "Accept-Encoding")
				_, _ = w.Write(gz)
				return
			}
			_, _ = w.Write(raw)
			return
		}
		http.StripPrefix("/static/", fileServer).ServeHTTP(w, r)
	}))
	indexHTML, _ := staticFS.ReadFile("static/index.html")
	indexHTML = []byte(strings.NewReplacer(
		`"/static/app.css"`, `"/static/app.css?v=`+assetV+`"`,
		`"/static/app.js"`, `"/static/app.js?v=`+assetV+`"`,
	).Replace(string(indexHTML)))
	indexETag := `"` + assetV + `-index"`
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if indexHTML == nil {
			http.Error(w, "ui not built", 500)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", indexETag)
		if r.Header.Get("If-None-Match") == indexETag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(indexHTML)
	})
	return httpx.Recover(d.Log, httpx.SecurityHeaders(accessLog(d.Log, httpx.Gzip(mux))))
}

// MediaHandler builds the Emby-compatible mux (port 8340 default).
func MediaHandler(d Deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "name": "Tesea", "version": Version})
	})
	mux.Handle("/", d.Media.EmbyHandler())
	// Media port gets the same content-type-aware gzip as
	// Tesea (2026-12-15 A组): Emby Items JSON compresses,
	// poster/stream bytes (image/*, Range) pass through.
	return httpx.Recover(d.Log, httpx.SecurityHeaders(accessLog(d.Log, httpx.Gzip(mux))))
}

// staticAssets fingerprints + precompresses the SPA JS/CSS.
func staticAssets() (string, map[string][]byte, map[string][]byte) {
	raw := map[string][]byte{}
	gz := map[string][]byte{}
	h := sha256.New()
	for _, name := range []string{"app.js", "app.css"} {
		b, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			continue
		}
		raw[name] = b
		h.Write(b)
		var buf bytes.Buffer
		w, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		_, _ = w.Write(b)
		_ = w.Close()
		gz[name] = buf.Bytes()
	}
	return hex.EncodeToString(h.Sum(nil))[:10], gz, raw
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
		"scan_enabled": d.Media.ScanEnabled(ctx),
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
				`SELECT id, name FROM items i WHERE i.parent_id IS NULL AND i.type IN ('movie','series','video') AND `+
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
		httpx.WriteJSON(w, 404, map[string]string{"error": "item not found"})
		return
	}
	event := body.Event
	if event == "" {
		event = "progress"
	}
	if err := d.Media.UpdateProgress(r.Context(), uid(r), it, body.PositionTicks, event, r.UserAgent()); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true})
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

// --- middleware / http server ---

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(w.ResponseWriter, src)
}

func accessLog(log *slog.Logger, next http.Handler) http.Handler {
	if log == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if sw.status >= 400 || time.Since(start) > time.Second {
			log.Info("http", "method", r.Method, "path", r.URL.Path,
				"status", sw.status, "ms", time.Since(start).Milliseconds())
		}
	})
}

func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}
