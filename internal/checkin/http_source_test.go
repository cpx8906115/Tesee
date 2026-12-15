package checkin_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/checkin"
)

func TestHTTPSourceSuccessWithCookieAndPoints(t *testing.T) {
	var gotCookie, gotMethod, gotForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotMethod = r.Method
		_ = r.ParseForm()
		gotForm = r.Form.Get("action")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"签到成功，获得 15 积分"}`))
	}))
	defer srv.Close()

	src := checkin.NewHTTPSource("财神", srv.URL)
	src.Method = http.MethodPost
	src.Form = map[string]string{"action": "sign"}
	src.CookieFunc = func(context.Context) (string, error) {
		return "session=secret-value", nil
	}
	src.SuccessPatterns = []string{"签到成功"}
	src.PointsPattern = `获得\s*(\d+)\s*积分`

	res, err := src.Checkin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.AlreadyDone || res.Points != 15 {
		t.Fatalf("result = %+v", res)
	}
	if gotCookie != "session=secret-value" || gotMethod != http.MethodPost ||
		gotForm != "sign" {
		t.Fatalf("request cookie=%q method=%q form=%q", gotCookie, gotMethod, gotForm)
	}
	if strings.Contains(res.Detail, "secret-value") {
		t.Fatalf("cookie leaked into detail: %q", res.Detail)
	}
	if res.Detail != "签到成功，获得 15 积分" {
		t.Fatalf("detail = %q, want JSON msg extracted", res.Detail)
	}
}

func TestHTTPSourceAlreadyDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest) // already-pattern beats status
		_, _ = w.Write([]byte(`{"msg":"今日已签到"}`))
	}))
	defer srv.Close()
	src := checkin.NewHTTPSource("115", srv.URL)
	src.Cookie = "a=b"
	res, err := src.Checkin(context.Background())
	if err != nil || !res.AlreadyDone {
		t.Fatalf("result = %+v, err = %v", res, err)
	}
}

func TestHTTPSourceFailures(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		tweak   func(*checkin.HTTPSource)
		wantSub string
	}{
		{
			name: "failure pattern",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("请先登录"))
			},
			tweak:   func(s *checkin.HTTPSource) { s.FailurePatterns = []string{"请先登录"} },
			wantSub: "rejected",
		},
		{
			name: "http error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("oops"))
			},
			wantSub: "HTTP 500",
		},
		{
			name: "success pattern missing (expired cookie login page)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("<html>login page</html>"))
			},
			tweak:   func(s *checkin.HTTPSource) { s.SuccessPatterns = []string{"签到成功"} },
			wantSub: "success pattern not found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			src := checkin.NewHTTPSource("x", srv.URL)
			src.Cookie = "a=b"
			if tc.tweak != nil {
				tc.tweak(src)
			}
			_, err := src.Checkin(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantSub)
			}
		})
	}
}

func TestHTTPSourceNoCookieNoRequest(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
	}))
	defer srv.Close()
	src := checkin.NewHTTPSource("x", srv.URL)
	if _, err := src.Checkin(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "cookie not configured") {
		t.Fatalf("err = %v", err)
	}
	if hit {
		t.Fatal("request sent without cookie")
	}
}
