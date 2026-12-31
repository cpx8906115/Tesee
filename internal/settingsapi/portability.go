package settingsapi

// D3 (2026-12-26 设置架构优化): config export/import + group
// reset-to-default.
//
// Export: POST /api/settings/export {include_secrets,
// passphrase} -> JSON document. Plain keys export as-is.
// Secrets export only when include_secrets AND a passphrase
// (>=8 chars) is given, encrypted AES-256-GCM with a
// PBKDF2-SHA256 derived key (210k iterations, random salt);
// without a passphrase secrets are omitted entirely — a
// plaintext secret export is never produced.
//
// Import: POST /api/settings/import {document, passphrase,
// confirm, confirm_over_limit}. Every key is whitelist +
// validator checked; dangerous-direction and over-soft-cap
// values need the same confirm flags as PUT (B2/B3); each
// applied key is audited (B4). Unknown keys are reported as
// skipped, not fatal. Guest pair is skipped (guest account
// reconciliation owns it; import must not strand it).
//
// Reset: POST /api/settings/reset-group {group, confirm}
// deletes stored rows for the group so registered defaults
// apply again. Secrets in the group are NOT deleted (reset
// must not log the admin out of every drive); they are
// reported as kept. Audited per key.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"crypto/sha256"
	"golang.org/x/crypto/pbkdf2"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

const exportFormat = "tesea-settings-v1"

type exportDoc struct {
	Format    string            `json:"format"`
	Exported  string            `json:"exported_at"`
	Settings  map[string]string `json:"settings"`
	Secrets   string            `json:"secrets_encrypted,omitempty"` // b64 salt|nonce|ciphertext
	SecretKDF string            `json:"secrets_kdf,omitempty"`
}

func deriveKey(passphrase string, salt []byte) []byte {
	return pbkdf2.Key([]byte(passphrase), salt, 210000, 32, sha256.New)
}

func encryptSecrets(passphrase string, plain []byte) (string, error) {
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	block, err := aes.NewCipher(deriveKey(passphrase, salt))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	blob := append(append(salt, nonce...), ct...)
	return base64.StdEncoding.EncodeToString(blob), nil
}

func decryptSecrets(passphrase, encoded string) ([]byte, error) {
	blob, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(blob) < 16+12+1 {
		return nil, fmt.Errorf("密钥包格式不合法")
	}
	salt, nonce, ct := blob[:16], blob[16:28], blob[28:]
	block, err := aes.NewCipher(deriveKey(passphrase, salt))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("口令不对或密钥包已损坏")
	}
	return plain, nil
}

