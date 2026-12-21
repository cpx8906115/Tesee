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

	"github.com/cpx8906115/Tesee/core/auth"
	"github.com/jackc/pgx/v5/pgconn"
)

// User is one account (core/auth type; alias keeps
// identity across the auth/store boundary).
type User = auth.User

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = auth.ErrNotFound

// ErrUsernameTaken reports a duplicate username (unique index).
var ErrUsernameTaken = errors.New("username taken")

// ErrLastAdmin reports an attempt to delete or demote the only
// remaining administrator, which would lock everyone out of admin.
var ErrLastAdmin = errors.New("last admin")

// ErrDeleteSelf reports an admin deleting their own account via
// the user-management API.
var ErrDeleteSelf = errors.New("cannot delete self")

// userAdminLockKey serializes admin-count-sensitive mutations
// (delete/demote) across concurrent requests.
const userAdminLockKey = 0x746573656f757372 // "teseausr"

func mapUserErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrUsernameTaken
	}
	return err
}

// CountUsers reports how many accounts exist (0 => first-run setup).
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&n)
	return n, err
}

// ErrSetupDone reports first-run setup attempted after accounts
// already exist (concurrent setup loser).
var ErrSetupDone = auth.ErrSetupDone

// CreateFirstAdmin atomically creates the first admin: the
// advisory lock serializes concurrent setup requests and the
// count check runs inside the same transaction, so two racing
// setups can never both create an admin (the loser gets
// ErrSetupDone). Previously HandleSetup counted then inserted
// in separate statements and both racers passed the count.
func (s *Store) CreateFirstAdmin(ctx context.Context, username, passwordHash string) (*User, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1)`, int64(userAdminLockKey)); err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, ErrSetupDone
	}
	u := &User{Username: username, PasswordHash: passwordHash, IsAdmin: true}
	if err := tx.QueryRow(ctx,
		`INSERT INTO users(username, password_hash, is_admin) VALUES($1, $2, TRUE)
		 RETURNING id, created_at`, username, passwordHash).Scan(&u.ID, &u.CreatedAt); err != nil {
		return nil, mapUserErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return u, nil
}

// CreateUser inserts an admin account with a pre-hashed password
// (first-run setup).
func (s *Store) CreateUser(ctx context.Context, username, passwordHash string) (*User, error) {
	return s.CreateUserWithRole(ctx, username, passwordHash, true)
}

// CreateUserWithRole inserts an account with an explicit role.
func (s *Store) CreateUserWithRole(ctx context.Context, username, passwordHash string, isAdmin bool) (*User, error) {
	u := &User{Username: username, PasswordHash: passwordHash, IsAdmin: isAdmin}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users(username, password_hash, is_admin) VALUES($1, $2, $3)
		 RETURNING id, created_at`,
		username, passwordHash, isAdmin).Scan(&u.ID, &u.CreatedAt)
	if err != nil {
		return nil, mapUserErr(err)
	}
	return u, nil
}

// ListUsers returns all accounts, oldest first (no password hashes
// or TOTP secrets are exposed by callers; those fields are simply
// left empty here — TOTPEnabled is safe and included).
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT id, username, is_admin, created_at, totp_enabled FROM users ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.IsAdmin, &u.CreatedAt, &u.TOTPEnabled); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// UserUpdate carries the optional fields of an admin user edit;
// nil means "leave unchanged".
type UserUpdate struct {
	Username     *string
	PasswordHash *string
	IsAdmin      *bool
}

// UpdateUser applies an admin edit (rename / password reset / role
// change). Demoting the last administrator is refused. The
// advisory lock makes the admin-count check race-free against a
// concurrent delete/demote.
func (s *Store) UpdateUser(ctx context.Context, id int64, upd UserUpdate) (*User, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", userAdminLockKey); err != nil {
		return nil, err
	}
	var cur User
	err = tx.QueryRow(ctx,
		"SELECT id, username, password_hash, is_admin, created_at FROM users WHERE id=$1 FOR UPDATE", id).
		Scan(&cur.ID, &cur.Username, &cur.PasswordHash, &cur.IsAdmin, &cur.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if upd.IsAdmin != nil && cur.IsAdmin && !*upd.IsAdmin {
		var admins int
		if err := tx.QueryRow(ctx,
			"SELECT COUNT(*) FROM users WHERE is_admin").Scan(&admins); err != nil {
			return nil, err
		}
		if admins <= 1 {
			return nil, ErrLastAdmin
		}
	}
	if upd.Username != nil {
		cur.Username = *upd.Username
	}
	if upd.PasswordHash != nil {
		cur.PasswordHash = *upd.PasswordHash
	}
	if upd.IsAdmin != nil {
		cur.IsAdmin = *upd.IsAdmin
	}
	if _, err := tx.Exec(ctx,
		"UPDATE users SET username=$2, password_hash=$3, is_admin=$4 WHERE id=$1",
		id, cur.Username, cur.PasswordHash, cur.IsAdmin); err != nil {
		return nil, mapUserErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.invalidateUserSessions(id, "")
	cur.PasswordHash = ""
	cur.TOTPSecret = ""
	return &cur, nil
}

// DeleteUser removes an account (sessions/play states cascade).
// Deleting yourself or the last administrator is refused.
func (s *Store) DeleteUser(ctx context.Context, id, actorID int64) error {
	if id == actorID {
		return ErrDeleteSelf
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", userAdminLockKey); err != nil {
		return err
	}
	var isAdmin bool
	err = tx.QueryRow(ctx,
		"SELECT is_admin FROM users WHERE id=$1 FOR UPDATE", id).Scan(&isAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if isAdmin {
		var admins int
		if err := tx.QueryRow(ctx,
			"SELECT COUNT(*) FROM users WHERE is_admin").Scan(&admins); err != nil {
			return err
		}
		if admins <= 1 {
			return ErrLastAdmin
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM users WHERE id=$1", id); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.invalidateUserSessions(id, "")
	return nil
}

// DeleteGuestUser deletes the NON-admin account with this
// username (guest disable; sessions/API keys/play states
// cascade). The NOT is_admin guard is in the DELETE itself, so
// an administrator row with the same name can never be removed
// by this path even under a race with a role change. A missing
// row is not an error (disable is idempotent).
func (s *Store) DeleteGuestUser(ctx context.Context, username string) error {
	var id int64
	err := s.pool.QueryRow(ctx,
		"DELETE FROM users WHERE username=$1 AND NOT is_admin RETURNING id",
		username).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	s.invalidateUserSessions(id, "")
	return nil
}

// UpdateUserTOTP stores the TOTP secret/enabled pair (pending
// setup: secret+false; verified: secret+true; disabled: ""+false).
// Session snapshots carry TOTPEnabled, so cached snapshots for
// the user are dropped to pick the new flag up immediately.
func (s *Store) UpdateUserTOTP(ctx context.Context, userID int64, secret string, enabled bool) error {
	tag, err := s.pool.Exec(ctx,
		"UPDATE users SET totp_secret=$2, totp_enabled=$3 WHERE id=$1",
		userID, secret, enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	s.invalidateUserSessions(userID, "")
	return nil
}

// UserByName looks up an account by username. This and UserByID
// are the only lookups that populate PasswordHash/TOTPSecret
// (login + security checks); never serialise the result as-is.
func (s *Store) UserByName(ctx context.Context, username string) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx,
		"SELECT id, username, password_hash, is_admin, created_at, totp_secret, totp_enabled FROM users WHERE username=$1", username))
}

// UserByID looks up an account by id.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx,
		"SELECT id, username, password_hash, is_admin, created_at, totp_secret, totp_enabled FROM users WHERE id=$1", id))
}

