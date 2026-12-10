"""115 上传 ECDH-AES 协议：加解密与签名（纯函数，无网络）。

协议常量与算法对齐 p115cipher / p115client 的公开实现：

- ``initupload.php`` 请求体为 urlencode 明文经 AES-128-CBC 加密后 base64；
  填充为 PKCS7 式，但明文长度恰为 16 倍数时不填充（与标准 PKCS7 不同）。
- 响应体为 AES 解密后再按 115 式 LZ4 分帧解压（``[u16le 块长][LZ4 block]``
  重复，每块解压上限 0x2000 字节），最后 JSON 解析。
- ``k_ec`` / ``sig`` / ``token`` 为 initupload 的三个签名参数。

本模块只做纯计算，不发网络请求；cookie、userkey 等凭据由调用方传入，
本模块不记录、不打印任何凭据值。
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import time
import zlib
from urllib.parse import urlencode

from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

AES_PUBKEY = bytes.fromhex(
    "1d030e80a178dceececda377de128d8ed9ddcf55ae61ed46ea121a1cfc81"
)
AES_KEY = bytes.fromhex("fb1a19d652f5aaf7bc651d0f69bf422f")
AES_IV = bytes.fromhex("69bf422f49960550a0ad44ec3446cb4c")
MD5_SALT = "Qclm8MGWUv59TnrR0XPg"
CRC_SALT = "^j>WD3Kr?J2gLFjD4W2y@"
APPVERSION = "36.2.28"
UA = "Mozilla/5.0 115disk/36.2.28 115Browser/36.2.28 115wangpan_android/36.2.28"

_LZ4_BLOCK_MAX = 0x2000


# -- AES-128-CBC ---------------------------------------------------------
def aes_encrypt(data: bytes) -> bytes:
    """AES-128-CBC 加密；填充规则：长度恰为 16 倍数时不填充。"""
    raw = bytes(data)
    pad_size = (-len(raw)) & 15
    if pad_size:
        raw = raw + bytes([pad_size]) * pad_size
    cipher = Cipher(algorithms.AES(AES_KEY), modes.CBC(AES_IV))
    encryptor = cipher.encryptor()
    return encryptor.update(raw) + encryptor.finalize()


def aes_decrypt(data: bytes) -> bytes:
    """AES-128-CBC 解密并按尾字节去填充。

    尾字节 ``b`` 在 1..15 且末尾 ``b`` 个字节全为 ``b`` 时去掉填充，
    否则原样返回（长度恰为 16 倍数的明文无填充，尾字节不构成填充时
    不得误删）。密文长度非 16 倍数时抛 ``ValueError``。
    """
    raw = bytes(data)
    if len(raw) % 16 != 0:
        raise ValueError("115 AES 密文长度不是 16 的倍数")
    cipher = Cipher(algorithms.AES(AES_KEY), modes.CBC(AES_IV))
    decryptor = cipher.decryptor()
    plain = decryptor.update(raw) + decryptor.finalize()
    if plain:
        pad = plain[-1]
        if 1 <= pad <= 15 and len(plain) >= pad and plain[-pad:] == bytes([pad]) * pad:
            plain = plain[:-pad]
    return plain


# -- 115 式 LZ4 ----------------------------------------------------------
def _lz4_decompress_block(block: bytes, max_output: int = _LZ4_BLOCK_MAX) -> bytes:
    """解压单个标准 LZ4 block（无帧头），输出上限 ``max_output`` 字节。

    格式：每段以 token 开头，高 4 位为 literal 长度（15 时后续字节累加，
    读到 <255 为止），随后 literal 字节；输入未结束时跟 2 字节小端 offset
    与低 4 位 match 长度（15 时累加，实际拷贝长度为该值 +4），从已输出
    内容的 ``offset`` 处回拷（允许重叠）。畸形输入抛 ``ValueError``。
    """
    out = bytearray()
    pos = 0
    total = len(block)
    while pos < total:
        token = block[pos]
        pos += 1
        literal_len = token >> 4
        if literal_len == 15:
            while True:
                if pos >= total:
                    raise ValueError("LZ4 literal 长度溢出")
                extra = block[pos]
                pos += 1
                literal_len += extra
                if extra != 255:
                    break
        if pos + literal_len > total:
            raise ValueError("LZ4 literal 越界")
        out += block[pos : pos + literal_len]
        pos += literal_len
        if len(out) > max_output:
            raise ValueError("LZ4 解压输出超过块上限")
        if pos >= total:
            break
        if pos + 2 > total:
            raise ValueError("LZ4 offset 越界")
        offset = block[pos] | (block[pos + 1] << 8)
        pos += 2
        if offset == 0 or offset > len(out):
            raise ValueError("LZ4 offset 非法")
        match_len = token & 15
        if match_len == 15:
            while True:
                if pos >= total:
                    raise ValueError("LZ4 match 长度溢出")
                extra = block[pos]
                pos += 1
                match_len += extra
                if extra != 255:
                    break
        match_len += 4
        if len(out) + match_len > max_output:
            raise ValueError("LZ4 解压输出超过块上限")
        start = len(out) - offset
        for i in range(match_len):
            out.append(out[start + i])
    return bytes(out)


def lz4_decompress_115(data: bytes) -> bytes:
    """解压 115 式 LZ4 分帧数据：重复的 ``[u16le 块长][LZ4 block]``。"""
    raw = bytes(data)
    out = bytearray()
    pos = 0
    while pos < len(raw):
        if pos + 2 > len(raw):
            raise ValueError("115 LZ4 分帧头不完整")
        block_len = raw[pos] | (raw[pos + 1] << 8)
        pos += 2
        if block_len == 0:
            break
        if pos + block_len > len(raw):
            raise ValueError("115 LZ4 块长度越界")
        out += _lz4_decompress_block(raw[pos : pos + block_len])
        pos += block_len
    return bytes(out)


def decrypt_response(data: bytes) -> dict:
    """解密 initupload 响应体：AES 解密 → 115 LZ4 解压 → JSON。

    响应帧格式（2026-12-10 NAS 实测）：``[AES-CBC 密文（16 的倍数）]
    [12 字节尾帧]``，尾帧不参与解密（与 p115cipher 参考实现的
    ``view[:len & -16]`` 截断一致）。故先截断到 16 的倍数再解密；
    截断后不足一块视为畸形响应。
    """
    raw = bytes(data)
    cipher_len = len(raw) & ~15
    if cipher_len < 16:
        raise ValueError("115 响应帧过短")
    plain = lz4_decompress_115(aes_decrypt(raw[:cipher_len]))
    result = json.loads(plain.decode("utf-8"))
    if not isinstance(result, dict):
        raise ValueError("115 响应 JSON 不是对象")
    return result


# -- 签名 ----------------------------------------------------------------
def make_k_ec(ts: int) -> str:
    """生成 initupload 的 ``k_ec`` 查询参数（base64）。"""
    payload = (
        AES_PUBKEY[:15]
        + b"\x00s\x00\x00\x00"
        + int(ts).to_bytes(4, "little")
        + AES_PUBKEY[15:]
        + b"\x00\x01\x00\x00\x00"
    )
    crc = zlib.crc32(CRC_SALT.encode("utf-8") + payload) & 0xFFFFFFFF
    return base64.b64encode(payload + crc.to_bytes(4, "little")).decode("ascii")


def make_sig(userid, fileid, target, userkey) -> str:
    """生成 initupload 的 ``sig``（大写 SHA1 hex）。"""
    inner = hashlib.sha1(f"{userid}{fileid}{target}0".encode("utf-8")).hexdigest()
    return hashlib.sha1((str(userkey) + inner + "000000").encode("utf-8")).hexdigest().upper()


def make_token(fileid, filesize, sign_key, sign_val, userid, t) -> str:
    """生成 initupload 的 ``token``（小写 MD5 hex）。"""
    userid_md5 = hashlib.md5(str(userid).encode("utf-8")).hexdigest()
    material = (
        MD5_SALT
        + f"{fileid}{filesize}{sign_key}{sign_val}{userid}{t}"
        + userid_md5
        + APPVERSION
    )
    return hashlib.md5(material.encode("utf-8")).hexdigest()


def build_initupload_body(
    *,
    filename,
    fileid,
    filesize,
    pid,
    userid,
    userkey,
    sign_key="",
    sign_val="",
    t=None,
) -> tuple[str, str]:
    """组装 initupload 请求，返回 ``(k_ec, data_b64)``。

    明文为 payload 真值项按 key 排序后的 urlencode（``appid=0``、空
    ``sign_key`` 等假值项不进明文，与参考实现一致）；``fileid`` 统一大写。
    ``filename`` 可含目录，此时 ``path`` 取其 dirname，纯文件名时为空串
    （进而被真值过滤）。
    """
    if t is None:
        t = int(time.time())
    t = int(t)
    fileid_upper = str(fileid).upper()
    target = f"U_1_{pid}"
    payload = {
        "appid": 0,
        "appversion": APPVERSION,
        "filename": str(filename),
        "fileid": fileid_upper,
        "filesize": filesize,
        "target": target,
        "path": os.path.dirname(str(filename)),
        "sign_key": sign_key or "",
        "sign_val": sign_val or "",
        "topupload": "true",
        "userid": userid,
        "userkey": userkey,
        "t": t,
        "sig": make_sig(userid, fileid_upper, target, userkey),
        "token": make_token(fileid_upper, filesize, sign_key or "", sign_val or "", userid, t),
    }
    plain = urlencode(sorted((k, str(v)) for k, v in payload.items() if v))
    data_b64 = base64.b64encode(aes_encrypt(plain.encode("utf-8"))).decode("ascii")
    return make_k_ec(t), data_b64
