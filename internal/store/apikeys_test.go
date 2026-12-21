package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/store"
)

func TestAPIKeyLifecycle(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin1", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	k, token, err := st.CreateAPIKey(ctx, u.ID, "MoviePilot")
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

// Scope/expiry (schema v33): legacy CreateAPIKey is full +
// never-expires; scoped keys resolve with their scope on the
// user snapshot; expired keys do not resolve at all; session
// snapshots never carry a scope.
func TestAPIKeyScopeAndExpiry(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin3", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	legacy, legacyTok, err := st.CreateAPIKey(ctx, u.ID, "legacy")
	if err != nil || legacy.Scope != store.APIKeyScopeFull || legacy.ExpiresAt != nil {
		t.Fatalf("legacy key: %v %+v", err, legacy)
	}
	got, err := st.TokenUser(ctx, legacyTok)
	if err != nil || got.APIKeyScope != store.APIKeyScopeFull {
		t.Fatalf("legacy resolve: %v %+v", err, got)
	}

	expires := time.Now().Add(30 * 24 * time.Hour).UTC()
	readKey, readTok, err := st.CreateAPIKeyScoped(ctx, u.ID, "reader",
		store.APIKeyScopeRead, &expires)
	if err != nil || readKey.Scope != store.APIKeyScopeRead || readKey.ExpiresAt == nil {
		t.Fatalf("read key: %v %+v", err, readKey)
	}
	got, err = st.TokenUser(ctx, readTok)
	if err != nil || got.APIKeyScope != store.APIKeyScopeRead {
		t.Fatalf("read resolve: %v %+v", err, got)
	}
	// Cached snapshot keeps the scope.
	got, err = st.TokenUser(ctx, readTok)
	if err != nil || got.APIKeyScope != store.APIKeyScopeRead {
		t.Fatalf("read resolve cached: %v %+v", err, got)
	}

	past := time.Now().Add(-time.Hour).UTC()
	_, expiredTok, err := st.CreateAPIKeyScoped(ctx, u.ID, "expired",
		store.APIKeyScopeFull, &past)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TokenUser(ctx, expiredTok); err != store.ErrNotFound {
		t.Fatalf("expired key resolve err = %v, want ErrNotFound", err)
	}
	if _, err := st.APIKeyUser(ctx, expiredTok); err != store.ErrNotFound {
		t.Fatalf("expired APIKeyUser err = %v, want ErrNotFound", err)
	}

	if _, _, err := st.CreateAPIKeyScoped(ctx, u.ID, "bad", "write", nil); err == nil {
		t.Fatal("invalid scope accepted")
	}

	keys, err := st.ListAPIKeys(ctx)
	if err != nil || len(keys) != 3 {
		t.Fatalf("list: %v %+v", err, keys)
	}
	byApp := map[string]store.APIKey{}
	for _, k := range keys {
		byApp[k.AppName] = k
	}
	if byApp["legacy"].Scope != "full" || byApp["legacy"].ExpiresAt != nil ||
		byApp["reader"].Scope != "read" || byApp["reader"].ExpiresAt == nil ||
		byApp["expired"].ExpiresAt == nil {
		t.Fatalf("list scope/expiry: %+v", byApp)
	}

	sess, err := st.CreateSession(ctx, u.ID, time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	got, err = st.TokenUser(ctx, sess)
	if err != nil || got.APIKeyScope != "" {
		t.Fatalf("session scope: %v %+v", err, got)
	}
}
