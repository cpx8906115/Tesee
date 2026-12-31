package drives

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func newTestGuangya(base string) *Guangya {
	return NewGuangya(GuangyaConfig{
		Config:      fastConfig(base),
		AccessToken: "fake-access",
		DeviceID:    "fakedevice",
		SMID:        "fakesmid",
		DiffRetries: 3,
	})
}

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("body not json: %s", body)
	}
	return m
}

func TestGuangyaListPaginationAndResType(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		req := decodeBody(t, body)
		if req["pageSize"].(float64) != 1000 {
			t.Errorf("pageSize = %v, want 1000", req["pageSize"])
		}
		page := int(req["page"].(float64))
		var sb strings.Builder
		sb.WriteString(`{"code":0,"msg":"success","data":{"total":150,"list":[`)
		n := 100
		if page == 1 {
			n = 50
		}
		for i := 0; i < n; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			if page == 0 && i == 0 {
				// mkv: resType=1 file, fileType=2 video — NOT a dir.
				sb.WriteString(`{"fileId":"v1","fileName":"movie.mkv","resType":1,"fileType":2,"fileSize":123,"parentId":""}`)
			} else if page == 0 && i == 1 {
				sb.WriteString(`{"fileId":"d1","fileName":"剧集","resType":2,"fileType":0,"parentId":""}`)
			} else {
				fmt.Fprintf(&sb, `{"fileId":"f%d-%d","fileName":"x.mkv","resType":1,"fileSize":1}`, page, i)
			}
		}
		sb.WriteString(`]}}`)
		writeJSON(w, 200, sb.String())
	})
	c := newTestGuangya(mock.URL)
	items, err := c.ListDir(context.Background(), "", PriorityBatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 150 {
		t.Fatalf("items = %d", len(items))
	}
	if items[0].IsDir {
		t.Fatal("resType=1/fileType=2 video misjudged as dir")
	}
	if !items[1].IsDir {
		t.Fatal("resType=2 must be dir")
	}
	req := mock.lastPath("/userres/v1/file/get_file_list")
	if req.Header.Get("Authorization") != "Bearer fake-access" {
		t.Fatal("auth header missing")
	}
	if req.Header.Get("Did") != "fakedevice" || req.Header.Get("Dt") != "4" {
		t.Fatal("did/dt headers missing")
	}
}

func TestGuangyaDirectURL(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		req := decodeBody(t, body)
		if req["fileId"] != "v1" {
			t.Errorf("fileId = %v", req["fileId"])
		}
		writeJSON(w, 200, `{"code":0,"data":{"signedURL":"https://cdn.example/v1.mkv","urlDuration":3600}}`)
	})
	du, err := newTestGuangya(mock.URL).DirectURL(context.Background(), "v1", PriorityPlayback)
	if err != nil || du.URL != "https://cdn.example/v1.mkv" || du.TTL != 3300*1e9 {
		t.Fatalf("du = %+v err=%v", du, err)
	}
}

