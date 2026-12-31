package playback

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

func acceptanceServer(t *testing.T, status int, body []byte, gotRange *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotRange != nil {
			*gotRange = r.Header.Get("Range")
		}
		if status == http.StatusPartialContent {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)*4))
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAcceptanceAliveRangeCappedAndNoURLLeak(t *testing.T) {
	var gotRange string
	srv := acceptanceServer(t, http.StatusPartialContent,
		[]byte(strings.Repeat("x", 4096)), &gotRange)
	signed := srv.URL + "/movie.mkv?sig=SECRET-SIGNATURE"
	drive := &mockDrive{url: signed, ttl: time.Hour}
	r := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives:   map[string]DriveResolver{Drive115: drive},
	})
	res := r.Acceptance(context.Background(),
		"/CloudNAS/115open/媒体/电影/示例 (2024) {tmdb-1}/示例(2024).mkv", "TestUA")
	if res.State != AcceptanceAlive || !res.RangeSupported {
		t.Fatalf("res %+v", res)
	}
	if res.BytesRead != AcceptanceMaxBytes {
		t.Fatalf("bytes read %d, want cap %d", res.BytesRead, AcceptanceMaxBytes)
	}
	if gotRange != "bytes=0-1023" {
		t.Fatalf("range header %q", gotRange)
	}
	blob, _ := json.Marshal(res)
	if strings.Contains(string(blob), "SECRET-SIGNATURE") ||
		strings.Contains(string(blob), srv.URL) {
		t.Fatalf("signed URL leaked: %s", blob)
	}
	if res.Drive != Drive115 || res.CloudPath == "" {
		t.Fatalf("drive/path missing: %+v", res)
	}
}

func TestAcceptanceThreeState(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusOK, AcceptanceAlive},
		{http.StatusNotFound, AcceptanceDead},
		{http.StatusGone, AcceptanceDead},
		{http.StatusForbidden, AcceptanceUnknown},
		{http.StatusUnauthorized, AcceptanceUnknown},
		{http.StatusTooManyRequests, AcceptanceUnknown},
		{http.StatusInternalServerError, AcceptanceUnknown},
		{http.StatusRequestedRangeNotSatisfiable, AcceptanceUnknown},
	}
	for _, tc := range cases {
		srv := acceptanceServer(t, tc.status, []byte("data"), nil)
		r := NewWithOptions(Options{
			Settings: &fakeSettings{kv: map[string]string{}},
			Logger:   quiet(),
			Drives: map[string]DriveResolver{Drive115: &mockDrive{
				url: srv.URL + "/x.mkv?sig=s", ttl: time.Hour}},
		})
		res := r.Acceptance(context.Background(),
			"/CloudNAS/115open/媒体/x.mkv", "UA")
		if res.State != tc.want {
			t.Errorf("status %d: state %s want %s (%+v)", tc.status, res.State, tc.want, res)
		}
		if tc.status == http.StatusOK && res.RangeSupported {
			t.Errorf("200 must not claim range support: %+v", res)
		}
	}
	// Resolve-side definitive absence is dead; auth is unknown.
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&drives.Error{Kind: drives.KindNotFound, Provider: "115", Message: "未找到"}, AcceptanceDead},
		{&drives.Error{Kind: drives.KindAuth, Provider: "115", Message: "登录失效"}, AcceptanceUnknown},
		{&drives.Error{Kind: drives.KindThrottle, Provider: "115", Message: "限流"}, AcceptanceUnknown},
	} {
		r := NewWithOptions(Options{
			Settings: &fakeSettings{kv: map[string]string{}},
			Logger:   quiet(),
			Drives:   map[string]DriveResolver{Drive115: &mockDrive{err: tc.err}},
		})
		res := r.Acceptance(context.Background(), "/CloudNAS/115open/媒体/x.mkv", "UA")
		if res.State != tc.want {
			t.Errorf("err %v: state %s want %s", tc.err, res.State, tc.want)
		}
	}
	// Empty source is dead; unmapped local is unknown/local.
	r := NewWithOptions(Options{Settings: &fakeSettings{kv: map[string]string{}}, Logger: quiet()})
	if res := r.Acceptance(context.Background(), "", "UA"); res.State != AcceptanceDead {
		t.Errorf("empty: %+v", res)
	}
	if res := r.Acceptance(context.Background(), "/data/local/movie.mkv", "UA"); res.State != AcceptanceUnknown || res.ErrorKind != "local" {
		t.Errorf("local: %+v", res)
	}
}

func TestAcceptanceCached(t *testing.T) {
	srv := acceptanceServer(t, http.StatusPartialContent, []byte("hello"), nil)
	r := NewWithOptions(Options{
		Settings: &fakeSettings{kv: map[string]string{}},
		Logger:   quiet(),
		Drives: map[string]DriveResolver{Drive115: &mockDrive{
			url: srv.URL + "/x.mkv?sig=SECRET", ttl: time.Hour}},
	})
	ctx := context.Background()
	if res := r.Acceptance(ctx, "/CloudNAS/115open/媒体/x.mkv", "UA"); res.State != AcceptanceAlive {
		t.Fatalf("seed acceptance %+v", res)
	}
	entries := r.CacheEntries()
	if len(entries) != 1 {
		t.Fatalf("cache entries %d", len(entries))
	}
	res := r.AcceptanceCached(ctx, entries[0].Key, "UA")
	if res.State != AcceptanceAlive || !res.CacheHit {
		t.Fatalf("cached acceptance %+v", res)
	}
	blob, _ := json.Marshal(res)
	if strings.Contains(string(blob), "SECRET") {
		t.Fatalf("signed URL leaked: %s", blob)
	}
	if res := r.AcceptanceCached(ctx, "115|nope|abc", "UA"); res.State != AcceptanceUnknown {
		t.Fatalf("cache miss must be unknown: %+v", res)
	}
}
