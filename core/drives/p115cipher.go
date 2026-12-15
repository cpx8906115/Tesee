package drives

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
)

var (
	p115AESPubKey = mustHex("1d030e80a178dceececda377de128d8ed9ddcf55ae61ed46ea121a1cfc81")
	p115AESKey    = mustHex("fb1a19d652f5aaf7bc651d0f69bf422f")
	p115AESIV     = mustHex("69bf422f49960550a0ad44ec3446cb4c")
)

const (
	p115MD5Salt    = "Qclm8MGWUv59TnrR0XPg"
	p115CRCSalt    = "^j>WD3Kr?J2gLFjD4W2y@"
	p115AppVersion = "36.2.28"
	p115DiskUA     = "Mozilla/5.0 115disk/36.2.28 115Browser/36.2.28 115wangpan_android/36.2.28"
	p115LZ4Max     = 0x2000
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func p115AESEncrypt(data []byte) []byte {
	raw := append([]byte{}, data...)
	if pad := (-len(raw)) & 15; pad > 0 {
		raw = append(raw, bytes.Repeat([]byte{byte(pad)}, pad)...)
	}
	block, _ := aes.NewCipher(p115AESKey)
	out := make([]byte, len(raw))
	cipher.NewCBCEncrypter(block, p115AESIV).CryptBlocks(out, raw)
	return out
}

func p115AESDecrypt(data []byte) ([]byte, error) {
	if len(data)%aes.BlockSize != 0 {
		return nil, errors.New("115 AES cipher length not a multiple of 16")
	}
	block, _ := aes.NewCipher(p115AESKey)
	plain := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, p115AESIV).CryptBlocks(plain, data)
	if len(plain) > 0 {
		pad := int(plain[len(plain)-1])
		if pad >= 1 && pad <= 15 && len(plain) >= pad &&
			bytes.Equal(plain[len(plain)-pad:], bytes.Repeat([]byte{byte(pad)}, pad)) {
			plain = plain[:len(plain)-pad]
		}
	}
	return plain, nil
}

// lz4DecompressBlock decompresses one raw LZ4 block (no frame
// header) with an output cap.
func lz4DecompressBlock(block []byte, maxOutput int) ([]byte, error) {
	var out []byte
	pos := 0
	total := len(block)
	for pos < total {
		token := block[pos]
		pos++
		literalLen := int(token >> 4)
		if literalLen == 15 {
			for {
				if pos >= total {
					return nil, errors.New("lz4 literal length overflow")
				}
				extra := block[pos]
				pos++
				literalLen += int(extra)
				if extra != 255 {
					break
				}
			}
		}
		if pos+literalLen > total {
			return nil, errors.New("lz4 literal out of bounds")
		}
		out = append(out, block[pos:pos+literalLen]...)
		pos += literalLen
		if len(out) > maxOutput {
			return nil, errors.New("lz4 output exceeds block cap")
		}
		if pos >= total {
			break
		}
		if pos+2 > total {
			return nil, errors.New("lz4 offset out of bounds")
		}
		offset := int(block[pos]) | int(block[pos+1])<<8
		pos += 2
		if offset == 0 || offset > len(out) {
			return nil, errors.New("lz4 offset invalid")
		}
		matchLen := int(token & 15)
		if matchLen == 15 {
			for {
				if pos >= total {
					return nil, errors.New("lz4 match length overflow")
				}
				extra := block[pos]
				pos++
				matchLen += int(extra)
				if extra != 255 {
					break
				}
			}
		}
		matchLen += 4
		if len(out)+matchLen > maxOutput {
			return nil, errors.New("lz4 output exceeds block cap")
		}
		start := len(out) - offset
		for i := 0; i < matchLen; i++ {
			out = append(out, out[start+i])
		}
	}
	return out, nil
}

// lz4Decompress115 decompresses 115-framed LZ4 data.
func lz4Decompress115(data []byte) ([]byte, error) {
	var out []byte
	pos := 0
	for pos < len(data) {
		if pos+2 > len(data) {
			return nil, errors.New("115 lz4 frame header incomplete")
		}
		blockLen := int(data[pos]) | int(data[pos+1])<<8
		pos += 2
		if blockLen == 0 {
			break
		}
		if pos+blockLen > len(data) {
			return nil, errors.New("115 lz4 block length out of bounds")
		}
		chunk, err := lz4DecompressBlock(data[pos:pos+blockLen], p115LZ4Max)
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		pos += blockLen
	}
	return out, nil
}

