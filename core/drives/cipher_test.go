package drives

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"math/big"
	"net/url"
	"strings"
	"testing"
)

func TestM115EncryptVector(t *testing.T) {
	got := m115Encrypt([]byte(`{"pickcode":"abc123"}`), m115RSAN, m115RSAE)
	want := "C/K77ytKjE5SY30/UtT17jMnyejh5T37Y+9d81OQjzpnjAOCFf4wcD8rdnb1libQRKTXYIemT2bL+larZoLw5pZeGo5VVhAJZ30kBza7gFvthr+fMoV5JdDakSH1ROiHtPjgzw58owP5qcr/mvbf1WOBGkfJwpiFIM9UFR/xlbo="
	if got != want {
		t.Fatalf("m115Encrypt mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestM115KeyDerivation(t *testing.T) {
	if got := hex.EncodeToString(rsaGenKey(m115ZeroRand, 4)); got != "8da5a58d" {
		t.Fatalf("rsaGenKey(zero,4) = %s", got)
	}
	if got := hex.EncodeToString(rsaGenKey(m115ZeroRand, 12)); got != "ac822114c15858c1142182ac" {
		t.Fatalf("rsaGenKey(zero,12) = %s", got)
	}
	// Encrypt-side 12-byte key is a fixed constant, NOT the derived
	// value (using the derived one is rejected by the server).
	if bytes.Equal(m115KeyL, rsaGenKey(m115ZeroRand, 12)) {
		t.Fatal("m115KeyL must differ from rsaGenKey(zero,12)")
	}
	if hex.EncodeToString(m115KeyL) != "7806ad4c33865d184c013f46" {
		t.Fatal("m115KeyL constant changed")
	}
}

func TestM115XorChunking(t *testing.T) {
	src := make([]byte, 20)
	for i := range src {
		src[i] = byte(i)
	}
	key := []byte{1, 2, 3, 4}
	out := m115Xor(src, key)
	// remainder (20&3=0 here) then key-aligned chunks; use len 21
	// to exercise the remainder path too.
	src21 := append(append([]byte{}, src...), 20)
	out21 := m115Xor(src21, key)
	if !bytes.Equal(m115Xor(out21, key), src21) {
		t.Fatal("xor not involutive for len 21")
	}
	if !bytes.Equal(m115Xor(out, key), src) {
		t.Fatal("xor not involutive for len 20")
	}
	// Explicit remainder semantics: first len&3=1 bytes use key
	// head, then chunks restart at key head (pos1 -> key[0]).
	want := []byte{0 ^ 1, 1 ^ 1, 2 ^ 2, 3 ^ 3, 4 ^ 4}
	if !bytes.Equal(out21[:5], want) {
		t.Fatalf("xor head = %v want %v", out21[:5], want)
	}
}

// serverEncryptM115 mimics the 115 server: private-key RSA over
// randkey || xor(reverse(xor(plain, RSA_KEY)), genKey(randkey,12)).
func serverEncryptM115(t *testing.T, plain []byte, n, d *big.Int) string {
	t.Helper()
	tmp := m115Xor(plain, m115RSAKey)
	reverseBytes(tmp)
	keyL := rsaGenKey(m115ZeroRand, 12)
	xorData := append(append([]byte{}, m115ZeroRand...), m115Xor(tmp, keyL)...)
	var out []byte
	for start := 0; start < len(xorData); start += m115PlainChunk {
		end := start + m115PlainChunk
		if end > len(xorData) {
			end = len(xorData)
		}
		c := new(big.Int).Exp(m115Pad(xorData[start:end]), d, n)
		block := make([]byte, m115BlockSize)
		c.FillBytes(block)
		out = append(out, block...)
	}
	return base64.StdEncoding.EncodeToString(out)
}

func testRSAKeypair(t *testing.T) (n, e, d *big.Int) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey.N, big.NewInt(int64(key.PublicKey.E)), key.D
}

func TestM115DecryptServerResponse(t *testing.T) {
	n, e, d := testRSAKeypair(t)
	plain := []byte(`{"file_name":"x.mkv","url":{"url":"https://cdn.example/x.mkv?t=1"}}`)
	got, err := m115Decrypt(serverEncryptM115(t, plain, n, d), n, e)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decrypt = %s", got)
	}
	// Multi-block payload.
	long := bytes.Repeat([]byte("x"), 500)
	got, err = m115Decrypt(serverEncryptM115(t, long, n, d), n, e)
	if err != nil || !bytes.Equal(got, long) {
		t.Fatalf("long decrypt err=%v len=%d", err, len(got))
	}
}

