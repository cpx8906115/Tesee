package ai_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/ai"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

// fakeUpstream scripts model responses: first call asks for a read
// tool and a write proposal, second call answers with text. It also
// verifies the Authorization header and tool whitelist shape.
func fakeUpstream(t *testing.T, subID int64) *httptest.Server {
	t.Helper()
	calls := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q", got)
		}
		var req struct {
			Model string `json:"model"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.Model != "test-model" {
			t.Errorf("model = %q", req.Model)
		}
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls%2 == 1 {
			names := map[string]bool{}
			for _, tool := range req.Tools {
				names[tool.Function.Name] = true
			}
			for _, want := range []string{"library_stats", "search_library",
				"subscription_status", "propose_subscription_status"} {
				if !names[want] {
					t.Errorf("tool %s not advertised", want)
				}
			}
			if names["run_sql"] || names["get_settings"] {
				t.Error("dangerous tool advertised")
			}
			json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{"id": "c1", "type": "function", "function": map[string]any{
							"name": "library_stats", "arguments": `{}`}},
						map[string]any{"id": "c2", "type": "function", "function": map[string]any{
							"name":      "propose_subscription_status",
							"arguments": `{"id":` + itoa(subID) + `,"status":"paused"}`}},
						map[string]any{"id": "c3", "type": "function", "function": map[string]any{
							"name": "run_sql", "arguments": `{"sql":"DROP TABLE items"}`}},
					},
				}}},
			})
			return
		}
		// Tool results must be present, including the whitelist refusal.
		var toolText strings.Builder
		for _, m := range req.Messages {
			if m.Role == "tool" {
				toolText.WriteString(m.Content)
			}
		}
		if !strings.Contains(toolText.String(), "items_by_type") {
			t.Errorf("library_stats result missing: %s", toolText.String())
		}
		if !strings.Contains(toolText.String(), "not in the whitelist") {
			t.Errorf("whitelist refusal missing: %s", toolText.String())
		}
		if !strings.Contains(toolText.String(), "confirm_card_created") {
			t.Errorf("confirm card result missing: %s", toolText.String())
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{
				"role": "assistant", "content": "库里有内容，暂停订阅待你确认。",
			}}},
		})
	}))
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestChatToolsAndConfirmCard(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	pool := st.Pool()
	if _, err := pool.Exec(ctx, `INSERT INTO libraries(name,type) VALUES('电影','movies')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items(library_id,type,name,year) VALUES(1,'movie','Film',2020)`); err != nil {
		t.Fatal(err)
	}
	var subID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO subscriptions(title,status) VALUES('Show','following') RETURNING id`).Scan(&subID); err != nil {
		t.Fatal(err)
	}

	svc := ai.New(st, settings, ai.Options{})
	// Not configured yet.
	if _, err := svc.Chat(ctx, []ai.Message{{Role: "user", Content: "hi"}}); err == nil {
		t.Fatal("chat without config succeeded")
	}

	upstream := fakeUpstream(t, subID)
	defer upstream.Close()
	if err := settings.Set(ctx, ai.KeyBaseURL, upstream.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, ai.KeyModel, "test-model"); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, ai.KeyAPIKey, "test-key"); err != nil {
		t.Fatal(err)
	}
	status, err := svc.Status(ctx)
	if err != nil || !status.Configured || !status.HasKey {
		t.Fatalf("status = %+v err=%v", status, err)
	}

	reply, err := svc.Chat(ctx, []ai.Message{{Role: "user", Content: "库里有什么？把 Show 暂停"}})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Content == "" || len(reply.Cards) != 1 {
		t.Fatalf("reply = %+v", reply)
	}
	if !strings.Contains(reply.Cards[0].Summary, "Show") {
		t.Fatalf("card summary = %q", reply.Cards[0].Summary)
	}
	// The write must NOT have executed during chat.
	var subStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM subscriptions WHERE id=$1`, subID).
		Scan(&subStatus); err != nil {
		t.Fatal(err)
	}
	if subStatus != "following" {
		t.Fatalf("subscription executed without confirm: %q", subStatus)
	}
	// Confirm executes exactly once.
	if _, err := svc.Confirm(ctx, reply.Cards[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM subscriptions WHERE id=$1`, subID).
		Scan(&subStatus); err != nil {
		t.Fatal(err)
	}
	if subStatus != "paused" {
		t.Fatalf("subscription after confirm = %q", subStatus)
	}
	if _, err := svc.Confirm(ctx, reply.Cards[0].ID); err == nil {
		t.Fatal("confirm replay succeeded")
	}
}

func TestMarkPlayedCardNeedsUser(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	pool := st.Pool()
	if _, err := pool.Exec(ctx, `INSERT INTO libraries(name,type) VALUES('电影','movies')`); err != nil {
		t.Fatal(err)
	}
	var itemID, userID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO items(library_id,type,name) VALUES(1,'movie','Film') RETURNING id`).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
INSERT INTO users(username,password_hash) VALUES('admin','x') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	// Upstream that only proposes mark-played, then answers.
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls%2 == 1 {
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{
				map[string]any{"message": map[string]any{"role": "assistant",
					"tool_calls": []any{map[string]any{"id": "c1", "type": "function",
						"function": map[string]any{"name": "propose_mark_played",
							"arguments": `{"item_id":` + itoa(itemID) + `,"played":true}`}}}}}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{
			map[string]any{"message": map[string]any{"role": "assistant", "content": "待确认"}}}})
	}))
	defer upstream.Close()
	_ = settings.Set(ctx, ai.KeyBaseURL, upstream.URL+"/v1")
	_ = settings.Set(ctx, ai.KeyModel, "m")
	svc := ai.New(st, settings, ai.Options{})
	reply, err := svc.Chat(ctx, []ai.Message{{Role: "user", Content: "标记已看"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Cards) != 1 {
		t.Fatalf("cards = %+v", reply.Cards)
	}
	// Without an authenticated user in context, confirm refuses.
	// (Card is consumed; propose a second one for the happy path.)
	if _, err := svc.Confirm(ctx, reply.Cards[0].ID); err == nil {
		t.Fatal("confirm without user succeeded")
	}
	reply, err = svc.Chat(ctx, []ai.Message{{Role: "user", Content: "标记已看"}})
	if err != nil {
		t.Fatal(err)
	}
	// Happy path through the real HTTP surface with a session cookie.
	authSvc := auth.New(st, false)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", authSvc.HandleLogin)
	svc.RegisterAdmin(mux, authSvc.RequireAuth)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	// Give the seeded user a real password hash via setup-free path:
	// create a second user through the store with a bcrypt hash.
	hash, err := auth.HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, "admin2", hash); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Post(srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"admin2","password":"correct horse","remember":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	resp, err = client.Post(srv.URL+"/api/ai/confirm", "application/json",
		strings.NewReader(`{"id":"`+reply.Cards[0].ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("confirm via HTTP: %d", resp.StatusCode)
	}
	var played bool
	if err := pool.QueryRow(ctx,
		`SELECT played FROM play_states WHERE item_id=$1`, itemID).Scan(&played); err != nil {
		t.Fatal(err)
	}
	if !played {
		t.Fatal("play state not marked played")
	}
	_ = userID
}
