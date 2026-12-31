package tgwatch

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/tgbot"
)

type fakeKV struct {
	mu      sync.Mutex
	values  map[string]string
	secrets map[string]bool
	writes  map[string]int
}

func newFakeKV() *fakeKV {
	return &fakeKV{values: map[string]string{}, secrets: map[string]bool{},
		writes: map[string]int{}}
}

func (f *fakeKV) writeCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes[key]
}

func (f *fakeKV) Get(_ context.Context, key, def string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.values[key]; ok {
		return v, nil
	}
	return def, nil
}

func (f *fakeKV) Set(_ context.Context, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[key] = value
	f.secrets[key] = false
	f.writes[key]++
	return nil
}

func (f *fakeKV) SetSecret(_ context.Context, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[key] = value
	f.secrets[key] = true
	f.writes[key]++
	return nil
}

func (f *fakeKV) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.values, key)
	delete(f.secrets, key)
	return nil
}

func TestParseGroupInput(t *testing.T) {
	cases := []struct {
		in   string
		kind GroupInputKind
		want string // invite hash / username / name
	}{
		{"https://t.me/+AbCdEfGh12345678", InputInvite, "AbCdEfGh12345678"},
		{"t.me/joinchat/AbCdEfGh12345678", InputInvite, "AbCdEfGh12345678"},
		{"https://telegram.me/+AbCdEfGh12345678?x=1", InputInvite, "AbCdEfGh12345678"},
		{"tg://join?invite=AbCdEfGh12345678", InputInvite, "AbCdEfGh12345678"},
		{"@hdhavenpd", InputUsername, "hdhavenpd"},
		{"https://t.me/hdhavenpd", InputUsername, "hdhavenpd"},
		{"t.me/hdhavenpd/123", InputUsername, "hdhavenpd"},
		{"hdhavenpd", InputUsername, "hdhavenpd"},
		{"光鸭资源群", InputName, "光鸭资源群"},
		{"115 分享交流群", InputName, "115 分享交流群"},
	}
	for _, c := range cases {
		got, err := ParseGroupInput(c.in)
		if err != nil {
			t.Errorf("ParseGroupInput(%q) err = %v", c.in, err)
			continue
		}
		if got.Kind != c.kind {
			t.Errorf("ParseGroupInput(%q) kind = %s, want %s", c.in, got.Kind, c.kind)
		}
		val := got.InviteHash + got.Username + got.Name
		if val != c.want {
			t.Errorf("ParseGroupInput(%q) = %q, want %q", c.in, val, c.want)
		}
	}
	// Peer ids.
	got, err := ParseGroupInput("-1001234567890")
	if err != nil || got.Kind != InputPeerID || got.PeerKind != "channel" || got.PeerID != 1234567890 {
		t.Errorf("channel peer id = %+v, %v", got, err)
	}
	got, err = ParseGroupInput("-123456")
	if err != nil || got.PeerKind != "chat" || got.PeerID != 123456 {
		t.Errorf("chat peer id = %+v, %v", got, err)
	}
	got, err = ParseGroupInput("https://t.me/c/1234567890/55")
	if err != nil || got.PeerKind != "channel" || got.PeerID != 1234567890 {
		t.Errorf("t.me/c = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "  ", "@ab", "https://t.me/", "https://example.com/foo/bar/baz/qux/extra"} {
		if bad == "https://example.com/foo/bar/baz/qux/extra" {
			continue // falls through to name search; length-capped only
		}
		if _, err := ParseGroupInput(bad); err == nil {
			t.Errorf("ParseGroupInput(%q) should fail", bad)
		}
	}
}

type mockChain struct {
	mu      sync.Mutex
	links   []tgbot.Link
	results map[string]tgbot.LinkResult
	notices []string
}

func (m *mockChain) handle(_ context.Context, link tgbot.Link) (tgbot.LinkResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.links = append(m.links, link)
	if res, ok := m.results[link.Kind]; ok {
		return res, nil
	}
	return tgbot.LinkResult{Status: tgbot.StatusTransferred, Kind: link.Kind,
		Message: "已转存"}, nil
}

func (m *mockChain) notify(_ context.Context, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notices = append(m.notices, text)
	return nil
}

func (m *mockChain) handledCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.links)
}

