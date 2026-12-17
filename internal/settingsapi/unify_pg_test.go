package settingsapi

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Legacy spellings fold into canonical keys at startup: a legacy
// secret is adopted (encrypted) when canonical is unset, the
// canonical value wins when both exist, and legacy rows are
// deleted either way. Idempotent on re-run.
func TestUnifyLegacyKeysPG(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, "hdhaven_token", "legacy-token"); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, "jying_token", "canonical-token"); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSecret(ctx, "juying_cookie", "stale-cookie"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "tg_admin_ids", "111,222"); err != nil {
		t.Fatal(err)
	}
	n, err := UnifyLegacyKeys(ctx, settings)
	if err != nil || n != 3 {
		t.Fatalf("unify = %d, %v; want 3", n, err)
	}
	if v, _ := settings.Get(ctx, "hdhaven_access_token", ""); v != "legacy-token" {
		t.Fatalf("hdhaven_access_token = %q", v)
	}
	if v, _ := settings.Get(ctx, "jying_token", ""); v != "canonical-token" {
		t.Fatalf("jying_token = %q, canonical must win", v)
	}
	if v, _ := settings.Get(ctx, "tg_admin_id", ""); v != "111,222" {
		t.Fatalf("tg_admin_id = %q", v)
	}
	for _, legacy := range []string{"hdhaven_token", "juying_cookie", "tg_admin_ids"} {
		if v, _ := settings.Get(ctx, legacy, ""); v != "" {
			t.Fatalf("legacy %s still %q", legacy, v)
		}
	}
	if n, err := UnifyLegacyKeys(ctx, settings); err != nil || n != 0 {
		t.Fatalf("rerun = %d, %v; want 0", n, err)
	}
}
