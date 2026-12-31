package httpx

// Shared embedded-static-asset serving for the two frontends
// (admin :8220 internal/web and media web :8320
// internal/mediaweb). Both UIs keep their own assets, shells and
// ports; only the mechanics live here so they cannot drift:
// content-hash fingerprint (a JS/CSS-only fix between versions
// busts caches too), precompressed gzip variants built once at
// startup (the gzip middleware no longer recompresses the JS/CSS
// on every page load), immutable caching for fingerprinted
// (?v=<fingerprint>) requests, and ETag/304 revalidation for
// unversioned ones.

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
)

// StaticAssets is one frontend's fingerprinted static tree.
// Root is the embed FS containing a static/ directory;
// fingerprint lists root-relative paths hashed in order (the
// order is part of the fingerprint: callers keep their historical
// order so an unchanged tree keeps its version); precompress
// lists names under static/ to hold in memory with a gzip
// variant (the big text assets).
type StaticAssets struct {
	// Version is the 10-hex-char content fingerprint, referenced
	// as ?v=<Version> by shells/manifests/service workers.
	Version string

	raw   map[string][]byte // precompressed names, identity bytes
	gz    map[string][]byte // precompressed names, gzip bytes
	files http.Handler      // FileServerFS over static/, prefix-stripped
}

// NewStaticAssets fingerprints and precompresses at construction
// (startup / handler build). Missing fingerprint files hash as
// empty and missing precompress files are skipped, matching the
// per-frontend code this replaced: a packaging mistake surfaces
// as a 404 from the file server, not a startup crash.
func NewStaticAssets(root fs.FS, fingerprint, precompress []string) *StaticAssets {
	s := &StaticAssets{
		raw: map[string][]byte{},
		gz:  map[string][]byte{},
	}
	h := sha256.New()
	for _, name := range fingerprint {
		raw := readAsset(root, name)
		h.Write(raw)
		// Icons ship as .b64 in clean checkouts (binary-safe
		// snapshot; Docker decodes at build time). Serve the
		// decoded bytes from memory so a source run does not
		// 404 PWA icons, and hash the decoded bytes either
		// way so the fingerprint is packaging-independent.
		if strings.HasSuffix(name, ".png") && len(raw) > 0 {
			if _, err := fs.ReadFile(root, name); err != nil {
				s.raw[strings.TrimPrefix(name, "static/")] = raw
			}
		}
	}
	s.Version = hex.EncodeToString(h.Sum(nil))[:10]
	for _, name := range precompress {
		raw, err := fs.ReadFile(root, "static/"+name)
		if err != nil {
			continue
		}
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		_, _ = gz.Write(raw)
		_ = gz.Close()
		s.raw[name] = raw
		s.gz[name] = buf.Bytes()
	}
	if sub, err := fs.Sub(root, "static"); err == nil {
		s.files = http.StripPrefix("/static/", http.FileServerFS(sub))
	}
	return s
}

// ETag is the validator for one asset name (or a shell/index
// pseudo-name): "<version>-<name>", quoted per RFC 9110.
func (s *StaticAssets) ETag(name string) string {
	return `"` + s.Version + "-" + name + `"`
}

// staticContentType covers the asset kinds both frontends ship;
// anything else falls through to the file server's detection.
func staticContentType(name string) string {
	switch {
	case strings.HasSuffix(name, ".js"):
		return "text/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".css"):
		return "text/css; charset=utf-8"
	case strings.HasSuffix(name, ".html"):
		return "text/html; charset=utf-8"
	case strings.HasSuffix(name, ".json"):
		return "application/json"
	case strings.HasSuffix(name, ".webmanifest"):
		return "application/manifest+json"
	case strings.HasSuffix(name, ".svg"):
		return "image/svg+xml"
	case strings.HasSuffix(name, ".txt"):
		return "text/plain; charset=utf-8"
	}
	return ""
}

// etagSafeName reports whether name can ride inside a quoted
// ETag header value (a crafted /static/ path must not break the
// header). Unsafe names simply get no ETag.
func etagSafeName(name string) bool {
	return !strings.ContainsAny(name, "\"\\\r\n")
}

