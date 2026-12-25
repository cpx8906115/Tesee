// Package storebase holds the persistence pieces extracted from
// the shared core: pool open + migration runner and the
// encrypted settings KV (write-generation cache guard +
// GetMany/PresentMany). The migration list itself lives in
// internal/store.
package storebase

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Settings is the key/value store for business configuration.
// Secret values are encrypted at rest with AES-256-GCM and are never
// returned by List (only their presence is reported), mirroring Tesee.
type Settings struct {
	pool   *pgxpool.Pool
	cipher cipher.AEAD

	// Short-TTL read cache: Get is called on hot paths (every Emby
	// System/Info, gate checks, dashboard). Writes through this
	// process invalidate immediately; the TTL only bounds staleness
	// for out-of-process writers (importer) and stays well under
	// the TG poll heartbeat's 90s ownership window.
	mu    sync.RWMutex
	cache map[string]settingsCacheEntry
	// gen counts writes per key: a Get that started before a
	// concurrent Set/Delete must not cachePut its stale DB read
	// over the write's invalidation (cache race).
	gen map[string]uint64
}

type settingsCacheEntry struct {
	value   string
	found   bool
	expires time.Time
}

const settingsCacheTTL = 5 * time.Second

// settingsCacheMax bounds the read cache. Keys are mostly fixed
// names, but per-id keys (pt_site_cookie_{id} etc.) and missing-
// key probes accumulate expired entries that cacheGet never
// deletes; cachePut sweeps expired entries once over the cap,
// then resets rather than growing without bound.
const settingsCacheMax = 1024

// NewSettings builds the settings store. keyB64 (base64, 32 bytes) takes
// precedence; otherwise the key is loaded from, or generated into, keyPath
// with 0600 permissions.
func NewSettings(pool *pgxpool.Pool, envPrefix, keyB64, keyPath string) (*Settings, error) {
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o755); err != nil {
		return nil, err
	}
	var key []byte
	if keyB64 != "" {
		var err error
		key, err = base64.StdEncoding.DecodeString(keyB64)
		if err != nil {
			return nil, fmt.Errorf("%s_SECRET_KEY: %w", envPrefix, err)
		}
	} else if raw, err := os.ReadFile(keyPath); err == nil {
		key, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, fmt.Errorf("secret key file: %w", err)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		enc := base64.StdEncoding.EncodeToString(key)
		if err := os.WriteFile(keyPath, []byte(enc+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("write secret key: %w", err)
		}
	} else {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("secret key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Settings{pool: pool, cipher: gcm, cache: map[string]settingsCacheEntry{},
		gen: map[string]uint64{}}, nil
}

// Pool returns the underlying pool (nil-safe) for callers that
// need a read alongside settings (e.g. cooldown seeding).
func (st *Settings) Pool() *pgxpool.Pool {
	if st == nil {
		return nil
	}
	return st.pool
}

func (st *Settings) cacheGet(key string) (string, bool, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	e, ok := st.cache[key]
	if !ok || time.Now().After(e.expires) {
		return "", false, false
	}
	return e.value, e.found, true
}

// cacheGen snapshots the key's write generation before a DB read.
func (st *Settings) cacheGen(key string) uint64 {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.gen[key]
}

// cachePut stores a DB read only if no write raced it (gen still
// matches the snapshot taken before the read).
func (st *Settings) cachePut(key, value string, found bool, gen uint64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.gen[key] != gen {
		return // a Set/Delete landed mid-read; its value wins
	}
	if st.cache == nil {
		st.cache = map[string]settingsCacheEntry{}
	}
	if len(st.cache) >= settingsCacheMax {
		now := time.Now()
		for k, e := range st.cache {
			if now.After(e.expires) {
				delete(st.cache, k)
			}
		}
		if len(st.cache) >= settingsCacheMax {
			st.cache = map[string]settingsCacheEntry{}
		}
	}
	st.cache[key] = settingsCacheEntry{value: value, found: found,
		expires: time.Now().Add(settingsCacheTTL)}
}

// Invalidate drops the cached read for key. Callers that
// write the settings table directly (atomic INSERT ... ON
// CONFLICT DO NOTHING create-if-absent) must call this or a
// cached not-found keeps shadowing the new row for the TTL.
func (st *Settings) Invalidate(key string) {
	if st != nil {
		st.cacheDrop(key)
	}
}

func (st *Settings) cacheDrop(key string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.cache, key)
	if st.gen == nil {
		st.gen = map[string]uint64{}
	}
	st.gen[key]++
}

const secretPrefix = "enc:v1:"

