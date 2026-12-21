package radar

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
)

// previewPage renders a minimal t.me/s page with the given posts
// (id -> inner text HTML), oldest first.
func previewPage(channel string, posts ...struct {
	ID   int64
	HTML string
}) string {
	var b strings.Builder
	b.WriteString("<html><body>")
	for _, p := range posts {
		fmt.Fprintf(&b, `<div class="tgme_widget_message" data-post="%s/%d">`+
			`<div class="tgme_widget_message_text">%s</div>`+
			`<div class="tgme_widget_message_footer"><span class="tgme_widget_message_date">`+
			`<time datetime="2026-12-15T00:00:00+00:00">00:00</time></span></div></div>`,
			channel, p.ID, p.HTML)
	}
	b.WriteString("</body></html>")
	return b.String()
}

func post(id int64, html string) struct {
	ID   int64
	HTML string
} {
	return struct {
		ID   int64
		HTML string
	}{id, html}
}

func TestParseChannelHTML(t *testing.T) {
	body := previewPage("testchan",
		post(101, `[大夏守墓人][2026][1080p]<br>第3集 更新<br>`+
			`<a href="https://www.guangyapan.com/s/abc123">点击下载</a> 提取码：x9k2`),
		post(102, `某电影 2160p<br>https://115.com/s/swxyz?password=ab12`),
	)
	posts := ParseChannelHTML(body, "testchan")
	if len(posts) != 2 {
		t.Fatalf("posts = %d, want 2", len(posts))
	}
	p := posts[0]
	if p.PostID != 101 || p.TitleCandidate != "大夏守墓人" {
		t.Fatalf("post0 = %+v", p)
	}
	if !strings.Contains(p.Text, "第3集") || p.Date == "" {
		t.Fatalf("post0 text/date = %q %q", p.Text, p.Date)
	}
	if len(p.Links) != 1 || p.Links[0].Kind != "guangya" ||
		p.Links[0].Code != "x9k2" {
		t.Fatalf("post0 links = %+v", p.Links)
	}
	if len(posts[1].Links) != 1 || posts[1].Links[0].Kind != "115" ||
		posts[1].Links[0].Code != "ab12" {
		t.Fatalf("post1 links = %+v", posts[1].Links)
	}
}

