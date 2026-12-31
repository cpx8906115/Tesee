package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Admin API (cookie-authenticated, mounted by the server package):
// libraries/roots CRUD, scan trigger, poster-wall item list/detail,
// scrape trigger, stats. The web UI batch builds on these.

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func pathID(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return n
}

// RegisterAdmin mounts /api/libraries, /api/media/* on mux behind
// the given auth wrappers (:8220 management surface): ordinary
// media reads (libraries list, items, people, posters) and the
// per-viewer rule-library API behind auth; library/scan/scrape
// writes and scan-run history behind adminAuth. RegisterWeb is
// the :8320 surface — since the FBZ A+B核心 round it carries
// the same management routes (library admin, rule editor,
// scrape, backfills) plus the version picker; settings/users/
// API keys/logs are mounted by mediaweb itself. Both share the
// register* handler sets below so the surfaces cannot drift.
type routeReg func(pattern string, fn http.HandlerFunc)

// Both wrappers are required: silently falling back to the
// plain auth wrapper for admin routes (the old variadic form)
// would expose library/scan writes to any logged-in user if a
// caller forgot the second argument.
func (s *Service) RegisterAdmin(mux *http.ServeMux, auth, adminAuth func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, auth(fn))
	}
	regAdmin := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, adminAuth(fn))
	}
	s.registerLibraryRead(reg)
	s.registerLibraryAdmin(regAdmin)
	// :8220 is the management surface: shelf collapse stays
	// off so every part remains individually manageable.
	s.registerRuleLibraryRoutes(reg, regAdmin, false)
	s.registerItemRead(reg, false)
	s.registerItemAdmin(regAdmin)
	s.registerRuntimeBackfillAdmin(regAdmin)
	s.registerPeopleBackfillAdmin(regAdmin)
}

// RegisterWeb mounts the :8320 media surface: everything
// RegisterAdmin mounts (library read+admin, rule libraries
// with per-viewer permissions, item read+admin scrape,
// runtime/people backfill admin) plus the version picker,
// which :8220 serves from internal/web instead (registering
// it in RegisterAdmin too would panic on the duplicate
// pattern). Cloud-drive binding stays :8220-only (cloudsvc
// is not mounted here).
func (s *Service) RegisterWeb(mux *http.ServeMux, auth, adminAuth func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, auth(fn))
	}
	regAdmin := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, adminAuth(fn))
	}
	s.registerLibraryRead(reg)
	s.registerLibraryAdmin(regAdmin)
	// :8320 is the watch surface: marked two-part sets fold
	// into one BoxSet card, same口径 as Emby.
	s.registerRuleLibraryRoutes(reg, regAdmin, true)
	s.registerItemRead(reg, true)
	s.registerItemAdmin(regAdmin)
	s.registerRuntimeBackfillAdmin(regAdmin)
	s.registerPeopleBackfillAdmin(regAdmin)
	reg("GET /api/media/items/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		it, err := s.GetItem(r.Context(), pathID(r, "id"), 0)
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		vs, err := s.Versions(r.Context(), it)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		// The picker labels versions by spec badges + size.
		s.AttachQualityBadges(r.Context(), vs)
		httpx.WriteJSON(w, 200, vs)
	})
	// Next episode for the 8320 player (C3): same handler
	// semantics as :8220 (internal/web nextEpisode) over the
	// cross-season, cross-shell NextEpisode — season finale
	// advances to the next season's first episode. 404 when
	// there is no next episode.
	reg("GET /api/media/items/{id}/next", func(w http.ResponseWriter, r *http.Request) {
		it, err := s.GetItem(r.Context(), pathID(r, "id"), 0)
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		next, err := s.NextEpisode(r.Context(), it)
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "no next episode"})
			return
		}
		httpx.WriteJSON(w, 200, next)
	})
}

func (s *Service) registerLibraryRead(reg routeReg) {
	reg("GET /api/libraries", func(w http.ResponseWriter, r *http.Request) {
		libs, err := s.ListLibraries(r.Context())
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		// The list itself is an ordinary media read (sidebar on
		// both web surfaces), but root paths are management
		// detail: only admins see them.
		if u := auth.UserFromContext(r.Context()); u == nil || !u.IsAdmin {
			for i := range libs {
				libs[i].Roots = nil
			}
		}
		httpx.WriteJSON(w, 200, libs)
	})
}

