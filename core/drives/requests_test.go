package drives

import (
	"encoding/json"
	"testing"
)

// Request JSON shapes must match the pre-typed map literals
// key-for-key (upstream APIs are picky about presence).
func TestRequestJSONShapes(t *testing.T) {
	cases := []struct {
		body any
		want string
	}{
		{guangyaListRequest{ParentID: "p", Page: 1, PageSize: 100, OrderBy: 3, SortType: 1, ClientID: "c"},
			`{"parentId":"p","page":1,"pageSize":100,"orderBy":3,"sortType":1,"clientId":"c"}`},
		{guangyaTokenRequest{ClientID: "c", GrantType: "refresh_token", RefreshToken: "r"},
			`{"client_id":"c","grant_type":"refresh_token","refresh_token":"r"}`},
		{p123DownloadInfoRequest{Etag: "e", FileID: 42, S3KeyFlag: "s", FileName: "f", Size: 7},
			`{"driveId":0,"etag":"e","fileId":42,"s3keyFlag":"s","type":0,"fileName":"f","size":7}`},
	}
	for _, c := range cases {
		raw, _ := json.Marshal(c.body)
		if string(raw) != c.want {
			t.Errorf("marshal = %s want %s", raw, c.want)
		}
	}
}
