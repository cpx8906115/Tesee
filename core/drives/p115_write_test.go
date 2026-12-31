package drives

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestP115CheckLogin(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"state":0,"data":{"user_id":12345678}}`)
	})
	c := newTestP115(mock.URL)
	st, err := c.CheckLogin(context.Background())
	if err != nil || !st.OK || st.UID != "12345678" {
		t.Fatalf("status = %+v err=%v", st, err)
	}
	// errno 99 = expired.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"state":false,"errno":99,"msg":"登录已失效"}`)
	})
	st, _ = newTestP115(mock2.URL).CheckLogin(context.Background())
	if st.OK || !st.NeedsLogin {
		t.Fatalf("expired status = %+v", st)
	}
	// Unconfigured.
	st, _ = NewP115(P115Config{}).CheckLogin(context.Background())
	if st.Configured || st.OK {
		t.Fatalf("unconfigured = %+v", st)
	}
}

func TestP115TransferShareRecent(t *testing.T) {
	received := false
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/share/snap":
			writeJSON(w, 200, `{"state":true,"data":{"count":2,"shareinfo":{},"list":[
				{"fid":"f1","n":"a.mkv","s":10,"sha":"AAA"},
				{"fid":"f2","n":"b.mkv","s":20,"sha":"BBB"}]}}`)
		case "/files":
			cid := r.URL.Query().Get("cid")
			if cid == "0" {
				writeJSON(w, 200, `{"state":true,"count":1,"data":[{"cid":"recentcid","n":"最近接收","fc":0}]}`)
			} else if received {
				writeJSON(w, 200, `{"state":true,"count":2,"data":[
					{"fid":"x1","n":"a.mkv","fc":1,"s":10,"sha1":"AAA"},
					{"fid":"x2","n":"b.mkv","fc":1,"s":20,"sha1":"BBB"}]}`)
			} else {
				writeJSON(w, 200, `{"state":true,"count":0,"data":[]}`)
			}
		case "/share/receive":
			received = true
			writeJSON(w, 200, `{"state":true}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	// Empty target and legacy MyHaven/sylink all unify to 最近接收.
	for _, target := range []string{"", "MyHaven", "sylink"} {
		received = false
		res, err := c.TransferShare(context.Background(),
			"https://115.com/s/swfake123?password=abcd", target)
		if err != nil {
			t.Fatal(err)
		}
		if !res.OK || res.Status != "ok" || res.TargetDir != "最近接收" || len(res.LandedNames) != 2 {
			t.Fatalf("transfer = %+v", res)
		}
		req := mock.lastPath("/share/receive")
		form, _ := url.ParseQuery(string(req.Body))
		if form.Get("share_code") != "swfake123" || form.Get("receive_code") != "abcd" ||
			form.Get("file_id") != "f1,f2" || form.Get("cid") != "recentcid" {
			t.Fatalf("receive form = %s", req.Body)
		}
	}
	// Second run with files present -> exists, no receive.
	received = true
	before := mock.countPath("/share/receive")
	res, err := c.TransferShare(context.Background(), "https://115.com/s/swfake123?password=abcd", "")
	if err != nil || res.Status != "exists" {
		t.Fatalf("exists res=%+v err=%v", res, err)
	}
	if mock.countPath("/share/receive") != before {
		t.Fatal("receive must not run when already landed")
	}
}

// Receive accepted but the pack lands minutes later (115 async):
// pending, not failed — archive poll ingests it when it appears.
func TestP115TransferShareAcceptedNotYetLandedPending(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/share/snap":
			writeJSON(w, 200, `{"state":true,"data":{"count":1,"shareinfo":{},"list":[
				{"cid":"d1","n":"big pack (2026)","s":999}]}}`)
		case "/files":
			if r.URL.Query().Get("cid") == "0" {
				writeJSON(w, 200, `{"state":true,"count":1,"data":[{"cid":"recentcid","n":"最近接收","fc":0}]}`)
			} else {
				writeJSON(w, 200, `{"state":true,"count":0,"data":[]}`)
			}
		case "/share/receive":
			writeJSON(w, 200, `{"state":true}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	c.cfg.VerifyDelay = time.Millisecond
	res, err := c.TransferShare(context.Background(),
		"https://115.com/s/swfake123?password=abcd", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Status != "pending" || res.TargetDir != "最近接收" {
		t.Fatalf("transfer = %+v, want pending", res)
	}
}

func TestP115ShareSnapInvalidVsUnknown(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		kind Kind
	}{
		{"分享已失效", KindInvalid},
		{"访问码错误", KindInvalid},
		{"该分享需要访问码", KindInvalid},
		{"系统繁忙，请稍后再试", KindUnknown},
	} {
		m := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeJSON(w, 200, fmt.Sprintf(`{"state":false,"errno":12345,"msg":%q}`, tc.msg))
		})
		_, _, err := newTestP115(m.URL).ShareSnap(context.Background(), "code", "", "")
		if KindOf(err) != tc.kind {
			t.Fatalf("msg %q kind=%s want %s", tc.msg, KindOf(err), tc.kind)
		}
	}
}

