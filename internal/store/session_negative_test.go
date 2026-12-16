package store

import (
	"testing"
	"time"
)

// Negative entries: scoped, expiring, never evicting positives.
func TestSessionNegativeCache(t *testing.T) {
	s := &Store{sessCache: map[string]sessionCacheEntry{}}
	s.sessionNegativePut("h1", "session")
	if !s.sessionNegativeGet("h1", "session") {
		t.Fatal("negative entry not found")
	}
	// Expired negative is dropped.
	s.sessMu.Lock()
	e := s.sessCache["h1"]
	e.validUntil = time.Now().Add(-time.Second)
	s.sessCache["h1"] = e
	s.sessMu.Unlock()
	if s.sessionNegativeGet("h1", "session") {
		t.Fatal("expired negative still hits")
	}
	if _, ok := s.sessCache["h1"]; ok {
		t.Fatal("expired negative not dropped")
	}
}

// A session-scoped negative must not poison API-key lookups.
func TestSessionNegativeScoped(t *testing.T) {
	s := &Store{sessCache: map[string]sessionCacheEntry{}}
	s.sessionNegativePut("h2", "session")
	if s.sessionNegativeGet("h2", "api") || s.sessionNegativeGet("h2", "") {
		t.Fatal("session negative leaked to other scopes")
	}
	s.sessionNegativePut("h3", "")
	if !s.sessionNegativeGet("h3", "session") || !s.sessionNegativeGet("h3", "api") {
		t.Fatal("both-kinds negative must cover every scope")
	}
}
