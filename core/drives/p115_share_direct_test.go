package drives

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// SPIKE tests for ShareDirectURL (p115_share_direct.go):
// mock transport only — no real account, no real share link,
// no live 115 traffic. Whether /share/snap really returns a
// pickcode and whether downurl accepts a foreign (not yet
// received) pickcode can only be settled by a live read-only
// check with a test share link; these tests pin the code
// behaviour for each possible answer.

const shareDirectLink = "https://115.com/s/swfake123?password=abcd"

func TestP115ShareDirectURLSnapPickcodeDownurlOK(t *testing.T) {
	n, e, d := testRSAKeypair(t)
	expire := time.Now().Add(2 * time.Hour).Unix()
	var gotUA string
	var gotPlain []byte
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/share/snap":
			q := r.URL.Query()
			if q.Get("share_code") != "swfake123" || q.Get("receive_code") != "abcd" {
				t.Errorf("snap query = %s", r.URL.RawQuery)
			}
			writeJSON(w, 200, `{"state":true,"data":{"count":2,"shareinfo":{},"list":[
				{"cid":"dir1","n":"Season 1"},
				{"fid":"f1","n":"a.mkv","s":10,"sha":"AAA","pc":"sharepick1"}]}}`)
		case "/app/chrome/downurl":
			gotUA = r.Header.Get("User-Agent")
			form, _ := url.ParseQuery(string(body))
			gotPlain = decryptM115RequestForTest(t, form.Get("data"), n, d)
			plain := fmt.Sprintf(`{"f1":{"url":{"url":"https://cdn.example/share.mkv?t=%d"}}}`, expire)
			resp, _ := json.Marshal(map[string]any{
				"state": true, "data": serverEncryptM115(t, []byte(plain), n, d),
			})
			writeJSON(w, 200, string(resp))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestP115(mock.URL)
	c.m115N, c.m115E = n, e

	// Explicit file_id selection.
	du, err := c.ShareDirectURL(context.Background(), shareDirectLink, "f1", "PlayerUA/2.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(du.URL, "share.mkv") {
		t.Fatalf("url = %s", du.URL)
	}
	if string(gotPlain) != `{"pickcode":"sharepick1"}` {
		t.Fatalf("downurl request plain = %s (snap pc not threaded through)", gotPlain)
	}
	if gotUA != "PlayerUA/2.0" {
		t.Fatalf("UA binding broken: %q", gotUA)
	}
	// 免转存 means exactly that: no receive, no webapi fallback
	// needed on downurl success.
	if mock.countPath("/share/receive") != 0 {
		t.Fatal("share/receive must never run in the spike path")
	}
	if mock.countPath("/files/download") != 0 {
		t.Fatal("fallback should not run on downurl success")
	}

	// Empty file_id with exactly one file at the root also works.
	if _, err := c.ShareDirectURL(context.Background(), shareDirectLink, "", ""); err != nil {
		t.Fatalf("single-file share, empty file_id: %v", err)
	}
}

