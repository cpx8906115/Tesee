package server

// HDHaven （栖影） OAuth 一键重绑 (restored 2026-12-27): the Go
// rewrite dropped the old Tesee binding flow, leaving only
// hand-filled app_key/access_token boxes — the user rightly said
// he has no HDHaven key to fill. The app_id/app_key already in
// settings are reused; he only logs in on hdhaven.com and
// approves. PKCE S256, state+verifier in settings (verifier
// encrypted), token exchanged server-side and stored encrypted.
//
// Redirect: primary is this origin's /oauth/hdhaven/callback
// (8220). The borrowed app may still have the pre-unification
// :8110 callback registered; if authorize rejects the 8220
// redirect, the legacy mode authorizes with the stored old
// redirect and he pastes the dead-end callback URL (or bare
// code) back into settings to finish the exchange.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
)

// Injectable for tests.
var (
	hdhavenSiteBase = "https://hdhaven.com"
	hdhavenHTTP     = &http.Client{Timeout: 20 * time.Second}
)

const hdhavenScope = "account:read checkin:write resources:read " +
	"resources:unlock notifications:read notifications:write"

func (d Deps) registerHDHavenOAuth(mux *http.ServeMux) {
	mux.Handle("POST /api/hdhaven/oauth/start",
		d.Auth.RequireAdmin(http.HandlerFunc(d.hdhavenOAuthStart)))
	mux.Handle("POST /api/hdhaven/oauth/complete",
		d.Auth.RequireAdmin(http.HandlerFunc(d.hdhavenOAuthComplete)))
	mux.Handle("GET /oauth/hdhaven/callback",
		d.Auth.RequireAdmin(http.HandlerFunc(d.hdhavenOAuthCallback)))
}

