package drives

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fake115Cookie = "UID=12345678_1; CID=fakecid; SEID=fakeseid; KID=fakekid"

func newTestP115(base string) *P115 {
	return NewP115(P115Config{Config: fastConfig(base), Cookie: fake115Cookie})
}

func TestP115ListDirPaginationAndEntryShape(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var sb strings.Builder
		sb.WriteString(`{"state":true,"count":1500,"data":[`)
		n := 1000
		if offset == 1000 {
			n = 500
		}
		for i := 0; i < n; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			if offset == 0 && i == 0 {
				// directory entry + big fid precision check on file below
				sb.WriteString(`{"cid":"111","n":"剧集","fc":0,"pid":"0"}`)
			} else if offset == 0 && i == 1 {
				sb.WriteString(`{"fid":1234567890123456789,"n":"a.mkv","fc":1,"s":2048,"pc":"pick1","sha1":"abcdef","te":1700000000,"pid":"0"}`)
			} else {
				fmt.Fprintf(&sb, `{"fid":"%d","n":"f%d.mkv","fc":1,"s":1,"pc":"p%d"}`, offset+i, offset+i, offset+i)
			}
		}
		sb.WriteString(`]}`)
		writeJSON(w, 200, sb.String())
	})
	c := newTestP115(mock.URL)
	items, err := c.ListDir(context.Background(), "0", PriorityBatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1500 {
		t.Fatalf("items = %d", len(items))
	}
	if !items[0].IsDir || items[0].ID != "111" {
		t.Fatalf("dir entry = %+v", items[0])
	}
	if items[1].ID != "1234567890123456789" || items[1].Pickcode != "pick1" ||
		items[1].SHA1 != "ABCDEF" || items[1].Modified != 1700000000 || items[1].Size != 2048 {
		t.Fatalf("file entry = %+v", items[1])
	}
	reqs := mock.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d", len(reqs))
	}
	q, _ := url.ParseQuery(reqs[0].Query)
	if q.Get("aid") != "1" || q.Get("show_dir") != "1" || q.Get("limit") != "1000" {
		t.Fatalf("list params = %s", reqs[0].Query)
	}
	if reqs[0].Header.Get("Cookie") != fake115Cookie {
		t.Fatal("cookie header missing")
	}
}

// decryptM115RequestForTest reverses m115Encrypt with the private key.
func decryptM115RequestForTest(t *testing.T, b64 string, n, d *big.Int) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	var xorData []byte
	for start := 0; start < len(raw); start += m115BlockSize {
		p := new(big.Int).Exp(new(big.Int).SetBytes(raw[start:start+m115BlockSize]), d, n)
		padded := make([]byte, m115BlockSize)
		p.FillBytes(padded)
		sep := 2
		for padded[sep] != 0 {
			sep++
		}
		xorData = append(xorData, padded[sep+1:]...)
	}
	tmp := m115Xor(xorData[16:], m115KeyL)
	reverseBytes(tmp)
	return m115Xor(tmp, m115RSAKey)
}

func TestP115DirectURLDownurlKeyedByFileID(t *testing.T) {
	n, e, d := testRSAKeypair(t)
	expire := time.Now().Add(2 * time.Hour).Unix()
	var gotUA string
	var gotPlain []byte
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		gotUA = r.Header.Get("User-Agent")
		form, _ := url.ParseQuery(string(body))
		gotPlain = decryptM115RequestForTest(t, form.Get("data"), n, d)
		plain := fmt.Sprintf(`{"111":{"url":{"url":"https://cdn.example/wrong.mkv?t=%d"}},"999":{"url":{"url":"https://cdn.example/right.mkv?t=%d"}}}`, expire, expire)
		resp, _ := json.Marshal(map[string]any{
			"state": true, "data": serverEncryptM115(t, []byte(plain), n, d),
		})
		writeJSON(w, 200, string(resp))
	})
	c := newTestP115(mock.URL)
	c.m115N, c.m115E = n, e
	du, err := c.DirectURL(context.Background(),
		FileRef{FileID: "999", Pickcode: "pick999"}, "PlayerUA/1.0", PriorityPlayback)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(du.URL, "right.mkv") {
		t.Fatalf("url = %s (file_id key not preferred)", du.URL)
	}
	if du.TTL < 100*time.Minute || du.TTL > 2*time.Hour {
		t.Fatalf("ttl = %v", du.TTL)
	}
	if gotUA != "PlayerUA/1.0" {
		t.Fatalf("UA binding broken: %q", gotUA)
	}
	if string(gotPlain) != `{"pickcode":"pick999"}` {
		t.Fatalf("downurl request plain = %s", gotPlain)
	}
	if mock.countPath("/files/download") != 0 {
		t.Fatal("fallback should not run on success")
	}
}

func TestP115DirectURLFallbackAndNoFallbackOnAuth(t *testing.T) {
	// Unknown downurl failure -> webapi fallback.
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/app/chrome/downurl":
			writeJSON(w, 200, `{"state":false,"errno":50001,"msg":"提取码不能为空"}`)
		case "/files/download":
			writeJSON(w, 200, `{"state":true,"data":{"url":{"url":"https://cdn.example/fallback.mkv"}}}`)
		}
	})
	c := newTestP115(mock.URL)
	du, err := c.DirectURL(context.Background(), FileRef{Pickcode: "p1"}, "", PriorityPlayback)
	if err != nil || !strings.Contains(du.URL, "fallback") {
		t.Fatalf("fallback du=%+v err=%v", du, err)
	}

	// errno 99 -> auth, no fallback.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"state":false,"errno":99,"msg":"登录已失效"}`)
	})
	_, err = newTestP115(mock2.URL).DirectURL(context.Background(),
		FileRef{Pickcode: "p1"}, "", PriorityPlayback)
	if KindOf(err) != KindAuth || IsRetryable(err) {
		t.Fatalf("auth err = %v kind=%s", err, KindOf(err))
	}
	if mock2.countPath("/files/download") != 0 {
		t.Fatal("fallback must not run on auth")
	}
}

