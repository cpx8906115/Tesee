package settingsapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Generic guest_enabled writes classify before reconciliation:
// clear/empty read back as disabled, so they reconcile as a
// disable (account deleted first); unknown spellings fall
// through to the shared bool validation.
func TestClassifyGuestSetting(t *testing.T) {
	cases := []struct {
		value string
		clear bool
		want  guestSettingAction
	}{
		{"0", false, guestSettingDisable},
		{"false", false, guestSettingDisable},
		{"", false, guestSettingDisable},
		{"1", true, guestSettingDisable},
		{"1", false, guestSettingEnable},
		{"yes", false, guestSettingEnable},
		{"maybe", false, guestSettingInvalid},
	}
	for _, c := range cases {
		if got := classifyGuestSetting(c.value, c.clear); got != c.want {
			t.Errorf("classifyGuestSetting(%q,%v)=%v want %v",
				c.value, c.clear, got, c.want)
		}
	}
}

// The shared PutHandler reconciles the guest pair on both
// ports: generic enable and rename-while-enabled are refused,
// generic disable deletes the account first (injected
// disabler), and a nil disabler fails closed instead of
// flipping the flag alone. DB-backed (test-pg).
func TestPutHandlerGuestReconciliationPG(t *testing.T) {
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
	if err := settings.Set(ctx, "guest_enabled", "1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, "guest_username", "visitor"); err != nil {
		t.Fatal(err)
	}

	var disabled []string
	disabler := func(_ context.Context, username string) error {
		disabled = append(disabled, username)
		return nil
	}
	put := func(h http.HandlerFunc, key, body string) int {
		t.Helper()
		req := httptest.NewRequest("PUT", "/api/settings/"+key,
			strings.NewReader(body))
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Code
	}
	h := PutHandler(settings, disabler)

	if code := put(h, "guest_enabled", `{"value":"1"}`); code != 400 {
		t.Fatalf("generic enable = %d, want 400", code)
	}
	if code := put(h, "guest_username", `{"value":"other"}`); code != 400 {
		t.Fatalf("rename while enabled = %d, want 400", code)
	}
	if code := put(h, "guest_enabled", `{"value":"maybe"}`); code != 400 {
		t.Fatalf("invalid guest_enabled = %d, want 400", code)
	}
	if len(disabled) != 0 {
		t.Fatalf("disabler called on refused writes: %v", disabled)
	}
	if v, _ := settings.Get(ctx, "guest_enabled", ""); v != "1" {
		t.Fatalf("guest_enabled = %q after refused writes, want 1", v)
	}

	// Nil disabler: disable fails closed, flag untouched.
	if code := put(PutHandler(settings, nil), "guest_enabled", `{"value":"0"}`); code != 500 {
		t.Fatalf("disable with nil disabler = %d, want 500", code)
	}
	if v, _ := settings.Get(ctx, "guest_enabled", ""); v != "1" {
		t.Fatalf("guest_enabled = %q after nil-disabler disable, want 1", v)
	}

	// Disabler error: flag untouched too.
	boom := PutHandler(settings, func(context.Context, string) error {
		return errors.New("boom")
	})
	if code := put(boom, "guest_enabled", `{"value":"0"}`); code != 500 {
		t.Fatalf("disable with failing disabler = %d, want 500", code)
	}
	if v, _ := settings.Get(ctx, "guest_enabled", ""); v != "1" {
		t.Fatalf("guest_enabled = %q after failing disable, want 1", v)
	}

	// Real disable: account deletion first, then the flag.
	if code := put(h, "guest_enabled", `{"value":"0"}`); code != 200 {
		t.Fatalf("generic disable = %d, want 200", code)
	}
	if len(disabled) != 1 || disabled[0] != "visitor" {
		t.Fatalf("disabled = %v, want [visitor]", disabled)
	}
	if v, _ := settings.Get(ctx, "guest_enabled", ""); v != "0" {
		t.Fatalf("guest_enabled = %q, want 0", v)
	}

	// Rename is fine once disabled; clear reconciles as a
	// disable again (idempotent account cleanup).
	if code := put(h, "guest_username", `{"value":"newguest"}`); code != 200 {
		t.Fatalf("rename while disabled = %d, want 200", code)
	}
	if code := put(h, "guest_enabled", `{"clear":true}`); code != 200 {
		t.Fatalf("clear guest_enabled = %d, want 200", code)
	}
	if len(disabled) != 2 || disabled[1] != "newguest" {
		t.Fatalf("disabled = %v, want second call for newguest", disabled)
	}
	if v, _ := settings.Get(ctx, "guest_enabled", "gone"); v != "gone" {
		t.Fatalf("guest_enabled after clear = %q, want deleted", v)
	}
}