func (s *Store) scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsAdmin, &u.CreatedAt, &u.TOTPSecret, &u.TOTPEnabled)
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
// Every authenticated request (admin API + every Emby call)
// resolved its token with a JOIN query, and API-key clients paid
// a second guaranteed-miss query. Ported from Tesea: 5s TTL
// (burst absorption; out-of-process revocation honoured within
// 5s), SHA-256 hash keys, password hash + TOTP secret stripped from snapshots
// (callers needing it re-fetch by id), misses negative-cached
// for the same window (invalid-token floods must not cost a DB
// query each; CreateSession/CreateAPIKey clear their hash),
// size-capped, invalidated synchronously on logout / credential
// change / user update / API-key delete.

const (
	sessionCacheTTL = 5 * time.Second
	sessionCacheMax = 1024
)

type sessionCacheEntry struct {
	user       User   // PasswordHash/TOTPSecret always empty
	kind       string // "session" | "api" | "negative[:session|:api]"
	validUntil time.Time
}

func (s *Store) sessionCacheGet(hash, wantKind string) (*User, bool) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	e, ok := s.sessCache[hash]
	if !ok || (wantKind != "" && e.kind != wantKind) {
		return nil, false
	}
	if !time.Now().Before(e.validUntil) {
		delete(s.sessCache, hash)
		return nil, false
	}
	u := e.user
	return &u, true
}

func (s *Store) sessionCachePut(hash string, u *User, kind string, validUntil time.Time) {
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
	snap.TOTPSecret = ""
	s.sessCache[hash] = sessionCacheEntry{user: snap, kind: kind, validUntil: validUntil}
}

// sessionNegativeGet reports a live negative entry covering
// wantKind ("" = both kinds, "session", "api"). A session-only
// miss must not poison an API-key lookup of the same token and
// vice versa, so negatives are scoped: "negative:" (both),
// "negative:session", "negative:api". A scoped entry only
// satisfies a lookup of that same scope; a both-kinds entry
// satisfies every lookup.
func (s *Store) sessionNegativeGet(hash, wantKind string) bool {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	e, ok := s.sessCache[hash]
	if !ok || (e.kind != "negative:" && e.kind != "negative:"+wantKind) {
		return false
	}
	if !time.Now().Before(e.validUntil) {
		delete(s.sessCache, hash)
		return false
	}
	return true
}

func (s *Store) sessionNegativePut(hash, wantKind string) {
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
			return // never evict live positives for negatives
		}
	}
	s.sessCache[hash] = sessionCacheEntry{
		kind: "negative:" + wantKind, validUntil: time.Now().Add(sessionCacheTTL),
	}
}

func (s *Store) invalidateSession(hash string) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	delete(s.sessCache, hash)
}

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

// SessionUser resolves a session token to its user (cached;
// returned User never carries PasswordHash/TOTPSecret — use
// UserByID when either is needed).
func (s *Store) SessionUser(ctx context.Context, token string) (*User, error) {
	return s.tokenUser(ctx, token, false, true)
}

// DeleteSession revokes one session (logout).
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	hash := hashToken(token)
	_, err := s.pool.Exec(ctx,
		"DELETE FROM sessions WHERE token_hash=$1", hash)
	if err == nil {
		s.invalidateSession(hash)
	}
	return err
}

// DeleteUserSessions revokes all sessions of a user (password change).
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
func (s *Store) UpdateUserCredentials(ctx context.Context, userID int64, username, passwordHash string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE users SET username=$2, password_hash=$3 WHERE id=$1",
		userID, username, passwordHash)
	if err == nil {
		s.invalidateUserSessions(userID, "")
	}
	return mapUserErr(err)
}

// DeleteOtherSessions revokes every session of a user except the
// current one (credential change kicks other devices, Tesee parity).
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
