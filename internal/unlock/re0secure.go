package unlock

// RE0 secure-session transport, ported from Tesee
// app/tesee/clients/re0.py (protocol reverse-engineered 2026-12-11
// from the site JS chunk + WASM hdh_security):
//
//   - Handshake POST /api/public/security/session/handshake:
//     X25519 ephemeral public key + ua_fingerprint (SHA256 hex) +
//     millisecond ts + bind_token + PoW (SHA256("{pub_b64}:{ts}:" +
//     nonce36) with >= 16 leading zero bits).
//   - Key derivation HKDF-SHA256(ikm=X25519 shared, salt=cid,
//     info="hdh/v1"): enc_key=OKM[0:32] (AES-256-GCM),
//     sign_key=OKM[32:64] (HMAC).
//   - Request signature headers X-HDH-Cid/TS/Nonce/Sig/Kid=1:
//     Sig=HMAC-SHA256(sign_key,
//     "METHOD\nsigningPath\nTS\nNONCE\nsha256hex(body)\nCID\nUID\n1").
//     signingPath is pathname + canonical query (numeric keys
//     ascending first, the rest in sent order; key/value
//     percent-decoded then re-encoded with RFC3986 unreserved).
//   - Responses with X-HDH-Enc carry base64(nonce12 || AES-256-GCM
//     ciphertext+tag); X-HDH-RSig =
//     HMAC-SHA256(sign_key, "{pathname}|{status}|{rts}|{sha256hex(body)}")
//     is verified when present, and sensitive paths without it are
//     discarded.
//   - 401 session codes re-handshake once; stale_ts calibrates the
//     clock; replay retries with a fresh nonce; auth failures try
//     refresh, then one re-login when credentials are configured.
//   - Login POST /api/public/auth/login (signed, plaintext password
//     to the backend API — base64 transport is only the web Server
//     Action layer, verified in Tesee 2026-12-11); afterwards the
//     session re-handshakes with the returned bindSecret.
//   - Sensitive operations may demand an Action Proof (ap-v1):
//     challenge from POST /api/customer/action-proof/challenge,
//     solved with the SHA256-derived tables + AES S-box custom
//     block cipher, returned as X-Action-Proof headers.
//
// Login state is injected by the caller through RE0 fields:
// Username/Password, SessionJSON (Tesee re0_session format), and/or
// a Cookie header. OnSession, when set, receives the updated
// session JSON after every change so the caller can persist it to
// its secret store; this package never reads settings itself.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	re0UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	re0Languages = "zh-CN,en-US"

	re0HandshakePath = "/api/public/security/session/handshake"
	re0TimePath      = "/api/public/security/time"
	re0LoginPath     = "/api/public/auth/login"
	re0RefreshPath   = "/api/public/auth/refresh"
	re0ChallengePath = "/api/customer/action-proof/challenge"
)

var (
	re0SessionCodes = map[string]bool{
		"invalid_session": true, "missing_signature": true,
		"signature_invalid": true, "session_user_mismatch": true,
	}
	re0ProofActions   = []string{"resource_unlock", "unlock_resource", "unlock", "resources_unlock"}
	re0SensitiveExact = map[string]bool{
		"/api/customer/user/checkin":           true,
		"/api/customer/user/change-email":      true,
		"/api/customer/user/change-email-code": true,
		"/api/customer/user/change-password":   true,
		"/api/customer/user/current":           true,
		"/api/customer/points-logs":            true,
		"/api/customer/site-data":              true,
	}
	re0SensitiveUnlockRe = regexp.MustCompile(
		`^/api/customer/(resources|music_resources|tv-follow/packs)/[^/]+/unlock$`)
	re0NumericKeyRe = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	re0UIDRe        = regexp.MustCompile(`^[1-9][0-9]*$`)
)

// ---------------------------------------------------------------------
// Pure protocol primitives (mock-vector tested against re0.py)
// ---------------------------------------------------------------------

func re0HKDFSHA256(ikm, salt, info []byte, length int) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	prk := mac.Sum(nil)
	var okm, block []byte
	for counter := byte(1); len(okm) < length; counter++ {
		mac = hmac.New(sha256.New, prk)
		mac.Write(block)
		mac.Write(info)
		mac.Write([]byte{counter})
		block = mac.Sum(nil)
		okm = append(okm, block...)
	}
	return okm[:length]
}

func re0DeriveSessionKeys(shared []byte, cid string) (encKey, signKey []byte) {
	okm := re0HKDFSHA256(shared, []byte(cid), []byte("hdh/v1"), 64)
	return okm[0:32], okm[32:64]
}

func re0UAFingerprint() string {
	sum := sha256.Sum256([]byte(re0UserAgent + "|" + re0Languages))
	return hex.EncodeToString(sum[:])
}

func re0Base36(n int64) string {
	if n == 0 {
		return "0"
	}
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	var out []byte
	for n > 0 {
		out = append([]byte{digits[n%36]}, out...)
		n /= 36
	}
	return string(out)
}

func re0LeadingZeroBits(digest []byte) int {
	bits := 0
	for _, b := range digest {
		if b == 0 {
			bits += 8
			continue
		}
		for b&0x80 == 0 {
			bits++
			b <<= 1
		}
		break
	}
	return bits
}

// re0SolvePoW finds the base36 nonce whose
// SHA256("{pub_b64}:{ts}:" + nonce) has >= bits leading zero bits.
func re0SolvePoW(ctx context.Context, clientPubB64 string, ts int64, bits int) (string, error) {
	prefix := fmt.Sprintf("%s:%d:", clientPubB64, ts)
	for nonce := int64(0); ; nonce++ {
		if nonce&0xfff == 0 && nonce > 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		text := re0Base36(nonce)
		sum := sha256.Sum256([]byte(prefix + text))
		if re0LeadingZeroBits(sum[:]) >= bits {
			return text, nil
		}
	}
}

func re0DecodeComponent(text string) string {
	// Python unquote_plus: '+' is a space, %XX decoded, invalid
	// sequences left as-is / replaced.
	decoded, err := url.QueryUnescape(text)
	if err != nil {
		return strings.ReplaceAll(text, "+", " ")
	}
	return decoded
}

