//go:build !drives_readonly

package drives

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestP123TransferShare(t *testing.T) {
	copied := false
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/user/info":
			writeJSON(w, 200, `{"code":0,"data":{}}`)
		case "/share/get":
			parent := r.URL.Query().Get("parentFileId")
			if r.URL.Query().Get("SharePwd") != "abcd" {
				t.Errorf("SharePwd missing: %s", r.URL.RawQuery)
			}
			if parent == "0" {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":21,"FileName":"Season 1","Type":1,"Size":0},
					{"FileId":22,"FileName":"top.mkv","Type":0,"Size":100,"Etag":"etag-top"}]}}`)
			} else {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":23,"FileName":"ep1.mkv","Type":0,"Size":200,"Etag":"etag-ep1"}]}}`)
			}
		case "/file/list/new":
			parent := r.URL.Query().Get("parentFileId")
			switch parent {
			case "0":
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":31,"FileName":"来自：分享","Type":1,"Size":0}]}}`)
			case "31":
				if copied {
					writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
						{"FileId":41,"FileName":"Season 1","Type":1,"Size":0},
						{"FileId":42,"FileName":"top.mkv","Type":0,"Size":100}]}}`)
				} else {
					writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[]}}`)
				}
			case "41":
				if copied {
					writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
						{"FileId":43,"FileName":"ep1.mkv","Type":0,"Size":200}]}}`)
				} else {
					writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[]}}`)
				}
			}
		case "/file/upload_request":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["type"].(float64) != 1 || req["fileName"] != "Season 1" ||
				req["parentFileId"].(float64) != 31 {
				t.Errorf("mkdir body = %s", body)
			}
			writeJSON(w, 200, `{"code":0,"data":{"FileId":41}}`)
		case "/file/copy/async":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["share_key"] != "sharekey1" || req["share_pwd"] != "abcd" {
				t.Errorf("copy body = %s", body)
			}
			fileList, _ := req["file_list"].([]any)
			if len(fileList) == 0 {
				t.Errorf("file_list empty: %s", body)
			}
			for _, item := range fileList {
				entry := item.(map[string]any)
				if _, ok := entry["parent_file_id"]; !ok {
					t.Errorf("snake_case parent_file_id missing: %s", body)
				}
				if _, ok := entry["file_id"]; !ok {
					t.Errorf("snake_case file_id missing: %s", body)
				}
			}
			copied = true
			writeJSON(w, 200, `{"code":0,"data":{}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	res, err := newTestP123(mock.URL).TransferShare(context.Background(),
		"https://www.123pan.com/s/sharekey1?pwd=abcd", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Status != "ok" || len(res.LandedNames) != 2 {
		t.Fatalf("transfer = %+v", res)
	}
	if mock.countPath("/file/copy/async") != 2 { // one per target folder
		t.Fatalf("copy calls = %d", mock.countPath("/file/copy/async"))
	}
}

func TestParse123Link(t *testing.T) {
	key, code, err := Parse123Link("https://www.123pan.com/s/AbC123?pwd=x1y2")
	if err != nil || key != "AbC123" || code != "x1y2" {
		t.Fatalf("parse = %s %s %v", key, code, err)
	}
	if _, _, err := Parse123Link("https://example.com/"); KindOf(err) != KindInvalid {
		t.Fatalf("bad link err=%v", err)
	}
}

func TestP123StatusAndResolve(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/user/info":
			writeJSON(w, 200, `{"code":0,"data":{"Nickname":"tester"}}`)
		case "/file/list/new":
			parent := r.URL.Query().Get("parentFileId")
			if parent == "0" {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":11,"FileName":"媒体","Type":1,"Size":0}]}}`)
			} else {
				writeJSON(w, 200, `{"code":0,"data":{"Next":-1,"InfoList":[
					{"FileId":12,"FileName":"a.mkv","Type":0,"Size":10,"Etag":"etag-a"}]}}`)
			}
		}
	})
	c := newTestP123(mock.URL)
	st := c.Status(context.Background())
	if !st.OK || !strings.Contains(st.Message, "tester") {
		t.Fatalf("status = %+v", st)
	}
	ref, err := c.Resolve(context.Background(), "媒体/a.mkv")
	if err != nil || ref.FileID != "12" || ref.Etag != "etag-a" {
		t.Fatalf("resolve = %+v err=%v", ref, err)
	}
	if _, err := c.Resolve(context.Background(), "媒体/nope.mkv"); KindOf(err) != KindNotFound {
		t.Fatalf("resolve missing err=%v", err)
	}
}