// decryptInitUploadResponse decrypts an initupload response body:
// [AES-CBC cipher (multiple of 16)][12-byte tail frame]. The tail
// is not part of the cipher; truncate to a multiple of 16 first.
func decryptInitUploadResponse(data []byte) (jobj, error) {
	cipherLen := len(data) &^ 15
	if cipherLen < 16 {
		return nil, errors.New("115 response frame too short")
	}
	plainAES, err := p115AESDecrypt(data[:cipherLen])
	if err != nil {
		return nil, err
	}
	plain, err := lz4Decompress115(plainAES)
	if err != nil {
		return nil, err
	}
	return decodeJSON(plain)
}

func makeKEc(ts int64) string {
	payload := make([]byte, 0, 64)
	payload = append(payload, p115AESPubKey[:15]...)
	payload = append(payload, 0x00, 's', 0x00, 0x00, 0x00)
	var tsb [4]byte
	binary.LittleEndian.PutUint32(tsb[:], uint32(ts))
	payload = append(payload, tsb[:]...)
	payload = append(payload, p115AESPubKey[15:]...)
	payload = append(payload, 0x00, 0x01, 0x00, 0x00, 0x00)
	crc := crc32.ChecksumIEEE(append([]byte(p115CRCSalt), payload...))
	var crcb [4]byte
	binary.LittleEndian.PutUint32(crcb[:], crc)
	return base64.StdEncoding.EncodeToString(append(payload, crcb[:]...))
}

func makeSig(userID int64, fileID, target, userKey string) string {
	inner := sha1.Sum([]byte(fmt.Sprintf("%d%s%s0", userID, fileID, target)))
	outer := sha1.Sum([]byte(userKey + hex.EncodeToString(inner[:]) + "000000"))
	return strings.ToUpper(hex.EncodeToString(outer[:]))
}

func makeToken(fileID string, fileSize int64, signKey, signVal string, userID, t int64) string {
	uidMD5 := md5.Sum([]byte(strconv.FormatInt(userID, 10)))
	material := p115MD5Salt +
		fmt.Sprintf("%s%d%s%s%d%d", fileID, fileSize, signKey, signVal, userID, t) +
		hex.EncodeToString(uidMD5[:]) + p115AppVersion
	sum := md5.Sum([]byte(material))
	return hex.EncodeToString(sum[:])
}

// buildInitUploadBody assembles an initupload request, returning
// (k_ec, data base64). Plaintext is the truthy payload entries
// sorted by key, urlencoded (appid=0 and empty sign_* are dropped,
// matching the reference); fileid is uppercased. filename may
// contain a directory, which becomes `path`.
func buildInitUploadBody(filename, fileID string, fileSize int64, pid string, userID int64, userKey, signKey, signVal string, t int64) (string, []byte) {
	fileIDUpper := strings.ToUpper(fileID)
	target := "U_1_" + pid
	payload := map[string]string{
		"appid":      "0",
		"appversion": p115AppVersion,
		"filename":   filename,
		"fileid":     fileIDUpper,
		"filesize":   strconv.FormatInt(fileSize, 10),
		"target":     target,
		"path":       path.Dir(filename),
		"sign_key":   signKey,
		"sign_val":   signVal,
		"topupload":  "true",
		"userid":     strconv.FormatInt(userID, 10),
		"userkey":    userKey,
		"t":          strconv.FormatInt(t, 10),
		"sig":        makeSig(userID, fileIDUpper, target, userKey),
		"token":      makeToken(fileIDUpper, fileSize, signKey, signVal, userID, t),
	}
	if payload["path"] == "." {
		payload["path"] = ""
	}
	keys := make([]string, 0, len(payload))
	for k, v := range payload {
		// truthy filter: drop "", "0"
		if v == "" || v == "0" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := url.Values{}
	for _, k := range keys {
		vals.Set(k, payload[k])
	}
	// url.Values.Encode sorts by key and uses QueryEscape; the
	// reference urlencode uses quote_plus semantics, which
	// QueryEscape matches (space -> +, etc.).
	plain := vals.Encode()
	return makeKEc(t), p115AESEncrypt([]byte(plain))
}
