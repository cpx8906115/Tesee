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
	}
	for _, c := range cases {
		raw, _ := json.Marshal(c.body)
		if string(raw) != c.want {
			t.Errorf("marshal = %s want %s", raw, c.want)
		}
	}
}
