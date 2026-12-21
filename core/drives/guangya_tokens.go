package drives

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"time"
)

// SecretStore is the settings-secret surface Guangya token
// persistence needs (*store.Settings satisfies it).
type SecretStore interface {
	Get(ctx context.Context, key, def string) (string, error)
	SetSecret(ctx context.Context, key, value string) error
}

// Setting keys for the persisted Guangya login state.
const (
	KeyGuangyaAccessToken  = "guangya_access_token"
	KeyGuangyaRefreshToken = "guangya_refresh_token"
)

// guangyaPersistMu serializes token persistence process-wide:
// playback, archive, TG transfer and the connection test each
// build their own Guangya client from the same stored tokens,
// and concurrent refreshes must not interleave their writes
// (access from rotation A with refresh from rotation B would
// strand the account).
var guangyaPersistMu sync.Mutex

// PersistGuangyaTokens returns an OnTokens callback that
// persists rotated tokens to the secret store (2026-12-18
// audit P1-2: playback and the connection test used to leave
// OnTokens nil, so a rotation there silently invalidated the
// stored refresh token and archive login died later).
//
// expectedRefresh is the refresh token the client was built
// with. A rotation is only written when the stored refresh
// token is still expectedRefresh (or empty — session-JSON
// fallback — or already the new one): if it differs, someone
// re-logged in or another client already persisted a newer
// rotation, and this stale client must not overwrite it.
// Writes are best-effort with a short detached deadline; the
// in-memory client keeps working either way.
func PersistGuangyaTokens(store SecretStore, expectedRefresh string) func(accessToken, refreshToken string, expiresIn int64) {
	if store == nil || reflect.ValueOf(store).Kind() == reflect.Pointer &&
		reflect.ValueOf(store).IsNil() {
		return nil // typed-nil settings (tests) must not panic
	}
	expectedRefresh = strings.TrimSpace(expectedRefresh)
	return func(access, refresh string, _ int64) {
		access = strings.TrimSpace(access)
		refresh = strings.TrimSpace(refresh)
		if access == "" && refresh == "" {
			return
		}
		guangyaPersistMu.Lock()
		defer guangyaPersistMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if expectedRefresh != "" {
			stored, err := store.Get(ctx, KeyGuangyaRefreshToken, "")
			if err == nil {
				stored = strings.TrimSpace(stored)
				if stored != "" && stored != expectedRefresh && stored != refresh {
					return // re-login / newer rotation wins
				}
			}
		}
		if access != "" {
			_ = store.SetSecret(ctx, KeyGuangyaAccessToken, access)
		}
		if refresh != "" {
			if err := store.SetSecret(ctx, KeyGuangyaRefreshToken, refresh); err == nil {
				// This client now holds the new token: its
				// next rotation must expect it, not the
				// construction-time one.
				expectedRefresh = refresh
			}
		}
	}
}
