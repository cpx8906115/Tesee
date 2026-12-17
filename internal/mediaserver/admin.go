package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"net/http"
	"strconv"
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
// the given auth wrappers (shared by :8220 and :8320): ordinary
// media reads (libraries list, items, people, posters) behind
// auth; library/scan/scrape writes and scan-run history behind
// adminAuth.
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
	s.registerLibraryAdmin(reg, regAdmin)
	s.registerItemAdmin(reg, regAdmin)
}

func (s *Service) registerLibraryAdmin(reg, regAdmin routeReg) {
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
	regAdmin("POST /api/libraries", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
			Type string `json:"type"`
			Root string `json:"root"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		lib, err := s.CreateLibrary(r.Context(), body.Name, body.Type)
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if body.Root != "" {
			if _, err := s.AddRoot(r.Context(), lib.ID, body.Root); err != nil {
				httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			lib, _ = s.GetLibrary(r.Context(), lib.ID)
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
		if err := s.DeleteRoot(r.Context(), pathID(r, "rootId")); err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "root not found"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
	})
	regAdmin("PUT /api/libraries/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name *string `json:"name"`
			Type *string `json:"type"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		lib, err := s.UpdateLibrary(r.Context(), pathID(r, "id"), body.Name, body.Type)
		if errors.Is(err, ErrNotFound) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "library not found"})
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
			go func() {
				defer logx.Recover(s.log, "async-scan")
				ctx, cancel := contextWithTimeout(6 * time.Hour)
				defer cancel()
				if _, err := s.ScanLibrary(ctx, libID, ScanOptions{Scrape: scrape}); err != nil {
					s.log.Warn("async scan failed", "library", libID, "err", err)
				}
			}()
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

func (s *Service) registerItemAdmin(reg, regAdmin routeReg) {
	// Poster wall / item browsing.
	reg("GET /api/media/items", func(w http.ResponseWriter, r *http.Request) {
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
		}
		if t := qget(r, "type"); t != "" {
			f.Types = []string{t}
		} else if qget(r, "parent_id") == "" {
			zero := int64(0)
			f.ParentID = &zero
			f.Types = []string{ItemMovie, ItemSeries, ItemVideo}
		}
		if p := qget(r, "parent_id"); p != "" {
			if pid, err := strconv.ParseInt(p, 10, 64); err == nil {
				f.ParentID = &pid
			}
		}
		if f.Sort == "" {
			f.Sort = "added_desc"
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
			if items[i].PosterPath != "" || items[i].SeriesID > 0 {
				items[i].PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", items[i].ID)
			}
		}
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
		it.PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=780", it.ID)
		it.BackdropURL = fmt.Sprintf("/api/media/items/%d/backdrop?w=1280", it.ID)
		items := []Item{*it}
		s.AttachPeople(r.Context(), items)
		if items[0].People == nil {
			items[0].People = []PersonCredit{}
		}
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
		httpx.WriteJSON(w, 200, map[string]any{"items": items})
	})
	reg("GET /api/people/{id}", func(w http.ResponseWriter, r *http.Request) {
		person, works, err := s.PersonDetail(r.Context(), pathID(r, "id"), userID(r), qint(r, 200, "limit"))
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
		httpx.WriteJSON(w, 200, map[string]any{"person": person, "items": works})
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
	regAdmin("POST /api/media/items/{id}/scrape", func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r, "id")
		if err := s.ScrapeItem(r.Context(), id); err != nil {
			httpx.WriteJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		it, _ := s.GetItem(r.Context(), id, 0)
		httpx.WriteJSON(w, 200, it)
	})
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
