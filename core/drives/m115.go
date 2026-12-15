package drives

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math/big"
)

// m115Kts is the 144-byte key-derivation table (protocol constant).
var m115Kts = []byte{
	0xf0, 0xe5, 0x69, 0xae, 0xbf, 0xdc, 0xbf, 0x8a, 0x1a, 0x45, 0xe8, 0xbe, 0x7d, 0xa6, 0x73, 0xb8,
	0xde, 0x8f, 0xe7, 0xc4, 0x45, 0xda, 0x86, 0xc4, 0x9b, 0x64, 0x8b, 0x14, 0x6a, 0xb4, 0xf1, 0xaa,
	0x38, 0x01, 0x35, 0x9e, 0x26, 0x69, 0x2c, 0x86, 0x00, 0x6b, 0x4f, 0xa5, 0x36, 0x34, 0x62, 0xa6,
	0x2a, 0x96, 0x68, 0x18, 0xf2, 0x4a, 0xfd, 0xbd, 0x6b, 0x97, 0x8f, 0x4d, 0x8f, 0x89, 0x13, 0xb7,
	0x6c, 0x8e, 0x93, 0xed, 0x0e, 0x0d, 0x48, 0x3e, 0xd7, 0x2f, 0x88, 0xd8, 0xfe, 0xfe, 0x7e, 0x86,
	0x50, 0x95, 0x4f, 0xd1, 0xeb, 0x83, 0x26, 0x34, 0xdb, 0x66, 0x7b, 0x9c, 0x7e, 0x9d, 0x7a, 0x81,
	0x32, 0xea, 0xb6, 0x33, 0xde, 0x3a, 0xa9, 0x59, 0x34, 0x66, 0x3b, 0xaa, 0xba, 0x81, 0x60, 0x48,
	0xb9, 0xd5, 0x81, 0x9c, 0xf8, 0x6c, 0x84, 0x77, 0xff, 0x54, 0x78, 0x26, 0x5f, 0xbe, 0xe8, 0x1e,
	0x36, 0x9f, 0x34, 0x80, 0x5c, 0x45, 0x2c, 0x9b, 0x76, 0xd5, 0x1b, 0x8f, 0xcc, 0xc3, 0xb8, 0xf5,
}

var (
	m115RSAN, _ = new(big.Int).SetString(
		"8686980c0f5a24c4b9d43020cd2c22703ff3f450756529058b1cf88f09b8602136477198a6e2683149659bd122c33592fdb5ad47944ad1ea4d36c6b172aad6338c3bb6ac6227502d010993ac967d1aef00f0c8e038de2e4d3bc2ec368af2e9f10a6f1eda4f7262f136420c07c331b871bf139f74f3010e3c4fe57df3afb71683", 16)
	m115RSAE     = big.NewInt(0x10001)
	m115KeyL     = []byte{'x', 0x06, 0xad, 'L', '3', 0x86, ']', 0x18, 'L', 0x01, '?', 'F'} // 12-byte encrypt-side constant
	m115RSAKey   = []byte{0x8d, 0xa5, 0xa5, 0x8d}                                          // 4-byte key (zero random segment)
	m115ZeroRand = make([]byte, 16)
)

const (
	m115BlockSize  = 128
	m115PlainChunk = m115BlockSize - 11
)

// m115Xor is 115's chunked XOR: the len&3 remainder first, then
// key-length chunks each aligned to the key head (not a plain
// cyclic XOR when len%4 != 0 and key length is not a multiple of 4
// alignment... in practice the remainder handling matters).
func m115Xor(src, key []byte) []byte {
	out := make([]byte, 0, len(src))
	i := len(src) & 0b11
	for j := 0; j < i; j++ {
		out = append(out, src[j]^key[j])
	}
	for pos := i; pos < len(src); pos += len(key) {
		end := pos + len(key)
		if end > len(src) {
			end = len(src)
		}
		for j := pos; j < end; j++ {
			out = append(out, src[j]^key[j-pos])
		}
	}
	return out
}

// rsaGenKey derives an XOR key of length skLen from the random
// segment (protocol algorithm).
func rsaGenKey(randKey []byte, skLen int) []byte {
	xorKey := make([]byte, skLen)
	length := skLen * (skLen - 1)
	index := 0
	for i := 0; i < skLen; i++ {
		x := (randKey[i] + m115Kts[index]) & 0xFF
		xorKey[i] = m115Kts[length] ^ x
		length -= skLen
		index += skLen
	}
	return xorKey
}

func m115Pad(message []byte) *big.Int {
	data := make([]byte, 0, m115BlockSize)
	data = append(data, 0x00)
	for i := 0; i < m115BlockSize-2-len(message); i++ {
		data = append(data, 0x02)
	}
	data = append(data, 0x00)
	data = append(data, message...)
	return new(big.Int).SetBytes(data)
}

func m115RSAEncrypt(data []byte, n, e *big.Int) []byte {
	var out []byte
	for start := 0; start < len(data); start += m115PlainChunk {
		end := start + m115PlainChunk
		if end > len(data) {
			end = len(data)
		}
		c := new(big.Int).Exp(m115Pad(data[start:end]), e, n)
		block := make([]byte, m115BlockSize)
		c.FillBytes(block)
		out = append(out, block...)
	}
	return out
}

func m115RSADecrypt(cipher []byte, n, e *big.Int) ([]byte, error) {
	if len(cipher) == 0 || len(cipher)%m115BlockSize != 0 {
		return nil, errors.New("m115 cipher length not a multiple of block size")
	}
	var out []byte
	for start := 0; start < len(cipher); start += m115BlockSize {
		block := cipher[start : start+m115BlockSize]
		p := new(big.Int).Exp(new(big.Int).SetBytes(block), e, n)
		b := p.Bytes() // no leading zero byte, as in the reference
		idx := bytes.IndexByte(b, 0)
		if idx < 0 {
			return nil, errors.New("m115 padding separator not found")
		}
		out = append(out, b[idx+1:]...)
	}
	return out, nil
}

// m115Encrypt encrypts a request body, returning the Base64 form
// value for the `data` field.
func m115Encrypt(data []byte, n, e *big.Int) string {
	key := m115RSAKey
	tmp := m115Xor(data, key)
	reverseBytes(tmp)
	xorData := append(append([]byte{}, m115ZeroRand...), m115Xor(tmp, m115KeyL)...)
	return base64.StdEncoding.EncodeToString(m115RSAEncrypt(xorData, n, e))
}

// m115Decrypt decrypts a response `data` field (Base64).
func m115Decrypt(cipherB64 string, n, e *big.Int) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		return nil, err
	}
	data, err := m115RSADecrypt(raw, n, e)
	if err != nil {
		return nil, err
	}
	if len(data) < 16 {
		return nil, errors.New("m115 plaintext too short")
	}
	randKey := data[:16]
	keyL := rsaGenKey(randKey, 12)
	tmp := m115Xor(data[16:], keyL)
	reverseBytes(tmp)
	return m115Xor(tmp, m115RSAKey), nil
}

func reverseBytes(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}