func TestP115RapidHitAndChallenge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var initCalls atomic.Int32
	var secondPlain string
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/android/2.0/user/upload_key":
			writeJSON(w, 200, `{"state":true,"data":{"userkey":"fakeuserkey"}}`)
		case "/4.0/initupload.php":
			if r.URL.Query().Get("k_ec") == "" {
				t.Error("k_ec missing")
			}
			plain, err := p115AESDecrypt(body)
			if err != nil {
				t.Errorf("init body not raw cipher: %v", err)
			}
			if initCalls.Add(1) == 1 {
				vals, _ := url.ParseQuery(string(plain))
				if vals.Get("fileid") != "AAF4C61DDCC5E8A2DABEDE0F3B482CD9AEA9434D" ||
					vals.Get("target") != "U_1_0" || vals.Get("filename") != "movie.mkv" {
					t.Errorf("init plain = %s", plain)
				}
				_, _ = w.Write(initUploadResponse(
					`{"state":true,"status":7,"sign_key":"sk1","sign_check":"0-4"}`))
			} else {
				secondPlain = string(plain)
				_, _ = w.Write(initUploadResponse(
					`{"state":true,"status":2,"pickcode":"pc-rapid"}`))
			}
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	res, err := c.UploadFile(context.Background(), path, "0", UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != "rapid" || res.Pickcode != "pc-rapid" || res.Size != 5 {
		t.Fatalf("upload = %+v", res)
	}
	vals, _ := url.ParseQuery(secondPlain)
	if vals.Get("sign_key") != "sk1" ||
		vals.Get("sign_val") != "AAF4C61DDCC5E8A2DABEDE0F3B482CD9AEA9434D" {
		t.Fatalf("challenge plain = %s", secondPlain)
	}
}