func re0EncodeComponent(text string) string {
	var b strings.Builder
	for _, c := range []byte(text) {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func re0IsNumericKey(key string) bool {
	if !re0NumericKeyRe.MatchString(key) {
		return false
	}
	n, err := strconv.ParseUint(key, 10, 64)
	return err == nil && n < 1<<32
}

// re0CanonicalQuery canonicalises a raw query string: numeric keys
// ascending first, the rest in first-seen order, values grouped by
// key in sent order, everything decoded then RFC3986 re-encoded.
func re0CanonicalQuery(query string) string {
	if query == "" {
		return ""
	}
	groups := map[string][]string{}
	var order []string
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		rawKey, rawVal, _ := strings.Cut(pair, "=")
		key, val := re0DecodeComponent(rawKey), re0DecodeComponent(rawVal)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], val)
	}
	return re0CanonicalFromGroups(groups, order)
}

func re0CanonicalFromGroups(groups map[string][]string, order []string) string {
	var numeric, rest []string
	for _, k := range order {
		if re0IsNumericKey(k) {
			numeric = append(numeric, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.Slice(numeric, func(i, j int) bool {
		a, _ := strconv.ParseUint(numeric[i], 10, 64)
		b, _ := strconv.ParseUint(numeric[j], 10, 64)
		return a < b
	})
	var parts []string
	for _, key := range append(numeric, rest...) {
		for _, val := range groups[key] {
			parts = append(parts, re0EncodeComponent(key)+"="+re0EncodeComponent(val))
		}
	}
	return strings.Join(parts, "&")
}

// re0CanonicalSigningPath builds (pathname, canonicalQuery,
// signingPath) for a path plus decoded query values. Non-numeric
// keys are sent in alphabetical order (url.Values has no order);
// the server canonicalises the received query the same way, so
// signing exactly what is sent stays consistent.
func re0CanonicalSigningPath(path string, query url.Values) (string, string, string) {
	pathname := path
	rawQuery := ""
	if i := strings.Index(path, "?"); i >= 0 {
		pathname, rawQuery = path[:i], path[i+1:]
	}
	var canon string
	if len(query) > 0 {
		keys := make([]string, 0, len(query))
		for k := range query {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		canon = re0CanonicalFromGroups(map[string][]string(query), keys)
	} else if rawQuery != "" {
		canon = re0CanonicalQuery(rawQuery)
	}
	signing := pathname
	if canon != "" {
		signing += "?" + canon
	}
	return pathname, canon, signing
}

func re0SignRequest(signKey []byte, method, signingPath, ts, nonce string,
	body []byte, cid, uid string) string {
	bodyHash := sha256.Sum256(body)
	msg := strings.Join([]string{
		strings.ToUpper(method), signingPath, ts, nonce,
		hex.EncodeToString(bodyHash[:]), cid, uid, "1",
	}, "\n")
	mac := hmac.New(sha256.New, signKey)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

func re0VerifyResponseSignature(signKey []byte, pathname string, status int,
	rts string, body []byte, rsig string) bool {
	bodyHash := sha256.Sum256(body)
	msg := fmt.Sprintf("%s|%d|%s|%s", pathname, status, rts,
		hex.EncodeToString(bodyHash[:]))
	mac := hmac.New(sha256.New, signKey)
	mac.Write([]byte(msg))
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected),
		[]byte(strings.ToLower(strings.TrimSpace(rsig))))
}

func re0B64DecodeLoose(value string) ([]byte, error) {
	text := strings.TrimSpace(value)
	if pad := len(text) % 4; pad != 0 {
		text += strings.Repeat("=", 4-pad)
	}
	if raw, err := base64.StdEncoding.DecodeString(text); err == nil {
		return raw, nil
	}
	return base64.URLEncoding.DecodeString(text)
}

// re0EncryptQueryPayload builds the encrypted /resources query
// payload: base64(nonce12 || AES-256-GCM(JSON)).
func re0EncryptQueryPayload(encKey []byte, payload map[string]any) (string, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	return base64.StdEncoding.EncodeToString(append(nonce, ct...)), nil
}

func re0DecryptResponseBody(encKey, body []byte) ([]byte, error) {
	text := strings.TrimSpace(string(body))
	if strings.HasPrefix(text, `"`) {
		var parsed string
		if json.Unmarshal([]byte(text), &parsed) == nil {
			text = parsed
		}
	}
	raw, err := re0B64DecodeLoose(text)
	if err != nil || len(raw) < 28 {
		return nil, re0ManualError("decrypt_failed", "影巢响应解密失败")
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, re0ManualError("decrypt_failed", "影巢响应解密失败")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, re0ManualError("decrypt_failed", "影巢响应解密失败")
	}
	plain, err := gcm.Open(nil, raw[:12], raw[12:], nil)
	if err != nil {
		return nil, re0ManualError("decrypt_failed", "影巢响应解密失败")
	}
	return plain, nil
}

func re0IsSensitivePath(pathname string) bool {
	if re0SensitiveExact[pathname] {
		return true
	}
	for p := range re0SensitiveExact {
		if strings.HasPrefix(pathname, p+"/") {
			return true
		}
	}
	return re0SensitiveUnlockRe.MatchString(pathname)
}

func re0ManualError(code, msg string) *Error {
	e := newError(SourceRE0, KindManual, msg)
	e.Code = code
	return e
}

// ---------------------------------------------------------------------
// Action Proof (ap-v1)
// ---------------------------------------------------------------------

// Standard AES S-box (site JS constant, byte-identical in re0.py).
var re0SBox = func() []byte {
	raw, _ := hex.DecodeString(
		"637c777bf26b6fc53001672bfed7ab76ca82c97dfa5947f0add4a2af9ca472c0" +
			"b7fd9326363ff7cc34a5e5f171d8311504c723c31896059a071280e2eb27b275" +
			"09832c1a1b6e5aa0523bd6b329e32f8453d100ed20fcb15b6acbbe394a4c58cf" +
			"d0efaafb434d338545f9027f503c9fa851a3408f929d38f5bcb6da2110fff3d2" +
			"cd0c13ec5f974417c4a77e3d645d197360814fdc222a908846eeb814de5e0bdb" +
			"e0323a0a4906245cc2d3ac629195e479e7c8376d8dd54ea96c56f4ea657aae08" +
			"ba78252e1ca6b4c6e8dd741f4bbd8b8a703eb5664803f60e613557b986c11d9e" +
			"e1f8981169d98e949b1e87e9ce5528df8ca1890dbfe6426841992d0fb054bb16")
	return raw
}()

func re0D16(text string) []byte {
	sum := sha256.Sum256([]byte(text))
	return append([]byte(nil), sum[:16]...)
}

func re0Rotl8(value int, shift int) byte {
	shift %= 8
	value &= 255
	if shift == 0 {
		return byte(value)
	}
	return byte(((value << shift) | (value >> (8 - shift))) & 255)
}

type re0ProofTables struct {
	wordTables   [4][256]uint32
	state        []byte
	iv           []byte
	seedMask     []byte
	finalIn      []byte
	finalOut     []byte
	roundKeys    [][]byte
	permutations [][]int
}

func re0BuildProofTables(tableVersion, profile, profileSalt string) *re0ProofTables {
	base := strings.TrimSpace(tableVersion) + ":" +
		strings.TrimSpace(profile) + ":" + strings.TrimSpace(profileSalt)
	t := &re0ProofTables{}
	for i := 0; i < 4; i++ {
		for e := 0; e < 256; e++ {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s:word:%d:%d", base, i, e)))
			t.wordTables[i][e] = uint32(sum[0])<<24 | uint32(sum[1])<<16 |
				uint32(sum[2])<<8 | uint32(sum[3])
		}
	}
	for i := 0; i < 12; i++ {
		t.roundKeys = append(t.roundKeys, re0D16(fmt.Sprintf("%s:round-key:%02d", base, i)))
		perm := make([]int, 16)
		for e := range perm {
			perm[e] = e
		}
		r := re0D16(fmt.Sprintf("%s:perm:%02d", base, i))
		for e := 0; e < 16; e++ {
			n := int(r[e]) % 16
			perm[e], perm[n] = perm[n], perm[e]
		}
		t.permutations = append(t.permutations, perm)
	}
	t.state = re0D16(base + ":state")
	t.iv = re0D16(base + ":iv")
	t.seedMask = re0D16(base + ":seed")
	t.finalIn = re0D16(base + ":final-in")
	t.finalOut = re0D16(base + ":final-out")
	return t
}

func re0ProofCanonical(challenge map[string]any, requestNonce, sessionHint,
	bodyHash, clientCaps string) (string, error) {
	s := func(key, def string) string {
		v, ok := challenge[key]
		if !ok || v == nil {
			return def
		}
		return strings.TrimSpace(stringify(v))
	}
	i := func(key string) int { return toInt(challenge[key], 0) }
	version := s("algorithm_version", "ap-v1")
	if version == "" {
		version = "ap-v1"
	}
	canonical := fmt.Sprintf(
		"v=%s&cid=%s&sn=%s&uid=%d&act=%s&m=%s&p=%s&slug=%s&bh=%s&rh=%s&sh=%s&cc=%s&iat=%d&exp=%d&tv=%s&pf=%s&ps=%s",
		version, s("challenge_id", ""), s("server_nonce", ""), i("user_id"),
		s("action", ""), strings.ToUpper(s("method", "")), s("path_template", ""),
		s("resource_slug", ""), strings.TrimSpace(bodyHash),
		strings.TrimSpace(requestNonce), strings.TrimSpace(sessionHint),
		strings.TrimSpace(clientCaps), i("issued_at"), i("expires_at"),
		s("table_version", ""), s("profile", ""), s("profile_salt", ""))
	if len(canonical) > 1024 {
		return "", re0ManualError("action_proof_canonical_too_long", "影巢行动证明参数过长")
	}
	return canonical, nil
}

func re0ProofEncrypt(canonical string, tables *re0ProofTables) string {
	data := []byte(canonical)
	pad := 16 - len(data)%16
	for i := 0; i < pad; i++ {
		data = append(data, byte(pad))
	}
	stage1 := make([]byte, len(data))
	for i := 0; i < len(data); i += 4 {
		a := tables.wordTables[0][data[i]] ^ tables.wordTables[1][data[i+1]] ^
			tables.wordTables[2][data[i+2]] ^ tables.wordTables[3][data[i+3]]
		stage1[i] = byte(a>>24) ^ tables.state[i%16]
		stage1[i+1] = byte(a>>16) ^ tables.state[(i+1)%16]
		stage1[i+2] = byte(a>>8) ^ tables.state[(i+2)%16]
		stage1[i+3] = byte(a) ^ tables.state[(i+3)%16]
	}
	var out []byte
	prev := append([]byte(nil), tables.iv...)
	for blockStart := 0; blockStart < len(stage1); blockStart += 16 {
		block := stage1[blockStart : blockStart+16]
		r := make([]byte, 16)
		for j := 0; j < 16; j++ {
			r[j] = re0SBox[(block[j]^prev[j]^tables.seedMask[j]^byte(17*j))&255]
		}
		n := 0
		for e := 0; e < 12; e++ {
			a := make([]byte, 16)
			perm, rk := tables.permutations[e], tables.roundKeys[e]
			for i := 0; i < 16; i++ {
				n = (n ^ int(r[i])) & 255
				o := (int(r[perm[i]]) ^ int(rk[i]) ^ n ^ ((13*e + i) & 255)) & 255
				a[i] = re0SBox[o] ^ re0Rotl8(o, (e+i)%7+1)
			}
			r = a
		}
		blockOut := make([]byte, 16)
		for j := 0; j < 16; j++ {
			blockOut[j] = re0Rotl8(
				int(re0SBox[re0Rotl8(int(r[j]^tables.finalIn[j]),
					int(tables.finalIn[j])%7+1)]^tables.finalOut[j]),
				int(tables.finalOut[j])%5+1)
		}
		out = append(out, blockOut...)
		prev = blockOut
	}
	return hex.EncodeToString(out)
}

// re0SolveActionProof solves an ap-v1 challenge and returns the
// headers to carry back on the sensitive request.
func (c *RE0) re0SolveActionProof(challenge map[string]any, sessionHint,
	requestNonce, bodyHash string) (map[string]string, error) {
	if challenge == nil || stringify(challenge["challenge_id"]) == "" {
		return nil, re0ManualError("action_proof_challenge_invalid", "影巢行动证明挑战无效")
	}
	tableVersion := strings.TrimSpace(stringify(challenge["table_version"]))
	profile := strings.TrimSpace(stringify(challenge["profile"]))
	profileSalt := strings.TrimSpace(stringify(challenge["profile_salt"]))
	cacheKey := tableVersion + ":" + profile + ":" + profileSalt
	c.secureMu.Lock()
	if c.proofTablesCache == nil {
		c.proofTablesCache = map[string]*re0ProofTables{}
	}
	tables, ok := c.proofTablesCache[cacheKey]
	if !ok {
		tables = re0BuildProofTables(tableVersion, profile, profileSalt)
		c.proofTablesCache[cacheKey] = tables
	}
	c.secureMu.Unlock()
	canonical, err := re0ProofCanonical(challenge, requestNonce, sessionHint, bodyHash, "")
	if err != nil {
		return nil, err
	}
	algorithm := stringify(challenge["algorithm_version"])
	if algorithm == "" {
		algorithm = "ap-v1"
	}
	return map[string]string{
		"X-Action-Proof":     re0ProofEncrypt(canonical, tables),
		"X-Action-Challenge": stringify(challenge["challenge_id"]),
		"X-Action-Nonce":     requestNonce,
		"X-Action-Algorithm": algorithm,
	}, nil
}

// ---------------------------------------------------------------------
// Session state (Tesee re0_session JSON format)
// ---------------------------------------------------------------------

type re0SecureSession struct {
	CID           string            `json:"cid"`
	ExpiresAtMs   int64             `json:"expires_at_ms"`
	EncKey        string            `json:"enc_key"`
	SignKey       string            `json:"sign_key"`
	UID           string            `json:"uid"`
	BindSecret    string            `json:"bind_secret"`
	Cookies       map[string]string `json:"cookies"`
	ClockOffsetMs int64             `json:"clock_offset_ms"`

	encKey  []byte
	signKey []byte
}

func (s *re0SecureSession) valid(nowMs int64) bool {
	return s.CID != "" && len(s.encKey) > 0 && len(s.signKey) > 0 &&
		s.ExpiresAtMs-60000 > nowMs
}

func (s *re0SecureSession) clearSecure(keepBind bool) {
	s.CID, s.ExpiresAtMs = "", 0
	s.encKey, s.signKey = nil, nil
	if !keepBind {
		s.BindSecret = ""
	}
}

func (s *re0SecureSession) toJSON() string {
	clone := *s
	clone.EncKey, clone.SignKey = "", ""
	if len(s.encKey) > 0 {
		clone.EncKey = base64.StdEncoding.EncodeToString(s.encKey)
	}
	if len(s.signKey) > 0 {
		clone.SignKey = base64.StdEncoding.EncodeToString(s.signKey)
	}
	if clone.UID == "" {
		clone.UID = "0"
	}
	if clone.Cookies == nil {
		clone.Cookies = map[string]string{}
	}
	raw, _ := json.Marshal(clone)
	return string(raw)
}

func re0SessionFromJSON(raw string) *re0SecureSession {
	s := &re0SecureSession{UID: "0", Cookies: map[string]string{}}
	if strings.TrimSpace(raw) == "" {
		return s
	}
	var parsed re0SecureSession
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return s
	}
	s = &parsed
	if s.Cookies == nil {
		s.Cookies = map[string]string{}
	}
	if s.UID == "" {
		s.UID = "0"
	}
	if parsed.EncKey != "" {
		s.encKey, _ = re0B64DecodeLoose(parsed.EncKey)
	}
	if parsed.SignKey != "" {
		s.signKey, _ = re0B64DecodeLoose(parsed.SignKey)
	}
	return s
}

// secureEnabled reports whether the secure-session transport is in
// play: any injected login state (credentials, session JSON, or a
// Cookie header) turns it on. With no login state at all the client
// keeps the plain unsigned behaviour (mock servers in tests).
func (c *RE0) secureEnabled() bool {
	if c.Username != "" && c.Password != "" {
		return true
	}
	if strings.TrimSpace(c.SessionJSON) != "" {
		return true
	}
	return c.Headers.Get("Cookie") != ""
}

func (c *RE0) configured() bool { return c.Username != "" && c.Password != "" }

// loadSessionLocked initialises session state from SessionJSON and
// the injected Cookie/CSRF headers. Caller holds secureMu.
func (c *RE0) loadSessionLocked() {
	if c.sessionLoaded {
		return
	}
	c.sessionLoaded = true
	c.session = re0SessionFromJSON(c.SessionJSON)
	// Header cookies are the fallback; session-JSON cookies win.
	for _, pair := range strings.Split(c.Headers.Get("Cookie"), ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && name != "" && value != "" {
			if _, exists := c.session.Cookies[name]; !exists {
				c.session.Cookies[name] = value
			}
		}
	}
	if csrf := c.Headers.Get("X-CSRF-TOKEN"); csrf != "" {
		if _, exists := c.session.Cookies["csrf_access_token"]; !exists {
			c.session.Cookies["csrf_access_token"] = csrf
		}
	}
	c.updateUIDLocked()
}

// persistLocked hands the updated session JSON to the caller's
// persistence hook. Caller holds secureMu; the hook must be quick
// and must not call back into the client.
func (c *RE0) persistLocked() {
	if c.OnSession != nil && c.session != nil {
		c.OnSession(c.session.toJSON())
	}
}

// ExportSession returns the current session JSON (Tesee format),
// e.g. for persisting to the re0_session secret.
func (c *RE0) ExportSession() string {
	c.secureMu.Lock()
	defer c.secureMu.Unlock()
	c.loadSessionLocked()
	return c.session.toJSON()
}

func (c *RE0) nowMsLocked() int64 {
	offset := int64(0)
	if c.session != nil {
		offset = c.session.ClockOffsetMs
	}
	return time.Now().UnixMilli() + offset
}

func (c *RE0) updateUIDLocked() {
	if uid := c.session.Cookies["hdh_uid"]; re0UIDRe.MatchString(uid) {
		c.session.UID = uid
		return
	}
	token := c.session.Cookies["token"]
	if parts := strings.Split(token, "."); len(parts) >= 2 {
		if raw, err := re0B64DecodeLoose(parts[1]); err == nil {
			var payload map[string]any
			if json.Unmarshal(raw, &payload) == nil {
				uid := stringify(payload["user_id"])
				if uid == "" {
					uid = stringify(payload["sub"])
				}
				if re0UIDRe.MatchString(uid) {
					c.session.UID = uid
					return
				}
			}
		}
	}
	if token == "" {
		c.session.UID = "0"
	}
}

func (c *RE0) hasAuthCookie() bool {
	c.secureMu.Lock()
	defer c.secureMu.Unlock()
	c.loadSessionLocked()
	return c.session.Cookies["token"] != "" || c.session.Cookies["hdh_uid"] != ""
}

func (c *RE0) baseHeadersLocked() http.Header {
	headers := http.Header{
		"Accept":     {"application/json"},
		"User-Agent": {re0UserAgent},
		"Referer":    {c.base() + "/"},
		"Origin":     {c.base()},
	}
	// Caller headers other than Cookie/CSRF ride along; the session
	// cookie jar is authoritative for those two.
	for k, vs := range c.Headers {
		ck := http.CanonicalHeaderKey(k)
		if ck == "Cookie" || ck == "X-Csrf-Token" {
			continue
		}
		headers[ck] = append([]string(nil), vs...)
	}
	if len(c.session.Cookies) > 0 {
		names := make([]string, 0, len(c.session.Cookies))
		for name, value := range c.session.Cookies {
			if value != "" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, name+"="+c.session.Cookies[name])
		}
		if len(parts) > 0 {
			headers.Set("Cookie", strings.Join(parts, "; "))
		}
	}
	if csrf := c.session.Cookies["csrf_access_token"]; csrf != "" {
		headers.Set("X-CSRF-TOKEN", csrf)
	}
	return headers
}

// collectCookiesLocked folds Set-Cookie headers into the jar.
func (c *RE0) collectCookiesLocked(header http.Header) {
	changed := false
	for _, line := range header["Set-Cookie"] {
		first, _, _ := strings.Cut(line, ";")
		name, value, ok := strings.Cut(strings.TrimSpace(first), "=")
		if !ok || name == "" {
			continue
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if value == "" || strings.Contains(strings.ToLower(line), "max-age=0") {
			if _, exists := c.session.Cookies[name]; exists {
				delete(c.session.Cookies, name)
				changed = true
			}
		} else if c.session.Cookies[name] != value {
			c.session.Cookies[name] = value
			changed = true
		}
	}
	if changed {
		c.updateUIDLocked()
		c.persistLocked()
	}
}

func (c *RE0) collectAuthPayload(data any) {
	tokenVal, _ := findValue(data, "token", "access_token", "jwt", "auth_token")
	csrfVal, _ := findValue(data, "csrf_access_token", "csrf_token", "csrfToken")
	c.secureMu.Lock()
	defer c.secureMu.Unlock()
	c.loadSessionLocked()
	changed := false
	if token := stringify(tokenVal); token != "" && c.session.Cookies["token"] != token {
		c.session.Cookies["token"] = token
		changed = true
	}
	if csrf := stringify(csrfVal); csrf != "" && c.session.Cookies["csrf_access_token"] != csrf {
		c.session.Cookies["csrf_access_token"] = csrf
		changed = true
	}
	if changed {
		c.updateUIDLocked()
		c.persistLocked()
	}
}

// ---------------------------------------------------------------------
// Raw HTTP execution
// ---------------------------------------------------------------------

func (c *RE0) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	// Tesee uses follow_redirects=False: a redirect on a signed
	// request must surface, not be chased with signing headers.
	return &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// doRawSecure performs one HTTP request, folds cookies, decrypts
// X-HDH-Enc bodies and verifies X-HDH-RSig. session may be nil for
// the unsigned handshake/time calls. Transport failures carry
// Code="transport" so the retry loop can tell them apart.
func (c *RE0) doRawSecure(ctx context.Context, method, rawURL string,
	headers http.Header, body []byte, session *re0SecureSession, pathname string) (*rawResponse, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, newError(SourceRE0, KindInvalid, "构造请求失败: "+err.Error())
	}
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if c.Prepare != nil {
		if err := c.Prepare(req); err != nil {
			return nil, err
		}
		// Signing headers are authoritative over Prepare mutations.
		for _, k := range []string{"X-HDH-Cid", "X-HDH-TS", "X-HDH-Nonce", "X-HDH-Sig", "X-HDH-Kid"} {
			if v := headers.Get(k); v != "" {
				req.Header.Set(k, v)
			}
		}
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		e := newError(SourceRE0, KindNetwork, "影巢网络请求失败: "+sanitizeTransportErr(err))
		e.Code = "transport"
		return nil, e
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))

	c.secureMu.Lock()
	c.loadSessionLocked()
	c.collectCookiesLocked(resp.Header)
	c.secureMu.Unlock()

	if session != nil && resp.Header.Get("X-HDH-Enc") != "" {
		plain, derr := re0DecryptResponseBody(session.encKey, raw)
		if derr != nil {
			return nil, derr
		}
		raw = plain
	}
	if session != nil {
		rsig := resp.Header.Get("X-HDH-RSig")
		rts := resp.Header.Get("X-HDH-RTS")
		if rsig != "" {
			if !re0VerifyResponseSignature(session.signKey, pathname,
				resp.StatusCode, rts, raw, rsig) {
				return nil, re0ManualError("response_signature_invalid", "影巢响应验签失败")
			}
		} else if re0IsSensitivePath(pathname) && resp.StatusCode != http.StatusUnauthorized {
			return nil, re0ManualError("missing_response_signature",
				"影巢敏感响应缺少签名，已丢弃")
		}
	}
	out := &rawResponse{Status: resp.StatusCode, Header: resp.Header, Body: raw}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && obj != nil {
		out.JSON, out.JSONOK = obj, true
		return out, nil
	}
	var arr []any
	if json.Unmarshal(raw, &arr) == nil && arr != nil {
		out.JSONArr, out.JSONOK = arr, true
	}
	return out, nil
}

