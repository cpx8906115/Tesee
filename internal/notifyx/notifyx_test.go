package notifyx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSettings is an in-memory Settings.
type fakeSettings map[string]string

func (f fakeSettings) Get(_ context.Context, key, def string) (string, error) {
	if v, ok := f[key]; ok {
		return v, nil
	}
	return def, nil
}

// recorder captures requests hitting an httptest server.
type recorder struct {
	mu       sync.Mutex
	requests []recordedRequest
	status   int    // response status, default 200
	body     string // response body
}

type recordedRequest struct {
	method      string
	path        string
	rawQuery    string
	contentType string
	body        string
}

func (r *recorder) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.requests = append(r.requests, recordedRequest{
			method:      req.Method,
			path:        req.URL.EscapedPath(),
			rawQuery:    req.URL.RawQuery,
			contentType: req.Header.Get("Content-Type"),
			body:        string(raw),
		})
		status, body := r.status, r.body
		r.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, body)
	}
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

func (r *recorder) last(t *testing.T) recordedRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.requests) == 0 {
		t.Fatal("no request recorded")
	}
	return r.requests[len(r.requests)-1]
}

func newRecorder(t *testing.T) (*recorder, *httptest.Server) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler())
	t.Cleanup(srv.Close)
	return rec, srv
}

func TestSendWeChatJSONFormat(t *testing.T) {
	rec, srv := newRecorder(t)
	rec.body = `{"errcode":0,"errmsg":"ok"}`
	n := New(fakeSettings{
		KeyWeChatEnabled: "1",
		KeyWeChatWebhook: srv.URL + "/cgi-bin/webhook/send?key=secret-key",
	})
	if err := n.Send(context.Background(), EventArchive, "甲剧 已归档", "🎬 甲剧 (2026) S01E01 已归档\n大小：1.0G"); err != nil {
		t.Fatal(err)
	}
	got := rec.last(t)
	if got.method != http.MethodPost {
		t.Errorf("method = %s, want POST", got.method)
	}
	if !strings.HasPrefix(got.contentType, "application/json") {
		t.Errorf("content-type = %s", got.contentType)
	}
	var payload struct {
		MsgType string `json:"msgtype"`
		Text    struct {
			Content string `json:"content"`
		} `json:"text"`
	}
	if err := json.Unmarshal([]byte(got.body), &payload); err != nil {
		t.Fatalf("body not JSON: %v (%s)", err, got.body)
	}
	if payload.MsgType != "text" {
		t.Errorf("msgtype = %q, want text", payload.MsgType)
	}
	want := "甲剧 已归档\n🎬 甲剧 (2026) S01E01 已归档\n大小：1.0G"
	if payload.Text.Content != want {
		t.Errorf("content = %q, want %q", payload.Text.Content, want)
	}
}

