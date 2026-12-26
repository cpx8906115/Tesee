package settingsapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDiscoverDerivesFromOrigin(t *testing.T) {
	req := httptest.NewRequest("GET", "http://nas.example:8220/api/settings/discover", nil)
	rec := httptest.NewRecorder()
	DiscoverHandler(nil)(rec, req)
	var out struct {
		PublicURL string            `json:"public_url"`
		MediaURL  string            `json:"media_url"`
		Defaults  map[string]string `json:"defaults"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.PublicURL != "http://nas.example:8220" ||
		out.MediaURL != "http://nas.example:8320" {
		t.Fatalf("derived = %+v", out)
	}
	if out.Defaults["media_p115_mount_prefix"] != "/media/115open" ||
		!strings.Contains(out.Defaults["media_guangya_api_bases"], "光鸭云盘") {
		t.Fatalf("defaults = %+v", out.Defaults)
	}
}

func TestQBDetectClassifies(t *testing.T) {
	open := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("v5.0.0"))
	}))
	defer open.Close()
	locked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer locked.Close()
	res := probeQBDetect(context.Background(),
		[]string{open.URL, locked.URL, "http://127.0.0.1:1"})
	if !res.OK || len(res.Candidate) != 3 ||
		res.Candidate[0].State != "open" ||
		res.Candidate[1].State != "needs_login" ||
		res.Candidate[2].State != "unreachable" {
		t.Fatalf("detect = %+v", res)
	}
}

func TestTGBindReadsLatestPrivate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"result":[
			{"message":{"from":{"id":7,"first_name":"Old"},"chat":{"id":7,"type":"private"}}},
			{"message":{"from":{"id":42,"first_name":"Tester","username":"d"},"chat":{"id":42,"type":"private"}}}]}`))
	}))
	defer srv.Close()
	old := probeTGBase
	probeTGBase = srv.URL
	defer func() { probeTGBase = old }()
	get := func(k string) string {
		return map[string]string{"tg_bot_token": "x"}[k]
	}
	res := probeTGBind(context.Background(), get)
	if !res.OK || res.ChatID != 42 || res.AdminID != 42 {
		t.Fatalf("bind = %+v", res)
	}
	// Poller on: must refuse rather than fight getUpdates.
	getPoll := func(k string) string {
		return map[string]string{"tg_bot_token": "x", "tg_poll_enabled": "1"}[k]
	}
	if res := probeTGBind(context.Background(), getPoll); res.OK {
		t.Fatalf("bind while polling = %+v", res)
	}
}

func TestRadarChannelVerify(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/s/good_chan" {
			_, _ = w.Write([]byte(`<meta property="og:title" content="好频道">` +
				`<div class="tgme_channel_info"></div>`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	old := probeRadarBase
	probeRadarBase = srv.URL
	defer func() { probeRadarBase = old }()
	res := probeRadarChannel(context.Background(), "https://t.me/good_chan")
	if !res.OK || res.Channel != "good_chan" || res.Title != "好频道" {
		t.Fatalf("radar = %+v", res)
	}
	if res := probeRadarChannel(context.Background(), "@nope_chan"); res.OK {
		t.Fatalf("radar missing = %+v", res)
	}
	if res := probeRadarChannel(context.Background(), "bad name!"); res.State != "not_found" {
		t.Fatalf("radar invalid = %+v", res)
	}
}

func TestStructuredValidators(t *testing.T) {
	if err := csvTokens("hdhaven,jying,radar"); err != nil {
		t.Fatal(err)
	}
	if err := csvTokens("zh-CN,zh-TW,en"); err != nil {
		t.Fatal(err)
	}
	if err := csvTokens("a/b"); err == nil {
		t.Fatal("csvTokens accepted slash")
	}
	if err := intIDList("42,-100123"); err != nil {
		t.Fatal(err)
	}
	if err := intIDList("@username"); err == nil {
		t.Fatal("intIDList accepted username")
	}
	if err := jsonObjectOrEmpty(`{"/media/115open":"媒体"}`); err != nil {
		t.Fatal(err)
	}
	if err := jsonObjectOrEmpty(`["/media/115open"]`); err == nil {
		t.Fatal("jsonObjectOrEmpty accepted array")
	}
}
