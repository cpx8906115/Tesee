package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// Collection auto-generation is management, so it mounts on
// :8220 (admin) since the 8320 B组 pure-watch split; :8320
// keeps only the collection reads. Path and response contract
// are unchanged from the old :8320 mount.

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
		if errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
			httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	// Every TMDB fetch failed: that is a failed run, not a
	// green "完成" — the result's failed count alone was
	// ignored by callers. Partial failure stays 200 with the
	// counts (checked/failed) in the body.
	if res != nil && res.Failed > 0 && res.Checked == 0 {
		httpx.WriteJSON(w, 502, map[string]any{
			"error":   fmt.Sprintf("合集自动生成失败：%d 部影片的 TMDB 信息获取全部失败", res.Failed),
			"checked": res.Checked, "failed": res.Failed,
			"created": res.Created, "updated": res.Updated,
			"collections": res.Collections, "members": res.Members,
			"remaining": res.Remaining,
		})
		return
	}
	httpx.WriteJSON(w, 200, res)
}
