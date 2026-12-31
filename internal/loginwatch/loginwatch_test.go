package loginwatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

type fakeRecorder struct {
	outcomes []store.LoginIPOutcome
	calls    []struct {
		ip         string
		suppress   bool
		deferClaim bool
	}
	released int
}

func (f *fakeRecorder) RecordLoginIP(_ context.Context, _ int64,
	ip, _ string, _ time.Time, _, _ time.Duration, _ int,
	suppress, deferClaim bool) (store.LoginIPOutcome, error) {
	f.calls = append(f.calls, struct {
		ip         string
		suppress   bool
		deferClaim bool
	}{ip, suppress, deferClaim})
	if len(f.outcomes) == 0 {
		return store.LoginIPOutcome{}, nil
	}
	o := f.outcomes[0]
	f.outcomes = f.outcomes[1:]
	return o, nil
}

func (f *fakeRecorder) ReleaseLoginIPClaim(context.Context, int64,
	string, time.Time) error {
	f.released++
	return nil
}

type fakeSettings struct {
	vals map[string]string
	err  error
}

func (f fakeSettings) GetMany(_ context.Context,
	keys []string) (map[string]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]string{}
	for _, k := range keys {
		out[k] = f.vals[k]
	}
	return out, nil
}

func loginReq(remoteAddr string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r.RemoteAddr = remoteAddr
	r.Header.Set("User-Agent", "TestBrowser/1.0")
	return r
}

var testNow = time.Date(2026, 12, 27, 21, 30, 0, 0, time.Local)

func newWatcher(rec *fakeRecorder, settings Settings,
	notify NotifyFunc) *Watcher {
	return &Watcher{Store: rec, Settings: settings, Notify: notify,
		Now: func() time.Time { return testNow }}
}

