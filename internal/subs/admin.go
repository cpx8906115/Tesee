package subs

import (
	"errors"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/imagex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RegisterAdmin mounts the subscription admin API behind requireAdmin,
// mirroring cloudsvc.RegisterAdmin's signature so server wiring is
// uniform. These endpoints only judge/record (CRUD, check, brief);
// any unlock execution stays inside the injected OnCandidate callback,
// which wiring gates behind cloud_write_enabled.
func (e *Engine) RegisterAdmin(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
	}

	reg("GET /api/subs", func(w http.ResponseWriter, r *http.Request) {
		subs, err := e.ListEnriched(r.Context(), r.URL.Query().Get("status"))
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, subs)
	})
	reg("POST /api/subs", func(w http.ResponseWriter, r *http.Request) {
		var body Subscription
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		body.ID = 0
		sub, err := e.Create(r.Context(), body)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, sub)
	})
	// TMDB 选片： search, then create from the picked hit.
	reg("GET /api/subs/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		results, err := e.SearchTMDB(r.Context(), q.Get("q"), q.Get("media_type"))
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, results)
	})
	reg("POST /api/subs/from-tmdb", func(w http.ResponseWriter, r *http.Request) {
		var body TMDBResult
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		sub, err := e.CreateFromTMDB(r.Context(), body)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, sub)
	})
	// A-group: subscription debug (per-candidate miss reasons,
	// read-only) + full update (regex rules edit/clear).
	reg("GET /api/subs/{id}/debug", func(w http.ResponseWriter, r *http.Request) {
		rep, err := e.DebugSubscription(r.Context(), pathID(r))
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, rep)
	})
	reg("PUT /api/subs/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body Subscription
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		body.ID = pathID(r)
		sub, err := e.Update(r.Context(), body)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"subscription": sub, "warnings": ValidateRegexRules(sub),
		})
	})
	reg("DELETE /api/subs", func(w http.ResponseWriter, r *http.Request) {
		n, err := e.DeleteAll(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": n})
	})
	reg("DELETE /api/subs/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := e.Delete(r.Context(), pathID(r)); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	reg("POST /api/subs/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status string `json:"status"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		sub, err := e.SetStatus(r.Context(), pathID(r), body.Status)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, sub)
	})
	reg("POST /api/subs/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		sub, err := e.CheckOne(r.Context(), pathID(r))
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, sub)
	})
	// 热播 status/list/subscribe were removed 2026-12-20 (A组
	// 孤儿API): 发现 (GET /api/discover) covers the same TMDB
	// lists and no frontend referenced them. The poster proxy
	// stays: discover/wall responses hand its URL to the UI.
	reg("GET /api/subs/hot/poster", func(w http.ResponseWriter, r *http.Request) {
		// Same-origin TMDB poster proxy (imagex validates the
		// bare-filename path; not an open proxy).
		imagex.ServeFile(w, r, r.URL.Query().Get("path"), nil)
	})
	reg("POST /api/subs/run", func(w http.ResponseWriter, r *http.Request) {
		res, err := e.RunOnce(r.Context())
		if errors.Is(err, ErrAllFailed) {
			// All-failed aggregate: structured result + error,
			// never a 200 fake success.
			httpx.WriteJSON(w, http.StatusBadGateway, res)
			return
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, res)
	})
	// 全库缺集扫描 / 剧集补全: inventory vs cached TMDB totals,
	// batch refresh of those totals, and staggered subscription
	// creation for eligible missing seasons (unlock stays gated
	// inside the normal subs pipeline).
	reg("GET /api/subs/gaps", func(w http.ResponseWriter, r *http.Request) {
		rep, err := e.GapInventory(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, rep)
	})
	reg("POST /api/subs/gaps/refresh", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Limit int `json:"limit"`
		}
		_ = httpx.DecodeJSONOptional(w, r, &body)
		fetched, remaining, errs, err := e.RefreshGapTotals(r.Context(), body.Limit)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"fetched": fetched, "remaining": remaining, "errors": errs,
		})
	})
	reg("POST /api/subs/gaps/subscribe", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Limit              int  `json:"limit"`
			IncludeWholeSeason bool `json:"include_whole_season"`
		}
		_ = httpx.DecodeJSONOptional(w, r, &body)
		created, rows, err := e.SubscribeGapsOpts(r.Context(), SubscribeGapOptions{
			Limit: body.Limit, BatchPerWindow: 20, Window: 12 * time.Hour,
			IncludeWholeSeason: body.IncludeWholeSeason})
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"created": created, "rows": rows,
		})
	})
}

func pathID(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

func writeErr(w http.ResponseWriter, err error) {
	// The UI shows this verbatim: Chinese, and never the English
	// sentinel prefix ("invalid subscription: ...").
	msg := err.Error()
	switch {
	case errors.Is(err, ErrNotFound):
		msg = "订阅不存在"
	case errors.Is(err, ErrAlreadyRunning):
		msg = "订阅检查正在运行，请稍后再试"
	case errors.Is(err, ErrNoBriefSender):
		msg = "简报发送未配置"
	default:
		for _, p := range []string{"invalid subscription: ", "invalid subscription"} {
			msg = strings.TrimPrefix(msg, p)
		}
		if msg == "" {
			msg = "订阅参数不对"
		}
	}
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": msg})
	case errors.Is(err, ErrInvalid):
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
	case errors.Is(err, ErrAlreadyRunning):
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": msg})
	case errors.Is(err, ErrNoSearcher), errors.Is(err, ErrNoBriefSender):
		httpx.WriteJSON(w, http.StatusNotImplemented, map[string]string{"error": msg})
	default:
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": msg})
	}
}
