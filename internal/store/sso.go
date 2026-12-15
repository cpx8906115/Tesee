package store

import (
	"context"
	"time"

	"github.com/cpx8906115/Tesee/core/storebase"
)

// ClaimSSOToken records a consumed SSO token id exactly once
// (core/storebase).
func (s *Store) ClaimSSOToken(ctx context.Context, jti string, expiresAt time.Time) (bool, error) {
	return storebase.ClaimSSOToken(ctx, s.pool, jti, expiresAt)
}
