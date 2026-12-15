package migrate

// Tesee (Python) encrypts settings secrets with Fernet
// (app/crypto.py): stored as "enc:<fernet-token>", key in
// <data_dir>/secret.key (urlsafe-base64, 32 bytes = 16 signing +
// 16 encryption). Tesea uses AES-256-GCM ("enc:v1:", store/settings.go),
// so import decrypts with the old key and re-encrypts with the new
// one. Plaintext never appears in reports or logs.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Fernet decrypts Tesee "enc:" values.
type Fernet struct {
	signKey []byte
	encKey  []byte
}

// LoadFernetKey reads a Tesee secret.key file (read-only).
func LoadFernetKey(path string) (*Fernet, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read source secret key: %w", err)
	}
	return ParseFernetKey(strings.TrimSpace(string(raw)))
}

// ParseFernetKey parses the urlsafe-base64 32-byte Fernet key.
func ParseFernetKey(s string) (*Fernet, error) {
	key, err := base64.URLEncoding.DecodeString(s)
	if err != nil {
		// Tolerate missing padding.
		key, err = base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil, errors.New("source secret key: not urlsafe base64")
		}
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("source secret key: %d bytes, want 32", len(key))
	}
	return &Fernet{signKey: key[:16], encKey: key[16:]}, nil
}

// Decrypt decrypts one "enc:<token>" value. Values without the prefix
// are legacy plaintext and returned as-is (mirrors app/crypto.py).
func (f *Fernet) Decrypt(stored string) (string, error) {
	if !strings.HasPrefix(stored, "enc:") {
		return stored, nil
	}
	token := strings.TrimPrefix(stored, "enc:")
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return "", errors.New("fernet: token not base64")
		}
	}
	// 0x80 | timestamp(8) | IV(16) | AES-128-CBC ciphertext | HMAC(32)
	if len(raw) < 1+8+16+16+32 || raw[0] != 0x80 {
		return "", errors.New("fernet: malformed token")
	}
	body, mac := raw[:len(raw)-32], raw[len(raw)-32:]
	h := hmac.New(sha256.New, f.signKey)
	h.Write(body)
	if !hmac.Equal(h.Sum(nil), mac) {
		return "", errors.New("fernet: HMAC mismatch (wrong source key?)")
	}
	iv := body[9:25]
	ct := body[25:]
	if len(ct)%aes.BlockSize != 0 {
		return "", errors.New("fernet: ciphertext not block aligned")
	}
	block, err := aes.NewCipher(f.encKey)
	if err != nil {
		return "", err
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(pt, ct)
	// PKCS7 unpad.
	pad := int(pt[len(pt)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(pt) {
		return "", errors.New("fernet: bad padding")
	}
	for _, b := range pt[len(pt)-pad:] {
		if int(b) != pad {
			return "", errors.New("fernet: bad padding")
		}
	}
	return string(pt[:len(pt)-pad]), nil
}