// registerLibraryAdmin is the :8220-only management half:
// library/root CRUD, scan trigger, scan-run history.
func (s *Service) registerLibraryAdmin(regAdmin routeReg) {
	regAdmin("POST /api/libraries", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
			Type string `json:"type"`
			Root string `json:"root"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		// Library + first root in one transaction: a bad root
		// or duplicate name leaves nothing behind.
		lib, err := s.CreateLibraryWithRoot(r.Context(), body.Name, body.Type, body.Root)
		if errors.Is(err, ErrLibraryNameExists) {
			httpx.WriteJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 201, lib)
	})
	regAdmin("DELETE /api/libraries/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.DeleteLibrary(r.Context(), pathID(r, "id")); err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "library not found"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
	})
	regAdmin("POST /api/libraries/{id}/roots", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Path string `json:"path"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		root, err := s.AddRoot(r.Context(), pathID(r, "id"), body.Path)
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 201, root)
	})
	regAdmin("DELETE /api/libraries/{id}/roots/{rootId}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.DeleteRoot(r.Context(), pathID(r, "id"), pathID(r, "rootId")); err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "root not found"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
	})
	regAdmin("PUT /api/libraries/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name       *string `json:"name"`
			Type       *string `json:"type"`
			HomeHidden *bool   `json:"home_hidden"`
			SortOrder  *int    `json:"sort_order"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		lib, err := s.UpdateLibraryFields(r.Context(), pathID(r, "id"), LibraryUpdate{
			Name: body.Name, Type: body.Type,
			HomeHidden: body.HomeHidden, SortOrder: body.SortOrder,
		})
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "library not found"})
			return
		}
		if errors.Is(err, ErrLibraryNameExists) {
			httpx.WriteJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 200, lib)
	})
	regAdmin("POST /api/libraries/{id}/scan", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Scrape *bool `json:"scrape"`
			Async  bool  `json:"async"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		scrape := true
		if body.Scrape != nil {
			scrape = *body.Scrape
		}
		libID := pathID(r, "id")
		if body.Async {
			// Validate synchronously: a missing library used
			// to get a 202 and then vanish (the goroutine's
			// error only reached the log, and scan_runs cannot
			// hold a row for a library that does not exist).
			if _, err := s.GetLibrary(r.Context(), libID); err != nil {
				if errors.Is(err, ErrNotFound) {
					httpx.WriteJSON(w, 404, map[string]string{"error": "library not found"})
					return
				}
				httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
				return
			}
			go s.runAsyncScan(libID, scrape)
			httpx.WriteJSON(w, 202, map[string]bool{"ok": true})
			return
		}
		runs, err := s.ScanLibrary(r.Context(), libID, ScanOptions{Scrape: scrape})
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "library not found"})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, runs)
	})
	// Scan history is operational detail; both UIs only fetch
	// it from admin pages.
	regAdmin("GET /api/scan-runs", func(w http.ResponseWriter, r *http.Request) {
		runs, err := s.ListScanRuns(r.Context(), qint(r, 50, "limit"))
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, runs)
	})
}

// runAsyncScan is the goroutine behind POST
// /api/libraries/{id}/scan {"async":true}. Per-root failures
// already land in scan_runs as failed/partial rows (scanRoot's
// finish); the paths that produced NO row — no enabled roots,
// every root busy-skipped, or an error before the first root
// row — get a library-level failed row here so the failure is
// visible in GET /api/scan-runs instead of only in the log.
func (s *Service) runAsyncScan(libID int64, scrape bool) {
	defer func() {
		if rec := recover(); rec != nil {
			s.log.Error("async scan panic", "library", libID, "panic", rec)
			s.recordFailedScanRun(context.Background(), libID,
				fmt.Sprintf("扫描异常中断：%v", rec))
		}
	}()
	ctx, cancel := contextWithTimeout(6 * time.Hour)
	defer cancel()
	runs, err := s.ScanLibrary(ctx, libID, ScanOptions{Scrape: scrape})
	switch {
	case err != nil:
		s.log.Warn("async scan failed", "library", libID, "err", err)
		if len(runs) == 0 {
			s.recordFailedScanRun(context.Background(), libID, err.Error())
		}
	case len(runs) == 0:
		s.recordFailedScanRun(context.Background(), libID,
			"扫描未执行：媒体库没有启用的根目录，或全部根目录正在扫描中")
	}
}

