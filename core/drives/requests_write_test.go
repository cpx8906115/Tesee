//go:build !drives_readonly

package drives

import (
	"encoding/json"
	"testing"
)

func TestWriteRequestJSONShapes(t *testing.T) {
	cases := []struct {
		body any
		want string
	}{
		{guangyaCreateTaskRequest{URL: "u", ParentID: "p"},
			`{"url":"u","parentId":"p"}`}, // newName omitted when empty, as before
		{guangyaCreateTaskRequest{URL: "u", ParentID: "p", NewName: "n"},
			`{"url":"u","parentId":"p","newName":"n"}`},
		{guangyaEmptyRequest{}, `{}`},
		{p123CopyRequest{ShareKey: "k", CurrentLevel: 1, Event: "transfer",
			FileList: []p123CopyFile{{FileID: 1, FileName: "f", Etag: "e", ParentFileID: 2}}},
			`{"share_key":"k","current_level":1,"event":"transfer","file_list":[{"drive_id":0,"file_id":1,"file_name":"f","etag":"e","parent_file_id":2}]}`},
		{p123UploadRequest{FileName: "f", ParentFileID: 3, Type: 1},
			`{"driveId":0,"etag":"","fileName":"f","parentFileId":3,"size":0,"type":1,"duplicate":0}`},
	}
	for _, c := range cases {
		raw, _ := json.Marshal(c.body)
		if string(raw) != c.want {
			t.Errorf("marshal = %s want %s", raw, c.want)
		}
	}
}
