// Package loginlimit is the shared failed-login limiter for the
// web login and the Emby AuthenticateByName endpoint. One instance
// per process must serve both surfaces (wired in main): separate
// counters would let a guesser alternate endpoints and double the
// budget, and a lock earned on one surface must hold on the other.
//
// Policy (the long-standing web口径, unchanged): 10 failures per
// username+IP inside a rolling 15-minute window lock further
// attempts for that pair until failures age out. Success clears
// the pair, so a client retrying with the correct password after
// a token expiry is never punished for earlier successes; only
// consecutive-ish failures count. The key is username+IP (not IP
// alone) so one household member's typos do not lock out another
// account behind the same NAT, and not username alone so an
// attacker cannot lock the owner out from elsewhere.
package loginlimit

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	MaxFails   = 10
	LockWindow = 15 * time.Minute
	// maxKeys bounds the map: keys are username+IP, both
	// attacker-controlled, so distinct-key floods must not grow
	// it without limit. At the cap, expired entries sweep first;
	// still full => new keys are not tracked (existing locked
	// keys keep their lock; bcrypt cost still throttles guesses).
	maxKeys = 4096
)

// Limiter tracks recent login failures. Safe for concurrent use.
type Limiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	now      func() time.Time
}

// New builds an empty limiter.
func New() *Limiter {
	return &Limiter{failures: map[string][]time.Time{}, now: time.Now}
}

// Key builds the limiter key for a login attempt. Username is
// case-folded and trimmed (account lookup trims; case variants of
// the same name must share one budget). IP is the direct peer
// only: forwarded headers are never trusted here, spoofing them
// would bypass the limiter entirely (direct-port deployment).
func Key(username string, r *http.Request) string {
	return strings.ToLower(strings.TrimSpace(username)) + "|" + ClientIP(r)
}

// ClientIP returns the direct peer IP of r.
func ClientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.Trim(r.RemoteAddr, "[]")
}

// Locked reports whether key has exhausted its failure budget.
// retryAfter is how long until the oldest counted failure ages
// out (0 when not locked), for the Retry-After header.
func (l *Limiter) Locked(key string) (locked bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.pruneLocked(key)
	if len(kept) < MaxFails {
		return false, 0
	}
	return true, kept[0].Add(LockWindow).Sub(l.now())
}

// RecordFailure counts one failed attempt for key.
func (l *Limiter) RecordFailure(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.failures[key]; !ok && len(l.failures) >= maxKeys {
		l.sweepLocked()
		if len(l.failures) >= maxKeys {
			return
		}
	}
	kept := append(l.pruneLocked(key), l.now())
	if len(kept) > MaxFails {
		kept = kept[len(kept)-MaxFails:]
	}
	l.failures[key] = kept
}

// Clear drops key's failures (successful login).
func (l *Limiter) Clear(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, key)
}

func (l *Limiter) sweepLocked() {
	cutoff := l.now().Add(-LockWindow)
	for key, ts := range l.failures {
		live := false
		for _, t := range ts {
			if t.After(cutoff) {
				live = true
				break
			}
		}
		if !live {
			delete(l.failures, key)
		}
	}
}

func (l *Limiter) pruneLocked(key string) []time.Time {
	cutoff := l.now().Add(-LockWindow)
	kept := l.failures[key][:0]
	for _, t := range l.failures[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		// Do not leave an empty slice keyed forever: one entry
		// per username+ip ever seen was the unbounded growth.
		delete(l.failures, key)
		return nil
	}
	l.failures[key] = kept
	return kept
}