func TestGuangyaErrorClassification(t *testing.T) {
	// 429 throttle, no retry.
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		w.Header().Set("Retry-After", "30")
		writeJSON(w, 429, `{"code":429,"msg":"too many"}`)
	})
	_, err := newTestGuangya(mock.URL).ListDir(context.Background(), "", PriorityBatch)
	if KindOf(err) != KindThrottle || IsRetryable(err) || calls.Load() != 1 {
		t.Fatalf("429 err=%v calls=%d", err, calls.Load())
	}
	// Unknown business code -> unknown retryable.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"code":9999,"msg":"神秘错误"}`)
	})
	_, err = newTestGuangya(mock2.URL).ListDir(context.Background(), "", PriorityBatch)
	if KindOf(err) != KindUnknown || !IsRetryable(err) {
		t.Fatalf("unknown code err=%v kind=%s", err, KindOf(err))
	}
	// Explicit invalid.
	mock3 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"code":1234,"msg":"分享已失效"}`)
	})
	_, err = newTestGuangya(mock3.URL).ListDir(context.Background(), "", PriorityBatch)
	if KindOf(err) != KindInvalid || IsRetryable(err) {
		t.Fatalf("invalid err=%v", err)
	}
	// 403 non-JSON -> network retryable, not auth/invalid.
	mock4 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 403, `<html>waf</html>`)
	})
	_, err = newTestGuangya(mock4.URL).ListDir(context.Background(), "", PriorityBatch)
	if KindOf(err) != KindNetwork || !IsRetryable(err) {
		t.Fatalf("403 err=%v kind=%s", err, KindOf(err))
	}
}

func TestGuangyaRefreshOn401(t *testing.T) {
	var listCalls atomic.Int32
	var onTokens []string
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			if listCalls.Add(1) == 1 {
				if r.Header.Get("Authorization") != "Bearer old-access" {
					t.Errorf("first auth = %s", r.Header.Get("Authorization"))
				}
				writeJSON(w, 401, `{"code":401,"msg":"unauthorized"}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer new-access" {
				t.Errorf("retry auth = %s", r.Header.Get("Authorization"))
			}
			writeJSON(w, 200, `{"code":0,"data":{"total":0,"list":[]}}`)
		case "/v1/auth/token":
			req := decodeBody(t, body)
			if req["grant_type"] != "refresh_token" || req["refresh_token"] != "old-refresh" {
				t.Errorf("refresh req = %s", body)
			}
			writeJSON(w, 200, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":7200}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := NewGuangya(GuangyaConfig{
		Config: fastConfig(mock.URL), AccessToken: "old-access", RefreshToken: "old-refresh",
		DeviceID: "fakedevice", SMID: "fakesmid",
		OnTokens: func(access, refresh string, expiresIn int64) {
			onTokens = []string{access, refresh}
		},
	})
	items, err := c.ListDir(context.Background(), "", PriorityBatch)
	if err != nil || len(items) != 0 {
		t.Fatalf("list after refresh err=%v", err)
	}
	if len(onTokens) != 2 || onTokens[0] != "new-access" || onTokens[1] != "new-refresh" {
		t.Fatalf("OnTokens = %v", onTokens)
	}
	// invalid_grant -> auth, no retry.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 400, `{"error":"invalid_grant"}`)
	})
	c2 := NewGuangya(GuangyaConfig{Config: fastConfig(mock2.URL), RefreshToken: "bad"})
	if _, err := c2.RefreshToken(context.Background(), PriorityBatch); KindOf(err) != KindAuth {
		t.Fatalf("invalid_grant err=%v", err)
	}
}

func TestGuangyaResolveEarlyStopAndPathCache(t *testing.T) {
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		req := decodeBody(t, body)
		page := int(req["page"].(float64))
		parent, _ := req["parentId"].(string)
		// Root: media dir on page 0. media/: target on page 1 of 3.
		if parent == "" {
			fmt.Fprint(w, `{"code":0,"data":{"total":1,"list":[{"fileId":"d1","fileName":"media","resType":2}]}}`)
			return
		}
		if page == 0 {
			fmt.Fprint(w, `{"code":0,"data":{"total":2500,"list":[{"fileId":"x1","fileName":"other.mkv","resType":1}]}}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"total":2500,"list":[{"fileId":"f9","fileName":"movie.mkv","resType":1,"fileSize":42},{"fileId":"f10","fileName":"sibling.mkv","resType":1}]}}`)
	})
	c := newTestGuangya(mock.URL)
	ref, err := c.Resolve(context.Background(), "media/movie.mkv", PriorityPlayback)
	if err != nil || ref.FileID != "f9" {
		t.Fatalf("resolve = %+v, %v", ref, err)
	}
	// Root page + media page 0 + one speculative wave (pages 1-4,
	// target on page 1): wave-parallel paging trades ≤3 extra
	// page fetches for not serializing on RTT.
	if calls.Load() != 6 {
		t.Fatalf("calls = %d, want 6 (root + page0 + wave of 4)", calls.Load())
	}
	// Second resolve + sibling: path cache, zero listing calls.
	if _, err := c.Resolve(context.Background(), "media/movie.mkv", PriorityPlayback); err != nil {
		t.Fatal(err)
	}
	ref, err = c.Resolve(context.Background(), "media/sibling.mkv", PriorityPlayback)
	if err != nil || ref.FileID != "f10" {
		t.Fatalf("sibling = %+v, %v", ref, err)
	}
	if calls.Load() != 6 {
		t.Fatalf("calls after cache = %d, want 6", calls.Load())
	}
}

func TestGuangyaModifiedAliases(t *testing.T) {
	cases := []struct {
		raw  jobj
		want int64
	}{
		{jobj{"updateTime": json.Number("1700000000")}, 1700000000},
		{jobj{"createTime": json.Number("1700000000000")}, 1700000000},
		{jobj{"gmtCreate": "1700000000"}, 1700000000},
		{jobj{"created_at": "2023-11-14T22:13:20Z"}, 1700000000},
		{jobj{"uploadTime": "2023-11-14 22:13:20"}, 0}, // local tz, checked below
		{jobj{"fileName": "x.mkv"}, 0},
	}
	for i, c := range cases {
		got := guangyaModified(c.raw)
		if i == 4 {
			if got == 0 {
				t.Fatalf("case %d: string date not parsed", i)
			}
			continue
		}
		if got != c.want {
			t.Fatalf("case %d: got %d want %d", i, got, c.want)
		}
	}
}