func TestSendOnePushCustomTemplateEscape(t *testing.T) {
	rec, srv := newRecorder(t)
	n := New(fakeSettings{
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderCustom,
		KeyOnePushURL:      srv.URL + "/push?title={title}&content={content}",
	})
	title := "标题 & 空格"
	text := "第一行\n第二行+加号"
	if err := n.Send(context.Background(), EventSubs, title, text); err != nil {
		t.Fatal(err)
	}
	got := rec.last(t)
	if got.method != http.MethodGet {
		t.Errorf("method = %s, want GET", got.method)
	}
	q, err := url.ParseQuery(got.rawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("title") != title || q.Get("content") != text {
		t.Errorf("query = %v, want title=%q content=%q", q, title, text)
	}
	// QueryEscape form: space as +, & and newline percent-escaped,
	// so the raw query must not contain a bare second parameter.
	if strings.Count(got.rawQuery, "&") != 1 {
		t.Errorf("raw query not escaped: %s", got.rawQuery)
	}
}

func TestSendOnePushBarkPath(t *testing.T) {
	rec, srv := newRecorder(t)
	rec.body = `{"code":200,"message":"success"}`
	// Base URL carries the key, as in https://api.day.app/<key>.
	n := New(fakeSettings{
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderBark,
		KeyOnePushURL:      srv.URL + "/barkkey",
	})
	if err := n.Send(context.Background(), EventSubs, "新剧 到达", "正文/带斜杠"); err != nil {
		t.Fatal(err)
	}
	got := rec.last(t)
	if got.method != http.MethodGet {
		t.Errorf("method = %s, want GET", got.method)
	}
	// PathEscape: space -> %20, slash in content -> %2F (one segment).
	wantPath := "/barkkey/" + url.PathEscape("新剧 到达") + "/" + url.PathEscape("正文/带斜杠")
	if got.path != wantPath {
		t.Errorf("path = %s, want %s", got.path, wantPath)
	}

	// Bare-host base + token as key.
	n = New(fakeSettings{
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderBark,
		KeyOnePushURL:      srv.URL,
		KeyOnePushToken:    "tokenkey",
	})
	if err := n.Send(context.Background(), EventSubs, "t", "c"); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(t); got.path != "/tokenkey/t/c" {
		t.Errorf("bare-host+token path = %s, want /tokenkey/t/c", got.path)
	}

	// Token only (public Bark host overridden for the test).
	n = New(fakeSettings{
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderBark,
		KeyOnePushToken:    "onlykey",
	})
	n.BarkBaseURL = srv.URL
	if err := n.Send(context.Background(), EventSubs, "t", "c"); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(t); got.path != "/onlykey/t/c" {
		t.Errorf("token-only path = %s, want /onlykey/t/c", got.path)
	}
}

func TestSendOnePushServerChanForm(t *testing.T) {
	rec, srv := newRecorder(t)
	rec.body = `{"code":0,"message":""}`
	n := New(fakeSettings{
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderServerChan,
		KeyOnePushToken:    "SCT123sendkey",
	})
	n.ServerChanBaseURL = srv.URL
	if err := n.Send(context.Background(), EventSubs, "标题", "正文内容"); err != nil {
		t.Fatal(err)
	}
	got := rec.last(t)
	if got.method != http.MethodPost {
		t.Errorf("method = %s, want POST", got.method)
	}
	if got.path != "/SCT123sendkey.send" {
		t.Errorf("path = %s, want /SCT123sendkey.send", got.path)
	}
	if !strings.HasPrefix(got.contentType, "application/x-www-form-urlencoded") {
		t.Errorf("content-type = %s", got.contentType)
	}
	form, err := url.ParseQuery(got.body)
	if err != nil {
		t.Fatal(err)
	}
	if form.Get("title") != "标题" || form.Get("desp") != "正文内容" {
		t.Errorf("form = %v", form)
	}
}

func TestSendOnePushPushPlusJSON(t *testing.T) {
	rec, srv := newRecorder(t)
	rec.body = `{"code":200,"msg":"执行成功"}`
	n := New(fakeSettings{
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderPushPlus,
		KeyOnePushToken:    "pushplus-token",
	})
	n.PushPlusURL = srv.URL + "/send"
	if err := n.Send(context.Background(), EventSubs, "标题", "正文内容"); err != nil {
		t.Fatal(err)
	}
	got := rec.last(t)
	if got.method != http.MethodPost || got.path != "/send" {
		t.Errorf("request = %s %s", got.method, got.path)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(got.body), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["token"] != "pushplus-token" || payload["title"] != "标题" || payload["content"] != "正文内容" {
		t.Errorf("payload = %v", payload)
	}
}

func TestSendEventSwitchesAndDefaults(t *testing.T) {
	rec, srv := newRecorder(t)
	base := fakeSettings{
		KeyWeChatEnabled: "1",
		KeyWeChatWebhook: srv.URL + "/hook",
	}
	ctx := context.Background()

	// Defaults: archive/subs on, sync off.
	n := New(base)
	for _, tc := range []struct {
		event string
		want  int
	}{
		{EventArchive, 1},
		{EventSubs, 2},
		{EventSync, 2}, // default off: no new request
	} {
		if err := n.Send(ctx, tc.event, "t", "c"); err != nil {
			t.Fatal(err)
		}
		if rec.count() != tc.want {
			t.Errorf("event %s: requests = %d, want %d", tc.event, rec.count(), tc.want)
		}
	}

	// Explicit off switches suppress even archive/subs; explicit
	// sync on lets sync through.
	off := fakeSettings{
		KeyWeChatEnabled: "1",
		KeyWeChatWebhook: srv.URL + "/hook",
		KeyEventArchive:  "0",
		KeyEventSubs:     "0",
		KeyEventSync:     "1",
	}
	n = New(off)
	before := rec.count()
	for _, event := range []string{EventArchive, EventSubs} {
		if err := n.Send(ctx, event, "t", "c"); err != nil {
			t.Fatal(err)
		}
	}
	if rec.count() != before {
		t.Errorf("switched-off events sent %d requests", rec.count()-before)
	}
	if err := n.Send(ctx, EventSync, "t", "c"); err != nil {
		t.Fatal(err)
	}
	if rec.count() != before+1 {
		t.Errorf("sync enabled: requests = %d, want %d", rec.count(), before+1)
	}
}

func TestSendNothingEnabledIsNil(t *testing.T) {
	rec, srv := newRecorder(t)
	ctx := context.Background()
	// Fully configured but both channels off: no request, no error.
	n := New(fakeSettings{
		KeyWeChatEnabled:   "0",
		KeyWeChatWebhook:   srv.URL + "/hook?key=secret",
		KeyOnePushEnabled:  "0",
		KeyOnePushProvider: ProviderCustom,
		KeyOnePushURL:      srv.URL + "/push?title={title}",
	})
	if err := n.Send(ctx, EventArchive, "t", "c"); err != nil {
		t.Fatal(err)
	}
	// Nothing configured at all, nil Settings, nil Notifier.
	if err := New(fakeSettings{}).Send(ctx, EventArchive, "t", "c"); err != nil {
		t.Fatal(err)
	}
	if err := New(nil).Send(ctx, EventArchive, "t", "c"); err != nil {
		t.Fatal(err)
	}
	var nilNotifier *Notifier
	if err := nilNotifier.Send(ctx, EventArchive, "t", "c"); err != nil {
		t.Fatal(err)
	}
	if rec.count() != 0 {
		t.Errorf("disabled channels sent %d requests", rec.count())
	}
}

func TestTestMissingConfigErrors(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		settings fakeSettings
		channel  string
		wantSub  string
	}{
		{"wechat no webhook", fakeSettings{}, ChannelWeChat, "wechat_webhook_url"},
		{"wechat bad webhook", fakeSettings{KeyWeChatWebhook: "not-a-url"}, ChannelWeChat, "无效"},
		{"onepush custom no url", fakeSettings{KeyOnePushProvider: ProviderCustom}, ChannelOnePush, "onepush_url"},
		{"onepush bark no key", fakeSettings{KeyOnePushProvider: ProviderBark}, ChannelOnePush, "onepush_token"},
		{"onepush serverchan no key", fakeSettings{KeyOnePushProvider: ProviderServerChan}, ChannelOnePush, "sendkey"},
		{"onepush pushplus no token", fakeSettings{KeyOnePushProvider: ProviderPushPlus}, ChannelOnePush, "onepush_token"},
		{"onepush bad provider", fakeSettings{KeyOnePushProvider: "telegram"}, ChannelOnePush, "不支持"},
		{"unknown channel", fakeSettings{}, "sms", "未知通知渠道"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := New(tc.settings).Test(ctx, tc.channel)
			if err == nil {
				t.Fatal("Test succeeded, want config error")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want substring %q", err, tc.wantSub)
			}
		})
	}
	if err := New(nil).Test(ctx, ChannelWeChat); err == nil {
		t.Error("Test with nil Settings succeeded, want error")
	}
}