// AcceptsGzip reports whether Accept-Encoding permits a gzip
// response: an explicit gzip token with q>0, or a * token with
// q>0 and no explicit gzip;q=0 refusal. (A substring check
// would gzip for "gzip;q=0" and for unrelated tokens that
// merely contain the letters.)
func AcceptsGzip(r *http.Request) bool {
	star := false
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		token, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		q := 1.0
		for _, p := range strings.Split(params, ";") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(p), "q="); ok {
				if f, err := strconv.ParseFloat(v, 64); err == nil {
					q = f
				}
			}
		}
		switch strings.ToLower(strings.TrimSpace(token)) {
		case "gzip":
			return q > 0
		case "*":
			star = q > 0
		}
	}
	return star
}

// IfNoneMatch reports whether the request's If-None-Match
// matches etag: exact, weak (W/) and list forms, plus *.
// Exported for handlers that mint their own ETags (e.g. the
// mediaweb /api/theme validator) so the matching rules cannot
// drift from the static layer's.
func IfNoneMatch(r *http.Request, etag string) bool {
	return ifNoneMatch(r, etag)
}

// ifNoneMatch is IfNoneMatch (kept unexported for the call
// sites below).
func ifNoneMatch(r *http.Request, etag string) bool {
	for _, part := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		part = strings.TrimSpace(part)
		if part == "*" || part == etag || part == "W/"+etag {
			return true
		}
	}
	return false
}

// Handler serves GET /static/... : fingerprinted requests are
// immutable for a year, unversioned ones revalidate via ETag;
// precompressed assets serve their gzip variant to clients that
// accept it, everything else falls to the embedded file server.
func (s *StaticAssets) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/static/")
		if name == "" || strings.HasSuffix(name, "/") {
			// No directory listings of the asset tree.
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") == s.Version {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if etagSafeName(name) {
			etag := s.ETag(name)
			w.Header().Set("ETag", etag)
			if ifNoneMatch(r, etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		if raw, ok := s.raw[name]; ok {
			if ct := staticContentType(name); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Add("Vary", "Accept-Encoding")
			// Range requests get the identity variant (the
			// range itself is ignored, as before: a full 200
			// is always a legal answer to Range, but byte
			// offsets must never be read against gzip bytes
			// the client asked to slice as identity).
			if gz, ok := s.gz[name]; ok && len(gz) < len(raw) &&
				r.Header.Get("Range") == "" && AcceptsGzip(r) {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
				if r.Method != http.MethodHead {
					_, _ = w.Write(gz)
				}
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(raw)
			}
			return
		}
		if s.files != nil {
			s.files.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

// ServeETagged writes one in-memory document (SPA index, page
// shell) with ETag/304 revalidation under the given cache
// policy. The surrounding gzip middleware still applies by
// content type.
func ServeETagged(w http.ResponseWriter, r *http.Request, etag, contentType, cacheControl string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	if ifNoneMatch(r, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// ServeETaggedGzip is ServeETagged for a document held in both
// identity and precompressed-gzip form (the :8320/:8360 themed
// shells): ETag/304 revalidation first, then the gzip variant
// for clients that accept it, so the surrounding gzip
// middleware neither recompresses per request (it skips
// already-encoded responses) nor is needed for the shell at
// all. Range requests and a gzip variant that is not actually
// smaller fall back to identity; HEAD sends headers only.
func ServeETaggedGzip(w http.ResponseWriter, r *http.Request, etag, contentType, cacheControl string, raw, gz []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	w.Header().Add("Vary", "Accept-Encoding")
	if ifNoneMatch(r, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := raw
	if len(gz) > 0 && len(gz) < len(raw) &&
		r.Header.Get("Range") == "" && AcceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		body = gz
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// readAsset reads one embedded asset, decoding the .b64 copy
// when the binary itself is absent (clean-checkout icons).
// Missing both ways hashes/serves as empty, as before.
func readAsset(root fs.FS, name string) []byte {
	raw, err := fs.ReadFile(root, name)
	if err == nil {
		return raw
	}
	enc, err := fs.ReadFile(root, name+".b64")
	if err != nil {
		return nil
	}
	raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(enc)))
	if err != nil {
		return nil
	}
	return raw
}