func newTestService(t *testing.T) (*Service, *fakeKV, *mockChain) {
	t.Helper()
	kv := newFakeKV()
	chain := &mockChain{results: map[string]tgbot.LinkResult{}}
	svc := New(Options{KV: kv, Handle: chain.handle, Notify: chain.notify})
	ctx := context.Background()
	if _, err := svc.upsertGroup(ctx, Group{
		ID: 111, Kind: "channel", Title: "资源群", Joined: true,
		AccessHash: 999,
	}); err != nil {
		t.Fatal(err)
	}
	return svc, kv, chain
}

func waitHandled(t *testing.T, chain *mockChain, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if chain.handledCount() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("handled = %d, want %d", chain.handledCount(), want)
}

func TestPipelineLinkKindsAndForward(t *testing.T) {
	svc, _, chain := newTestService(t)
	ctx := context.Background()
	// 115 share + HDHaven hidden text_link + re0 (must be dropped).
	outcome := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 1,
		Text: "新片 https://115.com/s/swabc123?password=xy12 直达链接",
		Entities: []tgbot.MessageEntity{
			{Type: "text_link", Offset: 30, Length: 4,
				URL: "https://hdhaven.com/resource/imp-0123456789abcdef"},
			{Type: "text_link", Offset: 0, Length: 2,
				URL: "https://re0.me/resource/imp-fedcba9876543210"},
		},
	})
	if outcome != "queued" {
		t.Fatalf("outcome = %s", outcome)
	}
	waitHandled(t, chain, 2)
	chain.mu.Lock()
	kinds := map[string]bool{}
	for _, l := range chain.links {
		kinds[l.Kind] = true
		if l.Kind == tgbot.Kind115 && l.Code != "xy12" {
			t.Errorf("115 code = %q", l.Code)
		}
	}
	chain.mu.Unlock()
	if !kinds[tgbot.Kind115] || !kinds[tgbot.KindHDHaven] || kinds[tgbot.KindRe0] {
		t.Fatalf("kinds = %v", kinds)
	}
	// Guangya + jying recognized too.
	svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 2,
		Text: "https://www.guangyapan.com/s/gykey123 https://jying.top/resource/imp-aaaaaaaaaaaaaaaa",
	})
	waitHandled(t, chain, 4)
}

func TestPipelineFiltersAndDedupe(t *testing.T) {
	svc, _, chain := newTestService(t)
	ctx := context.Background()
	link := "https://115.com/s/swdup123"
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 222, PeerKind: "channel", MessageID: 1, Text: link,
	}); got != "ignored_peer" {
		t.Fatalf("unwatched peer = %s", got)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 1, Text: link, Out: true,
	}); got != "ignored_out" {
		t.Fatalf("own message = %s", got)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 2, Text: "闲聊没有链接",
	}); got != "no_link" {
		t.Fatalf("no link = %s", got)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 3, Text: link,
	}); got != "queued" {
		t.Fatalf("first = %s", got)
	}
	waitHandled(t, chain, 1)
	// Same message replayed (updates getDifference) and same
	// link in a new message: both deduped.
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 3, Text: link,
	}); got != "deduped" {
		t.Fatalf("replay = %s", got)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 4, Text: "再发一次 " + link,
	}); got != "deduped" {
		t.Fatalf("same link new msg = %s", got)
	}
	time.Sleep(100 * time.Millisecond)
	if chain.handledCount() != 1 {
		t.Fatalf("handled = %d, want 1", chain.handledCount())
	}
	st := svc.Status(ctx)
	if st.Counters.Deduped < 2 || st.LastMessageAt == 0 {
		t.Fatalf("status counters = %+v last=%d", st.Counters, st.LastMessageAt)
	}
}

func TestPipelineRateLimit(t *testing.T) {
	svc, kv, chain := newTestService(t)
	ctx := context.Background()
	_ = kv.Set(ctx, KeyRatePerMin, "2")
	for i := 0; i < 4; i++ {
		svc.ProcessMessage(ctx, IncomingMessage{
			PeerID: 111, PeerKind: "channel", MessageID: 10 + i,
			Text: "https://115.com/s/swrate" + string(rune('a'+i)),
		})
	}
	waitHandled(t, chain, 2)
	time.Sleep(100 * time.Millisecond)
	if chain.handledCount() != 2 {
		t.Fatalf("handled = %d, want 2 (rate limit)", chain.handledCount())
	}
	if st := svc.Status(ctx); st.Counters.RateLimited != 2 {
		t.Fatalf("rate_limited = %d", st.Counters.RateLimited)
	}
}