func TestP115ThrottleAndUnknownClassification(t *testing.T) {
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		writeJSON(w, 429, `{"state":false,"msg":"too many"}`)
	})
	c := NewP115(P115Config{
		Config: Config{BaseURL: mock.URL, MinInterval: -1, PlaybackInterval: -1,
			RetryBackoffs: []time.Duration{time.Millisecond, time.Millisecond},
			Sleep:         func(ctx context.Context, d time.Duration) error { return nil }},
		Cookie: fake115Cookie,
	})
	_, err := c.ListDir(context.Background(), "0", PriorityBatch)
	if KindOf(err) != KindThrottle || IsRetryable(err) {
		t.Fatalf("429 err kind=%s retryable=%v", KindOf(err), IsRetryable(err))
	}
	if calls.Load() != 1 {
		t.Fatalf("429 must not retry, calls=%d", calls.Load())
	}

	// Unknown errno -> unknown + retryable; 911 -> manual.
	for _, tc := range []struct {
		body string
		kind Kind
	}{
		{`{"state":false,"errno":777,"msg":"神秘错误"}`, KindUnknown},
		{`{"state":false,"errno":911,"msg":"需要验证"}`, KindManual},
		{`{"state":false,"errno":10008,"msg":"无效"}`, KindInvalid},
	} {
		m := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeJSON(w, 200, tc.body)
		})
		_, err := newTestP115(m.URL).ListDir(context.Background(), "0", PriorityBatch)
		if KindOf(err) != tc.kind {
			t.Fatalf("body %s kind=%s want %s", tc.body, KindOf(err), tc.kind)
		}
		if tc.kind == KindUnknown && !IsRetryable(err) {
			t.Fatal("unknown must be retryable")
		}
	}

	// 5xx retried with backoff, then network.
	var calls5 atomic.Int32
	mock5 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls5.Add(1)
		writeJSON(w, 502, `bad gateway`)
	})
	c5 := NewP115(P115Config{
		Config: Config{BaseURL: mock5.URL, MinInterval: -1, PlaybackInterval: -1,
			RetryBackoffs: []time.Duration{time.Millisecond, time.Millisecond},
			Sleep:         func(ctx context.Context, d time.Duration) error { return nil }},
		Cookie: fake115Cookie,
	})
	_, err = c5.ListDir(context.Background(), "0", PriorityBatch)
	if KindOf(err) != KindNetwork || !IsRetryable(err) || calls5.Load() != 3 {
		t.Fatalf("5xx err=%v calls=%d", err, calls5.Load())
	}
}

// initUploadResponse builds a mock initupload response frame.
func initUploadResponse(plainJSON string) []byte {
	cipher := p115AESEncrypt(lz4LiteralFrame([]byte(plainJSON)))
	return append(cipher, make([]byte, 12)...)
}

// errno 990001 (LifeEvent 登录超时) is a terminal auth failure,
// not a retryable unknown; the message alone classifies too.
func TestP115LoginTimeoutClassification(t *testing.T) {
	for _, msg := range []string{"登录超时", "登陆超时", "登录已超时"} {
		if kind, ok := classifyMessage(msg); !ok || kind != KindAuth {
			t.Fatalf("classifyMessage(%q) = %s,%v want auth,true", msg, kind, ok)
		}
	}
	for _, tc := range []struct {
		body    string
		wantMsg string
	}{
		{`{"state":false,"errno":990001,"msg":"登录超时"}`, "登录超时"},
		{`{"state":false,"errno":990001}`, "115 登录已失效，请重新登录"},
		{`{"state":false,"errno":990001,"msg":""}`, "115 登录已失效，请重新登录"},
	} {
		m := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeJSON(w, 200, tc.body)
		})
		_, err := newTestP115(m.URL).ListDir(context.Background(), "0", PriorityBatch)
		if KindOf(err) != KindAuth || IsRetryable(err) {
			t.Fatalf("body %s kind=%s retryable=%v, want auth/non-retryable",
				tc.body, KindOf(err), IsRetryable(err))
		}
		if err.Error() != tc.wantMsg {
			t.Fatalf("body %s msg=%q want %q", tc.body, err.Error(), tc.wantMsg)
		}
		var de *Error
		if !errors.As(err, &de) || de.ProviderCode != "990001" {
			t.Fatalf("body %s provider code = %+v", tc.body, de)
		}
	}
	// state=true does not rescue an auth errno.
	for _, body := range []string{
		`{"state":true,"errno":990001,"msg":"登录超时"}`,
		`{"state":true,"errno":99}`,
	} {
		payload, err := decodeJSON([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if p115StateOK(payload) {
			t.Fatalf("p115StateOK(%s) = true, want false", body)
		}
	}
	payload, _ := decodeJSON([]byte(`{"state":true,"errno":0}`))
	if !p115StateOK(payload) {
		t.Fatal("p115StateOK(state=true, errno=0) = false, want true")
	}
}
