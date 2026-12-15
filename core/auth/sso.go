package auth

// SSO one-time tokens between Tesea and Teseo (2026-12-15
// B组): the sidebar jump should not need a second login. The issuer
// (the app the user is already logged into) mints a short-lived
// HMAC-SHA256-signed token; the peer verifies the signature, the
// audience and the expiry, claims the token id exactly once
// (anti-replay), maps the username to its local account (creating
// it on first jump) and starts a normal session cookie.
//
// Wire format: v1.<base64url(payload json)>.<base64url(hmac)>
// Payload: {iss, aud, sub, admin, iat, exp, jti} — 60s lifetime,
// so a leaked URL (browser history, proxy log) is useless almost
// immediately and single-use even within the window. Access logs
// record the path only, never the query string.
//
// The shared secret comes from the environment
// (TESEA_SSO_SECRET / TESEO_SSO_SECRET, same value both sides,
// >= 32 chars). Unset/short = SSO disabled: the issue endpoint
// answers 503 and the sidebar falls back to a plain link.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/loginlimit"

	"github.com/cpx8906115/Tesee/core/httpx"
)

const (
	ssoTTL       = 60 * time.Second
	ssoMinKey    = 32
	ssoClockSkew = 30 * time.Second
)

var errSSODisabled = errors.New("sso not configured")

type ssoClaims struct {
	Iss   string `json:"iss"`
	Aud   string `json:"aud"`
	Sub   string `json:"sub"`
	Admin bool   `json:"admin"`
	Iat   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
	Jti   string `json:"jti"`
}

// WithSSO enables one-time-token SSO with the peer app. self/peer
// are the audience names ("tesea"/"teseo"); failPath is where a
// rejected token lands the browser (the local login page). A short
// or empty secret leaves SSO disabled.
func (a *Service) WithSSO(secret, self, peer, failPath string) *Service {
	if len(secret) >= ssoMinKey {
		a.ssoSecret = secret
	}
	a.ssoSelf, a.ssoPeer, a.ssoFailPath = self, peer, failPath
	return a
}

func (a *Service) ssoSign(payload []byte) []byte {
	mac := hmac.New(sha256.New, []byte(a.ssoSecret))
	mac.Write([]byte("v1."))
	mac.Write(payload)
	return mac.Sum(nil)
}

// issueSSOToken mints a token for the peer app.
func (a *Service) issueSSOToken(u *User) (string, error) {
	if a.ssoSecret == "" {
		return "", errSSODisabled
	}
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	now := time.Now()
	raw, err := json.Marshal(ssoClaims{
		Iss: a.ssoSelf, Aud: a.ssoPeer, Sub: u.Username, Admin: u.IsAdmin,
		Iat: now.Unix(), Exp: now.Add(ssoTTL).Unix(), Jti: hex.EncodeToString(jti),
	})
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	sig := base64.RawURLEncoding.EncodeToString(a.ssoSign([]byte(body)))
	return "v1." + body + "." + sig, nil
}

// verifySSOToken checks signature, audience and lifetime. It does
// not claim the jti; the caller does that before trusting sub.
func (a *Service) verifySSOToken(token string) (*ssoClaims, error) {
	if a.ssoSecret == "" {
		return nil, errSSODisabled
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return nil, errors.New("bad token shape")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, a.ssoSign([]byte(parts[1]))) {
		return nil, errors.New("bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("bad payload")
	}
	var c ssoClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, errors.New("bad payload")
	}
	now := time.Now()
	switch {
	case c.Iss != a.ssoPeer || c.Aud != a.ssoSelf:
		return nil, errors.New("wrong audience")
	case c.Sub == "" || c.Jti == "":
		return nil, errors.New("missing subject")
	case now.Unix() > c.Exp:
		return nil, errors.New("expired")
	case c.Iat > now.Add(ssoClockSkew).Unix():
		return nil, errors.New("issued in the future")
	}
	return &c, nil
}

// HandleSSOToken mints a one-time token for the peer app (behind
// RequireAuth). The sidebar JS turns it into <peer>/sso?token=...
func (a *Service) HandleSSOToken(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	token, err := a.issueSSOToken(u)
	if errors.Is(err, errSSODisabled) {
		httpx.WriteJSON(w, http.StatusServiceUnavailable,
			map[string]string{"error": "sso not configured"})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, ssoTokenResponse{
		Token: token, ExpiresIn: int(ssoTTL.Seconds()), Peer: a.ssoPeer,
	})
}

// HandleSSOConsume verifies a peer-issued token, claims it once,
// maps the username to a local account and starts a session.
// Failures land on the local login page; the reason is not leaked.
func (a *Service) HandleSSOConsume(w http.ResponseWriter, r *http.Request) {
	fail := func() {
		path := a.ssoFailPath
		if path == "" {
			path = "/"
		}
		http.Redirect(w, r, path, http.StatusFound)
	}
	key := "sso|" + loginlimit.ClientIP(r)
	if locked, _ := a.limiter.Locked(key); locked {
		fail()
		return
	}
	claims, err := a.verifySSOToken(r.URL.Query().Get("token"))
	if err != nil {
		a.limiter.RecordFailure(key)
		fail()
		return
	}
	claimed, err := a.store.ClaimSSOToken(r.Context(), claims.Jti,
		time.Unix(claims.Exp, 0))
	if err != nil || !claimed {
		// Replay (or store trouble): never start a session.
		a.limiter.RecordFailure(key)
		fail()
		return
	}
	u, err := a.mapSSOUser(r, claims)
	if err != nil {
		fail()
		return
	}
	a.limiter.Clear(key)
	if !a.startSessionCookie(w, r, u, true) {
		fail()
		return
	}
	http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusFound)
}

// mapSSOUser resolves the token subject to a local account by
// username. A missing account is created with the token's admin
// flag and an unusable random password (SSO or a later password
// reset are the only ways in); an existing account keeps its local
// role — the peer never escalates or demotes it.
func (a *Service) mapSSOUser(r *http.Request, claims *ssoClaims) (*User, error) {
	u, err := a.store.UserByName(r.Context(), claims.Sub)
	if err == nil {
		return u, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	pw := make([]byte, 32)
	if _, err := rand.Read(pw); err != nil {
		return nil, err
	}
	hash, err := HashPassword(hex.EncodeToString(pw))
	if err != nil {
		return nil, err
	}
	u, err = a.store.CreateUserWithRole(r.Context(), claims.Sub, hash, claims.Admin)
	if err != nil {
		// Lost a create race: the account exists now.
		if again, err2 := a.store.UserByName(r.Context(), claims.Sub); err2 == nil {
			return again, nil
		}
		return nil, err
	}
	return u, nil
}

// safeNext only allows local paths as the post-SSO destination.
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return "/"
	}
	return next
}

type ssoTokenResponse struct {
	Token     string `json:"token"`
	ExpiresIn int    `json:"expires_in"`
	Peer      string `json:"peer"`
}