func TestTitleCandidate(t *testing.T) {
	cases := map[string]string{
		"[大夏守墓人][2026][第3集][1080p]\n链接": "大夏守墓人",
		"大夏守墓人 第3集 #国产剧":                "大夏守墓人 第3集",
		"\n\n  某电影 (2026)  ":            "某电影 (2026)",
		"#标题行\n正文":                      "标题行",
	}
	for in, want := range cases {
		if got := TitleCandidate(in); got != want {
			t.Errorf("TitleCandidate(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseChannels(t *testing.T) {
	if got := ParseChannels(""); len(got) != 1 || got[0].Name != DefaultChannel {
		t.Fatalf("empty = %+v, want default", got)
	}
	if got := ParseChannels("[]"); len(got) != 0 {
		t.Fatalf("[] = %+v, want none (disabled)", got)
	}
	got := ParseChannels(`[{"name":"@chan_a","label":"甲","enabled":1},{"channel":"chan_b","enabled":false},"chan_c"]`)
	if len(got) != 3 || got[0].Name != "chan_a" || got[0].Label != "甲" ||
		got[1].Enabled || got[2].Name != "chan_c" {
		t.Fatalf("json = %+v", got)
	}
	got = ParseChannels("chan_a, chan_b\nchan_a")
	if len(got) != 2 {
		t.Fatalf("list = %+v, want deduped 2", got)
	}
}

// mockTG serves preview pages keyed by channel+before.
type mockTG struct {
	pages map[string]string // "channel" or "channel?before=N" -> html
	hits  atomic.Int32
}

func (m *mockTG) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.hits.Add(1)
		switch {
		case strings.HasPrefix(r.URL.Path, "/s/nopreview"):
			http.Redirect(w, r, "/nopreview", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/s/gone"):
			http.NotFound(w, r)
		case strings.HasPrefix(r.URL.Path, "/s/limited"):
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasPrefix(r.URL.Path, "/s/"):
			key := strings.TrimPrefix(r.URL.Path, "/s/")
			if b := r.URL.Query().Get("before"); b != "" {
				key += "?before=" + b
			}
			if html, ok := m.pages[key]; ok {
				fmt.Fprint(w, html)
				return
			}
			http.NotFound(w, r)
		default:
			fmt.Fprint(w, "<html><body>channel page, no preview</body></html>")
		}
	})
}

func TestFetchNew(t *testing.T) {
	ctx := context.Background()
	mock := &mockTG{pages: map[string]string{
		"chan_a":           previewPage("chan_a", post(10, "a"), post(11, "b")),
		"chan_a?before=10": previewPage("chan_a", post(8, "x"), post(9, "y")),
		"chan_a?before=8":  previewPage("chan_a", post(7, "z")),
	}}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}

	// First run: newest page only.
	posts, maxID, connected, err := c.FetchNew(ctx, "chan_a", 0)
	if err != nil || !connected || len(posts) != 2 || maxID != 11 {
		t.Fatalf("first = %v %d %v", posts, maxID, err)
	}
	// Incremental with paging back to lastID.
	posts, maxID, connected, err = c.FetchNew(ctx, "chan_a", 7)
	if err != nil || !connected || len(posts) != 4 || maxID != 11 ||
		posts[0].PostID != 8 || posts[3].PostID != 11 {
		t.Fatalf("incremental = %v %d %v", posts, maxID, err)
	}
	// Nothing new.
	posts, maxID, connected, err = c.FetchNew(ctx, "chan_a", 11)
	if err != nil || !connected || len(posts) != 0 || maxID != 11 {
		t.Fatalf("none = %v %d %v", posts, maxID, err)
	}
	// Honest degradation classes.
	if _, _, _, err := c.FetchNew(ctx, "nopreview", 0); !errors.Is(err, ErrNoPreview) {
		t.Fatalf("nopreview err = %v, want ErrNoPreview", err)
	}
	if _, _, _, err := c.FetchNew(ctx, "gone", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("gone err = %v, want ErrNotFound", err)
	}
	if _, _, _, err := c.FetchNew(ctx, "limited", 0); !errors.Is(err, ErrThrottled) ||
		IsUnavailable(err) {
		t.Fatalf("limited err = %v, want transient ErrThrottled", err)
	}
}