func TestM115EncryptDecryptableByPrivateKey(t *testing.T) {
	n, e, d := testRSAKeypair(t)
	plain := []byte(`{"pickcode":"abc123"}`)
	raw, err := base64.StdEncoding.DecodeString(m115Encrypt(plain, n, e))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw)%m115BlockSize != 0 {
		t.Fatalf("cipher len %d not multiple of block", len(raw))
	}
	p := new(big.Int).Exp(new(big.Int).SetBytes(raw[:m115BlockSize]), d, n)
	padded := make([]byte, m115BlockSize)
	p.FillBytes(padded)
	if padded[0] != 0 || padded[1] != 2 {
		t.Fatalf("padding head %v", padded[:2])
	}
	sep := bytes.IndexByte(padded[2:], 0) + 2
	xorData := padded[sep+1:]
	if !bytes.Equal(xorData[:16], m115ZeroRand) {
		t.Fatal("random segment not zero")
	}
	tmp := m115Xor(xorData[16:], m115KeyL)
	reverseBytes(tmp)
	if got := m115Xor(tmp, m115RSAKey); !bytes.Equal(got, plain) {
		t.Fatalf("private decrypt = %s", got)
	}
}

func TestP115AESVectors(t *testing.T) {
	if got := hex.EncodeToString(p115AESEncrypt([]byte("hello tesea 12345"))); got != "5b58304efeabbcadb30e61d4764a628766a951a7fae0671e158ed520078269b7" {
		t.Fatalf("aes encrypt = %s", got)
	}
	// 16-multiple plaintext gets NO padding.
	enc := p115AESEncrypt([]byte("0123456789abcdef"))
	if hex.EncodeToString(enc) != "9ffc4333351194126766d96259fba76a" {
		t.Fatalf("aes16 = %s", hex.EncodeToString(enc))
	}
	dec, err := p115AESDecrypt(enc)
	if err != nil || string(dec) != "0123456789abcdef" {
		t.Fatalf("aes16 decrypt = %q err=%v", dec, err)
	}
	dec, err = p115AESDecrypt(p115AESEncrypt([]byte("hello tesea 12345")))
	if err != nil || string(dec) != "hello tesea 12345" {
		t.Fatalf("aes decrypt = %q err=%v", dec, err)
	}
	if _, err := p115AESDecrypt([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for non-multiple cipher")
	}
}

func TestLZ4Decompress115(t *testing.T) {
	// Literal-only block, length extension: 20 literals.
	plain := []byte("0123456789abcdefghij")
	block := append([]byte{0xF0, 5}, plain...)
	frame := append([]byte{byte(len(block)), 0}, block...)
	got, err := lz4Decompress115(frame)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("literal frame = %q err=%v", got, err)
	}
	// Match: literal "abc" + match offset 3 length 9.
	block = []byte{0x35, 'a', 'b', 'c', 0x03, 0x00}
	frame = append([]byte{byte(len(block)), 0}, block...)
	got, err = lz4Decompress115(frame)
	if err != nil || string(got) != "abcabcabcabc" {
		t.Fatalf("match frame = %q err=%v", got, err)
	}
	// Two frames concatenated + zero terminator.
	frame2 := append(append([]byte{}, frame...), frame...)
	frame2 = append(frame2, 0, 0)
	got, err = lz4Decompress115(frame2)
	if err != nil || string(got) != "abcabcabcabcabcabcabcabc" {
		t.Fatalf("double frame = %q err=%v", got, err)
	}
	// Malformed inputs error, never panic.
	for _, bad := range [][]byte{
		{0x05},                         // incomplete header
		{0x09, 0x00, 0x10, 'a'},        // block length beyond data
		{0x04, 0x00, 0x00, 0x05, 0x00}, // offset beyond output
		{0x02, 0x00, 0xF0, 0xFF},       // literal length overflow
	} {
		if _, err := lz4Decompress115(bad); err == nil {
			t.Fatalf("expected error for %x", bad)
		}
	}
}

