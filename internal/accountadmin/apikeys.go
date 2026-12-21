package accountadmin

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

// API key management for third-party Emby-compatible clients
// (admin-only routes). Raw token returned once at creation.
// Keys carry a scope (read = safe methods only, full =
// unrestricted) and an optional expiry (schema v33); the 8220
// UI defaults to read + 365 days.

type apiKeyDTO struct {
	ID         int64      `json:"id"`
	AppName    string     `json:"app_name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Scope      string     `json:"scope"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Token      string     `json:"token,omitempty"`
}

func toAPIKeyDTO(k store.APIKey) apiKeyDTO {
	scope := k.Scope
	if scope == "" {
		scope = store.APIKeyScopeFull
	}
	return apiKeyDTO{ID: k.ID, AppName: k.AppName,
		CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt,
		Scope: scope, ExpiresAt: k.ExpiresAt}
}

func (d Deps) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := d.Store.ListAPIKeys(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	out := make([]apiKeyDTO, 0, len(keys))
	for _, k := range keys {
		out = append(out, toAPIKeyDTO(k))
	}
	httpx.WriteJSON(w, 200, out)
}

func (d Deps) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AppName string `json:"app_name"`
		// Pointers distinguish "omitted" (legacy payload:
		// full scope, never expires — the pre-v33 behaviour)
		// from an explicit choice the UI always sends.
		Scope       *string `json:"scope"`
		ExpiresDays *int    `json:"expires_days"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	app := strings.TrimSpace(body.AppName)
	if app == "" || len([]rune(app)) > 64 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请填写应用名称（≤64 字）"})
		return
	}
	scope := store.APIKeyScopeFull
	if body.Scope != nil {
		scope = strings.TrimSpace(*body.Scope)
		if scope != store.APIKeyScopeRead && scope != store.APIKeyScopeFull {
			httpx.WriteJSON(w, 400, map[string]string{"error": "权限只能是只读（read）或全部（full）"})
			return
		}
	}
	var expiresAt *time.Time
	if body.ExpiresDays != nil {
		switch *body.ExpiresDays {
		case 0: // 永不过期
		case 30, 90, 365:
			t := time.Now().UTC().AddDate(0, 0, *body.ExpiresDays)
			expiresAt = &t
		default:
			httpx.WriteJSON(w, 400, map[string]string{"error": "有效期只能是 30/90/365 天或永不过期"})
			return
		}
	}
	u := auth.UserFromContext(r.Context())
	if u == nil {
		// Behind RequireAdmin this cannot happen; never panic
		// (or mint a key for user 0) if wiring changes.
		httpx.WriteJSON(w, 401, map[string]string{"error": "未登录或登录已失效"})
		return
	}
	k, token, err := d.Store.CreateAPIKeyScoped(r.Context(), u.ID, app, scope, expiresAt)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	dto := toAPIKeyDTO(*k)
	dto.Token = token
	httpx.WriteJSON(w, 200, dto)
}

func (d Deps) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	// This admin surface deletes by numeric id only; the
	// store's raw-token form belongs to the Emby API and a
	// token in a URL path would land in logs.
	id := r.PathValue("id")
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "API 密钥 id 无效"})
		return
	}
	ok, err := d.Store.DeleteAPIKey(r.Context(), id)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if !ok {
		httpx.WriteJSON(w, 404, map[string]string{"error": "API 密钥不存在"})
		return
	}
	w.WriteHeader(204)
}