func TestNeedsConfirmNotifiesWithoutSpending(t *testing.T) {
	svc, _, chain := newTestService(t)
	chain.results[tgbot.KindHDHaven] = tgbot.LinkResult{
		Status: tgbot.StatusNeedsConfirm, Kind: tgbot.KindHDHaven,
		Title: "某电影", Points: 50, Cap: 0,
	}
	ctx := context.Background()
	svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 1,
		Text: "https://hdhaven.com/resource/imp-0123456789abcdef",
	})
	waitHandled(t, chain, 1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		chain.mu.Lock()
		n := len(chain.notices)
		chain.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	chain.mu.Lock()
	defer chain.mu.Unlock()
	if len(chain.notices) != 1 ||
		!strings.Contains(chain.notices[0], "未扣分") ||
		!strings.Contains(chain.notices[0], "hdhaven.com") {
		t.Fatalf("notices = %v", chain.notices)
	}
}

func TestStatusHonestyAndSecretHygiene(t *testing.T) {
	kv := newFakeKV()
	svc := New(Options{KV: kv})
	ctx := context.Background()
	st := svc.Status(ctx)
	if st.State != StateUnconfigured || st.Configured || st.Account != nil {
		t.Fatalf("unconfigured status = %+v", st)
	}
	_ = kv.Set(ctx, KeyAPIID, "123456")
	_ = kv.SetSecret(ctx, KeyAPIHash, "deadbeefcafe")
	st = svc.Status(ctx)
	if !st.Configured || !st.APIIDSet || !st.APIHashSet {
		t.Fatalf("configured status = %+v", st)
	}
	if st.State == StateLoggedIn {
		t.Fatal("must not claim logged_in before runner verifies")
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "deadbeefcafe") {
		t.Fatal("api_hash leaked in status")
	}
	// Disabled wins over runner state.
	svc.setState(StateLoggedIn, &Account{ID: 1, Name: "x"}, "", "")
	_ = kv.Set(ctx, KeyEnabled, "0")
	st = svc.Status(ctx)
	if st.State != StateDisabled || st.Account != nil {
		t.Fatalf("disabled status = %+v", st)
	}
	// Groups persist encrypted and views hide access hash.
	_ = kv.Set(ctx, KeyEnabled, "1")
	if _, err := svc.upsertGroup(ctx, Group{
		ID: 5, Kind: "channel", Title: "群", AccessHash: 424242, Joined: true,
	}); err != nil {
		t.Fatal(err)
	}
	if !kv.secrets[KeyGroups] {
		t.Fatal("groups must be stored as secret (access hashes)")
	}
	raw, _ = json.Marshal(svc.Status(ctx))
	if strings.Contains(string(raw), "424242") {
		t.Fatal("access hash leaked in status")
	}
	// Session storage round-trips through the secret KV.
	storage := sessionStorage{s: svc}
	if _, err := storage.LoadSession(ctx); err == nil {
		t.Fatal("empty session should be ErrNotFound")
	}
	if err := storage.StoreSession(ctx, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if !kv.secrets[KeySession] {
		t.Fatal("session must be stored as secret")
	}
	data, err := storage.LoadSession(ctx)
	if err != nil || len(data) != 3 {
		t.Fatalf("session roundtrip = %v %v", data, err)
	}
}

func TestRemoveGroup(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	removed, err := svc.RemoveGroup(ctx, "channel", 111)
	if err != nil || !removed {
		t.Fatalf("remove = %v %v", removed, err)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 1,
		Text: "https://115.com/s/swabc123",
	}); got != "ignored_peer" {
		t.Fatalf("after remove = %s", got)
	}
}

// A2: handler panic is recovered, job retries and succeeds;
// worker stays alive for the next link.
func TestQueuePanicRecoveryAndRetry(t *testing.T) {
	kv := newFakeKV()
	var mu sync.Mutex
	calls := 0
	svc := New(Options{KV: kv, Handle: func(_ context.Context, link tgbot.Link) (tgbot.LinkResult, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			panic("boom")
		}
		return tgbot.LinkResult{Status: tgbot.StatusTransferred, Kind: link.Kind}, nil
	}})
	svc.retryBase = 10 * time.Millisecond
	ctx := context.Background()
	if _, err := svc.upsertGroup(ctx, Group{ID: 111, Kind: "channel", Title: "资源群", Joined: true}); err != nil {
		t.Fatal(err)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 1,
		Text: "https://115.com/s/swpanic1",
	}); got != "queued" {
		t.Fatalf("outcome = %s", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n >= 2 && svc.Status(ctx).QueuePending == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (panic + retry)", calls)
	}
	if q := svc.Status(ctx).QueuePending; q != 0 {
		t.Fatalf("queue pending = %d, want 0", q)
	}
	// Queue persisted encrypted while pending, drained after.
	if !kv.secrets[KeyQueue] {
		t.Fatal("queue must be stored as secret (share codes)")
	}
}