func (c *RE0) sleep(ctx context.Context, d time.Duration) error {
	if c.sleepFn != nil {
		return c.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ---------------------------------------------------------------------
// Handshake / clock / login / refresh
// ---------------------------------------------------------------------

func (c *RE0) syncClock(ctx context.Context) error {
	if err := c.limiter.wait(ctx, c.MinInterval); err != nil {
		return err
	}
	c.secureMu.Lock()
	c.loadSessionLocked()
	headers := c.baseHeadersLocked()
	c.secureMu.Unlock()
	resp, err := c.doRawSecure(ctx, http.MethodGet, c.base()+re0TimePath,
		headers, nil, nil, re0TimePath)
	if err != nil {
		e := newError(SourceRE0, KindNetwork, "影巢时钟同步失败")
		e.Code = "clock_sync_failed"
		return e
	}
	serverMsVal, ok := findValue(resp.JSON, "server_time_ms", "serverTimeMs", "time_ms")
	if !ok {
		e := newError(SourceRE0, KindNetwork, "影巢时钟同步失败")
		e.Code = "clock_sync_failed"
		return e
	}
	c.secureMu.Lock()
	c.session.ClockOffsetMs = int64(toInt(serverMsVal, 0)) - time.Now().UnixMilli()
	c.persistLocked()
	c.secureMu.Unlock()
	return nil
}

// handshakeLocked performs the X25519 handshake. bindToken nil means
// "use the stored bind secret, falling back to empty once on
// rejection"; a non-nil pointer is used verbatim. Caller must NOT
// hold secureMu (network I/O); concurrent handshakes are serialised
// by handshakeMu.
func (c *RE0) handshake(ctx context.Context, bindToken *string) error {
	c.handshakeMu.Lock()
	defer c.handshakeMu.Unlock()
	c.secureMu.Lock()
	c.loadSessionLocked()
	bind := c.session.BindSecret
	c.secureMu.Unlock()
	allowBindFallback := bindToken == nil
	if bindToken != nil {
		bind = *bindToken
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		priv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return re0ManualError("handshake_key_failed", "影巢会话握手密钥协商失败")
		}
		pubB64 := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
		c.secureMu.Lock()
		ts := c.nowMsLocked()
		headers := c.baseHeadersLocked()
		c.secureMu.Unlock()
		powNonce, err := re0SolvePoW(ctx, pubB64, ts, 16)
		if err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]any{
			"client_pub":     pubB64,
			"ua_fingerprint": re0UAFingerprint(),
			"ts":             ts,
			"bind_token":     bind,
			"pow_nonce":      powNonce,
		})
		headers.Set("Content-Type", "application/json")
		if err := c.limiter.wait(ctx, c.MinInterval); err != nil {
			return err
		}
		resp, err := c.doRawSecure(ctx, http.MethodPost,
			c.base()+re0HandshakePath, headers, body, nil, re0HandshakePath)
		if err != nil {
			lastErr = err
			if AsError(err).Code == "transport" && attempt < 2 {
				if serr := c.sleep(ctx, 500*time.Millisecond*time.Duration(attempt+1)); serr != nil {
					return serr
				}
				continue
			}
			return err
		}
		data := asMap(resp.JSON["data"])
		if resp.Status < 300 && data != nil && stringify(data["cid"]) != "" {
			serverPubRaw, derr := re0B64DecodeLoose(stringify(data["server_pub"]))
			if derr != nil {
				return re0ManualError("handshake_key_failed", "影巢会话握手密钥协商失败")
			}
			serverPub, kerr := ecdh.X25519().NewPublicKey(serverPubRaw)
			if kerr != nil {
				return re0ManualError("handshake_key_failed", "影巢会话握手密钥协商失败")
			}
			shared, kerr := priv.ECDH(serverPub)
			if kerr != nil {
				return re0ManualError("handshake_key_failed", "影巢会话握手密钥协商失败")
			}
			cid := stringify(data["cid"])
			encKey, signKey := re0DeriveSessionKeys(shared, cid)
			expires := int64(toInt(data["expires_at"], 0))
			expiresMs := expires
			if expires <= 100_000_000_000 {
				expiresMs = expires * 1000
			}
			c.secureMu.Lock()
			c.session.CID = cid
			c.session.ExpiresAtMs = expiresMs
			c.session.encKey, c.session.signKey = encKey, signKey
			c.session.BindSecret = bind
			c.updateUIDLocked()
			c.persistLocked()
			c.secureMu.Unlock()
			return nil
		}
		code, message := re0CodeMessage(resp)
		if code == "stale_ts" && attempt == 0 {
			if err := c.syncClock(ctx); err != nil {
				return err
			}
			continue
		}
		if bind != "" && allowBindFallback && attempt == 0 &&
			(resp.Status == 400 || resp.Status == 401 || resp.Status == 403) {
			bind = ""
			c.secureMu.Lock()
			c.session.BindSecret = ""
			c.secureMu.Unlock()
			continue
		}
		kind := KindNetwork
		if resp.Status == 403 {
			kind = KindManual
		}
		e := newError(SourceRE0, kind, firstNonEmpty(message, "影巢会话握手失败"))
		e.StatusCode = resp.Status
		e.Code = firstNonEmpty(code, "handshake_failed")
		e.Retryable = resp.Status >= 500
		lastErr = e
		if attempt < 2 && resp.Status >= 500 {
			if serr := c.sleep(ctx, 500*time.Millisecond*time.Duration(attempt+1)); serr != nil {
				return serr
			}
			continue
		}
		return lastErr
	}
	if lastErr != nil {
		return lastErr
	}
	return newError(SourceRE0, KindNetwork, "影巢会话握手失败")
}