// lz4LiteralFrame builds a 115-framed literal-only LZ4 payload.
func lz4LiteralFrame(plain []byte) []byte {
	var block []byte
	if len(plain) < 15 {
		block = append(block, byte(len(plain))<<4)
	} else {
		block = append(block, 0xF0)
		rest := len(plain) - 15
		for rest >= 255 {
			block = append(block, 255)
			rest -= 255
		}
		block = append(block, byte(rest))
	}
	block = append(block, plain...)
	frame := []byte{byte(len(block)), byte(len(block) >> 8)}
	return append(frame, block...)
}

func TestDecryptInitUploadResponse(t *testing.T) {
	plain := []byte(`{"state":true,"status":2,"pickcode":"pc123"}`)
	cipher := p115AESEncrypt(lz4LiteralFrame(plain))
	body := append(append([]byte{}, cipher...), make([]byte, 12)...) // 12-byte tail frame
	got, err := decryptInitUploadResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if got.integer("status") != 2 || got.str("pickcode") != "pc123" {
		t.Fatalf("decoded = %v", got)
	}
	if _, err := decryptInitUploadResponse([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for short frame")
	}
}

func TestInitUploadSigningVectors(t *testing.T) {
	if got := makeKEc(1700000000); got != "HQMOgKF43O7OzaN33hKNAHMAAAAA8VNljtndz1WuYe1G6hIaHPyBAAEAAACWHoRq" {
		t.Fatalf("k_ec = %s", got)
	}
	fileID := "ABCDEF0123456789ABCDEF0123456789ABCDEF01"
	if got := makeSig(12345678, fileID, "U_1_0", "fakeuserkey"); got != "4ADF5ED96FA11FDB5112A636C788EAE4F9D708A5" {
		t.Fatalf("sig = %s", got)
	}
	if got := makeToken(fileID, 1048576, "", "", 12345678, 1700000000); got != "f31146a471dbdc13168cf2060db767a8" {
		t.Fatalf("token = %s", got)
	}
	kEc, body := buildInitUploadBody("movie.mkv", strings.ToLower(fileID), 1048576, "0",
		12345678, "fakeuserkey", "", "", 1700000000)
	if kEc != "HQMOgKF43O7OzaN33hKNAHMAAAAA8VNljtndz1WuYe1G6hIaHPyBAAEAAACWHoRq" {
		t.Fatalf("init k_ec = %s", kEc)
	}
	wantB64 := "8h+v+9zHZDAPpuMW8OylYbqYCQvUako/g4qeDTh2ZtbX5N6mCiHBoAVJaOVR+SyxOIaA9LRMhcVJvR0dedbbzNS2WUFASSVl/sfeyP9mlPL+w2170Twmd5q+uonQEJNDjR/V61ZND9A13vIbluqiEiIKsYRkvkB2mtgHSWR7/yxc4NP7VOQ2uTKqaFAAyMQJOnWNzcF3jlTM4sqyyGttTm/3EQkPmoeUyAZpm93LeppgaLNQe+syb4ZSlY22hlUlDmD6ujuFZ4UBQOCkDw6zHsH+LYKfwTETTA3hYtqkSnfTWjfN3fjyJdZba7LT2YT52TOEvJdep1/QC7lbynDIrZEnruttl+0xYLlDDKSdCPw="
	if got := base64.StdEncoding.EncodeToString(body); got != wantB64 {
		t.Fatalf("init body mismatch:\n got %s\nwant %s", got, wantB64)
	}
	// Plaintext shape: truthy-only, sorted keys, fileid uppercase.
	plain, err := p115AESDecrypt(body)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := url.ParseQuery(string(plain))
	if err != nil {
		t.Fatal(err)
	}
	if vals.Get("fileid") != fileID || vals.Get("target") != "U_1_0" ||
		vals.Has("appid") || vals.Has("sign_key") || vals.Has("path") {
		t.Fatalf("init plaintext = %s", plain)
	}
}

func TestSignQuery123Vector(t *testing.T) {
	got := SignQuery123("/b/api/file/list/new", url.Values{"driveId": {"0"}}, 1700000000, 1234567)
	if got.Get("883022862") != "1700000000-1234567-226109213" {
		t.Fatalf("123 sign = %v", got)
	}
	if got.Get("driveId") != "0" {
		t.Fatal("original params lost")
	}
}