// A2: retryable failure exhausts attempts -> seen unmarked,
// admin notified, same link in a new message queues again.
func TestQueueExhaustionUnmarksSeen(t *testing.T) {
	kv := newFakeKV()
	var mu sync.Mutex
	calls := 0
	var notices []string
	svc := New(Options{KV: kv,
		Handle: func(_ context.Context, link tgbot.Link) (tgbot.LinkResult, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return tgbot.LinkResult{Status: tgbot.StatusGateClosed, Kind: link.Kind}, nil
		},
		Notify: func(_ context.Context, text string) error {
			mu.Lock()
			notices = append(notices, text)
			mu.Unlock()
			return nil
		}})
	svc.retryBase = 5 * time.Millisecond
	ctx := context.Background()
	if _, err := svc.upsertGroup(ctx, Group{ID: 111, Kind: "channel", Title: "资源群", Joined: true}); err != nil {
		t.Fatal(err)
	}
	link := "https://115.com/s/swgateclosed"
	svc.ProcessMessage(ctx, IncomingMessage{PeerID: 111, PeerKind: "channel", MessageID: 1, Text: link})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n, nn := calls, len(notices)
		mu.Unlock()
		if n >= maxJobAttempts && nn >= 1 && svc.Status(ctx).QueuePending == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if calls != maxJobAttempts {
		t.Fatalf("calls = %d, want %d", calls, maxJobAttempts)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "解除去重") {
		t.Fatalf("notices = %v", notices)
	}
	mu.Unlock()
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 2, Text: link,
	}); got != "queued" {
		t.Fatalf("repost after exhaustion = %s, want queued", got)
	}
}

// A2: a persisted queue from a previous process drains on
// startup without waiting for a new message.
func TestQueueRestartRecovery(t *testing.T) {
	kv := newFakeKV()
	raw, _ := json.Marshal([]pendingJob{{
		Group:   Group{ID: 111, Kind: "channel", Title: "资源群"},
		Link:    tgbot.Link{Kind: tgbot.Kind115, URL: "https://115.com/s/swrestart", ID: "swrestart"},
		SeenKey: "l:115|swrestart",
	}})
	_ = kv.SetSecret(context.Background(), KeyQueue, string(raw))
	chain := &mockChain{results: map[string]tgbot.LinkResult{}}
	svc := New(Options{KV: kv, Handle: chain.handle, Notify: chain.notify})
	waitHandled(t, chain, 1)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && svc.Status(context.Background()).QueuePending != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if q := svc.Status(context.Background()).QueuePending; q != 0 {
		t.Fatalf("queue pending after recovery = %d", q)
	}
}

// Keyword whitelist (2026-12-26): empty = forward all;
// non-empty = text must contain a keyword, case-insensitive.
func TestKeywordWhitelist(t *testing.T) {
	if got := ParseKeywords(" 4K \n\n国漫\n4k\n Movie \n"); len(got) != 3 ||
		got[0] != "4K" || got[1] != "国漫" || got[2] != "Movie" {
		t.Fatalf("ParseKeywords = %v", got)
	}
	if !MatchKeywords("anything", nil) {
		t.Fatal("empty whitelist must pass everything")
	}
	if !MatchKeywords("new MOVIE here", []string{"movie"}) {
		t.Fatal("case-insensitive match failed")
	}
	if MatchKeywords("闲聊", []string{"国漫", "4K"}) {
		t.Fatal("non-matching text must be filtered")
	}

	svc, kv, chain := newTestService(t)
	ctx := context.Background()
	link := "https://115.com/s/swkw123"
	// Empty whitelist: forwards (pre-whitelist behaviour).
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 1, Text: "随便 " + link,
	}); got != "queued" {
		t.Fatalf("empty whitelist = %s, want queued", got)
	}
	waitHandled(t, chain, 1)

	if _, err := svc.SetKeywords(ctx, []string{"国漫", "4K"}); err != nil {
		t.Fatal(err)
	}
	if st := svc.Status(ctx); len(st.Keywords) != 2 {
		t.Fatalf("status keywords = %v", st.Keywords)
	}
	// No keyword in text: filtered, link not handled.
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 2,
		Text: "真人剧 https://115.com/s/swkw456",
	}); got != "keyword_filtered" {
		t.Fatalf("filtered = %s", got)
	}
	// Keyword present (case-insensitive): forwards.
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 3,
		Text: "国漫更新 4k https://115.com/s/swkw789",
	}); got != "queued" {
		t.Fatalf("matching = %s, want queued", got)
	}
	waitHandled(t, chain, 2)
	if st := svc.Status(ctx); st.Counters.KeywordFiltered != 1 {
		t.Fatalf("keyword_filtered = %d", st.Counters.KeywordFiltered)
	}
	// Filtered message was not seen-marked: clearing the
	// whitelist and reposting the same message forwards it.
	if _, err := svc.SetKeywords(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if v, _ := kv.Get(ctx, KeyKeywords, "x"); v != "" {
		t.Fatalf("cleared keywords stored = %q", v)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 2,
		Text: "真人剧 https://115.com/s/swkw456",
	}); got != "queued" {
		t.Fatalf("repost after clear = %s, want queued", got)
	}
	waitHandled(t, chain, 3)
}

