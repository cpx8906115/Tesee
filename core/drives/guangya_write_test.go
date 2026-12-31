package drives

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestGuangyaMoveUsesParentId(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"code":0,"data":{}}`)
	})
	err := newTestGuangya(mock.URL).MoveFile(context.Background(), "f1", "target-dir")
	if err != nil {
		t.Fatal(err)
	}
	req := mock.lastPath("/nd.bizuserres.s/v1/file/move_file")
	body := decodeBody(t, req.Body)
	if body["parentId"] != "target-dir" {
		t.Fatalf("move body = %s", req.Body)
	}
	if _, ok := body["targetParentId"]; ok {
		t.Fatal("targetParentId must not be sent (API ignores it, lands in root)")
	}
}

func TestGuangyaCloudAddCreated(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
				{"fileId":"cloud-dir","fileName":"来自：云添加","resType":2}]}}`)
		case "/cloudcollection/v1/resolve_res":
			writeJSON(w, 200, `{"code":0,"data":{"urlResInfo":{"url":"https://cdn.example/real.mkv","fileName":"real.mkv"}}}`)
		case "/cloudcollection/v1/create_task":
			writeJSON(w, 200, `{"code":0,"data":{"taskId":"task-1"}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	res, err := newTestGuangya(mock.URL).CloudAdd(context.Background(),
		"https://example.com/file.mkv", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Status != "created" || res.TaskID != "task-1" || res.Name != "real.mkv" {
		t.Fatalf("cloud add = %+v", res)
	}
	req := mock.lastPath("/cloudcollection/v1/create_task")
	body := decodeBody(t, req.Body)
	if body["url"] != "https://cdn.example/real.mkv" || body["parentId"] != "cloud-dir" ||
		body["newName"] != "real.mkv" {
		t.Fatalf("create_task body = %s", req.Body)
	}
	// Magnet links skip resolve.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
				{"fileId":"cloud-dir","fileName":"来自：云添加","resType":2}]}}`)
		case "/cloudcollection/v1/create_task":
			writeJSON(w, 200, `{"code":0,"data":{"taskId":"task-2"}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	res, err = newTestGuangya(mock2.URL).CloudAdd(context.Background(),
		"magnet:?xt=urn:btih:fakehash", "")
	if err != nil || res.Status != "created" {
		t.Fatalf("magnet cloud add = %+v err=%v", res, err)
	}
	if mock2.countPath("/cloudcollection/v1/resolve_res") != 0 {
		t.Fatal("magnet must not resolve")
	}
}

func TestGuangyaTransferShare(t *testing.T) {
	restored := false
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			req := decodeBody(t, body)
			switch req["parentId"] {
			case "":
				writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
					{"fileId":"share-dir","fileName":"来自：分享","resType":2}]}}`)
			case "share-dir":
				if restored {
					writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
						{"fileId":"new1","fileName":"a.mkv","resType":1,"fileSize":10}]}}`)
				} else {
					writeJSON(w, 200, `{"code":0,"data":{"total":0,"list":[]}}`)
				}
			}
		case "/nd.bizuserres.s/v1/get_share_access_token":
			req := decodeBody(t, body)
			if req["shareId"] != "AbC123xYz" || req["code"] != "wxyz" {
				t.Errorf("share token req = %s", body)
			}
			writeJSON(w, 200, `{"code":0,"data":{"accessToken":"share-token"}}`)
		case "/nd.bizuserres.s/v1/get_share_page_files_list":
			writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
				{"fid":"sf1","file_name":"a.mkv","resType":1,"fileSize":10}]}}`)
		case "/nd.bizuserres.s/v1/restore_share":
			req := decodeBody(t, body)
			if req["parentId"] != "share-dir" || req["accessToken"] != "share-token" {
				t.Errorf("restore req = %s", body)
			}
			restored = true
			writeJSON(w, 200, `{"code":0,"data":{"taskId":"t1"}}`)
		case "/nd.bizuserres.s/v1/get_task_status":
			writeJSON(w, 200, `{"code":0,"data":{"status":2}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	res, err := newTestGuangya(mock.URL).TransferShare(context.Background(),
		"https://www.guangyapan.com/s/AbC123xYz?pwd=wxyz", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Status != "ok" || len(res.LandedNames) != 1 {
		t.Fatalf("transfer = %+v", res)
	}
}

func TestGuangyaEnsureDir159Reuse(t *testing.T) {
	created := false
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			if created {
				writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
					{"fileId":"d1","fileName":"媒体","resType":2}]}}`)
			} else {
				writeJSON(w, 200, `{"code":0,"data":{"total":0,"list":[]}}`)
			}
		case "/nd.bizuserres.s/v1/file/create_dir":
			created = true
			writeJSON(w, 200, `{"code":159,"msg":"dir exists","data":{}}`)
		}
	})
	entry, err := newTestGuangya(mock.URL).EnsureDir(context.Background(), "媒体", "")
	if err != nil || entry.ID != "d1" {
		t.Fatalf("ensure dir = %+v err=%v", entry, err)
	}
}