func (c *RE0) ensureSession(ctx context.Context) (*re0SecureSession, error) {
	c.secureMu.Lock()
	c.loadSessionLocked()
	if c.session.valid(c.nowMsLocked()) {
		snapshot := *c.session
		c.secureMu.Unlock()
		return &snapshot, nil
	}
	c.secureMu.Unlock()
	if err := c.handshake(ctx, nil); err != nil {
		return nil, err
	}
	c.secureMu.Lock()
	defer c.secureMu.Unlock()
	snapshot := *c.session
	return &snapshot, nil
}

// Login binds the configured username/password: signed login, then
// re-handshake with the returned bindSecret. With a live auth
// cookie it first tries the profile and only re-logs-in on failure.
func (c *RE0) Login(ctx context.Context) (Profile, error) {
	if !c.configured() {
		return Profile{}, newError(SourceRE0, KindNotConfigured, "尚未绑定影巢账号")
	}
	if c.hasAuthCookie() {
		if prof, err := c.profile(ctx, true); err == nil {
			return prof, nil
		}
	}
	return c.loginForce(ctx)
}

func (c *RE0) loginForce(ctx context.Context) (Profile, error) {
	if !c.configured() {
		return Profile{}, newError(SourceRE0, KindNotConfigured, "尚未绑定影巢账号")
	}
	// Serialise logins and mark in-progress so the profile fetch at
	// the end cannot recursively trigger another auto-login when
	// the login response set no auth cookie.
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.secureMu.Lock()
	c.loginInProgress = true
	c.secureMu.Unlock()
	defer func() {
		c.secureMu.Lock()
		c.loginInProgress = false
		c.secureMu.Unlock()
	}()
	empty := ""
	c.secureMu.Lock()
	c.loadSessionLocked()
	for _, name := range []string{"token", "csrf_access_token", "hdh_uid"} {
		delete(c.session.Cookies, name)
	}
	c.session.clearSecure(false)
	c.session.UID = "0"
	c.persistLocked()
	c.secureMu.Unlock()
	if err := c.handshake(ctx, &empty); err != nil {
		return Profile{}, err
	}
	// Backend login takes the plaintext password; base64 +
	// password_transport is only the web Server Action encoding.
	resp, err := c.signedRequest(ctx, http.MethodPost, re0LoginPath, nil,
		map[string]any{"username": c.Username, "password": c.Password},
		re0CallOpts{authRequired: false, allowRecovery: false})
	if err != nil {
		return Profile{}, err
	}
	if !re0RespOK(resp) {
		return Profile{}, re0Raise(resp)
	}
	c.collectAuthPayload(re0RespData(resp))
	bind := re0FindBindSecret(resp)
	c.secureMu.Lock()
	c.session.clearSecure(true)
	if bind != "" {
		c.session.BindSecret = bind
	}
	c.persistLocked()
	c.secureMu.Unlock()
	if err := c.handshake(ctx, &bind); err != nil {
		return Profile{}, err
	}
	c.secureMu.Lock()
	c.updateUIDLocked()
	c.persistLocked()
	c.secureMu.Unlock()
	c.profileMu.Lock()
	c.profileCache = nil
	c.profileMu.Unlock()
	return c.profile(ctx, true)
}

