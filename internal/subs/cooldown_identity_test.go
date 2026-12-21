package subs

import (
	"context"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/unlock"
)

// A source's 风控 cooldown binds to that source's own login
// fingerprint (P2-7): rotating another source's key must not
// clear it, a legacy row bound to the old global client hash
// migrates instead of clearing, and a real re-login of the same
// source clears it immediately.
func TestCooldownBindsToSourceIdentity(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	setSecret := func(k, v string) {
		t.Helper()
		if err := f.settings.SetSecret(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	setSecret(KeyHDHavenAppKey, "app-key")
	setSecret(KeyHDHavenAccessToken, "token-one")
	setSecret(KeyJyingToken, "jying-one")

	before := NewUnlockClients(ctx, f.settings)
	until := StartSourceCooldown(ctx, f.settings, before, unlock.SourceHDHaven, "风控")
	if until.IsZero() {
		t.Fatal("cooldown not started")
	}

	// Rotate only the other source's token: identity unchanged.
	setSecret(KeyJyingToken, "jying-two")
	after := NewUnlockClients(ctx, f.settings)
	if after.SourceHash(unlock.SourceHDHaven) != before.SourceHash(unlock.SourceHDHaven) {
		t.Fatal("other source's key change altered cooldown identity")
	}
	if got := SourceCooldownUntil(ctx, f.settings, after, unlock.SourceHDHaven, nil); !got.After(time.Now()) {
		t.Fatalf("cooldown cleared by other source's key change: %v", got)
	}

	// Legacy row bound to the old global client hash migrates to
	// the per-source fingerprint instead of clearing.
	legacyUntil := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	row := legacyUntil.Format(time.RFC3339) + "|" + after.Hash + "|legacy"
	if err := f.settings.Set(ctx, sourceCooldownKey(unlock.SourceHDHaven), row); err != nil {
		t.Fatal(err)
	}
	if got := SourceCooldownUntil(ctx, f.settings, after, unlock.SourceHDHaven, nil); !got.Equal(legacyUntil) {
		t.Fatalf("legacy cooldown not migrated: got %v want %v", got, legacyUntil)
	}
	if v, _ := f.settings.Get(ctx, sourceCooldownKey(unlock.SourceHDHaven), ""); v == row {
		t.Fatal("legacy cooldown row not rewritten to per-source fingerprint")
	}

	// A real re-login of the same source still clears it.
	setSecret(KeyHDHavenAccessToken, "token-two")
	relogin := NewUnlockClients(ctx, f.settings)
	if got := SourceCooldownUntil(ctx, f.settings, relogin, unlock.SourceHDHaven, nil); !got.IsZero() {
		t.Fatalf("re-login must clear cooldown, got %v", got)
	}
}
