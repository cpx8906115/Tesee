package storebase_test

// C5 (优化 C 组): settings store round-trip — plain/secret
// values, cache invalidation on write, GetMany/PresentMany,
// List masking, Delete, key-file persistence.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/storebase"
	"github.com/cpx8906115/Tesee/core/testdb"
)

func TestSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	pool, ver, err := storebase.OpenPool(ctx, "TESEA", testdb.DSN(t), 2,
		[]string{`CREATE TABLE settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT '',
			secret BOOLEAN NOT NULL DEFAULT FALSE,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now())`}, 424243)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if v, err := storebase.SchemaVersion(ctx, pool); err != nil || v != ver || v != 1 {
		t.Fatalf("SchemaVersion = %d, %v (open ver %d)", v, err, ver)
	}
	keyPath := filepath.Join(t.TempDir(), "secret.key")
	st, err := storebase.NewSettings(pool, "TESEA", "", keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Pool() != pool {
		t.Fatal("Pool() mismatch")
	}

	// Missing key returns default (and caches the miss).
	if v, err := st.Get(ctx, "nope", "def"); err != nil || v != "def" {
		t.Fatalf("Get missing = %q, %v", v, err)
	}
	// Plain set/get; write invalidates the cached miss.
	if err := st.Set(ctx, "nope", "now-set"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.Get(ctx, "nope", "def"); v != "now-set" {
		t.Fatalf("Get after Set = %q", v)
	}
	if err := st.Set(ctx, "plain", "p1"); err != nil {
		t.Fatal(err)
	}
	// Secret: stored encrypted, read back decrypted.
	if err := st.SetSecret(ctx, "token", "s3cret-value"); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := pool.QueryRow(ctx,
		`SELECT value FROM settings WHERE key='token'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "s3cret-value") || !strings.HasPrefix(stored, "enc:") {
		t.Fatalf("secret stored as %q", stored)
	}
	if v, _ := st.Get(ctx, "token", ""); v != "s3cret-value" {
		t.Fatalf("Get secret = %q", v)
	}
	// Encrypt/DecryptValue round-trip (importer path).
	enc, err := st.EncryptValue("abc")
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := st.DecryptValue(enc); err != nil || dec != "abc" {
		t.Fatalf("DecryptValue = %q, %v", dec, err)
	}

	// GetMany / PresentMany.
	many, err := st.GetMany(ctx, []string{"plain", "token", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if many["plain"] != "p1" || many["token"] != "s3cret-value" {
		t.Fatalf("GetMany = %v", many)
	}
	if _, ok := many["absent"]; ok {
		t.Fatalf("GetMany absent present: %v", many)
	}
	present, err := st.PresentMany(ctx, []string{"plain", "token", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if !present["plain"] || !present["token"] || present["absent"] {
		t.Fatalf("PresentMany = %v", present)
	}

	// List masks secrets.
	entries, err := st.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]storebase.Entry{}
	for _, e := range entries {
		byKey[e.Key] = e
	}
	if e := byKey["token"]; !e.Secret || e.Value != "" || !e.HasValue {
		t.Fatalf("List token entry = %+v", e)
	}
	if e := byKey["plain"]; e.Secret || e.Value != "p1" {
		t.Fatalf("List plain entry = %+v", e)
	}

	// Invalidate forces re-read after an out-of-process write.
	if _, err := pool.Exec(ctx,
		`UPDATE settings SET value='p2' WHERE key='plain'`); err != nil {
		t.Fatal(err)
	}
	st.Invalidate("plain")
	if v, _ := st.Get(ctx, "plain", ""); v != "p2" {
		t.Fatalf("Get after Invalidate = %q", v)
	}

	// Delete removes and un-caches.
	if err := st.Delete(ctx, "plain"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.Get(ctx, "plain", "gone"); v != "gone" {
		t.Fatalf("Get after Delete = %q", v)
	}

	// Key file persists: a second Settings over the same key
	// decrypts what the first wrote.
	st2, err := storebase.NewSettings(pool, "TESEA", "", keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := st2.Get(ctx, "token", ""); v != "s3cret-value" {
		t.Fatalf("second instance Get secret = %q", v)
	}
	// Bad key material is refused.
	if _, err := storebase.NewSettings(pool, "TESEA", "!!!not-base64!!!",
		filepath.Join(t.TempDir(), "k")); err == nil {
		t.Fatal("bad base64 key accepted")
	}
}
