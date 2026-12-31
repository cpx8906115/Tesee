package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/cpx8906115/Tesee/core/storebase"
)

// Settings is the encrypted settings KV (core/storebase;
// alias keeps identity). Entry is one listed setting.
type Settings = storebase.Settings

type Entry = storebase.Entry

// NewSettings builds the settings store over this app's pool.
// keyB64 (base64, 32 bytes) takes precedence; otherwise the key
// is loaded from, or generated into, keyPath with 0600.
//
// It also attaches the settings AES-256-GCM cipher to the
// store (users.totp_secret encryption, E2) and re-encrypts
// any plaintext TOTP secrets left by older versions in
// place, so a backup dump taken after startup never carries
// a plaintext second-factor secret. The migration is a
// compare-and-swap per row (a concurrent enrolment wins and
// is already encrypted by UpdateUserTOTP); a failure aborts
// startup rather than silently leaving plaintext behind —
// reads still tolerate plaintext (users.go) so a restored
// old dump cannot lock login out before this runs.
func NewSettings(s *Store, keyB64, keyPath string) (*Settings, error) {
	settings, err := storebase.NewSettings(s.pool, "TESEA", keyB64, keyPath)
	if err != nil {
		return nil, err
	}
	s.secretMu.Lock()
	s.secretCipher = settings
	s.secretMu.Unlock()
	if err := s.encryptPlaintextTOTPSecrets(context.Background()); err != nil {
		return nil, fmt.Errorf("encrypt plaintext totp secrets: %w", err)
	}
	return settings, nil
}

// encryptPlaintextTOTPSecrets rewrites every non-empty
// totp_secret that is not already in enc:v1: form.
func (s *Store) encryptPlaintextTOTPSecrets(ctx context.Context) error {
	cipher := s.totpCipher()
	if cipher == nil {
		return ErrTOTPCipherUnavailable
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, totp_secret FROM users
		 WHERE totp_secret <> '' AND totp_secret NOT LIKE 'enc:v1:%'`)
	if err != nil {
		return err
	}
	type pending struct {
		id     int64
		secret string
	}
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.secret); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range list {
		if strings.HasPrefix(p.secret, "enc:v1:") {
			continue
		}
		enc, err := cipher.EncryptValue(p.secret)
		if err != nil {
			return err
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE users SET totp_secret=$2 WHERE id=$1 AND totp_secret=$3`,
			p.id, enc, p.secret); err != nil {
			return err
		}
	}
	return nil
}
