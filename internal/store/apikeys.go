package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// APIKey is a long-lived third-party credential (Emby "API key").
// Only the SHA-256 hash is stored; the raw token is shown once at
// creation. It acts as its creating user.
type APIKey struct {
	ID         int64
	AppName    string
	UserID     int64
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

func (s *Store) CreateAPIKey(ctx context.Context, userID int64, appName string) (*APIKey, string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	token := hex.EncodeToString(raw) // 32 hex chars, Emby-shaped
	k := &APIKey{AppName: appName, UserID: userID}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO api_keys(app_name, token_hash, user_id) VALUES($1,$2,$3)
		 RETURNING id, created_at`, appName, hashToken(token), userID).Scan(&k.ID, &k.CreatedAt)
	if err != nil {
		return nil, "", err
	}
	s.invalidateSession(hashToken(token))
	return k, token, nil
}

func (s *Store) ListAPIKeys(ctx context.Context) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, app_name, user_id, created_at, last_used_at FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.AppName, &k.UserID, &k.CreatedAt, &k.LastUsedAt); err != nil {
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
	err := s.pool.QueryRow(ctx, `
SELECT id, username, is_admin, created_at, expires_at, kind FROM (
  SELECT u.id, u.username, u.is_admin, u.created_at, s.expires_at, 'session' AS kind
  FROM sessions s JOIN users u ON u.id = s.user_id
  WHERE s.token_hash = $1 AND s.expires_at > now() AND NOT $2
  UNION ALL
  SELECT u.id, u.username, u.is_admin, u.created_at, NULL, 'api'
  FROM api_keys k JOIN users u ON u.id = k.user_id
  WHERE k.token_hash = $1 AND NOT $3
) t LIMIT 1`, hash, apiOnly, sessionOnly).
		Scan(&u.ID, &u.Username, &u.IsAdmin, &u.CreatedAt, &expires, &kind)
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
