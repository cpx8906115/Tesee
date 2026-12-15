package drives

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestP123(base string) *P123 {
	return NewP123(P123Config{Config: fastConfig(base), Token: "Bearer fake-token"})
}

func TestP123ListPaginationAndHeaders(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/user/info":
			writeJSON(w, 200, `{"code":0,"data":{"Nickname":"tester"}}`)
		case "/file/list/new":
			page := r.URL.Query().Get("Page")
			if page == "1" {
				writeJSON(w, 200, `{"code":0,"data":{"Next":2,"InfoList":[
					{"FileId":11,"FileName":"剧集","Type":1,"Size":0},
					{"FileId":12,"FileName":"a.mkv","Type":0,"Size":2048,"Etag":"etag-a","S3KeyFlag":"flag-a"}]}}`)
			} else {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":13,"FileName":"b.mkv","Type":0,"Size":1024,"Etag":"etag-b"}]}}`)
			}
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP123(mock.URL)
	items, err := c.ListDir(context.Background(), "0")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || !items[0].IsDir || items[1].IsDir ||
		items[1].Etag != "etag-a" || items[1].S3KeyFlag != "flag-a" {
		t.Fatalf("items = %+v", items)
	}
	req := mock.lastPath("/file/list/new")
	if req.Header.Get("Authorization") != "Bearer fake-token" ||
		req.Header.Get("Platform") != "web" || req.Header.Get("App-Version") != "3" {
		t.Fatalf("headers = %v", req.Header)
	}
	// Signed query: original params plus one numeric timeSign key.
	q, _ := url.ParseQuery(req.Query)
	if q.Get("parentFileId") != "0" || q.Get("limit") != "100" {
		t.Fatalf("list params = %s", req.Query)
	}
	signed := false
	for k, vals := range q {
		if isAllDigits(k) && strings.Count(vals[0], "-") == 2 {
			signed = true
		}
	}
	if !signed {
		t.Fatalf("sign param missing in %s", req.Query)
	}
	if mock.countPath("/user/info") != 1 {
		t.Fatal("auth probe should run once")
	}
	// Second list within probe window: no extra probe.
	if _, err := c.ListDir(context.Background(), "0"); err != nil {
		t.Fatal(err)
	}
	if mock.countPath("/user/info") != 1 {
		t.Fatal("auth probe should be cached 60s")
	}
}

func TestP123DirectURL(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/file/download_info" {
			writeJSON(w, 404, `{}`)
			return
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		if req["fileId"].(float64) != 12 || req["etag"] != "etag-a" ||
			req["s3keyFlag"] != "flag-a" || req["fileName"] != "a.mkv" {
			t.Errorf("download_info body = %s", body)
		}
		writeJSON(w, 200, `{"code":0,"data":{"DownloadUrl":"https://cdn.example/a.mkv"}}`)
	})
	du, err := newTestP123(mock.URL).DirectURL(context.Background(),
		FileRef{FileID: "12", Name: "a.mkv", Size: 2048, Etag: "etag-a", S3KeyFlag: "flag-a"})
	if err != nil || du.URL != "https://cdn.example/a.mkv" {
		t.Fatalf("du = %+v err=%v", du, err)
	}
}

