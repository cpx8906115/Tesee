"""115 M115 编解码：chrome/downurl 的 RSA+XOR 混合方案。

算法事实（只读确立，见 DESIGN.md「协议确立依据」）：
- 加密：明文先与 4 字节密钥循环异或并整体逆序，再与 12 字节密钥异或，
  前缀 16 字节随机段（默认全零），最后按 117 字节分块做 RSA 公钥加密
  （PKCS#1 v1.5 形态填充：0x00 || 0x02… || 0x00 || msg），Base64 输出。
- 解密：Base64 解码后按 128 字节分块做 RSA 公钥运算（服务端以私钥加密
  响应），剥填充后取前 16 字节为随机段，由其派生 12 字节密钥异或并逆序，
  再与 4 字节密钥异或得明文。
- 密钥派生 ``rsa_gen_key`` 与常量表 G_kts 为协议常量。

本模块为按协议事实的独立实现；测试用本地生成 RSA 密钥对验证
「服务端私钥加密 → 本模块解密」与「本模块加密 → 私钥解密」双向回环。
"""

from __future__ import annotations

import base64

# 协议常量：密钥派生表（144 字节）
G_KTS = bytes((
    0xf0, 0xe5, 0x69, 0xae, 0xbf, 0xdc, 0xbf, 0x8a, 0x1a, 0x45, 0xe8, 0xbe, 0x7d, 0xa6, 0x73, 0xb8,
    0xde, 0x8f, 0xe7, 0xc4, 0x45, 0xda, 0x86, 0xc4, 0x9b, 0x64, 0x8b, 0x14, 0x6a, 0xb4, 0xf1, 0xaa,
    0x38, 0x01, 0x35, 0x9e, 0x26, 0x69, 0x2c, 0x86, 0x00, 0x6b, 0x4f, 0xa5, 0x36, 0x34, 0x62, 0xa6,
    0x2a, 0x96, 0x68, 0x18, 0xf2, 0x4a, 0xfd, 0xbd, 0x6b, 0x97, 0x8f, 0x4d, 0x8f, 0x89, 0x13, 0xb7,
    0x6c, 0x8e, 0x93, 0xed, 0x0e, 0x0d, 0x48, 0x3e, 0xd7, 0x2f, 0x88, 0xd8, 0xfe, 0xfe, 0x7e, 0x86,
    0x50, 0x95, 0x4f, 0xd1, 0xeb, 0x83, 0x26, 0x34, 0xdb, 0x66, 0x7b, 0x9c, 0x7e, 0x9d, 0x7a, 0x81,
    0x32, 0xea, 0xb6, 0x33, 0xde, 0x3a, 0xa9, 0x59, 0x34, 0x66, 0x3b, 0xaa, 0xba, 0x81, 0x60, 0x48,
    0xb9, 0xd5, 0x81, 0x9c, 0xf8, 0x6c, 0x84, 0x77, 0xff, 0x54, 0x78, 0x26, 0x5f, 0xbe, 0xe8, 0x1e,
    0x36, 0x9f, 0x34, 0x80, 0x5c, 0x45, 0x2c, 0x9b, 0x76, 0xd5, 0x1b, 0x8f, 0xcc, 0xc3, 0xb8, 0xf5,
))

RSA_N = 0x8686980c0f5a24c4b9d43020cd2c22703ff3f450756529058b1cf88f09b8602136477198a6e2683149659bd122c33592fdb5ad47944ad1ea4d36c6b172aad6338c3bb6ac6227502d010993ac967d1aef00f0c8e038de2e4d3bc2ec368af2e9f10a6f1eda4f7262f136420c07c331b871bf139f74f3010e3c4fe57df3afb71683
RSA_E = 0x10001

G_KEY_L = b"x\x06\xadL3\x86]\x18L\x01?F"  # 12 字节协议固定常量（加密侧用；解密侧按嵌入 randkey 派生）
RSA_KEY = b"\x8d\xa5\xa5\x8d"  # 4 字节（rand_key 全零时）
ZERO_RAND_KEY = b"\x00" * 16

BLOCK_SIZE = 128
_PLAIN_CHUNK = BLOCK_SIZE - 11


def _xor(src: bytes, key: bytes) -> bytes:
    """115 的分块异或：先处理 len&3 的余数段，再按密钥长度分块（每块从密钥头对齐）。"""
    out = bytearray()
    i = len(src) & 0b11
    if i:
        out += bytes(a ^ b for a, b in zip(src[:i], key[:i]))
    pos = i
    while pos < len(src):
        chunk = src[pos:pos + len(key)]
        out += bytes(a ^ b for a, b in zip(chunk, key))
        pos += len(key)
    return bytes(out)


def rsa_gen_key(rand_key: bytes, sk_len: int = 4) -> bytes:
    """由随机段派生异或密钥（协议算法）。"""
    xor_key = bytearray(sk_len)
    length = sk_len * (sk_len - 1)
    index = 0
    for i in range(sk_len):
        x = (rand_key[i] + G_KTS[index]) & 0xFF
        xor_key[i] = G_KTS[length] ^ x
        length -= sk_len
        index += sk_len
    return bytes(xor_key)


def _pad_pkcs1_v1_5(message: bytes, size: int = BLOCK_SIZE) -> int:
    data = bytearray(b"\x00")
    data += b"\x02" * (size - 2 - len(message))
    data += b"\x00"
    data += message
    return int.from_bytes(bytes(data), "big")


def _rsa_pubkey_encrypt(data: bytes, n: int = RSA_N, e: int = RSA_E) -> bytes:
    out = bytearray()
    for start in range(0, len(data), _PLAIN_CHUNK):
        chunk = data[start:start + _PLAIN_CHUNK]
        out += pow(_pad_pkcs1_v1_5(chunk), e, n).to_bytes(BLOCK_SIZE, "big")
    return bytes(out)


def _rsa_pubkey_decrypt(cipher_data: bytes, n: int = RSA_N, e: int = RSA_E) -> bytes:
    out = bytearray()
    for start in range(0, len(cipher_data), BLOCK_SIZE):
        block = cipher_data[start:start + BLOCK_SIZE]
        p = pow(int.from_bytes(block, "big"), e, n)
        b = p.to_bytes((p.bit_length() + 7) >> 3, "big")
        out += b[b.index(0) + 1:]
    return bytes(out)


def m115_encrypt(data: bytes, rand_key: bytes = ZERO_RAND_KEY,
                 n: int = RSA_N, e: int = RSA_E) -> bytes:
    """加密请求体，返回 Base64 字节串（表单 ``data`` 字段值）。"""
    key = RSA_KEY if rand_key == ZERO_RAND_KEY else rsa_gen_key(rand_key)
    tmp = _xor(data, key)[::-1]
    xor_data = rand_key + _xor(tmp, G_KEY_L)
    return base64.b64encode(_rsa_pubkey_encrypt(xor_data, n, e))


def m115_decrypt(cipher_data: bytes | str, n: int = RSA_N, e: int = RSA_E) -> bytes:
    """解密响应 ``data`` 字段（Base64 字符串），返回明文字节。"""
    if isinstance(cipher_data, str):
        cipher_data = cipher_data.encode("ascii")
    data = _rsa_pubkey_decrypt(base64.b64decode(cipher_data), n, e)
    randkey = data[:16]
    key_l = rsa_gen_key(randkey, 12)
    tmp = _xor(data[16:], key_l)[::-1]
    return _xor(tmp, RSA_KEY)
