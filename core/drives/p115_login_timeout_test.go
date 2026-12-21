package drives

import (
	"context"
	"net/http"
	"testing"
)

// 登录超时 (errno 990001, or an auth-classified message) must
// report NeedsLogin even when the payload still carries a uid:
// a stale uid is not proof of a live login.
func TestP115CheckLoginTimeoutNotOK(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"errno 990001 with uid",
			`{"state":false,"errno":990001,"msg":"登录超时","data":{"user_id":12345678}}`},
		{"errno 990001 state true with uid",
			`{"state":true,"errno":990001,"msg":"登录超时","data":{"user_id":12345678}}`},
		{"auth message only, uid and state present",
			`{"state":true,"errno":0,"msg":"登陆超时","data":{"user_id":12345678}}`},
		{"errno 99 with uid",
			`{"state":false,"errno":99,"msg":"登录已失效","data":{"user_id":12345678}}`},
	} {
		mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeJSON(w, 200, tc.body)
		})
		st, err := newTestP115(mock.URL).CheckLogin(context.Background())
		if err != nil {
			t.Fatalf("%s: err=%v", tc.name, err)
		}
		if st.OK || !st.NeedsLogin || !st.Configured {
			t.Fatalf("%s: status = %+v, want OK=false NeedsLogin=true", tc.name, st)
		}
	}
	// Empty message on timeout still explains itself.
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeJSON(w, 200, `{"state":false,"errno":990001,"data":{"user_id":12345678}}`)
	})
	st, _ := newTestP115(mock.URL).CheckLogin(context.Background())
	if st.OK || !st.NeedsLogin || st.Message != "115 登录已失效，请重新登录" {
		t.Fatalf("empty-msg timeout status = %+v", st)
	}
}
