package httpx

// CSRF guard for the browser (cookie-session) surfaces
// (A组 2026-12-25, aligned with Tesen's secureHandler口径):
// a state-changing request that carries the session cookie
// must also carry the frontend custom header X-Tesea-Request: 1
// (a cross-site form/simple request cannot set it, and setting
// it cross-origin triggers a CORS preflight that is never
// approved), its Origin (when present) must be same-host, and
// Sec-Fetch-Site must not be cross-site.
//
// Only cookie-session writes are checked: requests without the
// session cookie (login/setup before a session exists, Emby /
// Subsonic / Navidrome client APIs, Open API key calls) and
// requests bearing an Authorization / X-API-Key header (API-key
// clients, not ambient cookie authority) pass through, so
// player and script clients are unaffected. Mounted on the
// admin (:8220), web (:8320) and music (:8360) handlers, not
// on the Emby media handler (:8240).
import (
	"net/http"
	"net/url"
)

// CSRFHeader is the custom header every frontend write sends.
const CSRFHeader = "X-Tesea-Request"

// CSRFGuard wraps next with the check described above.
// cookieName is the session cookie that marks ambient
// browser authority.
func CSRFGuard(cookieName string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if csrfApplies(cookieName, r) {
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.Host != r.Host {
					WriteJSON(w, http.StatusForbidden,
						map[string]string{"error": "跨站请求已拒绝（Origin 不符）"})
					return
				}
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				WriteJSON(w, http.StatusForbidden,
					map[string]string{"error": "跨站请求已拒绝"})
				return
			}
			if r.Header.Get(CSRFHeader) != "1" {
				WriteJSON(w, http.StatusForbidden,
					map[string]string{"error": "缺少 X-Tesea-Request 头（CSRF 防护），请刷新页面后重试"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func csrfApplies(cookieName string, r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	// Header-authenticated clients are not ambient authority.
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" ||
		r.Header.Get("X-Emby-Token") != "" || r.Header.Get("x-nd-authorization") != "" {
		return false
	}
	c, err := r.Cookie(cookieName)
	return err == nil && c.Value != ""
}