func re0FindBindSecret(resp *rawResponse) string {
	if v, ok := findValue(resp.JSON, "bindSecret", "bind_secret", "bind_token",
		"bindToken", "secure_bind_secret"); ok {
		if s := stringify(v); s != "" {
			return s
		}
	}
	for _, header := range []string{"X-Bind-Secret", "X-HDH-Bind-Secret", "X-Bind-Token"} {
		if v := resp.Header.Get(header); v != "" {
			return v
		}
	}
	return ""
}

func (c *RE0) refreshAuth(ctx context.Context) bool {
	resp, err := c.signedRequest(ctx, http.MethodPost, re0RefreshPath, nil,
		map[string]any{}, re0CallOpts{
			authRequired: false, allowRecovery: false,
			extraHeaders: map[string]string{"x-skip-auth-refresh": "true"},
		})
	if err != nil || !re0RespOK(resp) {
		return false
	}
	c.collectAuthPayload(re0RespData(resp))
	c.profileMu.Lock()
	c.profileCache = nil
	c.profileMu.Unlock()
	return true
}

// ---------------------------------------------------------------------
// Signed request pipeline
// ---------------------------------------------------------------------

type re0CallOpts struct {
	authRequired  bool
	allowRecovery bool
	unlock        bool
	extraHeaders  map[string]string
}