// ExportHandler serves POST /api/settings/export.
func ExportHandler(settings *store.Settings) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IncludeSecrets bool   `json:"include_secrets"`
			Passphrase     string `json:"passphrase"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if body.IncludeSecrets && len(body.Passphrase) < 8 {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": "含密钥导出必须设至少 8 位加密口令（密钥永不明文导出）"})
			return
		}
		ctx := r.Context()
		entries, err := settings.List(ctx)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		doc := exportDoc{Format: exportFormat,
			Exported: time.Now().Format(time.RFC3339),
			Settings: map[string]string{}}
		secrets := map[string]string{}
		for _, e := range entries {
			sp, ok := lookup(e.Key)
			if !ok {
				continue // internal state never exports
			}
			if sp.secret {
				if body.IncludeSecrets && e.HasValue {
					if v, err := settings.Get(ctx, e.Key, ""); err == nil && v != "" {
						secrets[e.Key] = v
					}
				}
				continue
			}
			if e.HasValue {
				doc.Settings[e.Key] = e.Value
			}
		}
		if body.IncludeSecrets && len(secrets) > 0 {
			raw, _ := json.Marshal(secrets)
			enc, err := encryptSecrets(body.Passphrase, raw)
			if err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
				return
			}
			doc.Secrets = enc
			doc.SecretKDF = "pbkdf2-sha256-210k/aes-256-gcm"
		}
		auditSettingChange(ctx, settings, r, "_export", "",
			fmt.Sprintf("plain=%d secrets=%v", len(doc.Settings), body.IncludeSecrets),
			false, false)
		httpx.WriteJSON(w, http.StatusOK, doc)
	}
}

// ImportHandler serves POST /api/settings/import.
func ImportHandler(settings *store.Settings) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Document         exportDoc `json:"document"`
			Passphrase       string    `json:"passphrase"`
			Confirm          bool      `json:"confirm"`
			ConfirmOverLimit bool      `json:"confirm_over_limit"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if body.Document.Format != exportFormat {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": "不是 Tesea 设置导出文件（format 不符）"})
			return
		}
		ctx := r.Context()
		values := map[string]string{}
		for k, v := range body.Document.Settings {
			values[k] = v
		}
		if body.Document.Secrets != "" {
			if body.Passphrase == "" {
				httpx.WriteJSON(w, http.StatusBadRequest,
					map[string]string{"error": "导出文件含加密密钥，请填加密口令"})
				return
			}
			raw, err := decryptSecrets(body.Passphrase, body.Document.Secrets)
			if err != nil {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			var secrets map[string]string
			if json.Unmarshal(raw, &secrets) != nil {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "密钥包损坏"})
				return
			}
			for k, v := range secrets {
				values[k] = v
			}
		}
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// Validate everything before writing anything.
		var skipped []string
		type pending struct{ key, value string }
		var todo []pending
		for _, key := range keys {
			value := strings.TrimSpace(values[key])
			if key == "guest_enabled" || key == "guest_username" {
				skipped = append(skipped, key+"（访客设置不导入）")
				continue
			}
			sp, ok := lookup(key)
			if !ok {
				skipped = append(skipped, key+"（未知键）")
				continue
			}
			if sp.validate != nil {
				if err := sp.validate(value); err != nil {
					httpx.WriteJSON(w, http.StatusBadRequest,
						map[string]string{"error": key + " " + err.Error()})
					return
				}
			}
			oldStored, _ := settings.Get(ctx, key, "")
			oldEff := effectiveValue(oldStored, oldStored != "", key)
			if dangerousChange(key, oldEff, value) && !body.Confirm {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
					"error": "导入含危险变更（" + key + "），需二次确认",
					"code":  "confirm_required"})
				return
			}
			if overSoftCap(key, value) && !body.ConfirmOverLimit {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
					"error": "导入含超软上限值（" + key + "），需二次确认",
					"code":  "confirm_over_limit_required"})
				return
			}
			todo = append(todo, pending{key, value})
		}
		applied := 0
		for _, p := range todo {
			sp, _ := lookup(p.key)
			oldStored, _ := settings.Get(ctx, p.key, "")
			oldEff := effectiveValue(oldStored, oldStored != "", p.key)
			var err error
			switch {
			case sp.secret:
				if p.value == "" {
					continue
				}
				err = settings.SetSecret(ctx, p.key, p.value)
			case p.value == "":
				err = settings.Delete(ctx, p.key)
			default:
				v := p.value
				if boolKeys[p.key] {
					if boolx.Parse(v, false) {
						v = "1"
					} else {
						v = "0"
					}
				}
				err = settings.Set(ctx, p.key, v)
			}
			if err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError,
					map[string]string{"error": "导入 " + p.key + " 失败（已应用 " +
						fmt.Sprint(applied) + " 项）"})
				return
			}
			auditSettingChange(ctx, settings, r, p.key, oldEff, p.value, sp.secret, p.value == "")
			applied++
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "applied": applied, "skipped": skipped})
	}
}

// ResetGroupHandler serves POST /api/settings/reset-group.
func ResetGroupHandler(settings *store.Settings) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Group   string `json:"group"`
			Confirm bool   `json:"confirm"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		keys, ok := SettingGroups[body.Group]
		if !ok {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "未知设置分组"})
			return
		}
		if !body.Confirm {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"error": "恢复默认需二次确认（confirm=true）", "code": "confirm_required"})
			return
		}
		ctx := r.Context()
		reset, keptSecrets := 0, 0
		for _, key := range keys {
			if key == "guest_enabled" || key == "guest_username" {
				continue
			}
			sp, _ := lookup(key)
			if sp.secret {
				keptSecrets++
				continue
			}
			oldStored, _ := settings.Get(ctx, key, "")
			if oldStored == "" {
				continue
			}
			if err := settings.Delete(ctx, key); err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
				return
			}
			auditSettingChange(ctx, settings, r, key,
				effectiveValue(oldStored, true, key), Defaults[key], false, true)
			reset++
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "reset": reset, "kept_secrets": keptSecrets})
	}
}
