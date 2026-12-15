package unlock

import (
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
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Vectors generated from Tesee app/tesee/clients/re0.py pure
// functions (hkdf/derive/ua_fingerprint/solve_pow/canonical_query/
// sign_request/action-proof) with fixed inputs.
func TestRE0SecureVectors(t *testing.T) {
	shared := make([]byte, 32)
	for i := range shared {
		shared[i] = byte(i)
	}
	enc, sign := re0DeriveSessionKeys(shared, "cid-test-123")
	if hex.EncodeToString(enc) != "868c50b8b79150fb9152a42b937239c4962bafa3643cb8c988ecfdb8eb7789fd" {
		t.Errorf("enc_key = %x", enc)
	}
	if hex.EncodeToString(sign) != "367d4dfabd62d7fcfa3ce41d4d6b2f5f3e8a960654f3e9cb641e0399b306972f" {
		t.Errorf("sign_key = %x", sign)
	}
	if re0UAFingerprint() != "32245f643b0666635855c4ce8bbc557faea499e7e0b4320d598499188131b498" {
		t.Errorf("ua_fingerprint = %s", re0UAFingerprint())
	}
	pow, err := re0SolvePoW(context.Background(), "QUJDZA==", 1700000000000, 16)
	if err != nil || pow != "18o3" {
		t.Errorf("pow = %q err=%v", pow, err)
	}
	for raw, want := range map[string]string{
		"b=2&10=x&2=y&a=%E4%B8%AD+%2F&b=3": "2=y&10=x&b=2&b=3&a=%E4%B8%AD%20%2F",
		"keyword=a+b%26c&1=z&01=w":         "1=z&keyword=a%20b%26c&01=w",
		"x=%7E%21%2A%27%28%29":             "x=~%21%2A%27%28%29",
		"":                                 "",
	} {
		if got := re0CanonicalQuery(raw); got != want {
			t.Errorf("canonical %q = %q want %q", raw, got, want)
		}
	}
	pathname, canon, signing := re0CanonicalSigningPath("/api/customer/resources",
		url.Values{"page": {"1"}, "query": {"a+b/c"}, "tmdb_id": {"42"}})
	if pathname != "/api/customer/resources" ||
		canon != "page=1&query=a%2Bb%2Fc&tmdb_id=42" ||
		signing != "/api/customer/resources?page=1&query=a%2Bb%2Fc&tmdb_id=42" {
		t.Errorf("signing path = %q %q %q", pathname, canon, signing)
	}
	sig := re0SignRequest(sign, "POST", "/api/customer/resources/r1/unlock",
		"1700000000000", "aabbcc", []byte("{}"), "cid-test-123", "7")
	if sig != "27cbf8b68970f47be83ba9c24e60f6e4025cdab70a58bd3c40085be95d0c1e9d" {
		t.Errorf("sig = %s", sig)
	}
	if !re0VerifyResponseSignature(sign, "/api/customer/user/current", 200,
		"1700000000001", []byte(`{"data":{}}`),
		"0cd7a57d8e7c535fcd15e383f3a1254604632a367b0669aab7b20a8866f1451a") {
		t.Error("rsig vector rejected")
	}
	if re0VerifyResponseSignature(sign, "/api/customer/user/current", 200,
		"1700000000001", []byte(`{"data":{}}`), strings.Repeat("0", 64)) {
		t.Error("bad rsig accepted")
	}
	// Encrypted query payload round-trips through AES-256-GCM.
	encrypted, err := re0EncryptQueryPayload(enc, map[string]any{"keyword": "片"})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := re0DecryptResponseBody(enc, []byte(encrypted))
	if err != nil || string(plain) != `{"keyword":"片"}` {
		t.Errorf("query payload roundtrip = %s err=%v", plain, err)
	}
	if !re0IsSensitivePath("/api/customer/resources/r1/unlock") ||
		!re0IsSensitivePath("/api/customer/user/current") ||
		re0IsSensitivePath("/api/customer/resources") {
		t.Error("sensitive path classification wrong")
	}
}

func TestRE0ActionProofVector(t *testing.T) {
	challenge := map[string]any{
		"challenge_id": "ch-1", "server_nonce": "sn-abc", "user_id": float64(7),
		"action": "resource_unlock", "method": "POST",
		"path_template": "/api/customer/resources/{slug}/unlock",
		"resource_slug": "r1", "issued_at": float64(1700000000),
		"expires_at": float64(1700000300), "table_version": "tv1",
		"profile": "p1", "profile_salt": "salt1", "algorithm_version": "ap-v1",
	}
	bodyHash := sha256.Sum256([]byte("{}"))
	c := &RE0{}
	headers, err := c.re0SolveActionProof(challenge, "cid-test-123",
		"nonce123", hex.EncodeToString(bodyHash[:]))
	if err != nil {
		t.Fatal(err)
	}
	want := "2ef8eb485f33ebe9cc7b257760973e95bb9920d69463db69c7c433e9d525d8a81ffe6bcda9637e62dab9af3ede2761a7174faba88b865c001ad0b96cd1fb95c6647defbc8d86afc6ba0146e18a001ca9d818c9c6f7b48f31c5293d6076494f87577e493d5b2e4548b4672c5ac004f4f3a6693a8a0e18c962d745f3d9a2f984f1bf4645c6d5db45a82fa9b903d1cef7e98b1aad214c089e5f338af58d443fd6906300d6da402443a3b6f4e1de70d34c5ef81c54417763c7da2291a4a928e34aea8c7db4535839185dc71e940e7be23185be953b265b840514fd754ad7e4cb91ee77415701548fa6fb0884c81995d9849ce9a5da9638f7e3acd23e39a9e3909b8f981c7c410eb9eef94501708944947caf"
	if headers["X-Action-Proof"] != want {
		t.Errorf("proof = %s", headers["X-Action-Proof"])
	}
	if headers["X-Action-Challenge"] != "ch-1" ||
		headers["X-Action-Nonce"] != "nonce123" ||
		headers["X-Action-Algorithm"] != "ap-v1" {
		t.Errorf("proof headers = %v", headers)
	}
}

// --- mock RE0 server ---------------------------------------------------

type re0MockSession struct{ enc, sign []byte }

type re0Mock struct {
	t  *testing.T
	mu sync.Mutex

	sessions     map[string]re0MockSession
	handshakes   int
	bindTokens   []string
	uid          string // uid the client is expected to sign with
	encryptResp  bool
	omitRSig     bool
	tamperRSig   bool
	failCurrent  []string // 401 codes to emit on /current, in order
	timeHits     int
	loginBind    string
	unlocked     bool
	unlockPosts  int
	challengeHit int
	lastProof    http.Header
	queryPayload map[string]any
}

func newRE0Mock(t *testing.T) (*re0Mock, *httptest.Server) {
	m := &re0Mock{t: t, sessions: map[string]re0MockSession{}, uid: "7"}
	srv := httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *re0Mock) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case re0HandshakePath:
		m.handshake(w, body)
	case re0TimePath:
		m.mu.Lock()
		m.timeHits++
		m.mu.Unlock()
		fmt.Fprintf(w, `{"data":{"server_time_ms":%d}}`, time.Now().UnixMilli())
	default:
		m.signed(w, r, body)
	}
}