func TestP123DirectURLFillsFromCloudPathAndTTL(t *testing.T) {
	expires := time.Now().Add(2 * time.Hour).Unix()
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/user/info":
			writeJSON(w, 200, `{"code":0,"data":{}}`)
		case "/file/list/new":
			parent := r.URL.Query().Get("parentFileId")
			if parent == "0" {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":11,"FileName":"媒体","Type":1,"Size":0}]}}`)
			} else {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":12,"FileName":"a.mkv","Type":0,"Size":2048,"Etag":"etag-a","S3KeyFlag":"flag-a"}]}}`)
			}
		case "/file/download_info":
			var req map[string]any
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatal(err)
			}
			if req["fileId"].(float64) != 12 || req["etag"] != "etag-a" ||
				req["s3keyFlag"] != "flag-a" || req["fileName"] != "a.mkv" ||
				req["size"].(float64) != 2048 {
				t.Errorf("download_info body not completed from path: %s", body)
			}
			writeJSON(w, 200, `{"code":0,"data":{"download_url":"https://cdn.example/a.mkv?expires=`+
				strconv.FormatInt(expires, 10)+`"}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP123(mock.URL)
	// Ref with only a cloud path: etag/s3keyFlag/name/size filled in.
	du, err := c.DirectURL(context.Background(), FileRef{CloudPath: "媒体/a.mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(du.URL, "https://cdn.example/a.mkv") {
		t.Fatalf("du = %+v", du)
	}
	if du.TTL < 100*time.Minute || du.TTL > 2*time.Hour {
		t.Fatalf("ttl = %v, want ~115m (expiry minus 5m margin)", du.TTL)
	}
	// ResolveURL (playback interface shape) reaches the same endpoint.
	du, err = c.ResolveURL(context.Background(), "媒体/a.mkv", "ua", false)
	if err != nil || du.URL == "" {
		t.Fatalf("ResolveURL du=%+v err=%v", du, err)
	}
	if mock.countPath("/file/download_info") != 2 {
		t.Fatalf("download_info calls = %d", mock.countPath("/file/download_info"))
	}
}

func TestP123DirectURLMissingAndQuota(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"code":0,"data":{}}`)
	})
	_, err := newTestP123(mock.URL).DirectURL(context.Background(),
		FileRef{FileID: "12", Name: "a.mkv", Etag: "e", S3KeyFlag: "f", Size: 1})
	if KindOf(err) != KindUnknown || !IsRetryable(err) {
		t.Fatalf("missing url err = %v", err)
	}
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"code":5113,"message":"流量超限"}`)
	})
	_, err = newTestP123(mock2.URL).DirectURL(context.Background(),
		FileRef{FileID: "12", Name: "a.mkv", Etag: "e", S3KeyFlag: "f", Size: 1})
	if KindOf(err) != KindManual {
		t.Fatalf("quota err = %v", err)
	}
	if ttl := p123TTLFromURL("https://cdn.example/a.mkv", time.Now()); ttl != 0 {
		t.Fatalf("unknown expiry ttl = %v", ttl)
	}
}

func TestP123ErrorClassification(t *testing.T) {
	cases := []struct {
		status int
		body   string
		kind   Kind
	}{
		{429, `{"code":429,"message":"too many"}`, KindThrottle},
		{200, `{"code":5112,"message":"需要登录"}`, KindAuth},
		{200, `{"code":5113,"message":"流量超限"}`, KindManual},
		{200, `{"code":9999,"message":"神秘错误"}`, KindUnknown},
		{200, `{"code":1234,"message":"分享已失效"}`, KindInvalid},
		{200, `{"code":1234,"message":"账号存在安全风险，请短信验证码验证"}`, KindManual},
		{403, `<html>waf</html>`, KindNetwork},
		{401, `{"code":401,"message":"unauthorized"}`, KindAuth},
	}
	for _, tc := range cases {
		mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if r.URL.Path == "/user/info" {
				writeJSON(w, 200, `{"code":0,"data":{}}`)
				return
			}
			writeJSON(w, tc.status, tc.body)
		})
		_, err := newTestP123(mock.URL).ListDir(context.Background(), "0")
		if KindOf(err) != tc.kind {
			t.Fatalf("body %s kind=%s want %s", tc.body, KindOf(err), tc.kind)
		}
		if (tc.kind == KindUnknown || tc.kind == KindNetwork) && !IsRetryable(err) {
			t.Fatalf("kind %s must be retryable", tc.kind)
		}
		if (tc.kind == KindThrottle || tc.kind == KindAuth) && IsRetryable(err) {
			t.Fatalf("kind %s must not be retryable", tc.kind)
		}
	}
}
