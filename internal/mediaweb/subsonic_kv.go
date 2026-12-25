package mediaweb

// Subsonic per-user state storage (B6, 2026-12-25).
//
// Playlists / play queue / ratings / bookmarks / starred
// artists used to be JSON blobs in the settings KV, written
// load-modify-save with no lock and swallowed errors: two
// clients (or one client retrying) could silently overwrite
// each other's playlists. Now:
//   - storage is the subsonic_state table (schema v45,
//     backfilled from the settings keys): one atomic upsert
//     per (user, kind), JSONB-validated;
//   - the settings key is dual-written as the rollback copy,
//     so reverting to the previous binary (which reads only
//     settings) does not lose state created meanwhile;
//   - a per-user mutex serializes load-modify-save cycles
//     in-process (single-container deployment: one writer
//     process, so this closes the race);
//   - save errors propagate to the client as a Subsonic
//     error instead of a fake success.
import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
)

// subUserLocks serializes per-user Subsonic state writes.
var subUserLocks = struct {
	sync.Mutex
	byID map[int64]*sync.Mutex
}{byID: map[int64]*sync.Mutex{}}

// lockSubUser locks uid's state mutex; call the returned
// func to release. Hold it across a load-modify-save cycle.
func lockSubUser(uid int64) func() {
	subUserLocks.Lock()
	m, ok := subUserLocks.byID[uid]
	if !ok {
		m = &sync.Mutex{}
		subUserLocks.byID[uid] = m
	}
	subUserLocks.Unlock()
	m.Lock()
	return m.Unlock
}

// subStateKinds maps the legacy settings-key prefixes to
// subsonic_state kinds.
var subStateKinds = []struct{ prefix, kind string }{
	{"subsonic_playlists_", "playlists"},
	{"subsonic_playqueue_", "playqueue"},
	{"subsonic_ratings_", "ratings"},
	{"subsonic_bookmarks_", "bookmarks"},
	{"subsonic_star_artists_", "star_artists"},
}

func parseSubStateKey(key string) (kind string, uid int64, ok bool) {
	for _, k := range subStateKinds {
		if strings.HasPrefix(key, k.prefix) {
			n, err := strconv.ParseInt(
				strings.TrimPrefix(key, k.prefix), 10, 64)
			if err == nil && n > 0 {
				return k.kind, n, true
			}
			return "", 0, false
		}
	}
	return "", 0, false
}

// subStateKV is the table-backed subKV. Unknown keys fall
// back to the settings KV unchanged.
type subStateKV struct{ d Deps }

func (kv subStateKV) Get(ctx context.Context, key, def string) (string, error) {
	kind, uid, ok := parseSubStateKey(key)
	if !ok || kv.d.Store == nil {
		if kv.d.Settings != nil {
			return kv.d.Settings.Get(ctx, key, def)
		}
		return def, nil
	}
	var payload string
	err := kv.d.Store.Pool().QueryRow(ctx,
		`SELECT payload::text FROM subsonic_state
		 WHERE user_id=$1 AND kind=$2`, uid, kind).Scan(&payload)
	if err == nil {
		return payload, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return def, err
	}
	// No table row yet: a legacy settings blob the v45
	// backfill could not parse, or state written by a
	// rolled-back binary. Read it; the next Set lands in
	// the table.
	if kv.d.Settings != nil {
		return kv.d.Settings.Get(ctx, key, def)
	}
	return def, nil
}

func (kv subStateKV) Set(ctx context.Context, key, value string) error {
	kind, uid, ok := parseSubStateKey(key)
	if !ok || kv.d.Store == nil {
		if kv.d.Settings != nil {
			return kv.d.Settings.Set(ctx, key, value)
		}
		return nil
	}
	if _, err := kv.d.Store.Pool().Exec(ctx, `
		INSERT INTO subsonic_state (user_id, kind, payload, updated_at)
		VALUES ($1, $2, $3::jsonb, now())
		ON CONFLICT (user_id, kind) DO UPDATE
		SET payload=EXCLUDED.payload, updated_at=now()`,
		uid, kind, value); err != nil {
		return err
	}
	// Dual-write the rollback copy (see file header).
	if kv.d.Settings != nil {
		if err := kv.d.Settings.Set(ctx, key, value); err != nil {
			return err
		}
	}
	return nil
}