// Test ignores the enabled flag and event switches so a fresh
// configuration can be verified before turning it on.
func TestTestIgnoresEnabledAndEventSwitches(t *testing.T) {
	rec, srv := newRecorder(t)
	n := New(fakeSettings{
		KeyWeChatEnabled:   "0",
		KeyWeChatWebhook:   srv.URL + "/hook",
		KeyOnePushEnabled:  "0",
		KeyOnePushProvider: ProviderCustom,
		KeyOnePushURL:      srv.URL + "/push?title={title}&content={content}",
		KeyEventArchive:    "0",
		KeyEventSubs:       "0",
		KeyEventSync:       "0",
	})
	ctx := context.Background()
	if err := n.Test(ctx, ChannelWeChat); err != nil {
		t.Fatal(err)
	}
	if err := n.Test(ctx, ChannelOnePush); err != nil {
		t.Fatal(err)
	}
	if rec.count() != 2 {
		t.Errorf("test sends = %d, want 2", rec.count())
	}
}

// Errors report provider + status/code only, never the webhook
// URL or token.
func TestSendErrorsAreSanitized(t *testing.T) {
	rec, srv := newRecorder(t)
	ctx := context.Background()

	rec.status = http.StatusInternalServerError
	n := New(fakeSettings{
		KeyWeChatEnabled: "1",
		KeyWeChatWebhook: srv.URL + "/hook?key=super-secret-key",
	})
	n.retryBase = time.Millisecond
	err := n.Send(ctx, EventArchive, "t", "c")
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v, want HTTP 500", err)
	}
	if strings.Contains(err.Error(), "super-secret-key") || strings.Contains(err.Error(), srv.URL) {
		t.Errorf("error leaks webhook: %v", err)
	}

	// Provider-level failure on HTTP 200 （企业微信 errcode).
	rec.status = 0
	rec.body = `{"errcode":93000,"errmsg":"invalid webhook url"}`
	err = n.Send(ctx, EventArchive, "t", "c")
	if err == nil || !strings.Contains(err.Error(), "errcode=93000") {
		t.Fatalf("err = %v, want errcode=93000", err)
	}
	if strings.Contains(err.Error(), "super-secret-key") {
		t.Errorf("error leaks webhook: %v", err)
	}
}

