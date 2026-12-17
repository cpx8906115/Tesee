package store_test

import (
	"context"
	"testing"

	"github.com/cpx8906115/Tesee/internal/store"
)

func TestAPIKeyLifecycle(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin1", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	k, token, err := st.CreateAPIKey(ctx, u.ID, "external-tool")
	if err != nil || len(token) != 32 {
		t.Fatalf("create: %v token len %d", err, len(token))
	}
	got, err := st.APIKeyUser(ctx, token)
	if err != nil || got.ID != u.ID {
		t.Fatalf("resolve: %v %+v", err, got)
	}
	if _, err := st.APIKeyUser(ctx, "deadbeef"); err != store.ErrNotFound {
		t.Fatalf("bad token err = %v", err)
	}
	keys, err := st.ListAPIKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0].LastUsedAt == nil {
		t.Fatalf("list: %v %+v", err, keys)
	}
	// Delete by raw token (Emby path shape), then by id is a no-op.
	ok, err := st.DeleteAPIKey(ctx, token)
	if err != nil || !ok {
		t.Fatalf("delete by token: %v %v", ok, err)
	}
	if _, err := st.APIKeyUser(ctx, token); err != store.ErrNotFound {
		t.Fatalf("revoked token err = %v", err)
	}
	_ = k
}

// TokenUser resolves session tokens and API keys through one
// path; SessionUser must not accept API keys; deleted keys and
// logged-out sessions stop resolving immediately (cache
// invalidation), and snapshots never carry the password hash.
func TestTokenUserUnified(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin2", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, u.ID, 3600_000_000_000, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, apiTok, err := st.CreateAPIKey(ctx, u.ID, "app")
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{sess, apiTok} {
		got, err := st.TokenUser(ctx, tok)
		if err != nil || got.ID != u.ID || got.PasswordHash != "" {
			t.Fatalf("TokenUser: %v %+v", err, got)
		}
		// Second call is a cache hit; same result.
		got, err = st.TokenUser(ctx, tok)
		if err != nil || got.ID != u.ID {
			t.Fatalf("TokenUser cached: %v %+v", err, got)
		}
	}
	if _, err := st.SessionUser(ctx, apiTok); err != store.ErrNotFound {
		t.Fatalf("SessionUser accepted API key: %v", err)
	}
	if err := st.DeleteSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TokenUser(ctx, sess); err != store.ErrNotFound {
		t.Fatalf("logged-out session still resolves: %v", err)
	}
	if ok, err := st.DeleteAPIKey(ctx, apiTok); err != nil || !ok {
		t.Fatalf("delete api key: %v %v", ok, err)
	}
	if _, err := st.TokenUser(ctx, apiTok); err != store.ErrNotFound {
		t.Fatalf("deleted API key still resolves (cache): %v", err)
	}
}
