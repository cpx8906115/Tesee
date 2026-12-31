package checkin_test

// Batch-6 wiring tests: default sources, cloud_write_enabled
// gate default-off, 115 points-sign endpoint against a mock, and
// skipped semantics for unconfigured sources.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/checkin"
)

func TestDefaultSourcesAndGateOff(t *testing.T) {
	st, settings := openDB(t)
	ctx := context.Background()

	// No explicit sources: engine self-wires the sites and
	// the cloud_write_enabled gate (default off).
	e := checkin.New(checkin.Options{Pool: st.Pool(), Settings: settings, Logger: quietLogger()})
	names := e.Sources()
	want := []string{"jying", "hdhaven", "p115"}
	if len(names) != len(want) {
		t.Fatalf("sources=%v want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("sources=%v want %v", names, want)
		}
	}
	sum, err := e.RunOnce(ctx, false)
	if err != nil || !sum.Disabled {
		t.Fatalf("gate-off run: sum=%+v err=%v", sum, err)
	}
	for _, o := range sum.Outcomes {
		if o.Status != checkin.StatusDisabled {
			t.Fatalf("outcome while gated: %+v", o)
		}
	}
	// Nothing recorded while gated: flipping the gate later the
	// same day still allows a full run.
	records, err := e.Records(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.Attempts != 0 {
			t.Fatalf("attempt consumed while gated: %+v", r)
		}
	}

	// Gate on, nothing configured: unlock sources skip
	// (terminal), but 115 sign-in is enabled with its login
	// state gone => explicit failure (A6), not a skipped
	// success.
	if err := settings.Set(ctx, "cloud_write_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	_ = settings.Set(ctx, "p115_checkin_enabled", "1")
	sum, err = e.RunOnce(ctx, false)
	if err == nil || !strings.Contains(err.Error(), "登录态丢失") {
		t.Fatalf("gate-on run err=%v, want explicit 115 login-lost failure", err)
	}
	for _, o := range sum.Outcomes {
		if o.Source == "p115" {
			if o.Status == checkin.StatusSkipped {
				t.Fatalf("p115 outcome skipped despite login loss: %+v", o)
			}
		} else if o.Status != checkin.StatusSkipped {
			t.Fatalf("unconfigured outcome: %+v", o)
		}
	}
}

type mockP115 struct {
	signedToday bool
	posts       atomic.Int32
	lastToken   string
	authFail    bool
}

func (m *mockP115) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/sign", func(w http.ResponseWriter, r *http.Request) {
		if m.authFail {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"state":false,"errno":99,"msg":"未登录"}`)
			return
		}
		if r.Method == http.MethodGet {
			signed := 0
			if m.signedToday {
				signed = 1
			}
			fmt.Fprintf(w, `{"state":true,"data":{"is_sign_today":%d,"continuous_day":7}}`, signed)
			return
		}
		m.posts.Add(1)
		_ = r.ParseForm()
		m.lastToken = r.Form.Get("token")
		fmt.Fprint(w, `{"state":true,"data":{"points_num":15,"continuous_day":8}}`)
	})
	mux.HandleFunc("/balance", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"state":true,"data":{"balance":1234}}`)
	})
	return mux
}

func TestP115SourceSignFlow(t *testing.T) {
	_, settings := openDB(t)
	ctx := context.Background()
	if err := settings.SetSecret(ctx, "p115_cookie", "UID=4242_abc; CID=x"); err != nil {
		t.Fatal(err)
	}
	mock := &mockP115{}
	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)
	fixed := time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC)
	src := &checkin.P115Source{
		Settings: settings, SignURL: srv.URL + "/sign",
		BalanceURL: srv.URL + "/balance", Now: func() time.Time { return fixed },
	}

	res, err := src.Checkin(ctx)
	if err != nil || res.AlreadyDone || res.Points != 15 {
		t.Fatalf("sign: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Detail, "连续 8 天") || !strings.Contains(res.Detail, "枫叶余额 1234") {
		t.Fatalf("detail=%q", res.Detail)
	}
	sum := sha1.Sum([]byte(fmt.Sprintf("4242-Points_Sign@#115-%d", fixed.Unix())))
	if mock.lastToken != hex.EncodeToString(sum[:]) {
		t.Fatalf("token=%q want md5 form", mock.lastToken)
	}

	// Already signed: status probe only, no second POST.
	mock.signedToday = true
	res, err = src.Checkin(ctx)
	if err != nil || !res.AlreadyDone || mock.posts.Load() != 1 {
		t.Fatalf("already: res=%+v err=%v posts=%d", res, err, mock.posts.Load())
	}

	// Auth failure is a real failure (bounded retries), not skipped.
	mock.authFail = true
	if _, err := src.Checkin(ctx); err == nil || !strings.Contains(err.Error(), "登录失效") {
		t.Fatalf("auth failure err=%v", err)
	}

	// Toggle off => skipped; enabled with login state gone =>
	// explicit failure (A6), not a skipped success.
	mock.authFail = false
	_ = settings.Set(ctx, "p115_checkin_enabled", "0")
	res, err = src.Checkin(ctx)
	if err != nil || !res.Skipped {
		t.Fatalf("toggle off: res=%+v err=%v", res, err)
	}
	_ = settings.Set(ctx, "p115_checkin_enabled", "1")
	_ = settings.SetSecret(ctx, "p115_cookie", "")
	res, err = src.Checkin(ctx)
	if err == nil || res.Skipped || !strings.Contains(err.Error(), "登录态丢失") {
		t.Fatalf("no cookie: res=%+v err=%v, want explicit login-lost failure", res, err)
	}
}