func TestServiceRunOncePG(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	engine := subs.New(st, nil, subs.Options{
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2}, nil
		},
	})
	sub, err := engine.Create(ctx, subs.Subscription{
		Title: "大夏守墓人", MediaType: subs.MediaTV, Season: 1,
		TotalEpisodes: 40, Status: subs.StatusFollowing,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Put the sub deep in backoff: a radar hit must wake it.
	future := time.Now().Add(20 * time.Hour)
	if _, err := st.Pool().Exec(ctx,
		`UPDATE subscriptions SET fail_streak=5, next_check_at=$2 WHERE id=$1`,
		sub.ID, future); err != nil {
		t.Fatal(err)
	}

	mock := &mockTG{pages: map[string]string{
		"chan_a": previewPage("chan_a",
			post(201, `[大夏守墓人][2026][1080p]<br>第3集<br>`+
				`<a href="https://www.guangyapan.com/s/gy001">下载</a>`),
			post(202, `无关电影<br>https://115.com/s/sw001?password=ab12`),
		),
	}}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	if err := settings.Set(ctx, KeyChannels, `["chan_a","nopreview"]`); err != nil {
		t.Fatal(err)
	}
	var notified []string
	svc := New(Options{
		Settings: settings, Subs: engine,
		Client: &Client{BaseURL: srv.URL},
		Notify: func(_ context.Context, text string) error {
			notified = append(notified, text)
			return nil
		},
	})

	sum, err := svc.RunOnce(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Posts != 2 || sum.Matched != 1 || sum.Unmatched != 1 ||
		sum.Candidates != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	// Only the matched post is notified; unmatched stays silent.
	if len(notified) != 1 || !strings.Contains(notified[0], "大夏守墓人") ||
		strings.Contains(notified[0], "无关电影") {
		t.Fatalf("notified = %v", notified)
	}
	// Candidate entered the subs flow, scored, pending, direct link.
	cands, err := engine.ListCandidates(ctx, sub.ID, true)
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %v %v", cands, err)
	}
	c := cands[0]
	if c.Source != "radar" || c.Vetoed || c.Status != subs.CandidatePending ||
		c.EpisodeFrom != 3 || c.Score < 60 {
		t.Fatalf("candidate = %+v", c)
	}
	if !strings.Contains(string(c.Detail), "guangyapan.com/s/gy001") {
		t.Fatalf("candidate detail = %s", c.Detail)
	}
	// Backoff cleared by the radar hit.
	got, err := engine.Get(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FailStreak != 0 || got.NextCheckAt == nil ||
		got.NextCheckAt.After(time.Now().Add(time.Hour)) {
		t.Fatalf("sub not woken: %+v", got)
	}
	// Unavailable channel: honest status + reason, not healthy.
	status := svc.Status(ctx)
	var np *ChannelStatus
	for i := range status {
		if status[i].Name == "nopreview" {
			np = &status[i]
		}
	}
	if np == nil || np.Status != StatusUnavailable ||
		!strings.Contains(np.Reason, "无公开预览") {
		t.Fatalf("nopreview status = %+v", np)
	}

	// Second scheduled run: chan_a has nothing new (last_id
	// advanced, no duplicate candidates); nopreview is skipped
	// for the day without another fetch.
	hitsBefore := mock.hits.Load()
	sum, err = svc.RunOnce(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Posts != 0 || sum.Candidates != 0 {
		t.Fatalf("second summary = %+v", sum)
	}
	if delta := mock.hits.Load() - hitsBefore; delta != 1 {
		t.Fatalf("second run fetches = %d, want 1 (nopreview skipped)", delta)
	}
	cands, _ = engine.ListCandidates(ctx, sub.ID, true)
	if len(cands) != 1 {
		t.Fatalf("candidates after rerun = %d, want 1", len(cands))
	}
	// Manual force retries the unavailable channel.
	hitsBefore = mock.hits.Load()
	sum, err = svc.RunOnce(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if delta := mock.hits.Load() - hitsBefore; delta != 3 {
		t.Fatalf("force run fetches = %d, want 3 (chan_a + redirect hop)", delta)
	}
	found := false
	for _, r := range sum.Results {
		if r.Channel == "nopreview" && r.Status == StatusUnavailable && !r.Skipped {
			found = true
		}
	}
	if !found {
		t.Fatalf("force results = %+v", sum.Results)
	}
}

func TestServiceNoChannels(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, KeyChannels, "[]"); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Settings: settings})
	sum, err := svc.RunOnce(ctx, false)
	if err != nil || sum.Channels != 0 || sum.Note == "" {
		t.Fatalf("sum = %+v err = %v", sum, err)
	}
	if err := svc.AddChannel(ctx, "@new_chan", ""); err != nil {
		t.Fatal(err)
	}
	if st := svc.Status(ctx); len(st) != 1 || st[0].Status != StatusNever {
		t.Fatalf("status = %+v, want never-scanned", st)
	}
	if err := svc.AddChannel(ctx, "bad name!", ""); err == nil {
		t.Fatal("invalid channel accepted")
	}
}

func TestCleanupLegacyKeysPG(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Settings: settings})
	set := func(k, v string) {
		if err := settings.Set(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	// Production shape: canonical channels moved on, legacy keys
	// still name the dead default + duplicate interval.
	set(KeyChannels, `[{"name":"oneonefivewpfx","label":"115","enabled":true}]`)
	set(KeyLegacyNames, "hdhavenpd")
	set(KeyInterval, "1200")
	set(KeyLegacyInterval, "600")
	set(KeyLegacyDead, `{"hdhavenpd":"2026-12-14","oneonefivewpfx":"2026-12-14"}`)
	removed, err := svc.CleanupLegacyKeys(ctx)
	if err != nil || removed != 3 {
		t.Fatalf("cleanup = %d, %v; want 3", removed, err)
	}
	for _, k := range []string{KeyLegacyNames, KeyLegacyInterval, KeyLegacyDead} {
		if v, _ := settings.Get(ctx, k, ""); v != "" {
			t.Fatalf("legacy key %s still %q", k, v)
		}
	}
	// Canonical values win over legacy ones.
	if v, _ := settings.Get(ctx, KeyInterval, ""); v != "1200" {
		t.Fatalf("interval = %q, want canonical 1200", v)
	}
	channels := svc.Channels(ctx)
	if len(channels) != 1 || channels[0].Name != "oneonefivewpfx" {
		t.Fatalf("channels = %+v", channels)
	}
	// Dead mark for the configured channel became state; the
	// unconfigured hdhavenpd mark was dropped as stale.
	status := svc.Status(ctx)
	if len(status) != 1 || status[0].Status != StatusUnavailable {
		t.Fatalf("status = %+v", status)
	}
	// Idempotent.
	if removed, err := svc.CleanupLegacyKeys(ctx); err != nil || removed != 0 {
		t.Fatalf("second cleanup = %d, %v; want 0", removed, err)
	}
	// Legacy-only install: names/interval are adopted, not lost.
	set(KeyChannels, "")
	set(KeyInterval, "")
	set(KeyLegacyNames, "chan_a,chan_b")
	set(KeyLegacyInterval, "900")
	if removed, err := svc.CleanupLegacyKeys(ctx); err != nil || removed != 2 {
		t.Fatalf("adopt cleanup = %d, %v; want 2", removed, err)
	}
	if v, _ := settings.Get(ctx, KeyInterval, ""); v != "900" {
		t.Fatalf("adopted interval = %q", v)
	}
	channels = svc.Channels(ctx)
	if len(channels) != 2 || channels[0].Name != "chan_a" || channels[1].Name != "chan_b" {
		t.Fatalf("adopted channels = %+v", channels)
	}
}

// Every attempted channel failing returns ErrAllFailed with the
// summary populated (no fake job success).
func TestRunOnceAllChannelsFailed(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if err := settings.Set(ctx, KeyChannels, `["chan_a"]`); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Settings: settings, Client: &Client{BaseURL: srv.URL}})
	sum, err := svc.RunOnce(ctx, true)
	if !errors.Is(err, ErrAllFailed) || sum.Channels != 1 || sum.Error == "" {
		t.Fatalf("all-fail radar: sum=%+v err=%v", sum, err)
	}
}

func TestChannelGroupInfer(t *testing.T) {
	cases := map[string]string{
		"oneonefivewpfx": "115", "guangya_hdhive": "guangya", "hdhavenpd": "multi",
	}
	for name, want := range cases {
		if got := ChannelGroup(Channel{Name: name}); got != want {
			t.Fatalf("%s group=%s want %s", name, got, want)
		}
	}
	if got := ChannelGroup(Channel{Name: "x", Group: "115"}); got != "115" {
		t.Fatalf("explicit group lost: %s", got)
	}
	chs := ParseChannels(`[{"name":"abc_chan","group":"guangya"}]`)
	if len(chs) != 1 || chs[0].Group != "guangya" {
		t.Fatalf("parse group: %+v", chs)
	}
}