// registerItemRead is the shared read half: poster wall /
// item browsing, detail, similar, people, poster/backdrop.
func (s *Service) registerItemRead(reg routeReg, collapse bool) {
	// Poster wall / item browsing.
	reg("GET /api/media/items", func(w http.ResponseWriter, r *http.Request) {
		// Typeahead (topbar / search page): lightweight path, no
		// total count / badges / wide DTO (search_quick.go).
		if qbool(r, "quick") {
			limit := qint(r, 8, "limit")
			items, err := s.QuickSearch(r.Context(), qget(r, "search", "q"), limit, collapse)
			if err != nil {
				httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
				return
			}
			httpx.WriteJSON(w, 200, itemListResponse{
				Items: items, Total: len(items), Limit: limit,
			})
			return
		}
		f := ItemFilter{
			// UserID drives unplayed counts: without it the
			// web badge's 未看 mode silently showed totals.
			UserID:    userID(r),
			LibraryID: int64(qint(r, 0, "library_id")),
			Search:    qget(r, "search", "q"),
			Sort:      qget(r, "sort"),
			Limit:     qint(r, 60, "limit"),
			Offset:    qint(r, 0, "offset"),
			Cursor:    qget(r, "cursor"),
			Genre:     qget(r, "genre"),
			// 8320 library-page filters (FBZ B1): year range,
			// origin country (comma list), unplayed only.
			YearMin:      qint(r, 0, "year_min"),
			YearMax:      qint(r, 0, "year_max"),
			CountriesAny: parseCountryParam(qget(r, "country", "countries")),
			UnplayedOnly: qbool(r, "unplayed"),
		}
		if ts := qget(r, "types"); ts != "" {
			// Comma list (dashboard: types=movie,series keeps
			// music/audiobook albums out of hero + poster wall).
			for _, t := range strings.Split(ts, ",") {
				if t = strings.TrimSpace(t); t != "" {
					f.Types = append(f.Types, t)
				}
			}
			if qget(r, "parent_id") == "" {
				zero := int64(0)
				f.ParentID = &zero
			}
		} else if t := qget(r, "type"); t != "" {
			f.Types = []string{t}
		} else if qget(r, "parent_id") == "" {
			zero := int64(0)
			f.ParentID = &zero
			f.Types = []string{ItemMovie, ItemSeries, ItemVideo,
				ItemAlbum, ItemAudiobook, ItemAudio}
		}
		if p := qget(r, "parent_id"); p != "" {
			if pid, err := strconv.ParseInt(p, 10, 64); err == nil {
				f.ParentID = &pid
			}
		}
		if f.Sort == "" {
			f.Sort = "added_desc"
		}
		if collapse && qget(r, "parent_id") == "" {
			f.ExcludeBoxSetMembers = CollapseMarked
			f.InjectBoxSets = CollapseMarked
		}
		items, total, err := s.ListItems(r.Context(), f)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		for i := range items {
			// No URL for a poster-less item (UI placeholder
			// instead of a 404); series members keep theirs —
			// serveImage falls back to the series poster.
			// BoxSet cards carry preset cover URLs.
			if items[i].Type != ItemBoxSet &&
				(items[i].PosterPath != "" || items[i].SeriesID > 0) {
				items[i].PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", items[i].ID)
			}
		}
		s.AttachQualityBadges(r.Context(), items)
		SlimListItems(items, qget(r, "parent_id") != "")
		nextCursor := ""
		if len(items) > 0 && len(items) >= f.Limit {
			nextCursor = CursorFor(f.Sort, &items[len(items)-1])
		}
		httpx.WriteJSON(w, 200, itemListResponse{
			Items: items, Total: total,
			Limit: f.Limit, Offset: f.Offset,
			NextCursor: nextCursor,
		})
	})
	reg("GET /api/media/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		it, err := s.GetItem(r.Context(), pathID(r, "id"), userID(r))
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		// Same condition as the list: no URL for art-less
		// items (the poster endpoint would 404); series
		// members inherit series art in serveImage.
		if it.PosterPath != "" || it.SeriesID > 0 {
			it.PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=780", it.ID)
		}
		if it.BackdropPath != "" || it.SeriesID > 0 {
			// w=1920 maps past the w1280 TMDB tier to the
			// original: the detail hero is full-viewport.
			it.BackdropURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=1920", it.ID)
		}
		// Ordinary accounts get the file name only; the full
		// filesystem/cloud path is management detail.
		if u := auth.UserFromContext(r.Context()); u == nil || !u.IsAdmin {
			it.Path = displayPath(it.Path)
			it.SourcePath = ""
		}
		items := []Item{*it}
		s.AttachQualityBadges(r.Context(), items)
		s.canonicalizePresentation(r.Context(), items)
		s.AttachPeople(r.Context(), items)
		if items[0].People == nil {
			items[0].People = []PersonCredit{}
		}
		// Detail extras: directors/writers + version_info
		// (countries ride itemCols).
		s.AttachDetailExtras(r.Context(), &items[0])
		httpx.WriteJSON(w, 200, items[0])
	})
	reg("GET /api/media/items/{id}/similar", func(w http.ResponseWriter, r *http.Request) {
		items, err := s.SimilarItems(r.Context(), pathID(r, "id"), userID(r), qint(r, 20, "limit"))
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		s.AttachQualityBadges(r.Context(), items)
		httpx.WriteJSON(w, 200, map[string]any{"items": items})
	})
	reg("GET /api/people/{id}", func(w http.ResponseWriter, r *http.Request) {
		person, works, total, err := s.PersonDetail(r.Context(), pathID(r, "id"), userID(r), qint(r, 200, "limit"))
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "person not found"})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		if works == nil {
			works = []PersonWork{}
		}
		// total is the real credited-works count, decoupled
		// from the page limit (items is capped); the frontend
		// must not use items.length as the count.
		httpx.WriteJSON(w, 200, map[string]any{
			"person": person, "items": works, "total": total})
	})
	reg("GET /api/people/{id}/poster", func(w http.ResponseWriter, r *http.Request) {
		s.ServePersonPoster(w, r, pathID(r, "id"))
	})
	reg("GET /api/media/items/{id}/backdrop", func(w http.ResponseWriter, r *http.Request) {
		it, err := s.imageItem(r.Context(), pathID(r, "id"))
		if err != nil {
			http.Error(w, "no image", http.StatusNotFound)
			return
		}
		s.serveImage(w, r, it, "Backdrop")
	})
	reg("GET /api/media/items/{id}/poster", func(w http.ResponseWriter, r *http.Request) {
		// Light row only (Teseo parity): GetItem ran the
		// episode-count subqueries per poster-wall card.
		it, err := s.imageItem(r.Context(), pathID(r, "id"))
		if err != nil {
			http.Error(w, "no image", http.StatusNotFound)
			return
		}
		s.serveImage(w, r, it, "Primary")
	})
}