func (m *re0Mock) handshake(w http.ResponseWriter, body []byte) {
	var req struct {
		ClientPub     string `json:"client_pub"`
		UAFingerprint string `json:"ua_fingerprint"`
		TS            int64  `json:"ts"`
		BindToken     string `json:"bind_token"`
		PoWNonce      string `json:"pow_nonce"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		m.t.Errorf("handshake body: %v", err)
	}
	if req.UAFingerprint != re0UAFingerprint() {
		m.t.Errorf("ua_fingerprint = %q", req.UAFingerprint)
	}
	powSum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s",
		req.ClientPub, req.TS, req.PoWNonce)))
	if re0LeadingZeroBits(powSum[:]) < 16 {
		m.t.Errorf("pow too weak: nonce %q", req.PoWNonce)
	}
	clientPubRaw, err := base64.StdEncoding.DecodeString(req.ClientPub)
	if err != nil {
		m.t.Fatalf("client_pub: %v", err)
	}
	clientPub, err := ecdh.X25519().NewPublicKey(clientPubRaw)
	if err != nil {
		m.t.Fatalf("client_pub key: %v", err)
	}
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		m.t.Fatal(err)
	}
	shared, err := priv.ECDH(clientPub)
	if err != nil {
		m.t.Fatal(err)
	}
	m.mu.Lock()
	m.handshakes++
	cid := fmt.Sprintf("cid-%d", m.handshakes)
	m.bindTokens = append(m.bindTokens, req.BindToken)
	enc, sign := re0DeriveSessionKeys(shared, cid)
	m.sessions[cid] = re0MockSession{enc: enc, sign: sign}
	m.mu.Unlock()
	fmt.Fprintf(w, `{"data":{"cid":%q,"server_pub":%q,"expires_at":%d}}`,
		cid, base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()),
		time.Now().Unix()+3600)
}

// signed verifies the request signature, then routes.
func (m *re0Mock) signed(w http.ResponseWriter, r *http.Request, body []byte) {
	cid := r.Header.Get("X-HDH-Cid")
	m.mu.Lock()
	session, ok := m.sessions[cid]
	uid := m.uid
	m.mu.Unlock()
	if !ok || r.Header.Get("X-HDH-Kid") != "1" {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"code":"invalid_session","message":"no session"}`)
		return
	}
	signingPath := r.URL.RequestURI()
	want := re0SignRequest(session.sign, r.Method, signingPath,
		r.Header.Get("X-HDH-TS"), r.Header.Get("X-HDH-Nonce"), body, cid, uid)
	if want != r.Header.Get("X-HDH-Sig") {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"code":"signature_invalid","message":"bad sig"}`)
		return
	}
	respond := func(status int, payload string) {
		raw := []byte(payload)
		rts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		if !m.omitRSig {
			rsig := re0SignResponseForTest(session.sign, r.URL.Path, status, rts, raw)
			if m.tamperRSig {
				rsig = strings.Repeat("0", 64)
			}
			w.Header().Set("X-HDH-RSig", rsig)
			w.Header().Set("X-HDH-RTS", rts)
		}
		if m.encryptResp {
			block, _ := aes.NewCipher(session.enc)
			gcm, _ := cipher.NewGCM(block)
			nonce := make([]byte, 12)
			_, _ = rand.Read(nonce)
			raw = []byte(base64.StdEncoding.EncodeToString(
				append(nonce, gcm.Seal(nil, nonce, raw, nil)...)))
			w.Header().Set("X-HDH-Enc", "1")
		}
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}

	switch {
	case r.URL.Path == re0CurrentPath:
		m.mu.Lock()
		fail := ""
		if len(m.failCurrent) > 0 {
			fail, m.failCurrent = m.failCurrent[0], m.failCurrent[1:]
		}
		points := 50
		if m.unlocked {
			points = 42
		}
		m.mu.Unlock()
		if fail != "" {
			// 401 sensitive responses are exempt from RSig.
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"code":%q,"message":"retry"}`, fail)
			return
		}
		respond(200, fmt.Sprintf(
			`{"data":{"user":{"id":"7","nickname":"tester"},"points":%d}}`, points))
	case r.URL.Path == re0LoginPath:
		var creds struct{ Username, Password string }
		_ = json.Unmarshal(body, &creds)
		if creds.Username != "user" || creds.Password != "pass" {
			respond(401, `{"code":"invalid_credentials","message":"用户名或密码错误"}`)
			return
		}
		token := "hdr." + base64.RawURLEncoding.EncodeToString(
			[]byte(`{"user_id":7}`)) + ".sig"
		w.Header().Add("Set-Cookie", "token="+token+"; Path=/")
		w.Header().Add("Set-Cookie", "hdh_uid=7; Path=/")
		m.mu.Lock()
		m.uid = "7"
		bind := m.loginBind
		m.mu.Unlock()
		respond(200, fmt.Sprintf(`{"data":{"bindSecret":%q}}`, bind))
	case r.URL.Path == re0ChallengePath:
		m.mu.Lock()
		m.challengeHit++
		m.mu.Unlock()
		respond(200, `{"data":{"challenge_id":"ch-1","server_nonce":"sn-abc",`+
			`"user_id":7,"action":"resource_unlock","method":"POST",`+
			`"path_template":"/api/customer/resources/{slug}/unlock",`+
			`"resource_slug":"r1","issued_at":1700000000,"expires_at":9999999999,`+
			`"table_version":"tv1","profile":"p1","profile_salt":"salt1",`+
			`"algorithm_version":"ap-v1"}}`)
	case strings.HasSuffix(r.URL.Path, "/unlock"):
		m.mu.Lock()
		m.unlockPosts++
		m.lastProof = r.Header.Clone()
		proof := r.Header.Get("X-Action-Proof")
		m.mu.Unlock()
		if proof == "" {
			respond(403, `{"code":"action_proof_required",`+
				`"action":"resource_unlock",`+
				`"path_template":"/api/customer/resources/{slug}/unlock",`+
				`"message":"需要行动证明"}`)
			return
		}
		m.mu.Lock()
		m.unlocked = true
		m.mu.Unlock()
		respond(200, `{"data":{"url":"https://115.com/s/abc","access_code":"c1",`+
			`"pan_type":"115","already_owned":false}}`)
	case r.URL.Path == re0Resources:
		encrypted := r.URL.Query().Get("query")
		if encrypted == "" {
			respond(400, `{"code":"missing_query","message":"缺少查询参数"}`)
			return
		}
		plain, err := re0DecryptResponseBody(session.enc, []byte(encrypted))
		if err != nil {
			respond(400, `{"code":"decrypt_failed","message":"解密失败"}`)
			return
		}
		var payload map[string]any
		_ = json.Unmarshal(plain, &payload)
		m.mu.Lock()
		m.queryPayload = payload
		m.mu.Unlock()
		respond(200, `{"data":{"items":[{"slug":"r9","title":"测试片 1080p",`+
			`"unlock_points":0,"pan_type":"115"}]}}`)
	default:
		respond(404, `{"code":"not_found","message":"nope"}`)
	}
}

