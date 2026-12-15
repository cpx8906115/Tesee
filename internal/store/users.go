package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpx8906115/teseecore/auth"
)

// User is one account (teseecore/auth type; alias keeps
// identity across the auth/store boundary).
type User = auth.User

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = auth.ErrNotFound

// CountUsers reports how many accounts exist (0 => first-run setup).
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&n)
	return n, err
}

// CreateUser inserts an admin account with a pre-hashed password
// (first-run setup).
func (s *Store) CreateUser(ctx context.Context, username, passwordHash string) (*User, error) {
	return s.CreateUserWithRole(ctx, username, passwordHash, true)
}

// CreateUserWithRole inserts an account with an explicit role
// (SSO first-jump provisioning).
func (s *Store) CreateUserWithRole(ctx context.Context, username, passwordHash string, isAdmin bool) (*User, error) {
	u := &User{Username: username, PasswordHash: passwordHash, IsAdmin: isAdmin}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users(username, password_hash, is_admin) VALUES($1, $2, $3)
		 RETURNING id`,
		username, passwordHash, isAdmin).Scan(&u.ID)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// UserByName looks up an account by username.
func (s *Store) UserByName(ctx context.Context, username string) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx,
		"SELECT id, username, password_hash, is_admin FROM users WHERE username=$1", username))
}

// UserByID looks up an account by id.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx,
		"SELECT id, username, password_hash, is_admin FROM users WHERE id=$1", id))
}

func (s *Store) scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// --- session cache ---------------------------------------------------
//
// Every authenticated request (admin API + every Emby call from
// SenPlayer/Infuse) resolved its session with a JOIN query. The
// cache keeps that to one query per session per TTL window.
//
// Safety properties:
//   - Keys are SHA-256 token hashes (the same value stored in
//     the sessions table); raw tokens are never retained.
//   - Values are user snapshots with PasswordHash stripped: no
//     password material, plaintext or hashed, lives in the cache.
//     Callers needing the hash (credential change) re-fetch the
//     user row by id. SessionUser therefore returns an empty
//     PasswordHash on both cache hit and miss.
//   - TTL is short (5s) and never extends past the session's
//     own expiry, so a session still dies on schedule and an
//     out-of-process revocation (peer app, manual DB edit) is
//     honoured within 5s. 5s still absorbs Emby client request
//     bursts; the indexed lookup once per session per 5s is
//     negligible next to the media queries it guards.
//   - Logout, kick-other-sessions, delete-all-sessions and
//     credential changes invalidate synchronously in-process
//     (single-container deployment: no cross-process staleness
//     beyond the TTL if a second instance ever shares the DB).
//   - Misses are negative-cached for the same 5s window: an
//     invalid-token flood (stale client retrying, scanner)
//     otherwise costs one DB query per request. Tokens are
//     256-bit random and never reused, and CreateSession clears
//     any negative entry for its hash, so a just-minted token
//     is never judged by a stale negative entry.
//   - The map is size-capped; a flood of distinct valid sessions
//     evicts expired entries, then resets rather than growing
//     without bound.

const (
	sessionCacheTTL = 5 * time.Second
	sessionCacheMax = 1024
)

type sessionCacheEntry struct {
	user       User // PasswordHash always empty
	negative   bool // token judged invalid; user is zero
	validUntil time.Time
}

func (s *Store) sessionCacheGet(hash string) (*User, bool) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	e, ok := s.sessCache[hash]
	if !ok || e.negative {
		if ok && !time.Now().Before(e.validUntil) {
			delete(s.sessCache, hash)
		}
		return nil, false
	}
	if !time.Now().Before(e.validUntil) {
		delete(s.sessCache, hash)
		return nil, false
	}
	u := e.user // copy: callers must not mutate the cached snapshot
	return &u, true
}

func (s *Store) sessionCachePut(hash string, u *User, sessionExpires time.Time) {
	validUntil := time.Now().Add(sessionCacheTTL)
	if sessionExpires.Before(validUntil) {
		validUntil = sessionExpires
	}
	if !time.Now().Before(validUntil) {
		return
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if s.sessCache == nil {
		s.sessCache = map[string]sessionCacheEntry{}
	}
	if len(s.sessCache) >= sessionCacheMax {
		now := time.Now()
		for k, e := range s.sessCache {
			if !now.Before(e.validUntil) {
				delete(s.sessCache, k)
			}
		}
		if len(s.sessCache) >= sessionCacheMax {
			s.sessCache = map[string]sessionCacheEntry{}
		}
	}
	snap := *u
	snap.PasswordHash = ""
	s.sessCache[hash] = sessionCacheEntry{user: snap, validUntil: validUntil}
}

// sessionNegativeGet reports a live negative entry for hash.
func (s *Store) sessionNegativeGet(hash string) bool {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	e, ok := s.sessCache[hash]
	if !ok || !e.negative {
		return false
	}
	if !time.Now().Before(e.validUntil) {
		delete(s.sessCache, hash)
		return false
	}
	return true
}

func (s *Store) sessionNegativePut(hash string) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if s.sessCache == nil {
		s.sessCache = map[string]sessionCacheEntry{}
	}
	if len(s.sessCache) >= sessionCacheMax {
		now := time.Now()
		for k, e := range s.sessCache {
			if !now.Before(e.validUntil) {
				delete(s.sessCache, k)
			}
		}
		if len(s.sessCache) >= sessionCacheMax {
			// Never evict live positive entries for negatives:
			// skip caching this miss instead.
			return
		}
	}
	s.sessCache[hash] = sessionCacheEntry{
		negative: true, validUntil: time.Now().Add(sessionCacheTTL),
	}
}

// invalidateSession drops one cached session by token hash.
func (s *Store) invalidateSession(hash string) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	delete(s.sessCache, hash)
}

// invalidateUserSessions drops every cached session of a user,
// optionally sparing one token hash (credential change keeps the
// current session; it re-fetches fresh user data next request
// because the username may have changed, so callers pass "" to
// drop it too — see UpdateUserCredentials).
func (s *Store) invalidateUserSessions(userID int64, keepHash string) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for hash, e := range s.sessCache {
		if e.user.ID == userID && hash != keepHash {
			delete(s.sessCache, hash)
		}
	}
}

// CreateSession mints a session token. Only its SHA-256 hash is stored,
// so a database leak does not leak usable sessions.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration, userAgent string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	expires := time.Now().Add(ttl).UTC()
	_, err := s.pool.Exec(ctx,
		"INSERT INTO sessions(token_hash, user_id, expires_at, user_agent) VALUES($1, $2, $3, $4)",
		hashToken(token), userID, expires, userAgent)
	if err != nil {
		return "", err
	}
	s.invalidateSession(hashToken(token))
	return token, nil
}

// SessionUser resolves a session token to its user, enforcing expiry
// in the database (single clock source) on a cache miss. The
// returned User never carries PasswordHash (see session cache
// notes); use UserByID/UserByName when the hash is needed.
func (s *Store) SessionUser(ctx context.Context, token string) (*User, error) {
	hash := hashToken(token)
	if u, ok := s.sessionCacheGet(hash); ok {
		return u, nil
	}
	if s.sessionNegativeGet(hash) {
		return nil, ErrNotFound
	}
	var u User
	var expires time.Time
	err := s.pool.QueryRow(ctx, `
SELECT u.id, u.username, u.is_admin, s.expires_at
FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.token_hash = $1 AND s.expires_at > now()`, hash).
		Scan(&u.ID, &u.Username, &u.IsAdmin, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		s.sessionNegativePut(hash)
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.sessionCachePut(hash, &u, expires)
	return &u, nil
}

// DeleteSession revokes one session (logout) and drops it from
// the cache immediately.
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	hash := hashToken(token)
	_, err := s.pool.Exec(ctx,
		"DELETE FROM sessions WHERE token_hash=$1", hash)
	if err == nil {
		s.invalidateSession(hash)
	}
	return err
}

// DeleteUserSessions revokes all sessions of a user (password
// change) and drops them from the cache immediately.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64) error {
	_, err := s.pool.Exec(ctx,
		"DELETE FROM sessions WHERE user_id=$1", userID)
	if err == nil {
		s.invalidateUserSessions(userID, "")
	}
	return err
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// UpdateUserCredentials changes username and/or password hash.
// All cached sessions of the user are dropped (including the
// current one, whose snapshot may carry the old username); the
// next request re-resolves from the database. Other sessions are
// revoked separately via DeleteOtherSessions.
func (s *Store) UpdateUserCredentials(ctx context.Context, userID int64, username, passwordHash string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE users SET username=$2, password_hash=$3 WHERE id=$1",
		userID, username, passwordHash)
	if err == nil {
		s.invalidateUserSessions(userID, "")
	}
	return err
}

// DeleteOtherSessions revokes every session of a user except the
// current one (credential change kicks other devices, Tesee parity)
// and drops the kicked sessions from the cache immediately.
func (s *Store) DeleteOtherSessions(ctx context.Context, userID int64, keepToken string) error {
	keepHash := hashToken(keepToken)
	_, err := s.pool.Exec(ctx,
		"DELETE FROM sessions WHERE user_id=$1 AND token_hash<>$2",
		userID, keepHash)
	if err == nil {
		s.invalidateUserSessions(userID, keepHash)
	}
	return err
}
