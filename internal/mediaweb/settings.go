package mediaweb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/internal/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Settings API (admin-only): GET lists every stored key with secret
// values masked (store.List); PUT is whitelist-only — keys are
// exactly the ones Tesea code reads, so arbitrary keys (including
// internal ones like server_id) are rejected with 400. Whether a
// key is stored encrypted is decided here, not by the client: the
// body's legacy "secret" flag is ignored.

type settingSpec struct {
	secret   bool
	validate func(string) error // nil = any value
}

func intRange(min, max int) func(string) error {
	return func(v string) error {
		if strings.TrimSpace(v) == "" {
			return nil // empty = back to code default
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < min || n > max {
			return fmt.Errorf("must be an integer %d-%d", min, max)
		}
		return nil
	}
}

func bool01(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "1", "true", "false":
		return nil
	}
	return fmt.Errorf("must be 0 or 1")
}

func enumOf(values ...string) func(string) error {
	return func(v string) error {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			return nil
		}
		for _, want := range values {
			if v == want {
				return nil
			}
		}
		return fmt.Errorf("must be one of %s", strings.Join(values, "|"))
	}
}

func jsonArrayOrEmpty(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal([]byte(v), &arr); err != nil {
		return fmt.Errorf("must be a JSON array")
	}
	return nil
}

func httpURLOrEmpty(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an http(s) URL")
	}
	return nil
}

func maxLen(n int) func(string) error {
	return func(v string) error {
		if len([]rune(v)) > n {
			return fmt.Errorf("too long (max %d chars)", n)
		}
		return nil
	}
}

// settingsWhitelist: every key read by Tesea code (mediaserver
// TMDB, playback cloud-drive tokens/mappings/UA, auto-scan,
// server name). Imported legacy keys stay readable via GET but are
// not writable until code reads them again.
var settingsWhitelist = map[string]settingSpec{
	"tmdb_api_key":                {secret: true},
	"tmdb_base_url":               {validate: httpURLOrEmpty},
	"tmdb_language":               {validate: maxLen(16)},
	"tmdb_rate_ms":                {validate: intRange(0, 10000)},
	"media_auto_scan_hours":       {validate: intRange(0, 720)},
	"media_missing_delete_paused": {validate: bool01},
	"server_name":                 {validate: maxLen(64)},
	"p115_cookie":                 {secret: true},
	"guangya_access_token":        {secret: true},
	"guangya_refresh_token":       {secret: true},
	"guangya_session":             {secret: true},
	"mappings_json":               {validate: jsonArrayOrEmpty},
	"ua_strategy":                 {validate: enumOf("client", "fixed")},
	"ua_fixed":                    {validate: maxLen(512)},
	"url_cache_expire":            {validate: intRange(0, 31536000)},
	"prefetch_next_episode":       {validate: bool01},
	"scan_warm_guangya_cache":     {validate: bool01},
	"collection_auto_backfill":    {validate: bool01},
}

func (d Deps) listSettings(w http.ResponseWriter, r *http.Request) {
	entries, err := d.Settings.List(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if entries == nil {
		entries = []store.Entry{}
	}
	httpx.WriteJSON(w, 200, entries)
}

// putSetting stores one whitelisted key. Secret keys: an empty
// value leaves the stored secret unchanged (masked-form resubmit);
// {"clear":true} deletes the key. Plain keys: empty value stores
// empty (code defaults apply), clear deletes.
func (d Deps) putSetting(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	spec, ok := settingsWhitelist[key]
	if !ok {
		httpx.WriteJSON(w, 400, map[string]string{"error": "unknown setting key: " + key})
		return
	}
	var body struct {
		Value  string `json:"value"`
		Secret bool   `json:"secret"` // legacy, ignored: whitelist decides
		Clear  bool   `json:"clear"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "invalid json"})
		return
	}
	if body.Clear {
		if err := d.Settings.Delete(r.Context(), key); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "cleared": true})
		return
	}
	if spec.validate != nil {
		if err := spec.validate(body.Value); err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": key + " " + err.Error()})
			return
		}
	}
	if spec.secret && strings.TrimSpace(body.Value) == "" {
		httpx.WriteJSON(w, 200, map[string]any{"ok": true, "unchanged": true})
		return
	}
	var err error
	if spec.secret {
		err = d.Settings.SetSecret(r.Context(), key, body.Value)
	} else {
		err = d.Settings.Set(r.Context(), key, body.Value)
	}
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"ok": true})
}