func (st *Settings) encrypt(plain string) (string, error) {
	nonce := make([]byte, st.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := st.cipher.Seal(nonce, nonce, []byte(plain), nil)
	return secretPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func (st *Settings) decrypt(stored string) (string, error) {
	if !strings.HasPrefix(stored, secretPrefix) {
		return stored, nil // legacy/plain value, tolerate on read
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, secretPrefix))
	if err != nil {
		return "", err
	}
	ns := st.cipher.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := st.cipher.Open(nil, raw[:ns], raw[ns:], nil)
	return string(plain), err
}

// Set stores a plain setting.
func (st *Settings) Set(ctx context.Context, key, value string) error {
	return st.set(ctx, key, value, false)
}

// SetSecret stores an encrypted setting (cookies, tokens, passwords).
func (st *Settings) SetSecret(ctx context.Context, key, value string) error {
	enc, err := st.encrypt(value)
	if err != nil {
		return err
	}
	return st.set(ctx, key, enc, true)
}

func (st *Settings) set(ctx context.Context, key, value string, secret bool) error {
	_, err := st.pool.Exec(ctx, `
INSERT INTO settings(key, value, secret, updated_at) VALUES($1, $2, $3, now())
ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value, secret=EXCLUDED.secret, updated_at=EXCLUDED.updated_at`,
		key, value, secret)
	if err == nil {
		st.cacheDrop(key)
	}
	return err
}

// Get returns a setting, decrypting secrets. Missing keys return def.
func (st *Settings) Get(ctx context.Context, key, def string) (string, error) {
	if v, found, ok := st.cacheGet(key); ok {
		if !found {
			return def, nil
		}
		return v, nil
	}
	gen := st.cacheGen(key)
	var value string
	var secret bool
	err := st.pool.QueryRow(ctx,
		"SELECT value, secret FROM settings WHERE key=$1", key).Scan(&value, &secret)
	if errors.Is(err, errNoRows) {
		st.cachePut(key, "", false, gen)
		return def, nil
	}
	if err != nil {
		return "", err
	}
	if secret {
		value, err = st.decrypt(value)
		if err != nil {
			return "", err
		}
	}
	st.cachePut(key, value, true, gen)
	return value, nil
}

// GetMany returns the values for keys in one query (decrypting
// secrets), populating the read cache like Get. Missing keys are
// absent from the map. Callers that need several keys at once
// (gate evaluation, status pages) previously issued one query per
// key on every cache expiry.
func (st *Settings) GetMany(ctx context.Context, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	var missing []string
	for _, k := range keys {
		if v, found, ok := st.cacheGet(k); ok {
			if found {
				out[k] = v
			}
		} else {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	gens := make(map[string]uint64, len(missing))
	for _, k := range missing {
		gens[k] = st.cacheGen(k)
	}
	rows, err := st.pool.Query(ctx,
		"SELECT key, value, secret FROM settings WHERE key = ANY($1)", missing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool, len(missing))
	for rows.Next() {
		var key, value string
		var secret bool
		if err := rows.Scan(&key, &value, &secret); err != nil {
			return nil, err
		}
		seen[key] = true
		if secret {
			value, err = st.decrypt(value)
			if err != nil {
				return nil, err
			}
		}
		st.cachePut(key, value, true, gens[key])
		out[key] = value
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, k := range missing {
		if !seen[k] {
			st.cachePut(k, "", false, gens[k])
		}
	}
	return out, nil
}

// PresentMany reports which keys hold a non-empty value, in one
// query and without decrypting secrets: status pages only need
// presence, and decrypting every cookie/token to answer that put
// plaintext through the process for nothing.
func (st *Settings) PresentMany(ctx context.Context, keys []string) (map[string]bool, error) {
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = false
	}
	rows, err := st.pool.Query(ctx,
		"SELECT key FROM settings WHERE key = ANY($1) AND value <> ''", keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

// Delete removes a setting.
func (st *Settings) Delete(ctx context.Context, key string) error {
	_, err := st.pool.Exec(ctx, "DELETE FROM settings WHERE key=$1", key)
	if err == nil {
		st.cacheDrop(key)
	}
	return err
}

// Entry is one setting as exposed to the admin UI: secret values are
// masked, only HasValue is reported.
type Entry struct {
	Key      string `json:"key"`
	Value    string `json:"value,omitempty"`
	Secret   bool   `json:"secret"`
	HasValue bool   `json:"has_value"`
}

// List returns all settings with secret values masked.
func (st *Settings) List(ctx context.Context) ([]Entry, error) {
	rows, err := st.pool.Query(ctx,
		"SELECT key, value, secret FROM settings ORDER BY key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var value string
		if err := rows.Scan(&e.Key, &value, &e.Secret); err != nil {
			return nil, err
		}
		e.HasValue = value != ""
		if !e.Secret {
			e.Value = value
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EncryptValue encrypts a secret value for storage (enc:v1: form).
// Exported for the Tesee importer (internal/migrate), which must
// re-encrypt decrypted source secrets inside its own transaction
// instead of via SetSecret's pool write.
func (st *Settings) EncryptValue(plain string) (string, error) { return st.encrypt(plain) }

// DecryptValue decrypts a stored secret value (see EncryptValue).
func (st *Settings) DecryptValue(stored string) (string, error) { return st.decrypt(stored) }