func TestParseGuangyaLink(t *testing.T) {
	id, code, err := ParseGuangyaLink("https://www.guangyapan.com/s/AbC123xYz?pwd=wxyz")
	if err != nil || id != "AbC123xYz" || code != "wxyz" {
		t.Fatalf("parse = %s %s %v", id, code, err)
	}
	if _, _, err := ParseGuangyaLink("not a link!!"); KindOf(err) != KindInvalid {
		t.Fatalf("bad link err=%v", err)
	}
}

func TestGuangyaValidateShareAndStatus(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/nd.bizuserres.s/v1/get_share_summary":
			writeJSON(w, 200, `{"code":0,"data":{}}`)
		case "/nd.bizuserres.s/v1/get_share_access_token":
			req := decodeBody(t, body)
			if req["code"] == "good" {
				writeJSON(w, 200, `{"code":0,"data":{"accessToken":"tok"}}`)
			} else {
				writeJSON(w, 200, `{"code":0,"data":{"accessToken":""}}`)
			}
		case "/assets/v1/get_assets":
			writeJSON(w, 200, `{"code":0,"data":{"totalSpaceSize":1099511627776,"usedSpaceSize":549755813888}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	c := newTestGuangya(mock.URL)
	ok, needsCode, _ := c.ValidateShare(context.Background(),
		"https://www.guangyapan.com/s/AbC123?pwd=good")
	if !ok || needsCode {
		t.Fatal("valid share should pass")
	}
	ok, needsCode, _ = c.ValidateShare(context.Background(),
		"https://www.guangyapan.com/s/AbC123")
	if ok || !needsCode {
		t.Fatal("share without code should need code")
	}
	st := c.Status(context.Background())
	if !st.OK || !strings.Contains(st.Message, "512.0GB / 1024.0GB") {
		t.Fatalf("status = %+v", st)
	}
	// Explicitly gone share.
	mock2 := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"code":1234,"msg":"分享不存在"}`)
	})
	ok, _, msg := newTestGuangya(mock2.URL).ValidateShare(context.Background(),
		"https://www.guangyapan.com/s/Gone123")
	if ok || !strings.Contains(msg, "失效") {
		t.Fatalf("gone share ok=%v msg=%s", ok, msg)
	}
}

// A2: 光鸭 whole-pack filters already-present entries out of
// restore_share and reports pending (not failed/error) when
// the accepted transfer has not fully landed.
func TestGuangyaTransferShareFiltersExistingAndPending(t *testing.T) {
	var restoreIDs []any
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/userres/v1/file/get_file_list":
			req := decodeBody(t, body)
			switch req["parentId"] {
			case "":
				writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
					{"fileId":"share-dir","fileName":"来自：分享","resType":2}]}}`)
			case "share-dir":
				// a.mkv already there (same size); b.mkv never lands.
				writeJSON(w, 200, `{"code":0,"data":{"total":1,"list":[
					{"fileId":"old1","fileName":"a.mkv","resType":1,"fileSize":10}]}}`)
			}
		case "/nd.bizuserres.s/v1/get_share_access_token":
			writeJSON(w, 200, `{"code":0,"data":{"accessToken":"share-token"}}`)
		case "/nd.bizuserres.s/v1/get_share_page_files_list":
			writeJSON(w, 200, `{"code":0,"data":{"total":2,"list":[
				{"fid":"sf1","file_name":"a.mkv","resType":1,"fileSize":10},
				{"fid":"sf2","file_name":"b.mkv","resType":1,"fileSize":20}]}}`)
		case "/nd.bizuserres.s/v1/restore_share":
			req := decodeBody(t, body)
			restoreIDs, _ = req["fileIds"].([]any)
			writeJSON(w, 200, `{"code":0,"data":{"taskId":"t1"}}`)
		case "/nd.bizuserres.s/v1/get_task_status":
			writeJSON(w, 200, `{"code":0,"data":{"status":2}}`)
		default:
			writeJSON(w, 404, `{}`)
		}
	})
	res, err := newTestGuangya(mock.URL).TransferShare(context.Background(),
		"https://www.guangyapan.com/s/AbC123xYz?pwd=wxyz", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Status != "pending" {
		t.Fatalf("transfer = %+v, want pending", res)
	}
	if len(restoreIDs) != 1 || restoreIDs[0] != "sf2" {
		t.Fatalf("restore fileIds = %v, want only [sf2] (a.mkv filtered)", restoreIDs)
	}
	if len(res.ExpectedNames) != 2 || len(res.LandedNames) != 1 ||
		res.LandedNames[0] != "a.mkv" {
		t.Fatalf("expected/landed = %v/%v", res.ExpectedNames, res.LandedNames)
	}
}
