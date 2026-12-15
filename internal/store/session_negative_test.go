package store

import (
	"testing"
	"time"
)

// Negative entries: scoped, expiring, never evicting positives.
func TestSessionNegativeCache(t *testing.T) {
	s := &Store{sessCache: map[string]sessionCacheEntry{}}
	s.sessionNegativePut("h1")
	if !s.sessionNegativeGet("h1") {
		t.Fatal("negative entry not found")
	}
	// Expired negative is dropped.
	s.sessMu.Lock()
	e := s.sessCache["h1"]
	e.validUntil = time.Now().Add(-time.Second)
	s.sessCache["h1"] = e
	s.sessMu.Unlock()
	if s.sessionNegativeGet("h1") {
		t.Fatal("expired negative still hits")
	}
	if _, ok := s.sessCache["h1"]; ok {
		t.Fatal("expired negative not dropped")
	}
}
