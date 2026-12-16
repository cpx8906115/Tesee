package mediaweb

import (
	"net/http"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/httpx"
)

// API key management for third-party Emby-compatible clients
// (admin-only routes). Raw token returned once at creation.

type apiKeyDTO struct {
	ID         int64      `json:"id"`
	AppName    string     `json:"app_name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Token      string     `json:"token,omitempty"`
}

func (d Deps) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := d.Store.ListAPIKeys(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	out := make([]apiKeyDTO, 0, len(keys))
	for _, k := range keys {
		out = append(out, apiKeyDTO{ID: k.ID, AppName: k.AppName,
			CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt})
	}
	httpx.WriteJSON(w, 200, out)
}

func (d Deps) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AppName string `json:"app_name"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	app := strings.TrimSpace(body.AppName)
	if app == "" || len([]rune(app)) > 64 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请填写应用名称（≤64 字）"})
		return
	}
	u := auth.UserFromContext(r.Context())
	k, token, err := d.Store.CreateAPIKey(r.Context(), u.ID, app)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, apiKeyDTO{ID: k.ID, AppName: k.AppName,
		CreatedAt: k.CreatedAt, Token: token})
}

func (d Deps) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	ok, err := d.Store.DeleteAPIKey(r.Context(), r.PathValue("id"))
	if err != nil || !ok {
		httpx.WriteJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	w.WriteHeader(204)
}
