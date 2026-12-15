package drives

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type recordedReq struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
}

type mockServer struct {
	*httptest.Server
	mu      sync.Mutex
	reqs    []recordedReq
	handler func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newMock(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *mockServer {
	t.Helper()
	m := &mockServer{handler: handler}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.reqs = append(m.reqs, recordedReq{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
		m.mu.Unlock()
		m.handler(w, r, body)
	}))
	t.Cleanup(m.Server.Close)
	return m
}

func (m *mockServer) requests() []recordedReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedReq{}, m.reqs...)
}

func (m *mockServer) countPath(path string) int {
	n := 0
	for _, r := range m.requests() {
		if r.Path == path {
			n++
		}
	}
	return n
}

func (m *mockServer) lastPath(path string) *recordedReq {
	reqs := m.requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].Path == path {
			return &reqs[i]
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// fastConfig: no spacing, no retry backoff, instant sleeps.
func fastConfig(base string) Config {
	return Config{
		BaseURL:          base,
		MinInterval:      -1,
		PlaybackInterval: -1,
		RetryBackoffs:    []time.Duration{},
		Sleep: func(ctx context.Context, d time.Duration) error {
			return ctx.Err()
		},
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		kind      Kind
		retryable bool
	}{
		{KindNetwork, true},
		{KindUnknown, true}, // unknown: non-terminal, retryable
		{KindThrottle, false},
		{KindAuth, false},
		{KindInvalid, false},
		{KindManual, false},
		{KindNotConfigured, false},
		{KindNotFound, false},
	}
	for _, tc := range cases {
		err := &Error{Kind: tc.kind, Message: "x"}
		if err.Retryable() != tc.retryable || IsRetryable(err) != tc.retryable {
			t.Fatalf("kind %s retryable=%v want %v", tc.kind, err.Retryable(), tc.retryable)
		}
		if KindOf(err) != tc.kind {
			t.Fatalf("KindOf mismatch for %s", tc.kind)
		}
	}
	if KindOf(errors.New("boom")) != KindUnknown {
		t.Fatal("non-drive error should be unknown")
	}
}

func TestClassifyMessageExplicitOnly(t *testing.T) {
	cases := []struct {
		msg  string
		kind Kind
		ok   bool
	}{
		{"分享已失效", KindInvalid, true},
		{"提取码错误", KindInvalid, true},
		{"登录已失效，请重新登录", KindAuth, true},
		{"请求过于频繁", KindThrottle, true},
		{"请完成安全验证", KindManual, true},
		// Unknown wording must NOT be judged invalid.
		{"分享读取失败：未知错误", KindUnknown, false},
		{"目录操作失败", KindUnknown, false},
		{"server busy", KindUnknown, false},
		{"", KindUnknown, false},
	}
	for _, tc := range cases {
		kind, ok := classifyMessage(tc.msg)
		if kind != tc.kind || ok != tc.ok {
			t.Fatalf("classifyMessage(%q) = %s,%v want %s,%v", tc.msg, kind, ok, tc.kind, tc.ok)
		}
	}
	if classifyHTTP(429, "") != KindThrottle || classifyHTTP(401, "") != KindAuth ||
		classifyHTTP(403, "") != KindNetwork || classifyHTTP(500, "") != KindNetwork ||
		classifyHTTP(404, "") != KindInvalid {
		t.Fatal("classifyHTTP mismatch")
	}
}

func TestSerialGateSpacing(t *testing.T) {
	gate := newSerialGate(80*time.Millisecond, 10*time.Millisecond)
	ctx := context.Background()
	start := time.Now()
	if err := gate.acquire(ctx, PriorityBatch); err != nil {
		t.Fatal(err)
	}
	gate.release()
	if err := gate.acquire(ctx, PriorityBatch); err != nil {
		t.Fatal(err)
	}
	gate.release()
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("batch spacing not enforced: %v", elapsed)
	}
	// Playback spacing is shorter.
	start = time.Now()
	if err := gate.acquire(ctx, PriorityPlayback); err != nil {
		t.Fatal(err)
	}
	gate.release()
	if elapsed := time.Since(start); elapsed >= 80*time.Millisecond {
		t.Fatalf("playback spacing should be < batch: %v", elapsed)
	}
}

func TestSerialGatePlaybackJumpsQueue(t *testing.T) {
	gate := newSerialGate(0, 0)
	ctx := context.Background()
	if err := gate.acquire(ctx, PriorityBatch); err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 2)
	go func() {
		_ = gate.acquire(ctx, PriorityBatch)
		order <- "batch"
		gate.release()
	}()
	time.Sleep(30 * time.Millisecond) // batch enqueued first
	go func() {
		_ = gate.acquire(ctx, PriorityPlayback)
		order <- "playback"
		gate.release()
	}()
	time.Sleep(30 * time.Millisecond)
	gate.release()
	first := <-order
	second := <-order
	if first != "playback" || second != "batch" {
		t.Fatalf("order = %s,%s want playback,batch", first, second)
	}
}

func TestSerialGateContextCancel(t *testing.T) {
	gate := newSerialGate(0, 0)
	if err := gate.acquire(context.Background(), PriorityBatch); err != nil {
		t.Fatal(err)
	}
	defer gate.release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := gate.acquire(ctx, PriorityBatch); err == nil {
		t.Fatal("expected context error")
	}
}

func TestP115DefaultThrottle(t *testing.T) {
	c := NewP115(P115Config{Cookie: "UID=1_x"})
	if c.gate.batchInterval != 800*time.Millisecond {
		t.Fatalf("115 default batch interval = %v want 800ms", c.gate.batchInterval)
	}
	c2 := NewP115(P115Config{Cookie: "UID=1_x", Config: Config{MinInterval: 2 * time.Second}})
	if c2.gate.batchInterval != 2*time.Second {
		t.Fatal("115 interval not configurable")
	}
}