// registerItemAdmin is the :8220-only scrape half: automatic
// scrape trigger + manual scrape （手动刮削）.
func (s *Service) registerItemAdmin(regAdmin routeReg) {
	s.registerSTRMAuditAdmin(regAdmin)
	regAdmin("POST /api/media/items/{id}/scrape", func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r, "id")
		// Optional optimistic-lock token from a scrape preview
		// (B3): a stale preview must not trigger a rescrape over
		// a row that changed since. Body may be empty (old clients).
		var body struct {
			ExpectedTmdbID    int64  `json:"expected_tmdb_id"`
			ExpectedUpdatedAt string `json:"expected_updated_at"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		exp := &scrapeExpected{TmdbID: body.ExpectedTmdbID, UpdatedAt: body.ExpectedUpdatedAt}
		if err := s.checkScrapeExpected(r.Context(), id, exp); err != nil {
			writeScrapeErr(w, err)
			return
		}
		if err := s.ScrapeItem(r.Context(), id); err != nil {
			httpx.WriteJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		it, _ := s.GetItem(r.Context(), id, 0)
		httpx.WriteJSON(w, 200, it)
	})
	// Manual scrape （手动刮削）: search TMDB candidates and
	// apply the admin's pick, force-overwriting a wrong
	// automatic match. See manual_scrape.go.
	regAdmin("GET /api/media/items/{id}/scrape/candidates", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.ManualScrapeCandidates(r.Context(), pathID(r, "id"),
			qget(r, "q"), qget(r, "type"))
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		if errors.Is(err, errManualScrapeBadRequest) {
			httpx.WriteJSON(w, 400, map[string]string{"error": manualScrapeErrText(err)})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 200, out)
	})
	// Read-only diff preview (B3): candidate vs stored row plus
	// the optimistic-lock token apply carries back.
	regAdmin("POST /api/media/items/{id}/scrape/preview", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TmdbID    int64  `json:"tmdb_id"`
			MediaType string `json:"media_type"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		out, err := s.PreviewManualScrape(r.Context(), pathID(r, "id"),
			body.TmdbID, body.MediaType)
		if err != nil {
			writeScrapeErr(w, err)
			return
		}
		httpx.WriteJSON(w, 200, out)
	})
	regAdmin("POST /api/media/items/{id}/scrape/manual", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TmdbID            int64  `json:"tmdb_id"`
			MediaType         string `json:"media_type"`
			ExpectedTmdbID    int64  `json:"expected_tmdb_id"`
			ExpectedUpdatedAt string `json:"expected_updated_at"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		exp := &scrapeExpected{TmdbID: body.ExpectedTmdbID, UpdatedAt: body.ExpectedUpdatedAt}
		it, err := s.ApplyManualScrapeExpected(r.Context(), pathID(r, "id"),
			body.TmdbID, body.MediaType, exp)
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		if err != nil {
			writeScrapeErr(w, err)
			return
		}
		if it.PosterPath != "" || it.SeriesID > 0 {
			it.PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=780", it.ID)
		}
		httpx.WriteJSON(w, 200, it)
	})
}

// writeScrapeErr maps scrape errors: not-found 404, caller
// errors 400, optimistic-lock conflict 409, upstream/DB 502.
func writeScrapeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
	case errors.Is(err, errScrapeConflict):
		httpx.WriteJSON(w, 409, map[string]any{
			"error": err.Error(), "code": "scrape_conflict"})
	case errors.Is(err, errManualScrapeBadRequest):
		httpx.WriteJSON(w, 400, map[string]string{"error": manualScrapeErrText(err)})
	default:
		httpx.WriteJSON(w, 502, map[string]string{"error": err.Error()})
	}
}

// slimListItems strips detail-only fields from poster-wall list
// DTOs (overview is the bulk of the payload). Children listings
// (parent_id set: seasons/episodes) keep overview — the episode
// list renders it. Detail endpoints return the full item.
func SlimListItems(items []Item, keepOverview bool) {
	for i := range items {
		if !keepOverview {
			items[i].Overview = ""
		}
		items[i].SourcePath = ""
		items[i].Path = ""
		items[i].BackdropPath = ""
		items[i].PosterPath = ""
		items[i].SortName = ""
		items[i].TmdbHint = 0
		items[i].MatchConfidence = nil
		items[i].LockedFields = nil
		items[i].ScrapeStatus = ""
		items[i].MissingRounds = 0
	}
}

// itemListResponse is the poster-wall list DTO (was map[string]any;
// JSON field names unchanged).
type itemListResponse struct {
	Items      []Item `json:"items"`
	Total      int    `json:"total"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
	NextCursor string `json:"next_cursor"`
}

func userID(r *http.Request) int64 {
	if u := auth.UserFromContext(r.Context()); u != nil {
		return u.ID
	}
	return 0
}

// parseCountryParam parses ?country=CN,HK into validated
// upper-case ISO codes (invalid entries dropped).
func parseCountryParam(v string) []string {
	var out []string
	for _, c := range strings.Split(v, ",") {
		c = strings.ToUpper(strings.TrimSpace(c))
		if (c == "OTHER" || (len(c) == 2 && c[0] >= 'A' && c[0] <= 'Z' &&
			c[1] >= 'A' && c[1] <= 'Z')) && !containsString(out, c) {
			out = append(out, c)
		}
	}
	return out
}
