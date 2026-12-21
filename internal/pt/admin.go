package pt

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/jackc/pgx/v5"
)

// RegisterAdmin mounts the PT admin API behind requireAdmin,
// mirroring cloudsvc's style: reads always available, write
// endpoints (push / check-in / subscription check pushing) refuse
// with 423 while cloud_write_enabled is off. Site cookies are
// write-only: accepted on create/update, never returned.
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	handle := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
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
	// Edit a site incl. write-only cookie replacement
	// ({"cookie":"..."} replaces, {"clear_cookie":true} deletes,
	// omitted/empty keeps). The cookie is never echoed back.
	handle("PUT /api/pt/sites/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var body SiteUpdate
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		site, err := s.UpdateSite(r.Context(), id, body)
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
		if !s.Enabled(r.Context()) {
			httpx.WriteJSON(w, http.StatusLocked, map[string]string{"error": ErrDisabled.Error()})
			return
		}
		keyword := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("X-Accel-Buffering", "no")
		flusher, _ := w.(http.Flusher)
		ch := make(chan SiteResult)
		logx.Go(s.log(), "pt-search-stream", func() { s.SearchStream(r.Context(), keyword, ch) })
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
		if errors.Is(err, ErrWriteDisabled) || errors.Is(err, ErrDisabled) {
			httpx.WriteJSON(w, http.StatusLocked, map[string]string{"error": err.Error()})
			return
		}
		writeResult(w, result, err)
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
	// Edit / pause-resume / delete one subscription. Record
	// management only: no search or push, pt_enabled untouched.
	handle("PUT /api/pt/subs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var body SubUpdate
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		sub, err := s.UpdateSub(r.Context(), id, body)
		writeResult(w, sub, err)
	})
	handle("POST /api/pt/subs/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var body struct {
			Status string `json:"status"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		sub, err := s.SetSubStatus(r.Context(), id, body.Status)
		writeResult(w, sub, err)
	})
	handle("DELETE /api/pt/subs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		writeResult(w, map[string]bool{"ok": true}, s.DeleteSub(r.Context(), id))
	})
	// Manual poll-all (the PT page's 立即轮询全部 button): checks
	// every following subscription now, ignoring next_check_at;
	// pushing still follows the cloud_write_enabled gate inside
	// CheckSub. (Previously the button called this path but no
	// route existed — 404.)
	handle("POST /api/pt/subs/run", func(w http.ResponseWriter, r *http.Request) {
		results, err := s.RunAllSubs(r.Context(),
			CheckSubOptions{Enabled: s.WriteEnabled(r.Context())})
		if errors.Is(err, ErrAllFailed) {
			httpx.WriteJSON(w, http.StatusBadGateway, map[string]any{
				"results": results, "error": err.Error()})
			return
		}
		writeResult(w, results, err)
	})
}

func writeResult(w http.ResponseWriter, v any, err error) {
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrDisabled) {
			status = http.StatusLocked
		}
		if errors.Is(err, pgx.ErrNoRows) {
			status = http.StatusNotFound
		}
		if errors.Is(err, ErrInvalid) {
			status = http.StatusBadRequest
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