func TestP115RapidMissSinglePartOSS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "small.mkv")
	if err := os.WriteFile(path, []byte("small-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.URL.Path == "/android/2.0/user/upload_key":
			writeJSON(w, 200, `{"state":true,"data":{"userkey":"fakeuserkey"}}`)
		case r.URL.Path == "/4.0/initupload.php":
			_, _ = w.Write(initUploadResponse(`{"state":true,"status":1,"pickcode":"pc-init",
				"data":{"bucket":"bucket1","object":"obj/small.mkv",
				"callback":{"callback":"cb-body","callback_var":"cb-var"}}}`))
		case r.URL.Path == "/3.0/gettoken.php":
			writeJSON(w, 200, `{"AccessKeyId":"fakeid","AccessKeySecret":"fakesecret","SecurityToken":"faketoken"}`)
		case r.Method == http.MethodPut && r.URL.Path == "/obj/small.mkv":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "OSS fakeid:") {
				t.Errorf("oss auth = %s", r.Header.Get("Authorization"))
			}
			if r.Header.Get("X-Oss-Security-Token") != "faketoken" {
				t.Error("sts token header missing")
			}
			wantCB := base64.StdEncoding.EncodeToString([]byte("cb-body"))
			if r.Header.Get("X-Oss-Callback") != wantCB {
				t.Errorf("callback header = %s", r.Header.Get("X-Oss-Callback"))
			}
			if string(body) != "small-content" {
				t.Errorf("put body = %q", body)
			}
			writeJSON(w, 200, `{"state":true,"pickcode":"pc-uploaded"}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	// RapidOnly: need_upload, zero OSS traffic.
	res, err := c.UploadFile(context.Background(), path, "0", UploadOptions{RapidOnly: true})
	if err != nil || res.Mode != "need_upload" || res.Init == nil || res.Init.Bucket != "bucket1" {
		t.Fatalf("rapid-only = %+v err=%v", res, err)
	}
	if mock.countPath("/obj/small.mkv") != 0 {
		t.Fatal("OSS traffic during rapid-only")
	}
	res, err = c.UploadFile(context.Background(), path, "0", UploadOptions{})
	if err != nil || res.Mode != "uploaded" || res.Pickcode != "pc-uploaded" {
		t.Fatalf("uploaded = %+v err=%v", res, err)
	}
}

func TestP115OSSCallbackFailureNotSuccess(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.URL.Path == "/3.0/gettoken.php":
			writeJSON(w, 200, `{"AccessKeyId":"fakeid","AccessKeySecret":"fakesecret","SecurityToken":"faketoken"}`)
		case r.Method == http.MethodPut:
			writeJSON(w, 200, `{"state":false,"code":10002,"msg":"校验文件失败"}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "x.bin")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newTestP115(mock.URL)
	_, err := c.OSSUpload(context.Background(), path,
		RapidInitResult{Bucket: "b", Object: "o", Pickcode: "pc"}, nil)
	if err == nil {
		t.Fatal("callback state=false must error")
	}
}

func TestP115OSSMultipart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.mkv")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(10*1024*1024 + 5); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var partSizes []int
	var completeBody string
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.URL.Path == "/3.0/gettoken.php":
			writeJSON(w, 200, `{"AccessKeyId":"fakeid","AccessKeySecret":"fakesecret","SecurityToken":"faketoken"}`)
		case r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploads"):
			if strings.Contains(r.URL.RawQuery, "uploads=") {
				t.Error("uploads subresource must be bare key")
			}
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut:
			partSizes = append(partSizes, len(body))
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%s"`, r.URL.Query().Get("partNumber")))
			w.WriteHeader(200)
		case r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploadId=up-1"):
			completeBody = string(body)
			writeJSON(w, 200, `{"state":true,"pickcode":"pc-big"}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	pc, err := c.OSSUpload(context.Background(), path, RapidInitResult{
		Bucket: "bucket1", Object: "obj/big.mkv", Pickcode: "pc-init",
		Callback: map[string]string{"callback": "cb"},
	}, nil)
	if err != nil || pc != "pc-big" {
		t.Fatalf("multipart pc=%s err=%v", pc, err)
	}
	if len(partSizes) != 2 || partSizes[0] != 10*1024*1024 || partSizes[1] != 5 {
		t.Fatalf("part sizes = %v", partSizes)
	}
	if !strings.Contains(completeBody, `<PartNumber>1</PartNumber><ETag>"etag-1"</ETag>`) ||
		!strings.Contains(completeBody, `<PartNumber>2</PartNumber><ETag>"etag-2"</ETag>`) {
		t.Fatalf("complete body = %s", completeBody)
	}
}

func TestParse115Link(t *testing.T) {
	code, recv, err := Parse115Link("https://115.com/s/swAbC123?password=x1y2")
	if err != nil || code != "swAbC123" || recv != "x1y2" {
		t.Fatalf("parse = %s %s %v", code, recv, err)
	}
	code, recv, err = Parse115Link("链接 https://anxia.com/s/zz999 提取码: ab12")
	if err != nil || code != "zz999" || recv != "ab12" {
		t.Fatalf("parse2 = %s %s %v", code, recv, err)
	}
	if _, _, err := Parse115Link("https://example.com/nothing"); KindOf(err) != KindInvalid {
		t.Fatalf("bad link err = %v", err)
	}
}

func TestP115OfflineAddAndResolve(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/files":
			cid := r.URL.Query().Get("cid")
			switch cid {
			case "0":
				writeJSON(w, 200, `{"state":true,"count":2,"data":[
					{"cid":"recentcid","n":"最近接收","fc":0},
					{"cid":"mediacid","n":"媒体","fc":0}]}`)
			case "mediacid":
				writeJSON(w, 200, `{"state":true,"count":1,"data":[
					{"fid":"f9","n":"movie.mkv","fc":1,"s":99,"pc":"pick9"}]}`)
			}
		case "/":
			writeJSON(w, 200, `{"state":true,"sign":"fakesign","time":"1700000000"}`)
		case "/web/lixian/":
			form, _ := url.ParseQuery(string(body))
			if form.Get("wp_path_id") != "recentcid" || form.Get("sign") != "fakesign" ||
				form.Get("uid") != "12345678" {
				t.Errorf("offline form = %s", body)
			}
			writeJSON(w, 200, `{"state":true,"name":"movie","info_hash":"abc123"}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	res, err := c.OfflineAdd(context.Background(), "magnet:?xt=urn:btih:fake", "")
	if err != nil || !res.OK || res.TargetDir != "最近接收" || res.InfoHash != "abc123" {
		t.Fatalf("offline = %+v err=%v", res, err)
	}
	ref, err := c.Resolve(context.Background(), "媒体/movie.mkv", PriorityPlayback)
	if err != nil || ref.Pickcode != "pick9" || ref.FileID != "f9" {
		t.Fatalf("resolve = %+v err=%v", ref, err)
	}
	if _, err := c.Resolve(context.Background(), "媒体/nope.mkv", PriorityPlayback); KindOf(err) != KindNotFound {
		t.Fatalf("resolve missing err=%v", err)
	}
}

