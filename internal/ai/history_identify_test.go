package ai_test

// C5 (优化 C 组): chat history persistence + Identify verdict
// path (previously 0% in-package).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/ai"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestHistoryLoadAndClear(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	pool := st.Pool()
	var uid, other int64
	if err := pool.QueryRow(ctx, `
INSERT INTO users(username,password_hash) VALUES('a','x') RETURNING id`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
INSERT INTO users(username,password_hash) VALUES('b','x') RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	// 120 turns for uid (load cap is 100), 1 for other.
	for i := 0; i < 120; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO ai_chat_history(user_id, role, content) VALUES($1,$2,$3)`,
			uid, role, fmt.Sprintf("m%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO ai_chat_history(user_id, role, content) VALUES($1,'user','other')`,
		other); err != nil {
		t.Fatal(err)
	}
	svc := ai.New(st, settings, ai.Options{})
	hist, err := svc.History(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 100 {
		t.Fatalf("History len = %d, want load cap 100", len(hist))
	}
	// Oldest first within the latest window: m20..m119.
	if hist[0].Content != "m20" || hist[99].Content != "m119" {
		t.Fatalf("History window = %s..%s, want m20..m119",
			hist[0].Content, hist[99].Content)
	}
	// Per-user isolation + clear.
	if err := svc.ClearHistory(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if hist, err = svc.History(ctx, uid); err != nil || len(hist) != 0 {
		t.Fatalf("after clear: len=%d err=%v", len(hist), err)
	}
	if hist, err = svc.History(ctx, other); err != nil || len(hist) != 1 {
		t.Fatalf("other user history touched: len=%d err=%v", len(hist), err)
	}
}

func TestIdentifyVerdict(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	ident := ai.NewIdentifier(settings)
	req := ai.IdentifyRequest{
		Filename: "Stalker.1979.1080p.mkv", ParsedTitle: "Stalker", Year: 1979,
		Candidates: []ai.IdentifyCandidate{
			{ID: 1398, Title: "潜行者", Year: 1979, MediaType: "movie"},
		},
	}
	// Not configured yet.
	if _, err := ident.Identify(ctx, req); err == nil {
		t.Fatal("Identify without config succeeded")
	}
	upstream := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{
					"role":    "assistant",
					"content": `{"tmdb_id":1398,"media_type":"movie","confidence":0.92,"search_titles":[],"reason":"年份类型吻合"}`,
				}}},
			})
		}))
	defer upstream.Close()
	if err := settings.Set(ctx, ai.KeyBaseURL, upstream.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, ai.KeyModel, "test-model"); err != nil {
		t.Fatal(err)
	}
	res, err := ident.Identify(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.TMDBID != 1398 || res.MediaType != "movie" || res.Confidence < 0.9 {
		t.Fatalf("Identify = %+v", res)
	}
}
