package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCSRFGuard(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := CSRFGuard("tesea_session", next)
	cases := []struct {
		name    string
		method  string
		cookie  bool
		headers map[string]string
		want    int
	}{
		{"cookie write no header", "POST", true, nil, 403},
		{"cookie write with header", "POST", true,
			map[string]string{"X-Tesea-Request": "1"}, 200},
		{"cookie write cross origin", "POST", true,
			map[string]string{"X-Tesea-Request": "1", "Origin": "http://evil.example"}, 403},
		{"cookie write same origin", "POST", true,
			map[string]string{"X-Tesea-Request": "1", "Origin": "http://nas.example:8220"}, 200},
		{"cookie write cross-site fetch", "DELETE", true,
			map[string]string{"X-Tesea-Request": "1", "Sec-Fetch-Site": "cross-site"}, 403},
		{"cookie read", "GET", true, nil, 200},
		{"no cookie write (login/client API)", "POST", false, nil, 200},
		{"api key write with cookie present", "POST", true,
			map[string]string{"X-API-Key": "k"}, 200},
		{"bearer write with cookie present", "PUT", true,
			map[string]string{"Authorization": "Bearer x"}, 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(c.method, "http://nas.example:8220/api/x", nil)
			if c.cookie {
				r.AddCookie(&http.Cookie{Name: "tesea_session", Value: "tok"})
			}
			for k, v := range c.headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != c.want {
				t.Fatalf("code=%d want %d", w.Code, c.want)
			}
		})
	}
}
