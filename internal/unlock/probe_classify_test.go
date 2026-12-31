package unlock

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 429 is throttle, never expired — even with login wording in
// the body or a non-JSON WAF page (2026-12-27 ext-status audit).
func TestHDHaven429IsThrottleNotAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"code":"RATE_LIMITED","message":"请先登录，请求过于频繁"}`)
	}))
	defer srv.Close()
	c := NewHDHaven("appkey", "tok")
	c.BaseURL = srv.URL
	c.MinInterval = 0
	_, err := c.Profile(context.Background())
	e := AsError(err)
	if e.Kind != KindThrottle {
		t.Fatalf("kind=%s, want throttle (%v)", e.Kind, err)
	}
	if d := time.Until(e.CooldownUntil); d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("CooldownUntil in %v, want ~10m", d)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `<html>too many requests</html>`)
	}))
	defer srv2.Close()
	c2 := NewHDHaven("appkey", "tok")
	c2.BaseURL = srv2.URL
	c2.MinInterval = 0
	_, err = c2.Profile(context.Background())
	if AsError(err).Kind != KindThrottle {
		t.Fatalf("non-JSON 429 kind=%s, want throttle", AsError(err).Kind)
	}
}

// The personal-Key probe hits only the compliant read endpoint
// with X-API-Key, and a suspension message is throttle.
func TestJyingProbeAPIKeyCompliant(t *testing.T) {
	var sawPath, sawKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawKey = r.Header.Get("X-API-Key")
		if r.Header.Get("X-App-User-Token") != "" {
			t.Error("key probe must not send the login token")
		}
		fmt.Fprint(w, `{"status":"success","results":[]}`)
	}))
	defer srv.Close()
	c := &Jying{BaseURL: srv.URL, Token: "tok", APIKey: "pk"}
	if err := c.ProbeAPIKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sawPath != "/api/read/v1/movies/" || sawKey != "pk" {
		t.Fatalf("path=%s key=%s", sawPath, sawKey)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"status":"error","message":"个人 API Key 因异常调用已暂停使用，1 天后恢复"}`)
	}))
	defer srv2.Close()
	c2 := &Jying{BaseURL: srv2.URL, APIKey: "pk"}
	err := c2.ProbeAPIKey(context.Background())
	if AsError(err).Kind != KindThrottle {
		t.Fatalf("suspension kind=%s, want throttle (%v)", AsError(err).Kind, err)
	}
}
