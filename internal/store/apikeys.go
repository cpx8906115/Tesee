package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// APIKey is a long-lived third-party credential (Emby "API key").
// Only the SHA-256 hash is stored; the raw token is shown once at
// creation. It acts as its creating user.
// API key scopes (schema v33): read = safe methods only
// (GET/HEAD/OPTIONS), full = unrestricted like a session.
const (
	APIKeyScopeRead = "read"
	APIKeyScopeFull = "full"
)

type APIKey struct {
	ID         int64
	AppName    string
	UserID     int64
	CreatedAt  time.Time
	LastUsedAt *time.Time
	Scope      string
	// ExpiresAt nil = never expires (all pre-v33 keys).
	ExpiresAt *time.Time
}

// CreateAPIKey mints a full-scope, never-expiring key — the
// Emby /Auth/Keys behaviour, unchanged.
func (s *Store) CreateAPIKey(ctx context.Context, userID int64, appName string) (*APIKey, string, error) {
	return s.CreateAPIKeyScoped(ctx, userID, appName, APIKeyScopeFull, nil)
}

// CreateAPIKeyScoped mints a key with an explicit scope and
// optional expiry (nil = never). The 8220 account-admin surface
// uses it; scope must be "read" or "full".
func (s *Store) CreateAPIKeyScoped(ctx context.Context, userID int64, appName, scope string, expiresAt *time.Time) (*APIKey, string, error) {
	if scope != APIKeyScopeRead && scope != APIKeyScopeFull {
		return nil, "", fmt.Errorf("invalid api key scope %q", scope)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	token := hex.EncodeToString(raw)
	k := &APIKey{AppName: appName, UserID: userID, Scope: scope, ExpiresAt: expiresAt}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO api_keys(app_name, token_hash, user_id, scope, expires_at)
		 VALUES($1,$2,$3,$4,$5)
		 RETURNING id, created_at`, appName, hashToken(token), userID, scope, expiresAt).Scan(&k.ID, &k.CreatedAt)
	if err != nil {
		return nil, "", err
	}
	s.invalidateSession(hashToken(token))
	return k, token, nil
}

func (s *Store) ListAPIKeys(ctx context.Context) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, app_name, user_id, created_at, last_used_at, scope, expires_at FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.AppName, &k.UserID, &k.CreatedAt, &k.LastUsedAt, &k.Scope, &k.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteAPIKey removes by numeric id or by raw token (Emby deletes
// by token value in the path).
func (s *Store) DeleteAPIKey(ctx context.Context, idOrToken string) (bool, error) {
	ct, err := s.pool.Exec(ctx,
		`DELETE FROM api_keys WHERE id::text=$1 OR token_hash=$2`, idOrToken, hashToken(idOrToken))
	if err != nil {
		return false, err
	}
	if ct.RowsAffected() > 0 {
		// The deleted key may be cached under its token hash;
		// by-id deletes do not reveal the hash, so drop the
		// whole (small, 30s TTL) token cache.
		s.invalidateSession(hashToken(idOrToken))
		s.sessMu.Lock()
		s.sessCache = map[string]sessionCacheEntry{}
		s.sessMu.Unlock()
	}
	return ct.RowsAffected() > 0, nil
}

// APIKeyUser resolves an API key to its creating user.
func (s *Store) APIKeyUser(ctx context.Context, token string) (*User, error) {
	return s.tokenUser(ctx, token, true, false)
}

// TokenUser resolves either a session token or an API key to its
// user in one cache probe + at most one query. Emby auth used to
// chain SessionUser then APIKeyUser, so every API-key request
// paid a guaranteed-miss session query first (and API keys had
// no cache at all). Both kinds share the session cache (5s,
// hash-keyed, password hash stripped); API-key entries simply
// expire with the TTL, and DeleteAPIKey clears the cache.
func (s *Store) TokenUser(ctx context.Context, token string) (*User, error) {
	return s.tokenUser(ctx, token, false, false)
}

func (s *Store) tokenUser(ctx context.Context, token string, apiOnly, sessionOnly bool) (*User, error) {
	hash := hashToken(token)
	wantKind := ""
	if apiOnly {
		wantKind = "api"
	} else if sessionOnly {
		wantKind = "session"
	}
	if u, ok := s.sessionCacheGet(hash, wantKind); ok {
		return u, nil
	}
	if s.sessionNegativeGet(hash, wantKind) {
		return nil, ErrNotFound
	}
	var u User
	var expires *time.Time
	var kind string
	// Expired API keys do not resolve at all; the api branch
	// returns the key expiry as expires_at so the cache entry
	// below is capped at it too. Session users carry scope ''.
	err := s.pool.QueryRow(ctx, `
SELECT id, username, is_admin, created_at, totp_enabled, expires_at, kind, scope FROM (
  SELECT u.id, u.username, u.is_admin, u.created_at, u.totp_enabled, s.expires_at, 'session' AS kind, '' AS scope
  FROM sessions s JOIN users u ON u.id = s.user_id
  WHERE s.token_hash = $1 AND s.expires_at > now() AND NOT $2
  UNION ALL
  SELECT u.id, u.username, u.is_admin, u.created_at, u.totp_enabled, k.expires_at, 'api', k.scope
  FROM api_keys k JOIN users u ON u.id = k.user_id
  WHERE k.token_hash = $1 AND NOT $3
    AND (k.expires_at IS NULL OR k.expires_at > now())
) t LIMIT 1`, hash, apiOnly, sessionOnly).
		Scan(&u.ID, &u.Username, &u.IsAdmin, &u.CreatedAt, &u.TOTPEnabled, &expires, &kind, &u.APIKeyScope)
	if errors.Is(err, pgx.ErrNoRows) {
		s.sessionNegativePut(hash, wantKind)
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	validUntil := time.Now().Add(sessionCacheTTL)
	if expires != nil && expires.Before(validUntil) {
		validUntil = *expires
	}
	s.sessionCachePut(hash, &u, kind, validUntil)
	if kind == "api" {
		// Best-effort last-used stamp; cache hits skip it, so
		// this runs at most once per TTL per key (the WHERE
		// clause additionally throttles to 1/minute).
		if _, err := s.pool.Exec(ctx,
			`UPDATE api_keys SET last_used_at=now() WHERE token_hash=$1
			 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`,
			hash); err != nil {
			slog.Default().Warn("api key last-used stamp failed", "err", err)
		}
	}
	return &u, nil
}