// hdhavenStart builds the authorize URL and stashes state/verifier.
func (d Deps) hdhavenStart(ctx context.Context, redirectURI string) (string, error) {
	appID, err := d.Settings.Get(ctx, "hdhaven_app_id", "")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(appID) == "" {
		return "", errors.New("未配置 HDHaven App ID，无法一键绑定；请在高级设置填入应用 ID 后重试")
	}
	verifier := randToken(64)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randToken(24)
	if err := d.Settings.Set(ctx, "hdhaven_oauth_state", state); err != nil {
		return "", err
	}
	if err := d.Settings.SetSecret(ctx, "hdhaven_oauth_verifier", verifier); err != nil {
		return "", err
	}
	if err := d.Settings.Set(ctx, "hdhaven_oauth_pending_redirect", redirectURI); err != nil {
		return "", err
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {strings.TrimSpace(appID)},
		"redirect_uri":          {redirectURI},
		"scope":                 {hdhavenScope},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	return hdhavenSiteBase + "/oauth/authorize?" + q.Encode(), nil
}

func randToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func (d Deps) hdhavenOAuthStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LegacyRedirect bool `json:"legacy_redirect"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	redirectURI := requestOrigin(r) + "/oauth/hdhaven/callback"
	if body.LegacyRedirect {
		old, _ := d.Settings.Get(r.Context(), "hdhaven_oauth_redirect", "")
		if strings.TrimSpace(old) == "" {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": "没有保存的原回调地址，无法用原回调授权"})
			return
		}
		redirectURI = strings.TrimSpace(old)
	}
	u, err := d.hdhavenStart(r.Context(), redirectURI)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	httpx.WriteJSON(w, http.StatusOK,
		map[string]string{"url": u, "redirect_uri": redirectURI})
}

func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "https" || p == "http" {
		scheme = p
	}
	return scheme + "://" + r.Host
}

// parseOAuthInput accepts a pasted callback URL or a bare code.
func parseOAuthInput(input string) (code, state string) {
	input = strings.TrimSpace(input)
	if u, err := url.Parse(input); err == nil && u.Query().Get("code") != "" {
		return u.Query().Get("code"), u.Query().Get("state")
	}
	return input, ""
}

func (d Deps) hdhavenOAuthComplete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	code, state := parseOAuthInput(body.Input)
	name, err := d.hdhavenExchange(r.Context(), code, state)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

func (d Deps) hdhavenOAuthCallback(w http.ResponseWriter, r *http.Request) {
	back := "/settings?group=sources"
	if e := r.URL.Query().Get("error"); e != "" {
		http.Redirect(w, r, "/settings?hdhaven=err&group=sources", http.StatusSeeOther)
		return
	}
	if _, err := d.hdhavenExchange(r.Context(),
		r.URL.Query().Get("code"), r.URL.Query().Get("state")); err != nil {
		if d.Log != nil {
			d.Log.Warn("hdhaven oauth callback failed", "err", err.Error())
		}
		http.Redirect(w, r, "/settings?hdhaven=err&group=sources", http.StatusSeeOther)
		return
	}
	_ = back
	http.Redirect(w, r, "/settings?hdhaven=ok&group=sources", http.StatusSeeOther)
}

// hdhavenExchange swaps code+verifier for the access token and
// stores it encrypted. Returns the bound account name if the
// profile probe succeeds (best effort).
func (d Deps) hdhavenExchange(ctx context.Context, code, state string) (string, error) {
	if strings.TrimSpace(code) == "" {
		return "", errors.New("没有授权 code，请重新点绑定")
	}
	expected, _ := d.Settings.Get(ctx, "hdhaven_oauth_state", "")
	verifier, _ := d.Settings.Get(ctx, "hdhaven_oauth_verifier", "")
	redirectURI, _ := d.Settings.Get(ctx, "hdhaven_oauth_pending_redirect", "")
	if expected == "" || verifier == "" {
		return "", errors.New("绑定会话已过期，请重新点绑定")
	}
	if state != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(state)) != 1 {
		return "", errors.New("绑定状态校验失败（state 不匹配），请重新绑定")
	}
	appKey, _ := d.Settings.Get(ctx, "hdhaven_app_key", "")
	payload, _ := json.Marshal(map[string]string{
		"grant_type":    "authorization_code",
		"code":          code,
		"redirect_uri":  redirectURI,
		"code_verifier": verifier,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		hdhavenSiteBase+"/api/openapi/oauth/token", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if appKey != "" {
		req.Header.Set("X-HDHaven-App-Key", appKey)
	}
	resp, err := hdhavenHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("栖影换令牌请求失败：%w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	data := doc
	if inner, ok := doc["data"].(map[string]any); ok {
		data = inner
	}
	token, _ := data["access_token"].(string)
	if token == "" {
		msg, _ := doc["message"].(string)
		if msg == "" {
			msg, _ = data["message"].(string)
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return "", fmt.Errorf("栖影换令牌失败：%s", msg)
	}
	if err := d.Settings.SetSecret(ctx, "hdhaven_access_token", token); err != nil {
		return "", err
	}
	if refresh, _ := data["refresh_token"].(string); refresh != "" {
		_ = d.Settings.SetSecret(ctx, "hdhaven_refresh_token", refresh)
	}
	_ = d.Settings.Set(ctx, "hdhaven_bound_at", fmt.Sprint(time.Now().Unix()))
	// Fresh token: any cooldown bound to the dead token is void.
	_ = d.Settings.Set(ctx, "source_cooldown_until_hdhaven", "")
	_ = d.Settings.Set(ctx, "hdhaven_oauth_state", "")
	_ = d.Settings.SetSecret(ctx, "hdhaven_oauth_verifier", "")
	// Remember the redirect that actually worked.
	if redirectURI != "" {
		_ = d.Settings.Set(ctx, "hdhaven_oauth_redirect", redirectURI)
	}
	name := d.hdhavenProfileName(ctx, appKey, token)
	if name != "" {
		_ = d.Settings.Set(ctx, "hdhaven_bound_user", name)
	}
	return name, nil
}

func (d Deps) hdhavenProfileName(ctx context.Context, appKey, token string) string {
	base, _ := d.Settings.Get(ctx, "hdhaven_api_base", "")
	if strings.TrimSpace(base) == "" {
		base = hdhavenSiteBase + "/api/openapi/v1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimSuffix(base, "/")+"/me", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if appKey != "" {
		req.Header.Set("X-HDHaven-App-Key", appKey)
	}
	resp, err := hdhavenHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var doc map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc) != nil {
		return ""
	}
	data := doc
	if inner, ok := doc["data"].(map[string]any); ok {
		data = inner
	}
	for _, k := range []string{"nickname", "username", "name"} {
		if v, _ := data[k].(string); v != "" {
			return v
		}
	}
	return ""
}
