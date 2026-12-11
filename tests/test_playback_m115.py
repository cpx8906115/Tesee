"""M115 编解码：用本地 RSA 密钥对验证双向回环与协议细节。"""

from __future__ import annotations

import base64

import pytest
from cryptography.hazmat.primitives.asymmetric import rsa

from app.playback.drives import m115cipher


@pytest.fixture(scope="module")
def keypair():
    private = rsa.generate_private_key(public_exponent=65537, key_size=1024)
    numbers = private.private_numbers()
    return numbers.public_numbers.n, numbers.public_numbers.e, numbers.d


def _server_encrypt(plain: bytes, n: int, d: int) -> bytes:
    """模拟 115 服务端加密响应：嵌入随机段（全零），12 字节密钥由其派生。

    注意协议不对称：请求加密用固定常量 G_KEY_L，响应解密按嵌入的
    randkey 派生 key_l（rsa_gen_key(randkey, 12)），两者不相等。
    """
    tmp = m115cipher._xor(plain, m115cipher.RSA_KEY)[::-1]
    key_l = m115cipher.rsa_gen_key(m115cipher.ZERO_RAND_KEY, 12)
    xor_data = m115cipher.ZERO_RAND_KEY + m115cipher._xor(tmp, key_l)
    out = bytearray()
    for start in range(0, len(xor_data), m115cipher._PLAIN_CHUNK):
        chunk = xor_data[start:start + m115cipher._PLAIN_CHUNK]
        out += pow(m115cipher._pad_pkcs1_v1_5(chunk), d, n).to_bytes(128, "big")
    return base64.b64encode(bytes(out))


def test_decrypt_server_response(keypair):
    n, e, d = keypair
    plain = b'{"file_name":"x.mkv","url":{"url":"https://cdn.example/x.mkv?t=1"}}'
    cipher = _server_encrypt(plain, n, d)
    assert m115cipher.m115_decrypt(cipher, n=n, e=e) == plain


def test_encrypt_request_decryptable_by_private_key(keypair):
    n, e, d = keypair
    plain = b'{"pickcode":"abc123"}'
    cipher_b64 = m115cipher.m115_encrypt(plain, n=n, e=e)
    raw = base64.b64decode(cipher_b64)
    assert len(raw) % 128 == 0
    # 私钥解密后剥填充
    p = pow(int.from_bytes(raw[:128], "big"), d, n)
    padded = p.to_bytes(128, "big")
    assert padded[0] == 0 and padded[1] == 2
    xor_data = padded[padded.index(0, 2) + 1:]
    assert xor_data[:16] == m115cipher.ZERO_RAND_KEY
    tmp = m115cipher._xor(xor_data[16:], m115cipher.G_KEY_L)[::-1]
    assert m115cipher._xor(tmp, m115cipher.RSA_KEY) == plain


def test_g_key_l_is_protocol_constant():
    # 加密侧 12 字节密钥是协议固定常量，与 rsa_gen_key(全零,12) 的派生值
    # 不相等（2026-12-08 真实 downurl 实测：用派生值加密服务端报
    # 50001 提取码不能为空，改用此常量后正常）
    assert m115cipher.G_KEY_L == b"x\x06\xadL3\x86]\x18L\x01?F"
    assert m115cipher.rsa_gen_key(m115cipher.ZERO_RAND_KEY, 12) != m115cipher.G_KEY_L


def test_xor_chunking_matches_protocol():
    # 余数段先异或，随后每块从密钥头对齐（非标准循环异或）
    src = bytes(range(20))
    key = b"\x01\x02\x03\x04"
    out = m115cipher._xor(src, key)
    expected = bytearray()
    i = len(src) & 0b11
    expected += bytes(a ^ b for a, b in zip(src[:i], key[:i]))
    pos = i
    while pos < len(src):
        chunk = src[pos:pos + len(key)]
        expected += bytes(a ^ b for a, b in zip(chunk, key))
        pos += len(key)
    assert out == bytes(expected)
    assert m115cipher._xor(out, key) == src


def test_long_payload_multi_block(keypair):
    n, e, d = keypair
    plain = b"x" * 500
    cipher = _server_encrypt(plain, n, d)
    assert m115cipher.m115_decrypt(cipher, n=n, e=e) == plain
