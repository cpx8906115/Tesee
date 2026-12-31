package mediaweb

// Themed shell serving for :8320 (index.html) and :8360
// (music.html), B组: both shells used to be re-rendered per
// request — theme placeholder substitution over the whole
// document plus a fresh BestSpeed gzip pass in the middleware
// (15.8K / 56.8K raw) — with no ETag, so every page load paid
// the full body. The theme values are enum-validated
// (3 modes × 2 dark styles × 2 color styles), so at most 12
// variants exist per shell: each is rendered and precompressed
// (BestCompression) once, then served with ETag/304
// revalidation under the same no-cache policy as before. A
// theme change changes the ETag, so a revalidating client
// never keeps a stale-theme shell; the shell itself carries
// no per-user data (login state is probed via the API), so
// this stays on the unauthenticated path exactly as before.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/cpx8906115/Tesee/core/httpx"
)

// themePlaceholder is where the saved appearance theme is
// injected into both shells' first frame.
const themePlaceholder = "/*__TESEA_THEME__*/"

type shellVariant struct {
	raw  []byte
	gz   []byte
	etag string
}

// themedShell is one shell document plus its rendered theme
// variants, built lazily and kept for the process lifetime
// (bounded by the 12 enum combinations).
type themedShell struct {
	name        string // "8320" / "8360", ETag prefix
	fingerprint string // content fingerprint, ETag component
	version     string // C3: PWA icon ?v=<version>, same on 8220/8320/8360
	body        string // shell with themePlaceholder intact

	mu       sync.Mutex
	variants map[string]*shellVariant
}

// newThemedShell builds a shell server. fingerprint identifies
// the shell content (and, on :8320, the fingerprinted assets
// it references) for the ETag; empty hashes the body itself
// (:8360, whose shell is self-contained).
func newThemedShell(name, fingerprint string, body []byte) *themedShell {
	if fingerprint == "" {
		sum := sha256.Sum256(body)
		fingerprint = hex.EncodeToString(sum[:])[:10]
	}
	return &themedShell{
		name: name, fingerprint: fingerprint, body: string(body),
		variants: map[string]*shellVariant{},
	}
}

// adminURLSetting returns the saved public_url origin (the
// :8220 admin address) for cross-surface jumps. Behind a
// reverse proxy the music page's hostname:8220 is not the
// admin port (2026-12-30: landed on Tesen's 404), so the
// shell carries the configured origin instead of letting
// the page derive it from its own hostname. Empty/invalid
// returns "" and the page falls back to hostname:8220.
func (d Deps) adminURLSetting(ctx context.Context) string {
	if d.Settings == nil {
		return ""
	}
	vals, err := d.Settings.GetMany(ctx, []string{"public_url"})
	if err != nil {
		return ""
	}
	return httpx.ParseAdminOrigin(vals["public_url"])
}

// variant returns the rendered+precompressed shell for one
// theme combination, building it on first use.
func (s *themedShell) variant(mode, darkStyle, colorStyle, adminURL string) *shellVariant {
	key := mode + "/" + darkStyle + "/" + colorStyle + "/" + adminURL
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.variants[key]; ok {
		return v
	}
	adminJSON, _ := json.Marshal(adminURL)
	version := s.version
	if version == "" {
		version = "dev"
	}
	raw := []byte(strings.ReplaceAll(strings.Replace(s.body, themePlaceholder,
		`window.__teseaTheme={mode:"`+mode+`",darkStyle:"`+darkStyle+
			`",colorStyle:"`+colorStyle+`"};window.__teseaAdminURL=`+
			string(adminJSON)+`;`, 1), "__TESEA_VERSION__", version))
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = gz.Write(raw)
	_ = gz.Close()
	adminSum := sha256.Sum256([]byte(adminURL))
	v := &shellVariant{
		raw: raw, gz: buf.Bytes(),
		etag: `"` + s.name + "-" + s.fingerprint + "-" + version + "-" +
			mode + "-" + darkStyle + "-" + colorStyle + "-" +
			hex.EncodeToString(adminSum[:])[:8] + `"`,
	}
	s.variants[key] = v
	return v
}

// serve writes the shell for the currently saved theme with
// ETag/304 + precompressed gzip (identity for Range /
// non-gzip clients). Theme reads ride the settings store's
// 5s read cache with in-process write invalidation, so a
// theme saved on :8220 shows up here within that bound and
// immediately changes the ETag once read.
func (s *themedShell) serve(w http.ResponseWriter, r *http.Request, d Deps) {
	mode, darkStyle, colorStyle := d.themeSettings(r.Context())
	v := s.variant(mode, darkStyle, colorStyle, d.adminURLSetting(r.Context()))
	httpx.ServeETaggedGzip(w, r, v.etag,
		"text/html; charset=utf-8", "no-cache", v.raw, v.gz)
}

// serveTheme is GET /api/theme on both ports: the saved
// appearance theme (not sensitive, unauthenticated as before).
// private+no-cache with an ETag over the three enum values:
// an open tab regaining focus revalidates and gets a bodyless
// 304 unless the theme actually changed, instead of a fresh
// JSON body every time. No max-age: a theme change must be
// picked up on the next focus, not after a TTL.
func (d Deps) serveTheme(w http.ResponseWriter, r *http.Request) {
	mode, darkStyle, colorStyle := d.themeSettings(r.Context())
	etag := `"theme-` + mode + "-" + darkStyle + "-" + colorStyle + `"`
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", etag)
	if httpx.IfNoneMatch(r, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httpx.WriteJSON(w, 200, map[string]string{
		"mode": mode, "darkStyle": darkStyle, "colorStyle": colorStyle,
	})
}