func re0RespOK(resp *rawResponse) bool {
	if resp.Status < 200 || resp.Status >= 300 {
		return false
	}
	if resp.JSON != nil {
		if success, ok := resp.JSON["success"].(bool); ok && !success {
			return false
		}
	}
	return true
}

func re0RespData(resp *rawResponse) any {
	if resp.JSONArr != nil {
		return resp.JSONArr
	}
	if data, ok := resp.JSON["data"]; ok {
		return data
	}
	return resp.JSON
}

// signedRequest performs one logical call. Plain mode (no login
// state injected) is a single unsigned request, exactly as before.
// Secure mode signs, decrypts/verifies, and applies Tesee's
// recovery ladder (re-handshake / clock sync / replay / refresh /
// re-login, each at most once; 429 and transport retried bounded).
func (c *RE0) signedRequest(ctx context.Context, method, path string,
	query url.Values, body any, opts re0CallOpts) (*rawResponse, error) {
	if !c.secureEnabled() {
		lim, interval := &c.limiter, c.MinInterval
		if opts.unlock {
			lim, interval = &c.unlockLimiter, c.UnlockInterval
		}
		if err := lim.wait(ctx, interval); err != nil {
			return nil, err
		}
		u := c.base() + path
		if len(query) > 0 {
			u += "?" + query.Encode()
		}
		var rawBody []byte
		if body != nil {
			rawBody, _ = json.Marshal(body)
		}
		headers := http.Header{
			"Accept":     {"application/json"},
			"User-Agent": {re0UserAgent},
			"Referer":    {c.base() + "/"},
			"Origin":     {c.base()},
		}
		for k, vs := range c.Headers {
			headers[k] = append([]string(nil), vs...)
		}
		var doer httpDoer = c.httpClient()
		if c.Prepare != nil {
			doer = prepareDoer{next: c.httpClient(), prepare: c.Prepare}
		}
		return doJSON(ctx, doer, SourceRE0, method, u, headers, rawBody)
	}

	c.secureMu.Lock()
	loggingIn := c.loginInProgress
	c.secureMu.Unlock()
	if opts.authRequired && !loggingIn && !c.hasAuthCookie() && c.configured() {
		if _, err := c.loginForce(ctx); err != nil {
			return nil, err
		}
	}
	if opts.unlock {
		if err := c.unlockLimiter.wait(ctx, c.UnlockInterval); err != nil {
			return nil, err
		}
	}
	var rehandshaked, clockSynced, replayRetried, authRefreshed, relogged bool
	transportAttempts, throttleAttempts := 0, 0
	for {
		resp, err := c.sendOnceSecure(ctx, method, path, query, body, opts.extraHeaders)
		if err != nil {
			// Unlock POST is non-idempotent: a transport failure
			// may mean points already spent — never re-send.
			if !opts.unlock && AsError(err).Code == "transport" && transportAttempts < 2 {
				transportAttempts++
				if serr := c.sleep(ctx, 500*time.Millisecond*time.Duration(transportAttempts)); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, err
		}
		if resp.Status == http.StatusTooManyRequests && !opts.unlock && throttleAttempts < 2 {
			throttleAttempts++
			retryAfter := toInt(resp.Header.Get("Retry-After"), 0)
			delay := time.Duration(retryAfter) * time.Second
			if delay <= 0 {
				delay = 2 * time.Second * time.Duration(throttleAttempts)
			}
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
			if serr := c.sleep(ctx, delay); serr != nil {
				return nil, serr
			}
			continue
		}
		if resp.Status == http.StatusUnauthorized {
			code, _ := re0CodeMessage(resp)
			switch {
			case re0SessionCodes[code] && !rehandshaked:
				rehandshaked = true
				empty := ""
				c.secureMu.Lock()
				c.loadSessionLocked()
				if code == "session_user_mismatch" {
					c.session.clearSecure(false)
				} else {
					c.session.clearSecure(true)
				}
				c.persistLocked()
				c.secureMu.Unlock()
				var herr error
				if code == "session_user_mismatch" {
					herr = c.handshake(ctx, &empty)
				} else {
					herr = c.handshake(ctx, nil)
				}
				if herr != nil {
					return nil, herr
				}
				continue
			case code == "stale_ts" && !clockSynced:
				clockSynced = true
				if err := c.syncClock(ctx); err != nil {
					return nil, err
				}
				continue
			case code == "replay" && !replayRetried && !opts.unlock:
				// Replay means the original may have been processed;
				// an unlock is never re-sent on it.
				replayRetried = true
				continue
			case opts.authRequired && opts.allowRecovery && !opts.unlock:
				// Auth recovery re-sends the request; for unlock the
				// 401 is returned instead (ledger Fail allows a later
				// fresh attempt, no blind resend of a spend).
				if !authRefreshed {
					authRefreshed = true
					if c.refreshAuth(ctx) {
						continue
					}
				}
				if !relogged && !loggingIn && c.configured() {
					relogged = true
					if _, err := c.loginForce(ctx); err != nil {
						return nil, err
					}
					continue
				}
			}
		}
		return resp, nil
	}
}

func (c *RE0) sendOnceSecure(ctx context.Context, method, path string,
	query url.Values, body any, extraHeaders map[string]string) (*rawResponse, error) {
	session, err := c.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	pathname, canon, signingPath := re0CanonicalSigningPath(path, query)
	rawURL := c.base() + pathname
	if canon != "" {
		rawURL += "?" + canon
	}
	var rawBody []byte
	if body != nil {
		rawBody, _ = json.Marshal(body)
	}
	c.secureMu.Lock()
	c.loadSessionLocked()
	ts := strconv.FormatInt(c.nowMsLocked(), 10)
	headers := c.baseHeadersLocked()
	uid := c.session.UID
	c.secureMu.Unlock()
	nonceRaw := make([]byte, 16)
	if _, err := rand.Read(nonceRaw); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(nonceRaw)
	sig := re0SignRequest(session.signKey, method, signingPath, ts, nonce,
		rawBody, session.CID, uid)
	if body != nil {
		headers.Set("Content-Type", "application/json")
	}
	headers.Set("X-HDH-Cid", session.CID)
	headers.Set("X-HDH-TS", ts)
	headers.Set("X-HDH-Nonce", nonce)
	headers.Set("X-HDH-Sig", sig)
	headers.Set("X-HDH-Kid", "1")
	for k, v := range extraHeaders {
		headers.Set(k, v)
	}
	if err := c.limiter.wait(ctx, c.MinInterval); err != nil {
		return nil, err
	}
	return c.doRawSecure(ctx, strings.ToUpper(method), rawURL, headers,
		rawBody, session, pathname)
}

// ---------------------------------------------------------------------
// Action-proof unlock flow
// ---------------------------------------------------------------------

func re0ProofRequired(resp *rawResponse) bool {
	code, message := re0CodeMessage(resp)
	code = strings.ToLower(code)
	return re0ProofCodes[code] || strings.Contains(code, "proof") ||
		strings.Contains(strings.ToLower(message), "action proof") ||
		strings.Contains(message, "行动证明")
}

func (c *RE0) fetchChallenge(ctx context.Context, action, template, slug,
	bodyHash string) (map[string]any, error) {
	resp, err := c.signedRequest(ctx, http.MethodPost, re0ChallengePath, nil,
		map[string]any{
			"action": action, "method": "POST", "path": template,
			"resource_slug": slug, "body_hash": bodyHash,
		}, re0CallOpts{authRequired: true, allowRecovery: true})
	if err != nil {
		return nil, err
	}
	if re0RespOK(resp) {
		if data := asMap(re0RespData(resp)); data != nil &&
			stringify(data["challenge_id"]) != "" {
			return data, nil
		}
	}
	if code, _ := re0CodeMessage(resp); re0ManualCodes[code] {
		return nil, re0Raise(resp)
	}
	return nil, nil
}

// unlockWithProof mirrors re0.py _unlock_with_proof: try the hinted
// action/template first, then the known shapes; an expired
// challenge is refreshed once per shape. The unlock POST itself is
// only re-sent with a proof attached — never blindly retried.
func (c *RE0) unlockWithProof(ctx context.Context, slug string,
	firstResp *rawResponse) (*rawResponse, error) {
	bodyHashSum := sha256.Sum256([]byte("{}"))
	bodyHash := hex.EncodeToString(bodyHashSum[:])
	hintAction, _ := findValue(firstResp.JSON, "action")
	hintTemplate, _ := findValue(firstResp.JSON, "path_template", "path")
	var actions []string
	for _, action := range append([]string{stringify(hintAction)}, re0ProofActions...) {
		if action != "" && !containsString(actions, action) {
			actions = append(actions, action)
		}
	}
	var templates []string
	for _, template := range []string{
		stringify(hintTemplate),
		"/api/customer/resources/{slug}/unlock",
		"/api/customer/resources/" + slug + "/unlock",
	} {
		if template != "" && !containsString(templates, template) {
			templates = append(templates, template)
		}
	}
	lastResp := firstResp
	for _, action := range actions {
		for _, template := range templates {
			challenge, err := c.fetchChallenge(ctx, action, template, slug, bodyHash)
			if err != nil {
				return nil, err
			}
			if challenge == nil {
				continue
			}
			for attempt := 0; attempt < 2; attempt++ {
				nonceRaw := make([]byte, 16)
				if _, err := rand.Read(nonceRaw); err != nil {
					return nil, err
				}
				c.secureMu.Lock()
				c.loadSessionLocked()
				hint := c.session.CID
				c.secureMu.Unlock()
				headers, err := c.re0SolveActionProof(challenge, hint,
					hex.EncodeToString(nonceRaw), bodyHash)
				if err != nil {
					return nil, err
				}
				resp, err := c.signedRequest(ctx, http.MethodPost,
					re0Resources+"/"+url.PathEscape(slug)+"/unlock", nil,
					map[string]any{}, re0CallOpts{
						authRequired: true, allowRecovery: true,
						unlock: true, extraHeaders: headers,
					})
				if err != nil {
					return nil, err
				}
				lastResp = resp
				if re0RespOK(resp) {
					return resp, nil
				}
				if code, _ := re0CodeMessage(resp); code == "action_proof_expired" ||
					code == "expired_challenge" {
					refreshed, err := c.fetchChallenge(ctx,
						firstNonEmpty(stringify(challenge["action"]), action),
						firstNonEmpty(stringify(challenge["path_template"]), template),
						slug, bodyHash)
					if err != nil {
						return nil, err
					}
					if refreshed == nil {
						break
					}
					challenge = refreshed
					continue
				}
				break
			}
		}
	}
	return lastResp, nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