// Non-idempotent writes are never auto-retried: a 5xx on mkdir /
// move / delete / offline-add must surface after exactly one
// request (the write may already have been applied server-side).
func TestP115WritesNotAutoRetried(t *testing.T) {
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls.Add(1)
		writeJSON(w, 500, `{"state":false}`)
	})
	cfg := fastConfig(mock.URL)
	cfg.RetryBackoffs = []time.Duration{0, 0, 0}
	c := NewP115(P115Config{Config: cfg, Cookie: fake115Cookie})
	ctx := context.Background()
	if _, err := c.Mkdir(ctx, "0", "dir"); err == nil {
		t.Fatal("mkdir 500 must error")
	}
	if err := c.MoveFiles(ctx, []string{"1"}, "2"); err == nil {
		t.Fatal("move 500 must error")
	}
	if err := c.DeleteItems(ctx, []string{"1"}); err == nil {
		t.Fatal("delete 500 must error")
	}
	if err := c.RenameFile(ctx, "1", "x"); err == nil {
		t.Fatal("rename 500 must error")
	}
	if calls.Load() != 4 {
		t.Fatalf("write requests = %d, want exactly 4 (no retries)", calls.Load())
	}
}

// Idempotent reads still retry transport/5xx with backoff.
func TestP115ReadStillRetries(t *testing.T) {
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if calls.Add(1) < 3 {
			writeJSON(w, 500, `{}`)
			return
		}
		writeJSON(w, 200, `{"state":true,"count":0,"data":[]}`)
	})
	cfg := fastConfig(mock.URL)
	cfg.RetryBackoffs = []time.Duration{0, 0, 0}
	c := NewP115(P115Config{Config: cfg, Cookie: fake115Cookie})
	items, err := c.ListDir(context.Background(), "0", PriorityBatch)
	if err != nil || len(items) != 0 {
		t.Fatalf("list = %v %v", items, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("read requests = %d, want 3 (2 retries)", calls.Load())
	}
}

