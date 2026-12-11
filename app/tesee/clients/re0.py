"""影巢 RE0（re0.me）网页会话客户端。

协议还原（2026-12-11，站点 JS chunk 4102 + WASM hdh_security 逆向实测）：
- 会话握手 POST /api/public/security/session/handshake：X25519 临时公钥 +
  ua_fingerprint(SHA256 hex) + 毫秒 ts + bind_token + PoW
  (SHA256("{pub_b64}:{ts}:" + nonce36) 前导零比特 >= 16)。
- 密钥派生 HKDF-SHA256(ikm=X25519 shared, salt=cid UTF-8, info=b"hdh/v1")：
  enc_key=OKM[0:32]（AES-256-GCM 解密），sign_key=OKM[32:64]（HMAC）。
- 请求签名头 X-HDH-Cid/TS/Nonce/Sig/Kid=1：
  Sig=HMAC-SHA256(sign_key, "METHOD\\nsigningPath\\nTS\\nNONCE\\nsha256hex(body)\\nCID\\nUID\\n1")。
  signingPath 为 pathname + 规范化 query（数字 key 数值升序在前，其余原序，
  key/value 先百分号解码再按 RFC3986 unreserved 重编码）。
- 响应 X-HDH-Enc 存在时体为 base64(nonce12 || AES-256-GCM 密文+tag)。
- 响应验签 X-HDH-RSig = HMAC-SHA256(sign_key, "{pathname}|{status}|{rts}|{sha256hex(body)}")；
  敏感路径缺 RSig 丢弃。
- 401 会话类错误码重新握手重试；stale_ts 校准时钟；replay 换 nonce。
- 登录 POST /api/public/auth/login（签名），密码 base64 传输
  (password_transport="base64")；成功后以 bindSecret 为 bind_token 重新握手。
- 解锁等敏感操作可能要求 Action Proof：POST /api/customer/action-proof/challenge
  取挑战后按 ap-v1 算法（SHA256 派生表 + AES S-box 自定义分组加密）求解，
  以 X-Action-Proof 等头回带。求解器已用站点 JS 函数对拍验证。
"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import hmac
import json
import re
import secrets
import time
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import quote, unquote_plus, urlsplit

import httpx
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.x25519 import (
    X25519PrivateKey,
    X25519PublicKey,
)
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from app.tesee.clients.common import (
    AccountStatus,
    RateLimiter,
    ResourceCandidate,
    UnlockResult,
    parse_size_to_bytes,
    resolution_rank,
)
from app.tesee.clients.hdhaven import fold_access_code, normalize_pan
from app.tesee.errors import ClientError

PROVIDER = "re0"
DEFAULT_BASE = "https://re0.me"

_USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)
_LANGUAGES = "zh-CN,en-US"
_HANDSHAKE_PATH = "/api/public/security/session/handshake"
_TIME_PATH = "/api/public/security/time"
_LOGIN_PATH = "/api/public/auth/login"
_REFRESH_PATH = "/api/public/auth/refresh"
_CURRENT_PATH = "/api/customer/user/current"
_CHECKIN_PATH = "/api/customer/user/checkin"
_RESOURCES_PATH = "/api/customer/resources"
_PLAYLIST_CANDIDATES_PATH = "/api/customer/playlists/resource-candidates"
_CHALLENGE_PATH = "/api/customer/action-proof/challenge"

_SESSION_CODES = {
    "invalid_session",
    "missing_signature",
    "signature_invalid",
    "session_user_mismatch",
}
_MANUAL_CODES = {
    "probation_unlock_forbidden",
    "probation_daily_unlock_limit_exceeded",
    "probation_action_forbidden",
    "account_dormant",
}
_PROOF_CODES = {
    "action_proof_required",
    "proof_required",
    "challenge_required",
    "action_proof_missing",
    "missing_action_proof",
    "action_proof_invalid",
    "invalid_action_proof",
    "action_proof_expired",
    "expired_challenge",
}
_PROOF_ACTIONS = ("resource_unlock", "unlock_resource", "unlock", "resources_unlock")
_SENSITIVE_EXACT = {
    "/api/customer/user/checkin",
    "/api/customer/user/change-email",
    "/api/customer/user/change-email-code",
    "/api/customer/user/change-password",
    "/api/customer/user/current",
    "/api/customer/points-logs",
    "/api/customer/site-data",
}
_SENSITIVE_UNLOCK_RE = re.compile(
    r"^/api/customer/(resources|music_resources|tv-follow/packs)/[^/]+/unlock$"
)

# 标准 AES S-box（站点 JS 常量 l，逐字节一致）
_SBOX = bytes.fromhex(
    "637c777bf26b6fc53001672bfed7ab76ca82c97dfa5947f0add4a2af9ca472c0"
    "b7fd9326363ff7cc34a5e5f171d8311504c723c31896059a071280e2eb27b275"
    "09832c1a1b6e5aa0523bd6b329e32f8453d100ed20fcb15b6acbbe394a4c58cf"
    "d0efaafb434d338545f9027f503c9fa851a3408f929d38f5bcb6da2110fff3d2"
    "cd0c13ec5f974417c4a77e3d645d197360814fdc222a908846eeb814de5e0bdb"
    "e0323a0a4906245cc2d3ac629195e479e7c8376d8dd54ea96c56f4ea657aae08"
    "ba78252e1ca6b4c6e8dd741f4bbd8b8a703eb5664803f60e613557b986c11d9e"
    "e1f8981169d98e949b1e87e9ce5528df8ca1890dbfe6426841992d0fb054bb16"
)


def _sget(settings: Any, key: str, default: str = "", *, secret: bool = False) -> str:
    if settings is None:
        return default
    try:
        if secret and hasattr(settings, "get_secret"):
            val = settings.get_secret(key, default)
        elif hasattr(settings, "get"):
            val = settings.get(key, default)
        else:
            val = default
    except Exception:
        return default
    return default if val is None else str(val)


def _sset(settings: Any, key: str, value: str, *, secret: bool = False) -> None:
    if settings is None:
        return
    try:
        if secret and hasattr(settings, "set_secret"):
            settings.set_secret(key, value)
        elif hasattr(settings, "set"):
            settings.set(key, value)
    except Exception:
        pass


def _setting_float(settings: Any, key: str, default: float) -> float:
    try:
        return float(_sget(settings, key, str(default)) or default)
    except (TypeError, ValueError):
        return default


def _first(obj: Any, *keys: str, default: Any = None) -> Any:
    if isinstance(obj, dict):
        for key in keys:
            if key in obj and obj[key] not in (None, ""):
                return obj[key]
    return default


def _find_value(obj: Any, keys: tuple[str, ...]) -> Any:
    if isinstance(obj, dict):
        for key in keys:
            if key in obj and obj[key] not in (None, ""):
                return obj[key]
        for val in obj.values():
            found = _find_value(val, keys)
            if found not in (None, ""):
                return found
    elif isinstance(obj, list):
        for val in obj:
            found = _find_value(val, keys)
            if found not in (None, ""):
                return found
    return None


def _to_int(value: Any, default: int = 0) -> int:
    try:
        if isinstance(value, bool):
            return int(value)
        return int(float(value))
    except (TypeError, ValueError):
        return default


def _to_bool(value: Any, default: bool = False) -> bool:
    if isinstance(value, bool):
        return value
    if value is None:
        return default
    if isinstance(value, (int, float)):
        return value != 0
    text = str(value).strip().lower()
    if text in ("1", "true", "yes", "y", "on"):
        return True
    if text in ("0", "false", "no", "n", "off", ""):
        return False
    return default


def _b64decode_loose(value: str) -> bytes:
    text = str(value or "").strip()
    text += "=" * (-len(text) % 4)
    return base64.b64decode(text, altchars=b"-_", validate=False)


def hkdf_sha256(ikm: bytes, salt: bytes, info: bytes, length: int) -> bytes:
    prk = hmac.new(salt, ikm, hashlib.sha256).digest()
    okm = b""
    block = b""
    counter = 1
    while len(okm) < length:
        block = hmac.new(prk, block + info + bytes([counter]), hashlib.sha256).digest()
        okm += block
        counter += 1
    return okm[:length]


def derive_session_keys(shared: bytes, cid: str) -> tuple[bytes, bytes]:
    okm = hkdf_sha256(shared, str(cid).encode("utf-8"), b"hdh/v1", 64)
    return okm[0:32], okm[32:64]


def ua_fingerprint(user_agent: str = _USER_AGENT, languages: str = _LANGUAGES) -> str:
    return hashlib.sha256(f"{user_agent}|{languages}".encode("utf-8")).hexdigest()


def _base36(n: int) -> str:
    if n == 0:
        return "0"
    digits = "0123456789abcdefghijklmnopqrstuvwxyz"
    out = ""
    while n:
        n, rem = divmod(n, 36)
        out = digits[rem] + out
    return out


def _leading_zero_bits(digest: bytes) -> int:
    bits = 0
    for byte in digest:
        if byte == 0:
            bits += 8
            continue
        bits += 8 - byte.bit_length()
        break
    return bits


def solve_pow(client_pub_b64: str, ts: int, bits: int = 16) -> str:
    prefix = f"{client_pub_b64}:{ts}:".encode("utf-8")
    nonce = 0
    while True:
        text = _base36(nonce)
        if _leading_zero_bits(hashlib.sha256(prefix + text.encode("ascii")).digest()) >= bits:
            return text
        nonce += 1


def _decode_component(text: str) -> str:
    return unquote_plus(text, encoding="utf-8", errors="replace")


def _encode_component(text: str) -> str:
    return quote(text, safe="-._~")


_NUMERIC_KEY_RE = re.compile(r"^(0|[1-9][0-9]*)$")


def _is_numeric_key(key: str) -> bool:
    return bool(_NUMERIC_KEY_RE.match(key)) and int(key) < 2**32


def canonical_query(query: str) -> str:
    if not query:
        return ""
    groups: dict[str, list[str]] = {}
    order: list[str] = []
    for pair in query.split("&"):
        if not pair:
            continue
        if "=" in pair:
            raw_key, raw_val = pair.split("=", 1)
        else:
            raw_key, raw_val = pair, ""
        key = _decode_component(raw_key)
        val = _decode_component(raw_val)
        if key not in groups:
            groups[key] = []
            order.append(key)
        groups[key].append(val)
    numeric = sorted((k for k in order if _is_numeric_key(k)), key=int)
    rest = [k for k in order if not _is_numeric_key(k)]
    parts: list[str] = []
    for key in numeric + rest:
        for val in groups[key]:
            parts.append(f"{_encode_component(key)}={_encode_component(val)}")
    return "&".join(parts)


def canonical_signing_path(path: str, params: dict[str, Any] | None = None) -> tuple[str, str, str]:
    split = urlsplit(path)
    pathname = split.path or path
    raw_query = split.query
    if params:
        pairs: list[tuple[str, str]] = []
        for key, val in params.items():
            if val is None:
                continue
            if isinstance(val, (list, tuple)):
                for item in val:
                    pairs.append((str(key), str(item)))
            elif isinstance(val, bool):
                pairs.append((str(key), "true" if val else "false"))
            else:
                pairs.append((str(key), str(val)))
        raw_query = "&".join(
            f"{_encode_component(k)}={_encode_component(v)}" for k, v in pairs
        )
    canon = canonical_query(raw_query)
    signing = pathname + (f"?{canon}" if canon else "")
    return pathname, canon, signing


def sign_request(
    sign_key: bytes,
    method: str,
    signing_path: str,
    ts: str,
    nonce: str,
    body: bytes,
    cid: str,
    uid: str,
) -> str:
    body_hash = hashlib.sha256(body or b"").hexdigest()
    msg = f"{method.upper()}\n{signing_path}\n{ts}\n{nonce}\n{body_hash}\n{cid}\n{uid}\n1"
    return hmac.new(sign_key, msg.encode("utf-8"), hashlib.sha256).hexdigest()


def verify_response_signature(
    sign_key: bytes, pathname: str, status: int, rts: str, body: bytes, rsig: str
) -> bool:
    body_hash = hashlib.sha256(body or b"").hexdigest()
    msg = f"{pathname}|{status}|{rts}|{body_hash}"
    expected = hmac.new(sign_key, msg.encode("utf-8"), hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, str(rsig or "").strip().lower())


def encrypt_query_payload(enc_key: bytes, payload: Any) -> str:
    """请求侧加密查询载荷：base64(nonce12 || AES-256-GCM(JSON))。

    /api/customer/resources 的 query 参数是加密载荷（明文关键词
    会被上游以「缺少查询参数」拒绝，base64 明文则报解密失败）。
    """
    plain = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    nonce = secrets.token_bytes(12)
    ct = AESGCM(enc_key).encrypt(nonce, plain, None)
    return base64.b64encode(nonce + ct).decode("ascii")


def decrypt_response_body(enc_key: bytes, body: bytes) -> bytes:
    text = (body or b"").decode("utf-8", errors="replace").strip()
    if text.startswith('"'):
        try:
            parsed = json.loads(text)
            if isinstance(parsed, str):
                text = parsed
        except Exception:
            pass
    raw = _b64decode_loose(text)
    if len(raw) < 28:
        raise ClientError("影巢响应解密失败", kind="manual", provider=PROVIDER,
                          provider_code="decrypt_failed")
    return AESGCM(enc_key).decrypt(raw[:12], raw[12:], None)


def is_sensitive_path(pathname: str) -> bool:
    if pathname in _SENSITIVE_EXACT:
        return True
    if any(pathname.startswith(p + "/") for p in _SENSITIVE_EXACT):
        return True
    return bool(_SENSITIVE_UNLOCK_RE.match(pathname))


# ---------------------------------------------------------------------------
# Action Proof（ap-v1）
# ---------------------------------------------------------------------------

def _sha256_bytes(text: str) -> bytes:
    return hashlib.sha256(text.encode("utf-8")).digest()


def _d16(text: str) -> bytes:
    return _sha256_bytes(text)[:16]


def _rotl8(value: int, shift: int) -> int:
    shift %= 8
    value &= 255
    if shift == 0:
        return value
    return ((value << shift) | (value >> (8 - shift))) & 255


def _proof_tables(table_version: str, profile: str, profile_salt: str) -> dict[str, Any]:
    base = f"{table_version.strip()}:{profile.strip()}:{profile_salt.strip()}"
    word_tables: list[list[int]] = []
    for t in range(4):
        table = []
        for e in range(256):
            digest = _sha256_bytes(f"{base}:word:{t}:{e}")
            table.append(int.from_bytes(digest[:4], "big"))
        word_tables.append(table)
    round_keys = [_d16(f"{base}:round-key:{i:02d}") for i in range(12)]
    permutations: list[list[int]] = []
    for i in range(12):
        perm = list(range(16))
        r = _d16(f"{base}:perm:{i:02d}")
        for e in range(16):
            n = r[e] % 16
            perm[e], perm[n] = perm[n], perm[e]
        permutations.append(perm)
    return {
        "word_tables": word_tables,
        "state": _d16(f"{base}:state"),
        "iv": _d16(f"{base}:iv"),
        "seed_mask": _d16(f"{base}:seed"),
        "final_in": _d16(f"{base}:final-in"),
        "final_out": _d16(f"{base}:final-out"),
        "round_keys": round_keys,
        "permutations": permutations,
    }


def _proof_canonical(
    challenge: dict[str, Any],
    *,
    request_nonce: str,
    session_hint: str,
    body_hash: str,
    client_caps: str = "",
) -> str:
    def s(key: str, default: str = "") -> str:
        val = challenge.get(key, default)
        return str(default if val is None else val).strip()

    def i(key: str) -> int:
        return _to_int(challenge.get(key), 0)

    canonical = (
        f"v={s('algorithm_version', 'ap-v1') or 'ap-v1'}"
        f"&cid={s('challenge_id')}"
        f"&sn={s('server_nonce')}"
        f"&uid={i('user_id')}"
        f"&act={s('action')}"
        f"&m={s('method').upper()}"
        f"&p={s('path_template')}"
        f"&slug={s('resource_slug')}"
        f"&bh={str(body_hash or '').strip()}"
        f"&rh={str(request_nonce or '').strip()}"
        f"&sh={str(session_hint or '').strip()}"
        f"&cc={str(client_caps or '').strip()}"
        f"&iat={i('issued_at')}"
        f"&exp={i('expires_at')}"
        f"&tv={s('table_version')}"
        f"&pf={s('profile')}"
        f"&ps={s('profile_salt')}"
    )
    if len(canonical.encode("utf-8")) > 1024:
        raise ClientError("影巢行动证明参数过长", kind="manual", provider=PROVIDER,
                          provider_code="action_proof_canonical_too_long")
    return canonical


def _proof_encrypt(canonical: str, tables: dict[str, Any]) -> str:
    data = bytearray(canonical.encode("utf-8"))
    pad = 16 - (len(data) % 16)
    data.extend([pad] * pad)
    word_tables = tables["word_tables"]
    state = tables["state"]
    stage1 = bytearray(len(data))
    for i in range(0, len(data), 4):
        a = (
            word_tables[0][data[i]]
            ^ word_tables[1][data[i + 1]]
            ^ word_tables[2][data[i + 2]]
            ^ word_tables[3][data[i + 3]]
        ) & 0xFFFFFFFF
        stage1[i] = ((a >> 24) ^ state[i % 16]) & 255
        stage1[i + 1] = ((a >> 16) ^ state[(i + 1) % 16]) & 255
        stage1[i + 2] = ((a >> 8) ^ state[(i + 2) % 16]) & 255
        stage1[i + 3] = (a ^ state[(i + 3) % 16]) & 255
    out = bytearray()
    prev = bytearray(tables["iv"])
    seed_mask = tables["seed_mask"]
    final_in = tables["final_in"]
    final_out = tables["final_out"]
    round_keys = tables["round_keys"]
    permutations = tables["permutations"]
    for block_start in range(0, len(stage1), 16):
        block = stage1[block_start:block_start + 16]
        r = bytearray(16)
        for j in range(16):
            r[j] = _SBOX[(block[j] ^ prev[j] ^ seed_mask[j] ^ ((17 * j) & 255)) & 255]
        n = 0
        for e in range(12):
            a = bytearray(16)
            perm = permutations[e]
            rk = round_keys[e]
            for i in range(16):
                n = (n ^ r[i]) & 255
                o = (r[perm[i]] ^ rk[i] ^ n ^ (((13 * e) + i) & 255)) & 255
                a[i] = (_SBOX[o] ^ _rotl8(o, (e + i) % 7 + 1)) & 255
            r = a
        block_out = bytearray(16)
        for j in range(16):
            block_out[j] = _rotl8(
                _SBOX[_rotl8(r[j] ^ final_in[j], final_in[j] % 7 + 1)] ^ final_out[j],
                final_out[j] % 5 + 1,
            )
        out.extend(block_out)
        prev = block_out
    return out.hex()


def solve_action_proof(
    challenge: dict[str, Any],
    *,
    session_hint: str,
    request_nonce: str,
    body_hash: str,
    client_caps: str = "",
    tables_cache: dict[str, Any] | None = None,
) -> dict[str, str]:
    """按 ap-v1 求解行动证明，返回回带头。"""
    if not isinstance(challenge, dict) or not challenge.get("challenge_id"):
        raise ClientError("影巢行动证明挑战无效", kind="manual", provider=PROVIDER,
                          provider_code="action_proof_challenge_invalid")
    table_version = str(challenge.get("table_version") or "").strip()
    profile = str(challenge.get("profile") or "").strip()
    profile_salt = str(challenge.get("profile_salt") or "").strip()
    cache_key = f"{table_version}:{profile}:{profile_salt}"
    if tables_cache is not None and cache_key in tables_cache:
        tables = tables_cache[cache_key]
    else:
        tables = _proof_tables(table_version, profile, profile_salt)
        if tables_cache is not None:
            tables_cache[cache_key] = tables
    canonical = _proof_canonical(
        challenge,
        request_nonce=request_nonce,
        session_hint=session_hint,
        body_hash=body_hash,
        client_caps=client_caps,
    )
    proof = _proof_encrypt(canonical, tables)
    headers = {
        "X-Action-Proof": proof,
        "X-Action-Challenge": str(challenge.get("challenge_id")),
        "X-Action-Nonce": request_nonce,
        "X-Action-Algorithm": str(challenge.get("algorithm_version") or "ap-v1"),
    }
    if client_caps:
        headers["X-Action-Caps"] = client_caps
    return headers


# ---------------------------------------------------------------------------
# 会话与响应
# ---------------------------------------------------------------------------

@dataclass
class _SecureSession:
    cid: str = ""
    expires_at_ms: int = 0
    enc_key: bytes = b""
    sign_key: bytes = b""
    uid: str = "0"
    bind_secret: str = ""
    cookies: dict[str, str] = field(default_factory=dict)
    clock_offset_ms: int = 0

    def valid(self, now_ms: int) -> bool:
        return bool(self.cid and self.enc_key and self.sign_key
                    and self.expires_at_ms - 60000 > now_ms)

    def clear_secure(self, *, keep_bind: bool = True) -> None:
        self.cid = ""
        self.expires_at_ms = 0
        self.enc_key = b""
        self.sign_key = b""
        if not keep_bind:
            self.bind_secret = ""

    def to_json(self) -> str:
        return json.dumps({
            "cid": self.cid,
            "expires_at_ms": self.expires_at_ms,
            "enc_key": base64.b64encode(self.enc_key).decode() if self.enc_key else "",
            "sign_key": base64.b64encode(self.sign_key).decode() if self.sign_key else "",
            "uid": self.uid,
            "bind_secret": self.bind_secret,
            "cookies": self.cookies,
            "clock_offset_ms": self.clock_offset_ms,
        }, separators=(",", ":"))

    @classmethod
    def from_json(cls, raw: str) -> "_SecureSession":
        try:
            data = json.loads(raw or "{}")
        except Exception:
            return cls()
        if not isinstance(data, dict):
            return cls()

        def dec(key: str) -> bytes:
            try:
                return _b64decode_loose(str(data.get(key) or "")) if data.get(key) else b""
            except Exception:
                return b""

        cookies = data.get("cookies") if isinstance(data.get("cookies"), dict) else {}
        return cls(
            cid=str(data.get("cid") or ""),
            expires_at_ms=_to_int(data.get("expires_at_ms"), 0),
            enc_key=dec("enc_key"),
            sign_key=dec("sign_key"),
            uid=str(data.get("uid") or "0"),
            bind_secret=str(data.get("bind_secret") or ""),
            cookies={str(k): str(v) for k, v in cookies.items()},
            clock_offset_ms=_to_int(data.get("clock_offset_ms"), 0),
        )


@dataclass
class _Response:
    status: int
    payload: Any
    body: bytes
    headers: Any
    pathname: str

    @property
    def code(self) -> str:
        val = _find_value(self.payload, ("code", "error_code"))
        if isinstance(val, str) and val:
            return val
        err = self.payload.get("error") if isinstance(self.payload, dict) else None
        if isinstance(err, dict):
            inner = err.get("code") or err.get("error_code")
            if isinstance(inner, str):
                return inner
        return ""

    @property
    def message(self) -> str:
        val = _find_value(self.payload, ("description", "message", "msg", "error_message"))
        if isinstance(val, str) and val:
            return val
        err = self.payload.get("error") if isinstance(self.payload, dict) else None
        if isinstance(err, str):
            return err
        return ""

    @property
    def ok(self) -> bool:
        if not (200 <= self.status < 300):
            return False
        if isinstance(self.payload, dict) and self.payload.get("success") is False:
            return False
        return True

    @property
    def data(self) -> Any:
        if isinstance(self.payload, dict):
            if "data" in self.payload:
                return self.payload["data"]
            return self.payload
        return self.payload


# ---------------------------------------------------------------------------
# 客户端
# ---------------------------------------------------------------------------

class Re0Client:
    """影巢 RE0 网页会话客户端，接口对齐 HDHavenClient。"""

    provider = PROVIDER

    def __init__(
        self,
        settings: Any,
        client: httpx.AsyncClient | None = None,
        transport: httpx.AsyncBaseTransport | None = None,
        timeout: float = 20.0,
    ) -> None:
        self.settings = settings
        self.client = client or httpx.AsyncClient(
            timeout=timeout, transport=transport, follow_redirects=False, trust_env=False
        )
        self._limiter = RateLimiter(_setting_float(settings, "re0_min_interval_sec", 1.0))
        self._unlock_limiter = RateLimiter(
            _setting_float(settings, "re0_unlock_interval_sec", 6.0)
        )
        self._session = _SecureSession()
        self._session_loaded = False
        self._lock: asyncio.Lock | None = None
        self._lock_loop: Any = None
        self._profile_cache: dict[str, Any] | None = None
        self._profile_cached_at = 0.0
        self._proof_tables_cache: dict[str, Any] = {}

    @property
    def base_url(self) -> str:
        raw = (_sget(self.settings, "re0_api_base", DEFAULT_BASE) or DEFAULT_BASE).strip()
        raw = raw.rstrip("/")
        if raw.endswith("/api"):
            raw = raw[:-4]
        return raw or DEFAULT_BASE

    @property
    def _username(self) -> str:
        return _sget(self.settings, "re0_username", "").strip()

    @property
    def _password(self) -> str:
        return _sget(self.settings, "re0_password", "", secret=True)

    def _configured(self) -> bool:
        return bool(self._username and self._password)

    def _get_lock(self) -> asyncio.Lock:
        loop = asyncio.get_running_loop()
        if self._lock is None or self._lock_loop is not loop:
            self._lock = asyncio.Lock()
            self._lock_loop = loop
        return self._lock

    def _load_session(self) -> None:
        if self._session_loaded:
            return
        self._session_loaded = True
        raw = _sget(self.settings, "re0_session", "", secret=True)
        if raw:
            self._session = _SecureSession.from_json(raw)

    def _persist_session(self) -> None:
        _sset(self.settings, "re0_session", self._session.to_json(), secret=True)

    def _now_ms(self) -> int:
        return int(time.time() * 1000) + self._session.clock_offset_ms

    def _update_uid(self) -> None:
        hdh_uid = self._session.cookies.get("hdh_uid", "")
        if re.fullmatch(r"[1-9]\d*", hdh_uid or ""):
            self._session.uid = hdh_uid
            return
        token = self._session.cookies.get("token", "")
        parts = token.split(".")
        if len(parts) >= 2:
            try:
                payload = json.loads(_b64decode_loose(parts[1]).decode("utf-8", "replace"))
                uid = payload.get("user_id") or payload.get("sub")
                if uid is not None and re.fullmatch(r"[1-9]\d*", str(uid)):
                    self._session.uid = str(uid)
                    return
            except Exception:
                pass
        if not self._session.cookies.get("token"):
            self._session.uid = "0"

    def _collect_cookies(self, response: httpx.Response) -> None:
        try:
            headers = response.headers.get_list("set-cookie")
        except Exception:
            headers = []
        changed = False
        for header in headers:
            first = str(header).split(";", 1)[0].strip()
            if "=" not in first:
                continue
            name, value = first.split("=", 1)
            name = name.strip()
            value = value.strip()
            lowered = str(header).lower()
            if not value or "max-age=0" in lowered:
                if name in self._session.cookies:
                    del self._session.cookies[name]
                    changed = True
            elif self._session.cookies.get(name) != value:
                self._session.cookies[name] = value
                changed = True
        try:
            self.client.cookies.clear()
        except Exception:
            pass
        if changed:
            self._update_uid()
            self._persist_session()

    def _collect_auth_payload(self, data: Any) -> None:
        token = _find_value(data, ("token", "access_token", "jwt", "auth_token"))
        csrf = _find_value(data, ("csrf_access_token", "csrf_token", "csrfToken"))
        changed = False
        if isinstance(token, str) and token and self._session.cookies.get("token") != token:
            self._session.cookies["token"] = token
            changed = True
        if isinstance(csrf, str) and csrf and self._session.cookies.get("csrf_access_token") != csrf:
            self._session.cookies["csrf_access_token"] = csrf
            changed = True
        if changed:
            self._update_uid()
            self._persist_session()

    def _has_auth_cookie(self) -> bool:
        self._load_session()
        return bool(self._session.cookies.get("token") or self._session.cookies.get("hdh_uid"))

    def _base_headers(self) -> dict[str, str]:
        headers = {
            "Accept": "application/json",
            "User-Agent": _USER_AGENT,
            "Referer": self.base_url + "/",
            "Origin": self.base_url,
        }
        if self._session.cookies:
            headers["Cookie"] = "; ".join(
                f"{k}={v}" for k, v in self._session.cookies.items() if v
            )
        csrf = self._session.cookies.get("csrf_access_token")
        if csrf:
            headers["X-CSRF-TOKEN"] = csrf
        return headers

    async def _sync_clock(self) -> None:
        await self._limiter.acquire()
        try:
            resp = await self.client.get(
                self.base_url + _TIME_PATH, headers=self._base_headers()
            )
        except httpx.HTTPError as exc:
            raise ClientError(f"影巢时钟同步失败：{exc}", kind="network",
                              retryable=True, provider=PROVIDER,
                              provider_code="clock_sync_failed") from exc
        self._collect_cookies(resp)
        try:
            payload = resp.json()
        except Exception:
            payload = {}
        server_ms = _find_value(payload, ("server_time_ms", "serverTimeMs", "time_ms"))
        if server_ms is None:
            raise ClientError("影巢时钟同步失败", kind="network", retryable=True,
                              provider=PROVIDER, provider_code="clock_sync_failed")
        self._session.clock_offset_ms = _to_int(server_ms) - int(time.time() * 1000)
        self._persist_session()

    async def _handshake(self, bind_token: str | None = None) -> _SecureSession:
        self._load_session()
        bind = self._session.bind_secret if bind_token is None else bind_token
        allow_bind_fallback = bind_token is None
        last_error: ClientError | None = None
        for attempt in range(3):
            priv = X25519PrivateKey.generate()
            pub_raw = priv.public_key().public_bytes(
                serialization.Encoding.Raw, serialization.PublicFormat.Raw
            )
            pub_b64 = base64.b64encode(pub_raw).decode()
            ts = self._now_ms()
            pow_nonce = await asyncio.to_thread(solve_pow, pub_b64, ts, 16)
            body = {
                "client_pub": pub_b64,
                "ua_fingerprint": ua_fingerprint(),
                "ts": ts,
                "bind_token": bind or "",
                "pow_nonce": pow_nonce,
            }
            headers = self._base_headers()
            headers["Content-Type"] = "application/json"
            await self._limiter.acquire()
            try:
                resp = await self.client.post(
                    self.base_url + _HANDSHAKE_PATH, json=body, headers=headers
                )
            except httpx.HTTPError as exc:
                last_error = ClientError(f"影巢会话握手失败：{exc}", kind="network",
                                         retryable=True, provider=PROVIDER,
                                         provider_code="transport")
                if attempt < 2:
                    await asyncio.sleep(0.5 * (attempt + 1))
                    continue
                raise last_error from exc
            self._collect_cookies(resp)
            try:
                payload = resp.json()
            except Exception:
                payload = {}
            data = payload.get("data") if isinstance(payload, dict) else None
            if resp.status_code < 300 and isinstance(data, dict) and data.get("cid"):
                try:
                    server_pub = _b64decode_loose(str(data.get("server_pub") or ""))
                    shared = priv.exchange(X25519PublicKey.from_public_bytes(server_pub))
                except Exception as exc:
                    raise ClientError("影巢会话握手密钥协商失败", kind="manual",
                                      provider=PROVIDER,
                                      provider_code="handshake_key_failed") from exc
                cid = str(data["cid"])
                enc_key, sign_key = derive_session_keys(shared, cid)
                expires = _to_int(data.get("expires_at"), 0)
                expires_ms = expires if expires > 10**11 else expires * 1000
                self._session.cid = cid
                self._session.expires_at_ms = expires_ms
                self._session.enc_key = enc_key
                self._session.sign_key = sign_key
                self._session.bind_secret = bind or ""
                self._update_uid()
                self._persist_session()
                return self._session
            code = ""
            message = ""
            if isinstance(payload, dict):
                code = str(_find_value(payload, ("code", "error_code")) or "")
                message = str(_find_value(payload, ("message", "description", "msg")) or "")
            if code == "stale_ts" and attempt == 0:
                await self._sync_clock()
                continue
            if bind and allow_bind_fallback and attempt == 0 and resp.status_code in (400, 401, 403):
                bind = ""
                self._session.bind_secret = ""
                continue
            last_error = ClientError(
                message or "影巢会话握手失败",
                kind="manual" if resp.status_code == 403 else "network",
                retryable=resp.status_code >= 500,
                status_code=resp.status_code,
                provider_code=code or "handshake_failed",
                provider=PROVIDER,
            )
            if attempt < 2 and resp.status_code >= 500:
                await asyncio.sleep(0.5 * (attempt + 1))
                continue
            raise last_error
        raise last_error or ClientError("影巢会话握手失败", kind="network",
                                        retryable=True, provider=PROVIDER)

    async def _ensure_session(self) -> _SecureSession:
        self._load_session()
        if self._session.valid(self._now_ms()):
            return self._session
        async with self._get_lock():
            if self._session.valid(self._now_ms()):
                return self._session
            return await self._handshake()

    async def _send_once(
        self,
        method: str,
        path: str,
        params: dict[str, Any] | None,
        json_body: Any,
        extra_headers: dict[str, str] | None,
    ) -> _Response:
        session = await self._ensure_session()
        pathname, canon, signing_path = canonical_signing_path(path, params)
        url = self.base_url + pathname + (f"?{canon}" if canon else "")
        body = b"" if json_body is None else json.dumps(
            json_body, separators=(",", ":"), ensure_ascii=False
        ).encode("utf-8")
        ts = str(self._now_ms())
        nonce = secrets.token_hex(16)
        sig = sign_request(session.sign_key, method, signing_path, ts, nonce,
                           body, session.cid, session.uid)
        headers = self._base_headers()
        if json_body is not None:
            headers["Content-Type"] = "application/json"
        headers.update({
            "X-HDH-Cid": session.cid,
            "X-HDH-TS": ts,
            "X-HDH-Nonce": nonce,
            "X-HDH-Sig": sig,
            "X-HDH-Kid": "1",
        })
        if extra_headers:
            headers.update(extra_headers)
        await self._limiter.acquire()
        try:
            resp = await self.client.request(
                method.upper(), url, content=body if body else None, headers=headers
            )
        except httpx.HTTPError as exc:
            raise ClientError(f"影巢网络请求失败：{exc}", kind="network",
                              retryable=True, provider=PROVIDER,
                              provider_code="transport") from exc
        self._collect_cookies(resp)
        raw_body = resp.content or b""
        if resp.headers.get("x-hdh-enc"):
            try:
                raw_body = decrypt_response_body(session.enc_key, raw_body)
            except ClientError:
                raise
            except Exception as exc:
                raise ClientError("影巢响应解密失败", kind="manual", provider=PROVIDER,
                                  provider_code="decrypt_failed") from exc
        rsig = resp.headers.get("x-hdh-rsig") or ""
        rts = resp.headers.get("x-hdh-rts") or ""
        if rsig:
            if not verify_response_signature(session.sign_key, pathname, resp.status_code,
                                             rts, raw_body, rsig):
                raise ClientError("影巢响应验签失败", kind="manual", provider=PROVIDER,
                                  provider_code="response_signature_invalid")
        elif is_sensitive_path(pathname) and resp.status_code != 401:
            raise ClientError("影巢敏感响应缺少签名，已丢弃", kind="manual",
                              provider=PROVIDER, provider_code="missing_response_signature")
        if raw_body:
            try:
                payload = json.loads(raw_body.decode("utf-8", "replace"))
            except Exception:
                payload = {"message": raw_body.decode("utf-8", "replace")[:500]}
        else:
            payload = {}
        return _Response(status=resp.status_code, payload=payload, body=raw_body,
                         headers=resp.headers, pathname=pathname)

    async def _refresh_auth(self) -> bool:
        try:
            resp = await self._signed_request(
                "POST", _REFRESH_PATH, json_body={},
                extra_headers={"x-skip-auth-refresh": "true"},
                auth_required=False, allow_auth_recovery=False,
            )
        except ClientError:
            return False
        if resp.ok:
            self._collect_auth_payload(resp.data)
            self._profile_cache = None
            return True
        return False

    async def _signed_request(
        self,
        method: str,
        path: str,
        params: dict[str, Any] | None = None,
        json_body: Any = None,
        extra_headers: dict[str, str] | None = None,
        *,
        auth_required: bool = True,
        allow_auth_recovery: bool = True,
        unlock: bool = False,
    ) -> _Response:
        self._load_session()
        if auth_required and not self._has_auth_cookie():
            await self.login()
        if unlock:
            await self._unlock_limiter.acquire()
        rehandshaked = False
        clock_synced = False
        replay_retried = False
        auth_refreshed = False
        relogged = False
        transport_attempts = 0
        throttle_attempts = 0
        while True:
            try:
                resp = await self._send_once(method, path, params, json_body, extra_headers)
            except ClientError as exc:
                if exc.provider_code == "transport" and transport_attempts < 2:
                    transport_attempts += 1
                    await asyncio.sleep(0.5 * transport_attempts)
                    continue
                raise
            if resp.status == 429 and throttle_attempts < 2:
                throttle_attempts += 1
                retry_after = _to_int(resp.headers.get("retry-after"), 0)
                await asyncio.sleep(min(retry_after or 2 * throttle_attempts, 5))
                continue
            if resp.status == 401:
                code = resp.code
                if code in _SESSION_CODES and not rehandshaked:
                    rehandshaked = True
                    async with self._get_lock():
                        if code == "session_user_mismatch":
                            self._session.clear_secure(keep_bind=False)
                            self._persist_session()
                            await self._handshake("")
                        else:
                            self._session.clear_secure(keep_bind=True)
                            self._persist_session()
                            await self._handshake()
                    continue
                if code == "stale_ts" and not clock_synced:
                    clock_synced = True
                    await self._sync_clock()
                    continue
                if code == "replay" and not replay_retried:
                    replay_retried = True
                    continue
                if auth_required and allow_auth_recovery:
                    if not auth_refreshed:
                        auth_refreshed = True
                        if await self._refresh_auth():
                            continue
                    if not relogged and self._configured():
                        relogged = True
                        await self.login(force=True)
                        continue
            return resp


    def _raise_for_response(self, resp: _Response) -> None:
        if resp.ok:
            return
        code = resp.code
        message = resp.message or f"影巢请求失败（HTTP {resp.status}）"
        if code in _MANUAL_CODES:
            raise ClientError(message or "影巢账号当前权限受限，需要手动处理",
                              kind="manual", status_code=resp.status,
                              provider_code=code, provider=PROVIDER)
        if code in _PROOF_CODES:
            raise ClientError(message or "影巢需要行动证明", kind="manual",
                              status_code=resp.status, provider_code=code, provider=PROVIDER)
        if resp.status == 429:
            raise ClientError(message, kind="throttle", retryable=True,
                              status_code=resp.status, provider_code=code or "rate_limited",
                              provider=PROVIDER)
        if resp.status == 401 or code in ("unauthorized", "invalid_credentials"):
            if "用户名或密码错误" in message or "账号或密码" in message:
                raise ClientError("影巢账号或密码错误，请检查绑定信息", kind="auth",
                                  status_code=resp.status,
                                  provider_code=code or "invalid_credentials", provider=PROVIDER)
            raise ClientError("影巢登录已失效，请重新绑定影巢", kind="auth",
                              status_code=resp.status, provider_code=code or "auth_expired",
                              provider=PROVIDER)
        if "积分不足" in message or code in ("insufficient_points", "points_insufficient"):
            raise ClientError(message or "影巢积分不足", kind="invalid",
                              status_code=resp.status, provider_code=code or "insufficient_points",
                              provider=PROVIDER)
        if resp.status == 404:
            raise ClientError(message or "影巢资源不存在", kind="invalid",
                              status_code=resp.status, provider_code=code or "not_found",
                              provider=PROVIDER)
        if resp.status in (400, 409, 422):
            raise ClientError(message, kind="invalid", status_code=resp.status,
                              provider_code=code or "bad_request", provider=PROVIDER)
        if resp.status >= 500:
            raise ClientError(message, kind="network", retryable=True,
                              status_code=resp.status, provider_code=code or "server_error",
                              provider=PROVIDER)
        raise ClientError(message, kind="invalid", status_code=resp.status,
                          provider_code=code or "request_failed", provider=PROVIDER)

    async def _request(self, method: str, path: str, **kwargs: Any) -> Any:
        resp = await self._signed_request(method, path, **kwargs)
        self._raise_for_response(resp)
        return resp.data

    def _find_bind_secret(self, resp: _Response) -> str:
        val = _find_value(resp.payload, ("bindSecret", "bind_secret", "bind_token",
                                         "bindToken", "secure_bind_secret"))
        if isinstance(val, str) and val:
            return val
        for header in ("x-bind-secret", "x-hdh-bind-secret", "x-bind-token"):
            val = resp.headers.get(header)
            if val:
                return str(val)
        return ""

    async def login(self, username: str | None = None, password: str | None = None,
                    force: bool = False) -> dict[str, Any]:
        self._load_session()
        if username is not None:
            _sset(self.settings, "re0_username", username.strip())
        if password is not None:
            _sset(self.settings, "re0_password", password, secret=True)
        user = (username or self._username).strip()
        pwd = password if password is not None else self._password
        if not user or not pwd:
            raise ClientError("尚未绑定影巢账号", kind="not_configured", provider=PROVIDER)
        if not force and self._has_auth_cookie():
            try:
                return await self.profile(fresh=True)
            except ClientError:
                pass
        async with self._get_lock():
            for name in ("token", "csrf_access_token", "hdh_uid"):
                self._session.cookies.pop(name, None)
            self._session.clear_secure(keep_bind=False)
            self._session.uid = "0"
            self._persist_session()
            await self._handshake("")
        # 后端登录接口收明文密码；base64+password_transport 只是网页
        # Server Action 层的传输编码（2026-12-11 实测：明文 200，
        # base64 直发后端 401 用户名或密码错误）。
        body = {
            "username": user,
            "password": pwd,
        }
        resp = await self._signed_request(
            "POST", _LOGIN_PATH, json_body=body,
            auth_required=False, allow_auth_recovery=False,
        )
        if not resp.ok:
            self._raise_for_response(resp)
        self._collect_auth_payload(resp.data)
        bind = self._find_bind_secret(resp)
        async with self._get_lock():
            self._session.clear_secure(keep_bind=True)
            if bind:
                self._session.bind_secret = bind
            self._persist_session()
            await self._handshake(bind if bind else "")
        self._update_uid()
        self._persist_session()
        self._profile_cache = None
        prof = await self.profile(fresh=True)
        bound = str(prof.get("nickname") or prof.get("id") or "")
        if bound:
            _sset(self.settings, "re0_bound_user", bound)
        return prof

    async def profile(self, fresh: bool = False) -> dict[str, Any]:
        if (not fresh and self._profile_cache is not None
                and time.time() - self._profile_cached_at < 600):
            return self._profile_cache
        data = await self._request("GET", _CURRENT_PATH)
        if not isinstance(data, dict):
            data = {}
        user = data.get("user") if isinstance(data.get("user"), dict) else data
        points_val = _find_value(data, ("points", "balance", "score", "available_points",
                                        "total_points", "point"))
        checkin_today = _to_bool(_find_value(
            data, ("checkin_today", "checked_in_today", "today_checked_in",
                   "is_checked_in", "checked_in")))
        prof = {
            "id": str(_first(user, "id", "user_id", "uid", default="") or ""),
            "nickname": str(_first(user, "nickname", "username", "name",
                                   "display_name", "email", default="") or ""),
            "username": str(_first(user, "username", "email", "nickname", default="") or ""),
            "points": _to_int(points_val, 0),
            "checkin_today": checkin_today,
            "last_checkin": _find_value(data, ("last_checkin", "last_checkin_date",
                                               "checkin_date")),
            "raw": data,
        }
        self._profile_cache = prof
        self._profile_cached_at = time.time()
        return prof

    async def status(self) -> AccountStatus:
        self._load_session()
        if not self._configured() and not self._has_auth_cookie():
            return AccountStatus(ok=False, configured=False, message="尚未绑定影巢账号")
        try:
            prof = await self.profile()
        except ClientError as exc:
            return AccountStatus(
                ok=False, configured=True, message=exc.message,
                needs_login=exc.kind in ("auth", "not_configured"),
                needs_manual=exc.kind == "manual",
            )
        name = prof.get("nickname") or prof.get("username") or self._username
        return AccountStatus(
            ok=True, configured=True,
            message=f"{name}（积分 {prof.get('points', 0)}）",
        )


    # -- 资源 --
    @staticmethod
    def _normalize_media_type(media_type: str) -> str:
        text = str(media_type or "").strip().lower()
        if text in ("tv", "series", "show", "电视剧"):
            return "tv"
        if text in ("movie", "film", "电影"):
            return "movie"
        return text

    @staticmethod
    def _normalize_item(item: dict[str, Any]) -> dict[str, Any]:
        merged = dict(item)
        resource = item.get("resource")
        if isinstance(resource, dict):
            merged.update(resource)
        media = item.get("media")
        if isinstance(media, dict):
            merged.setdefault("media_title", _first(media, "title", "name"))
            merged.setdefault("tmdb_id", _first(media, "tmdb_id", "tmdbId", "id"))
            merged.setdefault("media_type", _first(media, "media_type", "type"))
            merged.setdefault("year", _first(media, "year", "release_year"))
        return merged

    @staticmethod
    def _looks_like_resource(obj: dict[str, Any]) -> bool:
        keys = set(obj.keys())
        has_id = bool(keys & {"slug", "resource_slug", "resource_id", "id", "resource"})
        has_resource_fields = bool(keys & {
            "unlock_points", "pan_type", "website", "video_resolution", "share_size",
            "media_url", "hide_link", "subtitle_language", "resource",
        })
        return has_id and has_resource_fields

    @classmethod
    def _extract_items(cls, data: Any, pan_hint: str = "") -> list[dict[str, Any]]:
        out: list[dict[str, Any]] = []

        def collect(obj: Any, hint: str) -> None:
            if isinstance(obj, list):
                for entry in obj:
                    collect(entry, hint)
                return
            if not isinstance(obj, dict):
                return
            if cls._looks_like_resource(obj):
                entry = dict(obj)
                if hint and not _first(entry, "pan_type", "website", "pan"):
                    entry["_pan_hint"] = hint
                out.append(entry)
                return
            known = [k for k in ("items", "resources", "results", "list", "data",
                                 "candidates", "records", "groups")
                     if k in obj]
            if known:
                group_hint = str(_first(obj, "pan_type", "website", "pan", default="") or hint)
                for key in known:
                    collect(obj[key], group_hint)
                return
            for key, val in obj.items():
                if isinstance(val, (list, dict)):
                    collect(val, str(key) if normalize_pan(str(key)) else hint)

        collect(data, pan_hint)
        return out

    @staticmethod
    def _extract_total(payload_data: Any) -> int:
        val = _find_value(payload_data, ("total", "total_count", "count"))
        return _to_int(val, 0)

    async def _playlist_candidates(self, tmdb_id: str, media_type: str) -> list[dict[str, Any]]:
        params: dict[str, Any] = {"tmdb_id": tmdb_id}
        if media_type:
            params["media_type"] = media_type
        data = await self._request("GET", _PLAYLIST_CANDIDATES_PATH, params=params)
        return self._extract_items(data)

    async def _resources_items(
        self,
        *,
        tmdb_id: str = "",
        media_type: str = "",
        query: str = "",
        page_size: int = 50,
    ) -> list[dict[str, Any]]:
        variants: list[dict[str, Any]] = []
        if query:
            # /resources 的 query 参数是加密载荷（2026-12-11 线上
            # 探针：明文 q/keyword/title 均被以「缺少查询参数」拒绝，
            # query=明文报解密失败，加密载荷可通过解密层）。
            # 第四轮深挖结论（2026-12-11）：解密层之后上游 handler
            # 对一切载荷恒返回 500 INTERNAL_ERROR——keyword/q/
            # title/search/name、media_id/movie_id/tmdb_id（int 与
            # str）、media_type/type、字符串分页、空对象、JSON
            # 数组/字符串、query-string 明文全部同一 500；网页端
            # 浏览器从不调用该接口（关键词搜索走 Server Action
            # searchTmdb，详情页资源服务端渲染，WASM 无 query
            # 加密导出），无网页载荷可对齐。属上游故障，载荷保持
            # 现状待上游修复后自动恢复；失败由 search_candidates
            # 降级为无候选。加密变体排最前；精度由
            # search_candidates 的 tmdb 不符丢弃兜底。
            if not self._has_auth_cookie():
                await self.login()
            session = await self._ensure_session()
            payload: dict[str, Any] = {
                "keyword": query, "page": 1, "page_size": page_size}
            if media_type:
                payload["media_type"] = media_type
            if tmdb_id:
                payload["tmdb_id"] = tmdb_id
            variants.append({
                "query": encrypt_query_payload(session.enc_key, payload),
                "page_size": page_size})
        if tmdb_id:
            base: dict[str, Any] = {"tmdb_id": tmdb_id, "page_size": page_size}
            if media_type:
                variants.append({**base, "type": media_type})
                variants.append({**base, "media_type": media_type})
            else:
                variants.append(base)
        elif not query:
            variants.append({"page_size": page_size})
        items: list[dict[str, Any]] = []
        chosen: dict[str, Any] | None = None
        for variant in variants:
            try:
                data = await self._request("GET", _RESOURCES_PATH,
                                           params={**variant, "page": 1})
            except ClientError as exc:
                if exc.kind in ("invalid", "network") and variant is not variants[-1]:
                    continue
                raise
            page_items = self._extract_items(data)
            if page_items:
                items = page_items
                chosen = variant
                break
            if variant is variants[-1]:
                chosen = variant
        if chosen is None or not items:
            return items
        for page in (2, 3):
            if len(items) < page_size:
                break
            data = await self._request("GET", _RESOURCES_PATH,
                                       params={**chosen, "page": page})
            page_items = self._extract_items(data)
            if not page_items:
                break
            items.extend(page_items)
            total = self._extract_total(data)
            if total and len(items) >= total:
                break
        return items

    @staticmethod
    def _episode_range_from_text(text: str) -> str:
        if not text:
            return ""
        m = re.search(r"S(\d{1,2})\s*E(\d{1,3})\s*(?:-|~|至|到)\s*(?:S\d{1,2}\s*)?E(\d{1,3})",
                      text, re.IGNORECASE)
        if m:
            return f"S{int(m.group(1)):02d}E{int(m.group(2)):02d}-E{int(m.group(3)):02d}"
        m = re.search(r"S(\d{1,2})\s*E(\d{1,3})", text, re.IGNORECASE)
        if m:
            return f"S{int(m.group(1)):02d}E{int(m.group(2)):02d}"
        m = re.search(r"第\s*(\d{1,3})\s*(?:-|~|至|到)\s*(\d{1,3})\s*集", text)
        if m:
            return f"第{int(m.group(1))}-{int(m.group(2))}集"
        m = re.search(r"E(\d{1,3})\s*(?:-|~)\s*E(\d{1,3})", text, re.IGNORECASE)
        if m:
            return f"第{int(m.group(1))}-{int(m.group(2))}集"
        m = re.search(r"(?:更新至|更至|全)\s*第?\s*(\d{1,3})\s*集", text)
        if m:
            return f"第1-{int(m.group(1))}集"
        m = re.search(r"第\s*(\d{1,3})\s*集", text)
        if m:
            return f"第{int(m.group(1))}集"
        return ""

    @staticmethod
    def _normalize_re0_pan(raw: Any, link: str = "") -> str:
        normalized = normalize_pan(str(raw or ""), link)
        if normalized:
            return normalized
        text = str(raw or "").strip().lower()
        aliases = {
            "quark": "quark", "夸克": "quark", "xunlei": "xunlei", "迅雷": "xunlei",
            "baidu": "baidu", "百度": "baidu", "189": "189", "天翼": "189",
            "p115": "115", "p123": "123", "guangya": "guangya", "光鸭": "guangya",
        }
        if text in aliases:
            return aliases[text]
        if re.fullmatch(r"[a-z0-9_-]+", text):
            return text
        return ""

    def _candidate_from_item(
        self,
        item: dict[str, Any],
        *,
        media_type: str = "",
        tmdb_id: str = "",
        title_hint: str = "",
    ) -> ResourceCandidate | None:
        if not isinstance(item, dict):
            return None
        item = self._normalize_item(item)
        slug = str(_first(item, "slug", "resource_slug", "resource_id", "id", default="") or "")
        if not slug:
            return None
        title = str(_first(item, "title", "resource_title", "name", "media_title",
                           "media_name", default="") or "")
        media_title = str(_first(item, "media_title", "media_name", "movie_title",
                                 "tv_title", default="") or "")
        if not title:
            title = media_title or title_hint
        desc = str(_first(item, "description", "desc", "remark", "caption", "content",
                          "summary", default="") or "")
        explicit_range = str(_first(item, "episode_range", "episodes", "episode_text",
                                    "episode_info", "range_text", default="") or "")
        combined = " ".join(x for x in (title, media_title, desc, explicit_range) if x)
        episode_range = ""
        if explicit_range:
            episode_range = self._episode_range_from_text(explicit_range) or explicit_range
        if not episode_range:
            episode_range = self._episode_range_from_text(combined)
        res_raw = _first(item, "video_resolution", "resolution", "quality", "res", default="")
        res = ""
        if isinstance(res_raw, (list, tuple)):
            best = ""
            for entry in res_raw:
                text = str(entry)
                if resolution_rank(text) > resolution_rank(best):
                    best = text
            res = best
        else:
            res = str(res_raw or "")
        if not res or resolution_rank(res) <= 0:
            m = re.search(r"(2160p|1080p|720p|480p|4K)", combined, re.IGNORECASE)
            if m:
                res = m.group(1).lower()
        size_raw = _first(item, "share_size", "size", "file_size", "total_size", default="")
        if isinstance(size_raw, dict):
            size_raw = _first(size_raw, "size", "bytes", "text", default="")
        if isinstance(size_raw, (int, float)):
            size_bytes = int(size_raw)
            size_text = str(size_raw)
        else:
            size_text = str(size_raw or "")
            size_bytes = parse_size_to_bytes(size_text)
        user_obj = item.get("user") if isinstance(item.get("user"), dict) else {}
        uploader = str(_first(user_obj, "nickname", "username", "name", default="") or
                       _first(item, "uploader", "publisher", "author", "username",
                              default="") or "")
        points = _to_int(_first(item, "unlock_points", "points", "price", "cost",
                                "default_unlock_points", default=0), 0)
        is_unlocked = _to_bool(_first(item, "is_unlocked", "unlocked", "already_owned",
                                      "already_unlocked", "has_unlocked", default=False))
        hide_link = _to_bool(_first(item, "hide_link", default=True), True)
        raw_link = str(_first(item, "full_url", "url", "share_url", "link", "media_url",
                              default="") or "")
        link = raw_link if (is_unlocked or (raw_link and not hide_link)) else ""
        access_code = str(_first(item, "access_code", "code", "pwd", default="") or "") if link else ""
        pan_raw = _first(item, "pan_type", "website", "pan", "provider", "disk_type",
                         "drive_type", "_pan_hint", default="")
        pan_type = self._normalize_re0_pan(pan_raw, link)
        item_tmdb = str(_first(item, "tmdb_id", "tmdbId", default=tmdb_id) or tmdb_id)
        item_media_type = self._normalize_media_type(
            str(_first(item, "media_type", "type", default=media_type) or media_type))
        year = _to_int(_first(item, "year", "media_year", "release_year", default=""), 0)
        if not year:
            date_text = str(_first(item, "release_date", "first_air_date", default="") or "")
            m = re.search(r"(19|20)\d{2}", date_text)
            year = int(m.group(0)) if m else 0
        raw = {}
        for key, val in item.items():
            lowered = str(key).lower()
            if any(x in lowered for x in ("token", "cookie", "password", "secret",
                                          "session", "csrf", "bind")):
                continue
            if not is_unlocked and lowered in ("url", "media_url", "full_url",
                                               "share_url", "link", "access_code"):
                continue
            raw[key] = val
        return ResourceCandidate(
            source=PROVIDER, slug=slug, title=title, media_type=item_media_type,
            tmdb_id=item_tmdb, year=year, episode_range=episode_range, res=res,
            size_bytes=size_bytes, size_text=size_text, uploader=uploader,
            pan_type=pan_type, points=points, link=link, access_code=access_code,
            resource_id=slug, needs_unlock=not is_unlocked and not link, raw=raw,
        )

    @staticmethod
    def _title_norm(text: str) -> str:
        return re.sub(r"[\s\-_·:：/\\|()（）\[\]【】.,，。!！?？]+", "", str(text or "").lower())

    async def search_candidates(
        self,
        tmdb_id: str = "",
        media_type: str = "",
        title: str = "",
        include_unlocked: bool = False,
    ) -> list[ResourceCandidate]:
        tmdb_id = str(tmdb_id or "").strip()
        media_type = self._normalize_media_type(media_type)
        title = str(title or "").strip()
        items: list[dict[str, Any]] = []
        if tmdb_id:
            try:
                items = await self._playlist_candidates(tmdb_id, media_type)
            except ClientError as exc:
                if exc.kind not in ("invalid", "not_implemented"):
                    raise
            if not items:
                try:
                    items = await self._resources_items(
                        tmdb_id=tmdb_id, media_type=media_type, query=title)
                except ClientError as exc:
                    # playlist 已是电影/剧集的权威候选源；resources
                    # 回退失败（如上游 500）不应拖垮整轮搜索。
                    if exc.kind not in ("invalid", "network"):
                        raise
                    items = []
        elif title:
            try:
                items = await self._resources_items(query=title, media_type=media_type)
            except ClientError as exc:
                # /resources 加密 query 通道上游当前恒 500
                # INTERNAL_ERROR（2026-12-11 探针矩阵：解密层已过，
                # keyword/q/title/search/media_id/空对象/非 JSON 明文
                # 全部同一 500，属上游 handler 故障，见
                # _resources_items 注释）。与 tmdb 分支一致降级为
                # 无候选，避免每轮订阅检查重复报错；auth/manual
                # 仍上抛。
                if exc.kind not in ("invalid", "network"):
                    raise
                items = []
        candidates: list[ResourceCandidate] = []
        seen: set[str] = set()
        query_norm = self._title_norm(title)
        for item in items:
            cand = self._candidate_from_item(
                item, media_type=media_type, tmdb_id=tmdb_id, title_hint=title)
            if cand is None or cand.slug in seen:
                continue
            if tmdb_id and cand.tmdb_id and cand.tmdb_id != tmdb_id:
                continue
            if not tmdb_id and query_norm:
                media_title = str(_first(item, "media_title", "media_name", default="") or "")
                title_norm = self._title_norm(cand.title)
                media_norm = self._title_norm(media_title)
                if query_norm not in title_norm and not (media_norm and media_norm in query_norm):
                    continue
            if not include_unlocked and _to_bool(
                    _first(item, "is_unlocked", "unlocked", "already_owned", default=False)):
                continue
            seen.add(cand.slug)
            candidates.append(cand)
        return candidates

    async def search(self, sub_or_keyword: Any = "", media_type: str = "",
                     include_unlocked: bool = False) -> list[ResourceCandidate]:
        if isinstance(sub_or_keyword, dict):
            title = str(_first(sub_or_keyword, "title", "name", "keyword", default="") or "")
            tmdb_id = str(_first(sub_or_keyword, "tmdb_id", "tmdbId", default="") or "")
            mtype = media_type or str(_first(sub_or_keyword, "media_type", "type",
                                             default="") or "")
        elif isinstance(sub_or_keyword, str):
            title, tmdb_id, mtype = sub_or_keyword, "", media_type
        else:
            title = str(getattr(sub_or_keyword, "title", "") or "")
            tmdb_id = str(getattr(sub_or_keyword, "tmdb_id", "") or "")
            mtype = media_type or str(getattr(sub_or_keyword, "media_type", "") or "")
        return await self.search_candidates(
            tmdb_id=tmdb_id, media_type=mtype, title=title,
            include_unlocked=include_unlocked)

    async def resource_detail(self, slug: str) -> dict[str, Any]:
        data = await self._request("GET", f"{_RESOURCES_PATH}/{slug}")
        if isinstance(data, dict):
            if isinstance(data.get("resource"), dict):
                return self._normalize_item(data)
            return data
        return {}

    async def resources(self, tmdb_id: str = "", media_type: str = "",
                        query: str = "") -> dict[str, Any]:
        items = await self._resources_items(
            tmdb_id=str(tmdb_id or ""), media_type=self._normalize_media_type(media_type),
            query=str(query or ""))
        return {"items": items, "total": len(items)}

    async def media_resources(self, media_slug: str, media_type: str = "",
                              include_unlocked: bool = True) -> list[ResourceCandidate]:
        """按站内媒体页 id/slug 拉资源（/tv/{id}、/movie/{id} 直达用）。"""
        media_slug = str(media_slug or "").strip()
        if not media_slug:
            return []
        media_type = self._normalize_media_type(media_type)
        attempts: list[tuple[str, dict[str, Any]]] = []
        for key in ("media_id", "media_slug", "mediaId"):
            params: dict[str, Any] = {key: media_slug, "page": 1, "page_size": 50}
            if media_type:
                params["type"] = media_type
            attempts.append((_RESOURCES_PATH, params))
        if media_type in ("tv", "movie"):
            attempts.append((f"/api/customer/{media_type}/{media_slug}/resources", {}))
            attempts.append((f"/api/customer/{media_type}/{media_slug}", {}))
        attempts.append((f"/api/customer/media/{media_slug}/resources", {}))
        items: list[dict[str, Any]] = []
        for path, params in attempts:
            try:
                data = await self._request("GET", path, params=params or None)
            except ClientError as exc:
                if exc.kind == "invalid":
                    continue
                raise
            items = self._extract_items(data)
            if items:
                break
        candidates: list[ResourceCandidate] = []
        seen: set[str] = set()
        for item in items:
            cand = self._candidate_from_item(item, media_type=media_type)
            if cand is None or cand.slug in seen:
                continue
            if not include_unlocked and _to_bool(
                    _first(item, "is_unlocked", "unlocked", "already_owned", default=False)):
                continue
            seen.add(cand.slug)
            candidates.append(cand)
        return candidates

    # -- 解锁 --
    @staticmethod
    def _proof_required(resp: _Response) -> bool:
        code = resp.code.lower()
        message = resp.message.lower()
        return (
            code in _PROOF_CODES
            or "action_proof" in code
            or "proof" in code
            or "action proof" in message
            or "行动证明" in resp.message
        )

    async def _fetch_challenge(
        self, action: str, template: str, slug: str, body_hash: str
    ) -> dict[str, Any] | None:
        body = {
            "action": action,
            "method": "POST",
            "path": template,
            "resource_slug": slug,
            "body_hash": body_hash,
        }
        resp = await self._signed_request("POST", _CHALLENGE_PATH, json_body=body)
        if resp.ok and isinstance(resp.data, dict) and resp.data.get("challenge_id"):
            return resp.data
        if resp.code in _MANUAL_CODES:
            self._raise_for_response(resp)
        return None

    async def _unlock_with_proof(self, slug: str, first_resp: _Response) -> _Response:
        body_hash = hashlib.sha256(b"{}").hexdigest()
        hint_action = str(_find_value(first_resp.payload, ("action",)) or "")
        hint_template = str(_find_value(first_resp.payload, ("path_template", "path")) or "")
        actions: list[str] = []
        for action in (hint_action, *_PROOF_ACTIONS):
            if action and action not in actions:
                actions.append(action)
        templates: list[str] = []
        for template in (hint_template, "/api/customer/resources/{slug}/unlock",
                         f"/api/customer/resources/{slug}/unlock"):
            if template and template not in templates:
                templates.append(template)
        last_resp = first_resp
        for action in actions:
            for template in templates:
                challenge = await self._fetch_challenge(action, template, slug, body_hash)
                if challenge is None:
                    continue
                for _attempt in range(2):
                    request_nonce = secrets.token_hex(16)
                    headers = solve_action_proof(
                        challenge,
                        session_hint=self._session.cid,
                        request_nonce=request_nonce,
                        body_hash=body_hash,
                        tables_cache=self._proof_tables_cache,
                    )
                    resp = await self._signed_request(
                        "POST", f"{_RESOURCES_PATH}/{slug}/unlock",
                        json_body={}, extra_headers=headers, unlock=True,
                    )
                    last_resp = resp
                    if resp.ok:
                        return resp
                    if resp.code in ("action_proof_expired", "expired_challenge"):
                        refreshed = await self._fetch_challenge(
                            str(challenge.get("action") or action),
                            str(challenge.get("path_template") or template),
                            slug, body_hash)
                        if refreshed is None:
                            break
                        challenge = refreshed
                        continue
                    break
        return last_resp

    def _parse_unlock_result(
        self, resp: _Response, *, pan_hint: str, points_before: int | None, price: int
    ) -> UnlockResult:
        data = resp.data if isinstance(resp.data, dict) else {}
        full_url = str(_find_value(data, ("full_url", "fullUrl")) or "")
        url = str(_find_value(data, ("url", "share_url", "link", "media_url")) or "")
        code = str(_find_value(data, ("access_code", "code", "pwd")) or "")
        already = _to_bool(_find_value(data, ("already_owned", "already_unlocked",
                                              "is_unlocked")))
        pan_raw = _find_value(data, ("pan_type", "website", "pan", "provider"))
        pan = self._normalize_re0_pan(pan_raw or pan_hint, full_url or url)
        if full_url:
            link = full_url
        elif url:
            lines = []
            for line in url.splitlines():
                line = line.strip()
                if line:
                    lines.append(fold_access_code(line, code, pan))
            link = "\n".join(lines)
        else:
            link = ""
        if not link:
            raise ClientError(resp.message or "影巢解锁未返回分享链接", kind="manual",
                              status_code=resp.status, provider_code=resp.code or "no_link",
                              provider=PROVIDER)
        return UnlockResult(
            link=link, pan_type=pan, points_before=points_before,
            points_after=None, status="already_owned" if already else "unlocked",
        )

    async def unlock(self, candidate: Any = None, max_points: int | None = None,
                     **kwargs: Any) -> UnlockResult:
        if candidate is None:
            candidate = kwargs.get("slug") or kwargs.get("resource_id") or ""
        if isinstance(candidate, dict):
            slug = str(_first(candidate, "slug", "resource_id", "id", default="") or "")
            price = _to_int(_first(candidate, "points", "unlock_points", default=0), 0)
            pan_hint = str(_first(candidate, "pan_type", "pan", default="") or "")
            link = str(_first(candidate, "link", default="") or "")
            needs_unlock = _to_bool(_first(candidate, "needs_unlock", default=True), True)
        elif isinstance(candidate, str):
            slug, price, pan_hint, link, needs_unlock = candidate, 0, "", "", True
        else:
            slug = str(getattr(candidate, "slug", "") or getattr(candidate, "resource_id", "") or "")
            price = _to_int(getattr(candidate, "points", 0), 0)
            pan_hint = str(getattr(candidate, "pan_type", "") or "")
            link = str(getattr(candidate, "link", "") or "")
            needs_unlock = bool(getattr(candidate, "needs_unlock", True))
        if not slug:
            raise ClientError("影巢资源缺少 slug", kind="invalid", provider=PROVIDER)
        if max_points is not None and price > int(max_points):
            raise ClientError("资源价格超过预算上限，未扣分", kind="invalid",
                              provider_code="PRICE_EXCEEDS_LIMIT", provider=PROVIDER)
        if link and not needs_unlock:
            return UnlockResult(link=link, pan_type=self._normalize_re0_pan(pan_hint, link),
                                points_before=None, points_after=None, status="already_owned")
        points_before: int | None = None
        try:
            points_before = _to_int((await self.profile()).get("points"), 0)
        except ClientError:
            points_before = None
        resp = await self._signed_request(
            "POST", f"{_RESOURCES_PATH}/{slug}/unlock", json_body={}, unlock=True)
        if not resp.ok and self._proof_required(resp):
            resp = await self._unlock_with_proof(slug, resp)
            if not resp.ok and self._proof_required(resp):
                raise ClientError("影巢解锁需要行动证明，自动求解未通过，请在站点手动解锁",
                                  kind="manual", status_code=resp.status,
                                  provider_code="action_proof_failed", provider=PROVIDER)
        self._raise_for_response(resp)
        result = self._parse_unlock_result(resp, pan_hint=pan_hint,
                                           points_before=points_before, price=price)
        if result.status == "already_owned":
            result.points_after = points_before
        else:
            try:
                result.points_after = _to_int((await self.profile(fresh=True)).get("points"), 0)
            except ClientError:
                result.points_after = (
                    points_before - price if points_before is not None and price else points_before
                )
        return result

    async def unlock_resource(self, slug: str, max_points: int | None = None) -> UnlockResult:
        return await self.unlock(slug, max_points=max_points)

    # -- 签到 --
    async def checkin(self) -> dict[str, Any]:
        if not self._configured() and not self._has_auth_cookie():
            raise ClientError("尚未绑定影巢账号", kind="not_configured", provider=PROVIDER)
        before: int | None = None
        try:
            before = _to_int((await self.profile(fresh=True)).get("points"), 0)
        except ClientError:
            before = None
        # 「已签到」类文案判定：影巢实际返回「你已经签到过了，明天再来吧」，
        # 不含连写的「已签到」，须覆盖已经签到/签到过了等变体（2026-12-11 实测）。
        already_markers = ("已签到", "已经签到", "签到过了", "重复签到", "今日已签")
        try:
            data = await self._request("POST", _CHECKIN_PATH, json_body={})
        except ClientError as exc:
            if any(marker in exc.message for marker in already_markers):
                total = before
                try:
                    total = _to_int((await self.profile(fresh=True)).get("points"), 0)
                except ClientError:
                    pass
                return {"ok": True, "points": 0, "message": "今日已签到",
                        "total": total, "already": True}
            raise
        if not isinstance(data, dict):
            data = {}
        message = str(_first(data, "message", "description", "msg", default="") or "")
        already = _to_bool(_find_value(data, ("already_checked_in", "already",
                                              "already_checkin", "checked_in_today")))
        if any(marker in message for marker in already_markers):
            already = True
        after: int | None = None
        try:
            after = _to_int((await self.profile(fresh=True)).get("points"), 0)
        except ClientError:
            after = None
        awarded_val = _find_value(data, ("awarded", "reward", "points_awarded",
                                         "earned", "gain", "bonus"))
        points_field = _find_value(data, ("points",))
        total_val = _find_value(data, ("total", "balance", "points_total", "current_points"))
        if already:
            awarded = 0
        elif awarded_val is not None:
            awarded = _to_int(awarded_val, 0)
        elif before is not None and after is not None and after >= before:
            awarded = after - before
        elif points_field is not None and _to_int(points_field, 0) <= 100:
            awarded = _to_int(points_field, 0)
        else:
            awarded = 0
        total = after
        if total is None and total_val is not None:
            total = _to_int(total_val, 0)
        if total is None and points_field is not None and _to_int(points_field, 0) > 100:
            total = _to_int(points_field, 0)
        if already:
            message = "今日已签到"
        elif not message:
            message = f"签到成功 +{awarded} 积分"
        return {"ok": True, "points": awarded, "message": message,
                "total": total, "already": already}
