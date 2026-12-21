package drives

// P1-2 regression: Guangya rotation persistence guard.

import (
	"context"
	"sync"
	"testing"
)

type fakeSecretStore struct {
	mu sync.Mutex
	kv map[string]string
}

func (f *fakeSecretStore) Get(_ context.Context, key, def string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.kv[key]; ok {
		return v, nil
	}
	return def, nil
}

func (f *fakeSecretStore) SetSecret(_ context.Context, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kv[key] = value
	return nil
}

func TestPersistGuangyaTokens(t *testing.T) {
	store := &fakeSecretStore{kv: map[string]string{
		KeyGuangyaAccessToken: "a0", KeyGuangyaRefreshToken: "r0",
	}}
	onTokens := PersistGuangyaTokens(store, "r0")
	if onTokens == nil {
		t.Fatal("nil callback")
	}
	// Rotation persists, and the same client's next rotation
	// (expecting the new token) persists too.
	onTokens("a1", "r1", 3600)
	onTokens("a2", "r2", 3600)
	if store.kv[KeyGuangyaAccessToken] != "a2" ||
		store.kv[KeyGuangyaRefreshToken] != "r2" {
		t.Fatalf("stored = %v", store.kv)
	}
	// A stale client built from r0 must not overwrite r2
	// (re-login / newer rotation wins).
	stale := PersistGuangyaTokens(store, "r0")
	stale("aX", "rX", 3600)
	if store.kv[KeyGuangyaRefreshToken] != "r2" ||
		store.kv[KeyGuangyaAccessToken] != "a2" {
		t.Fatalf("stale client overwrote: %v", store.kv)
	}
	// Session-fallback client (nothing stored under the
	// refresh key) still persists its rotation.
	store2 := &fakeSecretStore{kv: map[string]string{}}
	PersistGuangyaTokens(store2, "rS")("aS", "rS2", 3600)
	if store2.kv[KeyGuangyaRefreshToken] != "rS2" {
		t.Fatalf("session fallback stored = %v", store2.kv)
	}
	// Nil / typed-nil store: no callback, no panic.
	if PersistGuangyaTokens(nil, "r") != nil {
		t.Fatal("nil store must yield nil callback")
	}
	var typedNil *fakeSecretStore
	if PersistGuangyaTokens(typedNil, "r") != nil {
		t.Fatal("typed-nil store must yield nil callback")
	}
}