// OSS part PUT is idempotent and retries 5xx; the callback-
// carrying complete POST is not auto-retried.
func TestP115OSSPartRetryCompleteNoRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.mkv")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(10*1024*1024 + 5); err != nil {
		t.Fatal(err)
	}
	f.Close()
	var partCalls, completeCalls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.URL.Path == "/3.0/gettoken.php":
			writeJSON(w, 200, `{"AccessKeyId":"fakeid","AccessKeySecret":"fakesecret","SecurityToken":"faketoken"}`)
		case r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploads"):
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut:
			if partCalls.Add(1) == 1 {
				writeJSON(w, 500, `<Error/>`)
				return
			}
			w.Header().Set("ETag", `"etag-x"`)
			w.WriteHeader(200)
		case r.Method == http.MethodPost && strings.Contains(r.URL.RawQuery, "uploadId=up-1"):
			completeCalls.Add(1)
			writeJSON(w, 500, `<Error/>`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	cfg := fastConfig(mock.URL)
	cfg.RetryBackoffs = []time.Duration{0, 0, 0}
	c := NewP115(P115Config{Config: cfg, Cookie: fake115Cookie})
	_, err = c.OSSUpload(context.Background(), path, RapidInitResult{
		Bucket: "bucket1", Object: "obj/big.mkv", Pickcode: "pc-init",
		Callback: map[string]string{"callback": "cb"},
	}, nil)
	if err == nil {
		t.Fatal("complete 500 must error")
	}
	// Part 1 failed once then succeeded, part 2 succeeded: 3 PUTs.
	if partCalls.Load() != 3 {
		t.Fatalf("part PUTs = %d, want 3 (one retry)", partCalls.Load())
	}
	if completeCalls.Load() != 1 {
		t.Fatalf("complete POSTs = %d, want 1 (no auto-retry)", completeCalls.Load())
	}
}

// OSS 403 (expired STS) refreshes credentials and retries once,
// even for the single-part callback PUT (rejected = not applied).
func TestP115OSSStaleSTSRefresh(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "small.mkv")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	var tokenCalls, putCalls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.URL.Path == "/3.0/gettoken.php":
			n := tokenCalls.Add(1)
			writeJSON(w, 200, fmt.Sprintf(
				`{"AccessKeyId":"id%d","AccessKeySecret":"secret%d","SecurityToken":"token%d"}`, n, n, n))
		case r.Method == http.MethodPut:
			if putCalls.Add(1) == 1 {
				writeJSON(w, 403, `<Error><Code>SecurityTokenExpired</Code></Error>`)
				return
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "OSS id2:") {
				t.Errorf("retry auth = %s, want refreshed id2", r.Header.Get("Authorization"))
			}
			writeJSON(w, 200, `{"state":true,"pickcode":"pc-ok"}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	pc, err := c.OSSUpload(context.Background(), path,
		RapidInitResult{Bucket: "b", Object: "o", Pickcode: "pc"}, nil)
	if err != nil || pc != "pc-ok" {
		t.Fatalf("pc=%s err=%v", pc, err)
	}
	if tokenCalls.Load() != 2 || putCalls.Load() != 2 {
		t.Fatalf("token=%d put=%d, want 2/2", tokenCalls.Load(), putCalls.Load())
	}
}

// verifyLanded identity: a same-name different file is NOT landed.
func TestLandedMatchIdentity(t *testing.T) {
	want := Entry{Name: "a.mkv", Size: 100, SHA1: "AAA"}
	if landedMatch(want, Entry{Name: "a.mkv", Size: 100, SHA1: "BBB"}) {
		t.Fatal("same name, different SHA1 counted as landed")
	}
	if !landedMatch(want, Entry{Name: "a.mkv", Size: 999, SHA1: "aaa"}) {
		t.Fatal("same SHA1 (case-insensitive) not landed")
	}
	wantNoSHA := Entry{Name: "a.mkv", Size: 100}
	if landedMatch(wantNoSHA, Entry{Name: "a.mkv", Size: 200}) {
		t.Fatal("same name, different size counted as landed")
	}
	if !landedMatch(wantNoSHA, Entry{Name: "a.mkv", Size: 100}) {
		t.Fatal("same name+size not landed")
	}
	if landedMatch(want, Entry{Name: "b.mkv", SHA1: "AAA"}) {
		t.Fatal("different name counted as landed")
	}
}