// Both channels enabled: both receive the notice.
func TestSendBothChannels(t *testing.T) {
	rec, srv := newRecorder(t)
	n := New(fakeSettings{
		KeyWeChatEnabled:   "1",
		KeyWeChatWebhook:   srv.URL + "/wechat",
		KeyOnePushEnabled:  "1",
		KeyOnePushProvider: ProviderCustom,
		KeyOnePushURL:      srv.URL + "/onepush?title={title}&content={content}",
	})
	if err := n.Send(context.Background(), EventArchive, "t", "c"); err != nil {
		t.Fatal(err)
	}
	if rec.count() != 2 {
		t.Fatalf("requests = %d, want 2", rec.count())
	}
	paths := map[string]bool{}
	for _, r := range rec.requests {
		paths[r.path] = true
	}
	if !paths["/wechat"] || !paths["/onepush"] {
		t.Errorf("paths = %v", paths)
	}
}

// A4: transient 5xx failures retry (bounded) and deliver;
// configuration errors do not retry.
func TestSendRetriesTransientFailure(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"errcode":0}`)
	}))
	defer srv.Close()
	n := New(fakeSettings{
		KeyWeChatEnabled: "1",
		KeyWeChatWebhook: srv.URL + "/hook",
	})
	n.retryBase = time.Millisecond
	if err := n.Send(context.Background(), EventArchive, "t", "c"); err != nil {
		t.Fatalf("send after retries: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 (2 failures + success)", calls)
	}
}
