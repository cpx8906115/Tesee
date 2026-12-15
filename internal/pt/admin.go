package pt

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/cpx8906115/Tesee/internal/httpx"
)

// RegisterAdmin mounts the PT admin API behind requireAuth,
// mirroring cloudsvc's style: reads always available, write
// endpoints (push / check-in / subscription check pushing) refuse
// with 423 while cloud_write_enabled is off. Site cookies are
// write-only: accepted on create/update, never returned.
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAuth func(http.Handler) http.Handler) {
	handle := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAuth(fn))
	}

	handle("GET /api/pt/sites", func(w http.ResponseWriter, r *http.Request) {
		sites, err := s.ListSites(r.Context(), false)
		writeResult(w, sites, err)
	})
	handle("POST /api/pt/sites", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name    string `json:"name"`
			BaseURL string `json:"base_url"`
			Enabled *bool  `json:"enabled"`
			Cookie  string `json:"cookie"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		enabled := body.Enabled == nil || *body.Enabled
		site, err := s.CreateSite(r.Context(), body.Name, body.BaseURL, enabled, body.Cookie)
		writeResult(w, site, err)
	})
	handle("PUT /api/pt/sites/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var body struct {
			Name    string  `json:"name"`
			BaseURL string  `json:"base_url"`
			Enabled *bool   `json:"enabled"`
			Cookie  *string `json:"cookie"` // present = set/clear, absent = keep
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		enabled := body.Enabled == nil || *body.Enabled
		site, err := s.UpdateSite(r.Context(), id, body.Name, body.BaseURL, enabled)
		if err == nil && body.Cookie != nil {
			err = s.SetSiteCookie(r.Context(), id, *body.Cookie)
			site.HasCookie = *body.Cookie != ""
		}
		writeResult(w, site, err)
	})
	handle("DELETE /api/pt/sites/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		writeResult(w, map[string]bool{"ok": true}, s.DeleteSite(r.Context(), id))
	})

	// Progressive search (NDJSON, one
	// SiteResult per line as each site answers).
	handle("GET /api/pt/search/stream", func(w http.ResponseWriter, r *http.Request) {
		keyword := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("X-Accel-Buffering", "no")
		flusher, _ := w.(http.Flusher)
		ch := make(chan SiteResult)
		go s.SearchStream(r.Context(), keyword, ch)
		enc := json.NewEncoder(w)
		for res := range ch {
			if err := enc.Encode(res); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	})

	handle("POST /api/pt/push", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SiteID      int64  `json:"site_id"`
			TorrentID   string `json:"torrent_id"`
			DownloadURL string `json:"download_url"`
			Title       string `json:"title"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		ctx := r.Context()
		req := PushRequest{TorrentID: body.TorrentID,
			DownloadURL: body.DownloadURL, Title: body.Title}
		if body.SiteID != 0 {
			site, err := s.GetSite(ctx, body.SiteID)
			if err != nil {
				writeResult(w, nil, err)
				return
			}
			req.Site = &site
		}
		result, err := s.Push(ctx, s.WriteEnabled(ctx), req)
		if errors.Is(err, ErrWriteDisabled) {
			httpx.WriteJSON(w, http.StatusLocked, map[string]string{"error": err.Error()})
			return
		}
		writeResult(w, result, err)
	})

	handle("POST /api/pt/checkin", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SiteID int64 `json:"site_id"` // 0 = all enabled sites
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ctx := r.Context()
		enabled := s.WriteEnabled(ctx)
		if body.SiteID != 0 {
			site, err := s.GetSite(ctx, body.SiteID)
			if err != nil {
				writeResult(w, nil, err)
				return
			}
			c, err := s.CheckinSite(ctx, enabled, site)
			if errors.Is(err, ErrWriteDisabled) {
				httpx.WriteJSON(w, http.StatusLocked, map[string]string{"error": err.Error()})
				return
			}
			writeResult(w, c, err)
			return
		}
		results, err := s.CheckinAll(ctx, enabled)
		if errors.Is(err, ErrWriteDisabled) {
			httpx.WriteJSON(w, http.StatusLocked, map[string]string{"error": err.Error()})
			return
		}
		writeResult(w, results, err)
	})
	handle("GET /api/pt/checkins", func(w http.ResponseWriter, r *http.Request) {
		results, err := s.ListCheckins(r.Context(), r.URL.Query().Get("date"))
		writeResult(w, results, err)
	})

	handle("GET /api/pt/subs", func(w http.ResponseWriter, r *http.Request) {
		subs, err := s.ListSubs(r.Context())
		writeResult(w, subs, err)
	})
	handle("POST /api/pt/subs", func(w http.ResponseWriter, r *http.Request) {
		var sub PTSub
		if !httpx.DecodeJSON(w, r, &sub) {
			return
		}
		created, err := s.CreateSub(r.Context(), sub)
		writeResult(w, created, err)
	})
	handle("PUT /api/pt/subs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var sub PTSub
		if !httpx.DecodeJSON(w, r, &sub) {
			return
		}
		sub.ID = id
		updated, err := s.UpdateSub(r.Context(), sub)
		writeResult(w, updated, err)
	})
	handle("DELETE /api/pt/subs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		writeResult(w, map[string]bool{"ok": true}, s.DeleteSub(r.Context(), id))
	})
	handle("POST /api/pt/subs/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		sub, err := s.GetSub(ctx, id)
		if err != nil {
			writeResult(w, nil, err)
			return
		}
		// Search/selection always run (dry run); pushing follows
		// the cloud_write_enabled gate inside CheckSubOptions.
		result, err := s.CheckSub(ctx, sub, CheckSubOptions{Enabled: s.WriteEnabled(ctx)})
		if err != nil && len(result.Picks) == 0 {
			httpx.WriteJSON(w, http.StatusBadGateway, map[string]any{
				"error": err.Error(), "result": result})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, result)
	})
}

func writeResult(w http.ResponseWriter, v any, err error) {
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, pgx.ErrNoRows) {
			status = http.StatusNotFound
		}
		httpx.WriteJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "id 无效"})
		return 0, false
	}
	return id, true
}