func re0SignResponseForTest(signKey []byte, pathname string, status int,
	rts string, body []byte) string {
	// Same formula as re0VerifyResponseSignature, computed here so
	// the mock signs independently of the client's verify path.
	bodyHash := sha256.Sum256(body)
	msg := fmt.Sprintf("%s|%d|%s|%s", pathname, status, rts,
		hex.EncodeToString(bodyHash[:]))
	return hmacSHA256Hex(signKey, msg)
}

func hmacSHA256Hex(key []byte, msg string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

func re0AuthHeaders() http.Header {
	token := "hdr." + base64.RawURLEncoding.EncodeToString(
		[]byte(`{"user_id":7}`)) + ".sig"
	return http.Header{"Cookie": {"token=" + token + "; hdh_uid=7"}}
}

func TestRE0SecureProfileEncryptedSigned(t *testing.T) {
	mock, srv := newRE0Mock(t)
	mock.encryptResp = true
	var persisted []string
	c := &RE0{BaseURL: srv.URL, Headers: re0AuthHeaders(),
		OnSession: func(s string) { persisted = append(persisted, s) }}
	prof, err := c.Profile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if prof.ID != "7" || prof.Points != 50 || prof.Nickname != "tester" {
		t.Fatalf("profile = %+v", prof)
	}
	if mock.handshakes != 1 {
		t.Fatalf("handshakes = %d", mock.handshakes)
	}
	if len(persisted) == 0 {
		t.Fatal("OnSession never called")
	}
	restored := re0SessionFromJSON(persisted[len(persisted)-1])
	if restored.CID != "cid-1" || len(restored.encKey) != 32 ||
		len(restored.signKey) != 32 || restored.UID != "7" ||
		restored.Cookies["hdh_uid"] != "7" {
		t.Fatalf("persisted session = %+v", restored)
	}
	// A client restored from SessionJSON reuses the session
	// without a new handshake.
	c2 := &RE0{BaseURL: srv.URL, SessionJSON: c.ExportSession()}
	if _, err := c2.profile(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if mock.handshakes != 1 {
		t.Fatalf("restored client re-handshook: %d", mock.handshakes)
	}
}

func TestRE0SecureSensitiveMissingOrBadRSig(t *testing.T) {
	mock, srv := newRE0Mock(t)
	mock.omitRSig = true
	c := &RE0{BaseURL: srv.URL, Headers: re0AuthHeaders()}
	if _, err := c.Profile(context.Background()); AsError(err).Code != "missing_response_signature" {
		t.Fatalf("missing rsig err = %v", err)
	}
	mock2, srv2 := newRE0Mock(t)
	mock2.tamperRSig = true
	c2 := &RE0{BaseURL: srv2.URL, Headers: re0AuthHeaders()}
	if _, err := c2.Profile(context.Background()); AsError(err).Code != "response_signature_invalid" {
		t.Fatalf("bad rsig err = %v", err)
	}
}

func TestRE0SecureRehandshakeAndStaleTS(t *testing.T) {
	mock, srv := newRE0Mock(t)
	mock.failCurrent = []string{"invalid_session"}
	c := &RE0{BaseURL: srv.URL, Headers: re0AuthHeaders()}
	c.sleepFn = func(context.Context, time.Duration) error { return nil }
	if _, err := c.Profile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mock.handshakes != 2 {
		t.Fatalf("handshakes = %d, want re-handshake once", mock.handshakes)
	}

	mock2, srv2 := newRE0Mock(t)
	mock2.failCurrent = []string{"stale_ts"}
	c2 := &RE0{BaseURL: srv2.URL, Headers: re0AuthHeaders()}
	c2.sleepFn = func(context.Context, time.Duration) error { return nil }
	if _, err := c2.Profile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mock2.timeHits != 1 || mock2.handshakes != 1 {
		t.Fatalf("stale_ts: timeHits=%d handshakes=%d", mock2.timeHits, mock2.handshakes)
	}
}

func TestRE0SecureLoginBindRehandshake(t *testing.T) {
	mock, srv := newRE0Mock(t)
	mock.uid = "0" // pre-login requests sign as uid 0
	mock.loginBind = "bind-xyz"
	c := &RE0{BaseURL: srv.URL, Username: "user", Password: "pass"}
	prof, err := c.Login(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if prof.Points != 50 || prof.ID != "7" {
		t.Fatalf("profile = %+v", prof)
	}
	if mock.handshakes != 2 {
		t.Fatalf("handshakes = %d, want pre-login + bind re-handshake", mock.handshakes)
	}
	if len(mock.bindTokens) != 2 || mock.bindTokens[0] != "" ||
		mock.bindTokens[1] != "bind-xyz" {
		t.Fatalf("bind tokens = %q", mock.bindTokens)
	}
	if !strings.Contains(c.ExportSession(), `"bind_secret":"bind-xyz"`) {
		t.Fatal("bind secret not persisted in session JSON")
	}
}

func TestRE0SecureUnlockActionProof(t *testing.T) {
	mock, srv := newRE0Mock(t)
	c := &RE0{BaseURL: srv.URL, Headers: re0AuthHeaders()}
	cand := Candidate{Source: SourceRE0, Slug: "r1", Points: 8, NeedsUnlock: true}
	res, err := c.Unlock(context.Background(), cand, 8)
	if err != nil {
		t.Fatal(err)
	}
	if res.Link != "https://115.com/s/abc?password=c1" || res.PointsCost != 8 {
		t.Fatalf("result = %+v", res)
	}
	if mock.unlockPosts != 2 || mock.challengeHit != 1 {
		t.Fatalf("unlock posts=%d challenge=%d", mock.unlockPosts, mock.challengeHit)
	}
	if mock.lastProof.Get("X-Action-Challenge") != "ch-1" ||
		mock.lastProof.Get("X-Action-Algorithm") != "ap-v1" ||
		mock.lastProof.Get("X-Action-Nonce") == "" ||
		len(mock.lastProof.Get("X-Action-Proof")) < 64 {
		t.Fatalf("proof headers = %v", mock.lastProof)
	}
}

func TestRE0SecureEncryptedQuerySearch(t *testing.T) {
	mock, srv := newRE0Mock(t)
	c := &RE0{BaseURL: srv.URL, Headers: re0AuthHeaders()}
	cands, err := c.Search(context.Background(), SearchQuery{Title: "测试片"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].Slug != "r9" {
		t.Fatalf("candidates = %+v", cands)
	}
	if mock.queryPayload["keyword"] != "测试片" ||
		mock.queryPayload["page"] != float64(1) ||
		mock.queryPayload["page_size"] != float64(50) {
		t.Fatalf("query payload = %v", mock.queryPayload)
	}
}