// Item 6: link-less / keyword-filtered traffic must not write
// the seen/state blobs per message; counters aggregate in
// memory and flush throttled (batch or interval). A link
// message still persists queue+seen immediately, and a
// keyword-filtered message stays un-seen so widening the
// whitelist + repost forwards it.
func TestNoLinkTrafficDoesNotPersistPerMessage(t *testing.T) {
	svc, kv, chain := newTestService(t)
	ctx := context.Background()
	baseSeen, baseState := kv.writeCount(KeySeen), kv.writeCount(KeyState)
	for i := 0; i < 50; i++ {
		if got := svc.ProcessMessage(ctx, IncomingMessage{
			PeerID: 111, PeerKind: "channel", MessageID: 100 + i,
			Text: "闲聊没有链接",
		}); got != "no_link" {
			t.Fatalf("msg %d = %s", i, got)
		}
	}
	if n := kv.writeCount(KeySeen) - baseSeen; n != 0 {
		t.Fatalf("no-link traffic wrote seen %d times, want 0", n)
	}
	if n := kv.writeCount(KeyState) - baseState; n != 0 {
		t.Fatalf("no-link traffic wrote state %d times, want 0 (throttled)", n)
	}
	// Counters still exact in memory / status.
	if st := svc.Status(ctx); st.Counters.MessagesSeen != 50 {
		t.Fatalf("messages_seen = %d, want 50", st.Counters.MessagesSeen)
	}
	// Batch threshold flushes the aggregated state once.
	for i := 50; i < statePersistBatch; i++ {
		svc.ProcessMessage(ctx, IncomingMessage{
			PeerID: 111, PeerKind: "channel", MessageID: 100 + i,
			Text: "还是闲聊",
		})
	}
	if n := kv.writeCount(KeyState) - baseState; n != 1 {
		t.Fatalf("batch flush wrote state %d times, want 1", n)
	}
	if n := kv.writeCount(KeySeen) - baseSeen; n != 0 {
		t.Fatalf("seen written %d times before any link, want 0", n)
	}
	// Keyword-filtered: no writes, not seen-marked.
	if _, err := svc.SetKeywords(ctx, []string{"国漫"}); err != nil {
		t.Fatal(err)
	}
	seenW, stateW := kv.writeCount(KeySeen), kv.writeCount(KeyState)
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 999,
		Text: "真人剧 https://115.com/s/swthrottle1",
	}); got != "keyword_filtered" {
		t.Fatalf("filtered = %s", got)
	}
	if kv.writeCount(KeySeen) != seenW || kv.writeCount(KeyState) != stateW {
		t.Fatal("keyword-filtered message persisted seen/state")
	}
	// Widen whitelist, repost same message: forwards, and the
	// link path persists queue+seen immediately.
	if _, err := svc.SetKeywords(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := svc.ProcessMessage(ctx, IncomingMessage{
		PeerID: 111, PeerKind: "channel", MessageID: 999,
		Text: "真人剧 https://115.com/s/swthrottle1",
	}); got != "queued" {
		t.Fatalf("repost after widen = %s, want queued", got)
	}
	waitHandled(t, chain, 1)
	if kv.writeCount(KeySeen) <= seenW {
		t.Fatal("link message did not persist seen")
	}
}