func TestP115ShareDirectURLNoPickcodeNoDownurl(t *testing.T) {
	// The recorded snap shape (fid/n/s/sha, no pc): the spike
	// must fail explicitly and must NOT probe downurl/download
	// with a guessed pickcode.
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/share/snap":
			writeJSON(w, 200, `{"state":true,"data":{"count":1,"shareinfo":{},"list":[
				{"fid":"f1","n":"a.mkv","s":10,"sha":"AAA"}]}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			writeJSON(w, 404, `{}`)
		}
	})
	_, err := newTestP115(mock.URL).ShareDirectURL(
		context.Background(), shareDirectLink, "f1", "")
	if KindOf(err) != KindInvalid || IsRetryable(err) {
		t.Fatalf("no-pickcode err = %v kind=%s", err, KindOf(err))
	}
	if !strings.Contains(err.Error(), "pickcode") {
		t.Fatalf("error must name the missing pickcode: %v", err)
	}
	if mock.countPath("/app/chrome/downurl") != 0 || mock.countPath("/files/download") != 0 {
		t.Fatal("downurl/download must not be probed without a pickcode")
	}
	if mock.countPath("/share/receive") != 0 {
		t.Fatal("share/receive must never run in the spike path")
	}
}

func TestP115ShareDirectURLShareInvalidAndCode(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		kind Kind
	}{
		{"分享已失效", KindInvalid},
		{"分享不存在", KindInvalid},
		{"该分享需要访问码", KindInvalid},
		{"访问码错误", KindInvalid},
		{"系统繁忙，请稍后再试", KindUnknown},
	} {
		mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeJSON(w, 200, fmt.Sprintf(`{"state":false,"errno":12345,"msg":%q}`, tc.msg))
		})
		_, err := newTestP115(mock.URL).ShareDirectURL(
			context.Background(), shareDirectLink, "f1", "")
		if KindOf(err) != tc.kind {
			t.Fatalf("msg %q kind=%s want %s (err=%v)", tc.msg, KindOf(err), tc.kind, err)
		}
		if mock.countPath("/app/chrome/downurl") != 0 {
			t.Fatalf("msg %q: downurl must not run after snap failure", tc.msg)
		}
	}
}

func TestP115ShareDirectURLSelectionAndRiskControl(t *testing.T) {
	snap := `{"state":true,"data":{"count":3,"shareinfo":{},"list":[
		{"cid":"dir1","n":"Season 1"},
		{"fid":"f1","n":"a.mkv","s":10,"pc":"p1"},
		{"fid":"f2","n":"b.mkv","s":20,"pc":"p2"}]}}`

	// Ambiguous (2 files, no file_id), directory id, absent id:
	// all rejected before any downurl request.
	for _, tc := range []struct {
		fileID string
		kind   Kind
	}{
		{"", KindInvalid},
		{"dir1", KindInvalid},
		{"nope", KindNotFound},
	} {
		mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeJSON(w, 200, snap)
		})
		_, err := newTestP115(mock.URL).ShareDirectURL(
			context.Background(), shareDirectLink, tc.fileID, "")
		if KindOf(err) != tc.kind {
			t.Fatalf("fileID %q kind=%s want %s (err=%v)", tc.fileID, KindOf(err), tc.kind, err)
		}
		if mock.countPath("/app/chrome/downurl") != 0 {
			t.Fatalf("fileID %q: downurl must not run", tc.fileID)
		}
	}

	// 风控 on downurl (errno 911): KindManual, and DirectURL's
	// no-fallback rule for manual errors must hold — no second
	// request to webapi download, no retry storm.
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/share/snap":
			writeJSON(w, 200, snap)
		case "/app/chrome/downurl":
			writeJSON(w, 200, `{"state":false,"errno":911,"msg":"需要安全验证"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			writeJSON(w, 404, `{}`)
		}
	})
	_, err := newTestP115(mock.URL).ShareDirectURL(
		context.Background(), shareDirectLink, "f1", "")
	if KindOf(err) != KindManual || IsRetryable(err) {
		t.Fatalf("risk-control err = %v kind=%s", err, KindOf(err))
	}
	if mock.countPath("/files/download") != 0 {
		t.Fatal("fallback must not run on manual/风控 errors")
	}

	// Foreign pickcode rejected as invalid by both direct-URL
	// paths (the live unknown): surfaces KindInvalid so a
	// future caller can degrade to TransferShare. This also
	// pins the cost: downurl + webapi fallback = 2 requests.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/share/snap":
			writeJSON(w, 200, snap)
		case "/app/chrome/downurl", "/files/download":
			writeJSON(w, 200, `{"state":false,"errno":50001,"msg":"文件不存在"}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	_, err = newTestP115(mock2.URL).ShareDirectURL(
		context.Background(), shareDirectLink, "f1", "")
	if KindOf(err) != KindInvalid {
		t.Fatalf("rejected pickcode err = %v kind=%s", err, KindOf(err))
	}
	if mock2.countPath("/share/receive") != 0 {
		t.Fatal("spike must not degrade into receive by itself")
	}
}
