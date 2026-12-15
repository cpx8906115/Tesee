package store

import "github.com/cpx8906115/teseecore/storebase"

// Settings is the encrypted settings KV (teseecore/storebase;
// alias keeps identity). Entry is one listed setting.
type Settings = storebase.Settings

type Entry = storebase.Entry

// NewSettings builds the settings store over this app's pool.
// keyB64 (base64, 32 bytes) takes precedence; otherwise the key
// is loaded from, or generated into, keyPath with 0600.
func NewSettings(s *Store, keyB64, keyPath string) (*Settings, error) {
	return storebase.NewSettings(s.pool, "TESEA", keyB64, keyPath)
}
