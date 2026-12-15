package store

import (
	"context"
	"time"

	"github.com/cpx8906115/teseecore/storebase"
)

// ClaimSSOToken records a consumed SSO token id exactly once
// (teseecore/storebase).
func (s *Store) ClaimSSOToken(ctx context.Context, jti string, expiresAt time.Time) (bool, error) {
	return storebase.ClaimSSOToken(ctx, s.pool, jti, expiresAt)
}