// The alert fires with username/IP/surface/UA/time and no
// secret material; forwarded headers are ignored in favour of
// the direct peer (spoofing must not forge a known IP).
func TestObserveSendsAlertFromPeerIPOnly(t *testing.T) {
	rec := &fakeRecorder{outcomes: []store.LoginIPOutcome{
		{NewIP: true, Notify: true, FirstSeenAt: testNow, ClaimedAt: testNow}}}
	var title, text string
	w := newWatcher(rec, nil, func(_ context.Context, ti, te string) error {
		title, text = ti, te
		return nil
	})
	r := loginReq("203.0.113.9:5555")
	r.Header.Set("X-Forwarded-For", "1.1.1.1")
	r.Header.Set("X-Real-IP", "1.1.1.1")
	w.Observe(context.Background(), r,
		&auth.User{ID: 1, Username: "alice", IsAdmin: true}, "网页端（8220 管理）")
	if len(rec.calls) != 1 || rec.calls[0].ip != "203.0.113.9" {
		t.Fatalf("recorded calls = %+v, want peer IP only", rec.calls)
	}
	if title != "新 IP 登录" {
		t.Fatalf("title = %q", title)
	}
	for _, want := range []string{"alice", "203.0.113.9", "8220", "TestBrowser/1.0",
		"2026-12-27 21:30:00"} {
		if !strings.Contains(text, want) {
			t.Errorf("alert text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "1.1.1.1") {
		t.Errorf("alert leaked forwarded IP:\n%s", text)
	}
}

// Seed/known outcomes send nothing.
func TestObserveSilentWhenNoNotify(t *testing.T) {
	rec := &fakeRecorder{outcomes: []store.LoginIPOutcome{
		{NewIP: true, Seeded: true}, {}}}
	sent := 0
	w := newWatcher(rec, nil, func(context.Context, string, string) error {
		sent++
		return nil
	})
	u := &auth.User{ID: 1, Username: "alice", IsAdmin: true}
	w.Observe(context.Background(), loginReq("1.2.3.4:1"), u, "网页端")
	w.Observe(context.Background(), loginReq("1.2.3.4:2"), u, "网页端")
	if sent != 0 {
		t.Fatalf("sent = %d, want 0", sent)
	}
}

// Feature off / TG master off / guest account suppress (record
// + settle); settings failure also suppresses.
func TestObserveSuppression(t *testing.T) {
	cases := []struct {
		name     string
		settings Settings
		user     *auth.User
	}{
		{"feature off", fakeSettings{vals: map[string]string{
			KeyEnabled: "0", "tg_notify_enabled": "1"}},
			&auth.User{ID: 1, Username: "alice", IsAdmin: true}},
		{"tg master off", fakeSettings{vals: map[string]string{
			KeyEnabled: "1", "tg_notify_enabled": "0"}},
			&auth.User{ID: 1, Username: "alice", IsAdmin: true}},
		{"guest", fakeSettings{vals: map[string]string{
			KeyEnabled: "1", "tg_notify_enabled": "1",
			"guest_enabled": "1", "guest_username": "guest"}},
			&auth.User{ID: 2, Username: "guest"}},
		{"settings error", fakeSettings{err: errors.New("db down")},
			&auth.User{ID: 1, Username: "alice", IsAdmin: true}},
	}
	for _, c := range cases {
		rec := &fakeRecorder{}
		w := newWatcher(rec, c.settings, nil)
		w.Observe(context.Background(), loginReq("1.2.3.4:1"), c.user, "网页端")
		if len(rec.calls) != 1 || !rec.calls[0].suppress {
			t.Errorf("%s: calls = %+v, want one suppressed record", c.name, rec.calls)
		}
	}
	// Admin named like the guest is not the guest.
	rec := &fakeRecorder{}
	w := newWatcher(rec, fakeSettings{vals: map[string]string{
		"guest_enabled": "1", "guest_username": "guest"}}, nil)
	w.Observe(context.Background(), loginReq("1.2.3.4:1"),
		&auth.User{ID: 1, Username: "guest", IsAdmin: true}, "网页端")
	if rec.calls[0].suppress {
		t.Error("admin must not be suppressed as guest")
	}
}

// A failed send releases the claim and defers re-claiming for
// the retry window (no per-login TG hammering, alert kept).
func TestObserveSendFailureReleasesAndDefers(t *testing.T) {
	rec := &fakeRecorder{outcomes: []store.LoginIPOutcome{
		{NewIP: true, Notify: true, FirstSeenAt: testNow, ClaimedAt: testNow},
		{NewIP: false}}}
	w := newWatcher(rec, nil, func(context.Context, string, string) error {
		return errors.New("tg down")
	})
	u := &auth.User{ID: 1, Username: "alice", IsAdmin: true}
	w.Observe(context.Background(), loginReq("1.2.3.4:1"), u, "网页端")
	if rec.released != 1 {
		t.Fatalf("released = %d, want 1", rec.released)
	}
	w.Observe(context.Background(), loginReq("1.2.3.4:1"), u, "网页端")
	if !rec.calls[1].deferClaim || rec.calls[1].suppress {
		t.Fatalf("second call = %+v, want deferClaim only", rec.calls[1])
	}
}

// Unparseable peer addresses record nothing.
func TestObserveSkipsBadIP(t *testing.T) {
	rec := &fakeRecorder{}
	w := newWatcher(rec, nil, nil)
	w.Observe(context.Background(), loginReq("not-an-ip"),
		&auth.User{ID: 1, Username: "alice"}, "网页端")
	if len(rec.calls) != 0 {
		t.Fatalf("calls = %+v, want none", rec.calls)
	}
}

func TestNormalizeIP(t *testing.T) {
	for in, want := range map[string]string{
		"1.2.3.4":        "1.2.3.4",
		"::ffff:1.2.3.4": "1.2.3.4",
		"2001:DB8::1":    "2001:db8::1",
		"fe80::1%eth0":   "fe80::1",
		" 1.2.3.4 ":      "1.2.3.4",
		"":               "",
		"example.com":    "",
		"1.2.3.4:8080":   "",
		"999.1.1.1":      "",
	} {
		if got := NormalizeIP(in); got != want {
			t.Errorf("NormalizeIP(%q) = %q, want %q", in, got, want)
		}
	}
}

// UA/username cannot forge extra alert lines.
func TestFormatAlertSanitizes(t *testing.T) {
	text := formatAlert("da\nvide", "1.2.3.4", "网页端",
		"UA\r\nIP：9.9.9.9", testNow, testNow)
	if strings.Contains(text, "\nIP：9.9.9.9") || strings.Contains(text, "da\nvide") {
		t.Fatalf("forged lines in alert:\n%s", text)
	}
	// Deferred delivery names the first-seen time.
	text = formatAlert("alice", "1.2.3.4", "网页端", "",
		testNow, testNow.Add(-2*time.Hour))
	if !strings.Contains(text, "首次出现") {
		t.Fatalf("deferred alert missing first-seen note:\n%s", text)
	}
}
