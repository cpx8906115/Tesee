"""Tesee 授权客户端：机器指纹、令牌验签、激活/复验/解绑、宽限状态机与功能门控。

按《Tesee 授权系统设计方案》v1.1（§4 流程、§5 令牌、§6 宽限、§7 功能位、
§9 客户端改造点、§13 决策）实现，与授权服务器的接口契约：

- ``POST {server}/api/v1/activate`` ``{key, machine_id, version}`` →
  200 ``{token, plan, expires_at, grace_until, features}``；
  失败 ``{error: invalid_key|expired|revoked|activation_limit|rate_limited}``。
- ``POST {server}/api/v1/verify`` ``{token, machine_id}`` →
  200 ``{token（新签）,...}``；拒绝 ``{error: revoked|expired|unknown_license|machine_mismatch}``。
- ``POST {server}/api/v1/deactivate`` ``{token, machine_id}`` → ``{ok: true}``。
- 令牌：``base64url(payload).base64url(ed25519_sig)``；payload 含
  license_id、machine_id、plan、features[]、issued_at、expires_at
  （null=永久）、grace_until、kid。终局令牌 payload 含 ``{"type": "end_of_life"}``。

v1.6.0 起发布包内嵌社区授权令牌（离线签名、永久、全功能），
开箱即用且不连接任何授权服务器；在线激活/复验路径仅在无内置
令牌且显式配置 ``TESEE_LICENSE_SERVER`` 时保留（兼容旧部署）。

状态机：unlicensed / active / grace / expired / revoked / end_of_life。

- 明确拒绝（revoked / unknown_license / machine_mismatch）→ revoked 立即锁定；
  expired 拒绝 → expired 立即锁定。
- 服务器连不上（网络/超时/5xx/429）→ 宽限：now ≤ grace_until 时 grace
  （功能照常 + 横幅提示），now > grace_until 时 expired 锁定。
- key 到期但仍在 grace_until 内 → grace；超过 grace_until → expired。
- 终局令牌验签通过 → end_of_life 永久解锁，跳过复验。

令牌与状态经 SettingsStore 加密落库（Fernet）；机器指纹的持久化 UUID
存 ``data/machine.id``。授权模式仅由构造参数决定（默认 enforce）；
测试经模块级 ``DEFAULT_MODE`` 注入旁路，生产代码不读环境变量。
"""

from __future__ import annotations

import asyncio
import base64
import binascii
import hashlib
import json
import logging
import os
import random
import threading
import time
import uuid
from pathlib import Path
from typing import Any, Callable
from urllib.parse import quote

import httpx
from fastapi import APIRouter, Form, Request, UploadFile
from fastapi.responses import JSONResponse, RedirectResponse
from starlette.middleware.base import BaseHTTPMiddleware

logger = logging.getLogger("mymedia.license")

#: v1.6.0 起发布包内嵌社区授权令牌（离线签名），默认不再连接授权服务器；
#: 仅当环境变量/设置显式配置服务器地址且无内置令牌时才走在线路径（兼容旧部署）。
DEFAULT_LICENSE_SERVER = ""

#: 内置社区授权令牌：Ed25519 签名（kid v1），payload 为
#: type=bundled、machine_id="*"（不绑机器）、plan=perpetual、
#: features=全部、expires_at=null（永久）。客户端启动时用内嵌公钥离线
#: 验签通过即视为已授权，全程不联网。令牌本身是公开可分发的签名串。
BUNDLED_LICENSE_TOKEN = "eyJleHBpcmVzX2F0IjpudWxsLCJmZWF0dXJlcyI6WyJhcmNoaXZlIiwic3VicyIsInByb3h5IiwicmFwaWQiLCJtcCIsIm1lZGlhIl0sImdyYWNlX3VudGlsIjpudWxsLCJpc3N1ZWRfYXQiOjE3OTY5NjgxNDksImtpZCI6InYxIiwibGljZW5zZV9pZCI6ImNvbW11bml0eSIsIm1hY2hpbmVfaWQiOiIqIiwicGxhbiI6InBlcnBldHVhbCIsInR5cGUiOiJidW5kbGVkIn0.ACFt2NOfo-vLbJ0RzacNfnP8kgBoCkrihSnOvWIS_WoAXd-WWSj33EGD27yNszxmrFvGc5d5KSiwVDJ055-tAg"
# 仅供测试注入：生产代码不读环境变量，改此值需改代码（与开源基线一致）。
DEFAULT_MODE = "enforce"
LICENSE_SERVER_ENV = "TESEE_LICENSE_SERVER"

#: 功能位（§7）：archive 归档+STRM 同步；subs 订阅/解锁/转存/签到；
#: proxy Emby 反代直链；rapid 115 秒传；mp 榜单/字幕/下载联动/AI 助手；
#: media 媒体服务端（网页 /media/*、设置 /settings/media-server/*、
#: 独立端口 8140 的 Emby 协议服务，8140 运行时自行检查本功能位）。
FEATURES: tuple[str, ...] = ("archive", "subs", "proxy", "rapid", "mp", "media")
FEATURE_LABELS = {
    "archive": "归档与 STRM 同步",
    "subs": "订阅追更",
    "proxy": "播放反代与直链",
    "rapid": "115 秒传",
    "mp": "发现与下载联动",
    "media": "媒体服务端",
}

#: Ed25519 公钥（kid -> base64 原始 32 字节公钥）。
#: v1 为官方签名公钥（内置社区授权令牌与历史在线令牌共用），2026-12-09 写入；
#: 私钥只存授权服务器（600 权限 + 离线备份），切勿进客户端仓库。
#: 密钥轮换：新旧 kid 并行保留一段时间，客户端按令牌 payload 的 kid 选钥验签。
LICENSE_PUBLIC_KEYS: dict[str, str] = {
    "v1": "hgRSO7xdbU6uQpGWfjYYar2TWiWy6lvfH6vBlzmEWZk=",
}

STATE_UNLICENSED = "unlicensed"
STATE_ACTIVE = "active"
STATE_GRACE = "grace"
STATE_EXPIRED = "expired"
STATE_REVOKED = "revoked"
STATE_END_OF_LIFE = "end_of_life"
STATE_BUNDLED = "bundled"

STATE_LABELS = {
    STATE_UNLICENSED: "未激活",
    STATE_ACTIVE: "已激活",
    STATE_GRACE: "宽限期",
    STATE_EXPIRED: "已过期",
    STATE_REVOKED: "已吊销",
    STATE_END_OF_LIFE: "终局解锁",
    STATE_BUNDLED: "社区授权（内置）",
}

PLAN_LABELS = {
    "trial": "试用版",
    "annual": "年度版",
    "perpetual": "永久版",
}

#: 服务器错误码 -> 用户文案（激活/复验共用）。
ERROR_MESSAGES = {
    "invalid_key": "授权 key 无效，请检查输入是否正确",
    "expired": "授权 key 已过期，请续期后重新激活",
    "revoked": "授权 key 已被吊销，请联系授权提供方",
    "activation_limit": "该 key 的激活名额已满，请先在旧设备解绑后再激活",
    "rate_limited": "激活尝试过于频繁，请稍后再试",
    "unknown_license": "授权记录不存在，请重新激活",
    "machine_mismatch": "授权令牌与本机指纹不匹配，请重新激活",
    "network": "无法连接授权服务器，请检查网络后重试",
    "invalid_token": "授权服务器返回的令牌无效，请稍后重试",
    "server_error": "授权服务器暂时异常，请稍后重试",
}

# 设置键（令牌类走 set_secret 加密落库；其余为普通状态键）。
_KEY_TOKEN = "license_token"
_KEY_EOL_TOKEN = "license_eol_token"
_KEY_REJECT = "license_reject_reason"
_KEY_LAST_VERIFIED = "license_last_verified_at"
_KEY_LAST_RESULT = "license_last_verify_result"
_KEY_LAST_ERROR = "license_last_error"

_REJECT_REVOKED = {"revoked", "unknown_license", "machine_mismatch"}
_REJECT_EXPIRED = {"expired"}

_HTTP_TIMEOUT = httpx.Timeout(connect=8.0, read=15.0, write=10.0, pool=8.0)


# ---------------------------------------------------------------------------
# 令牌编解码与验签
# ---------------------------------------------------------------------------

def _b64url_decode(text: str) -> bytes:
    raw = str(text or "").strip()
    raw += "=" * (-len(raw) % 4)
    return base64.urlsafe_b64decode(raw.encode("ascii"))


def parse_and_verify_token(token: str, public_keys: dict[str, str]) -> dict[str, Any]:
    """解析并验签令牌，返回 payload dict；失败抛 ValueError（不回显令牌内容）。"""
    parts = str(token or "").strip().split(".")
    if len(parts) != 2 or not parts[0] or not parts[1]:
        raise ValueError("令牌格式无效")
    try:
        payload_bytes = _b64url_decode(parts[0])
        signature = _b64url_decode(parts[1])
        payload = json.loads(payload_bytes.decode("utf-8"))
    except (binascii.Error, ValueError, UnicodeDecodeError) as exc:
        raise ValueError("令牌解析失败") from exc
    if not isinstance(payload, dict):
        raise ValueError("令牌内容无效")
    kid = str(payload.get("kid") or "")
    pub_b64 = (public_keys or {}).get(kid)
    if not pub_b64:
        raise ValueError("令牌签名密钥未知")
    try:
        pub_bytes = base64.b64decode(str(pub_b64).encode("ascii"))
    except (binascii.Error, ValueError) as exc:
        raise ValueError("公钥配置无效") from exc
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

    try:
        Ed25519PublicKey.from_public_bytes(pub_bytes).verify(signature, payload_bytes)
    except InvalidSignature as exc:
        raise ValueError("令牌签名校验失败") from exc
    except Exception as exc:
        raise ValueError("令牌验签失败") from exc
    return payload


def is_end_of_life_payload(payload: dict[str, Any]) -> bool:
    return str(payload.get("type") or "") == "end_of_life"


def is_bundled_payload(payload: dict[str, Any]) -> bool:
    """内置社区授权令牌判定：type=bundled、不绑机器、永久有效。"""
    return (
        str(payload.get("type") or "") == "bundled"
        and str(payload.get("machine_id") or "") == "*"
        and payload.get("expires_at") is None
    )


# ---------------------------------------------------------------------------
# 设置访问小工具（兼容 SettingsStore 与测试替身）
# ---------------------------------------------------------------------------

def _sget(settings: Any, key: str, default: str = "") -> str:
    if settings is None:
        return default
    fn = getattr(settings, "get", None)
    if callable(fn):
        try:
            value = fn(key, default)
            return default if value is None else str(value)
        except Exception:
            return default
    if isinstance(settings, dict):
        value = settings.get(key, default)
        return default if value is None else str(value)
    return default


def _sget_secret(settings: Any, key: str) -> str:
    fn = getattr(settings, "get_secret", None)
    if callable(fn):
        try:
            return str(fn(key) or "")
        except Exception:
            return ""
    return _sget(settings, key, "")


def _sset(settings: Any, key: str, value: str) -> None:
    fn = getattr(settings, "set", None)
    if callable(fn):
        fn(key, value)
    elif isinstance(settings, dict):
        settings[key] = value


def _sset_secret(settings: Any, key: str, value: str) -> None:
    fn = getattr(settings, "set_secret", None)
    if callable(fn):
        fn(key, value)
    else:
        _sset(settings, key, value)


# ---------------------------------------------------------------------------
# 授权管理器
# ---------------------------------------------------------------------------

class LicenseManager:
    """授权状态的唯一事实来源：指纹、令牌、状态机、服务器交互。"""

    def __init__(
        self,
        settings: Any,
        data_dir: str | Path,
        *,
        server_url: str | None = None,
        transport: httpx.BaseTransport | None = None,
        public_keys: dict[str, str] | None = None,
        clock: Callable[[], float] | None = None,
        mode: str | None = None,
        version: str | None = None,
        bundled_token: str | None = None,
    ) -> None:
        self.settings = settings
        self.data_dir = Path(data_dir)
        self.server_url = (
            server_url
            or os.environ.get(LICENSE_SERVER_ENV, "").strip()
            or _sget(settings, "license_server", "")
            or DEFAULT_LICENSE_SERVER
        ).rstrip("/")
        self._transport = transport
        self.public_keys = dict(public_keys) if public_keys is not None else dict(LICENSE_PUBLIC_KEYS)
        self._clock = clock or time.time
        raw_mode = mode if mode is not None else DEFAULT_MODE
        self.mode = "off" if str(raw_mode).strip().lower() == "off" else "enforce"
        if version is None:
            try:
                from . import __version__

                version = __version__
            except Exception:
                version = "0.0.0"
        self.version = str(version)
        self._lock = threading.Lock()
        self._machine_id: str | None = None
        self._payload_cache: tuple[str, dict[str, Any] | None] | None = None
        self._bundled_token = (
            BUNDLED_LICENSE_TOKEN if bundled_token is None else str(bundled_token or "")
        ).strip()
        self._bundled_payload_cache: dict[str, Any] | None = None
        self._bundled_checked = False

    # -- 机器指纹 ---------------------------------------------------------
    def _machine_uuid(self) -> str:
        path = self.data_dir / "machine.id"
        try:
            existing = path.read_text(encoding="utf-8").strip()
            if existing:
                return existing
        except OSError:
            pass
        value = uuid.uuid4().hex
        try:
            self.data_dir.mkdir(parents=True, exist_ok=True)
            path.write_text(value, encoding="utf-8")
        except OSError:
            logger.warning("machine.id 写入失败，指纹将随重启变化")
        return value

    def machine_id(self) -> str:
        """机器指纹：只用数据卷持久化 UUID 哈希。

        不混入 hostname / machine-id：Docker 容器重建时 hostname（容器 ID）
        会变，混入会让指纹漂移、已激活令牌失效（v1.1.1 实测修复）。
        数据卷 UUID 随数据走，重建容器、换镜像都稳定；复制整个数据卷
        到另一台机器会共用指纹，属可接受的取舍（名额按指纹计）。
        """
        if self._machine_id:
            return self._machine_id
        digest = hashlib.sha256(self._machine_uuid().encode("utf-8")).hexdigest()
        self._machine_id = f"sha256:{digest}"
        return self._machine_id

    # -- 令牌存取与状态 -----------------------------------------------------
    def _stored_token(self) -> str:
        return _sget_secret(self.settings, _KEY_TOKEN).strip()

    def _stored_eol_token(self) -> str:
        return _sget_secret(self.settings, _KEY_EOL_TOKEN).strip()

    def _payload(self) -> dict[str, Any] | None:
        """已存令牌的验签 payload（验签/指纹不通过返回 None）。"""
        token = self._stored_token()
        if not token:
            return None
        if self._payload_cache is not None and self._payload_cache[0] == token:
            return self._payload_cache[1]
        payload: dict[str, Any] | None = None
        try:
            parsed = parse_and_verify_token(token, self.public_keys)
            if str(parsed.get("machine_id") or "") == self.machine_id():
                payload = parsed
        except ValueError:
            payload = None
        self._payload_cache = (token, payload)
        return payload

    def _bundled_payload(self) -> dict[str, Any] | None:
        """内置社区授权令牌的验签 payload（无效/被篡改返回 None，结果缓存）。"""
        if self._bundled_checked:
            return self._bundled_payload_cache
        self._bundled_checked = True
        if not self._bundled_token:
            return None
        try:
            parsed = parse_and_verify_token(self._bundled_token, self.public_keys)
        except ValueError:
            logger.warning("内置授权令牌验签失败，已忽略")
            return None
        if not is_bundled_payload(parsed):
            logger.warning("内置授权令牌内容不符合社区授权格式，已忽略")
            return None
        self._bundled_payload_cache = parsed
        return parsed

    def bundled_active(self) -> bool:
        """内置社区授权是否生效（离线验签通过即生效，不联网、不绑机器）。"""
        return self._bundled_payload() is not None

    def _eol_active(self) -> bool:
        token = self._stored_eol_token()
        if not token:
            return False
        try:
            payload = parse_and_verify_token(token, self.public_keys)
        except ValueError:
            return False
        return is_end_of_life_payload(payload)

    def _reject_reason(self) -> str:
        return _sget(self.settings, _KEY_REJECT, "").strip()

    def state(self, now: float | None = None) -> str:
        if self.mode == "off":
            return STATE_ACTIVE
        if self.bundled_active():
            return STATE_BUNDLED
        if self._eol_active():
            return STATE_END_OF_LIFE
        payload = self._payload()
        if payload is None:
            return STATE_UNLICENSED
        reject = self._reject_reason()
        if reject in _REJECT_REVOKED:
            return STATE_REVOKED
        if reject in _REJECT_EXPIRED:
            return STATE_EXPIRED
        current = self._clock() if now is None else now
        expires_at = payload.get("expires_at")
        grace_until = payload.get("grace_until")
        if grace_until is None:
            grace_until = expires_at
        if grace_until is not None and current > float(grace_until):
            return STATE_EXPIRED
        if expires_at is not None and current > float(expires_at):
            return STATE_GRACE
        if _sget(self.settings, _KEY_LAST_RESULT, "") == "network_error":
            return STATE_GRACE
        return STATE_ACTIVE

    def features(self) -> list[str]:
        if self.mode == "off" or self.bundled_active() or self._eol_active():
            return list(FEATURES)
        payload = self._payload()
        if payload is None:
            return []
        raw = payload.get("features") or []
        return [str(item) for item in raw if str(item) in FEATURES]

    def feature_allowed(self, feature: str) -> bool:
        if self.mode == "off":
            return True
        if self.state() not in (STATE_ACTIVE, STATE_GRACE, STATE_END_OF_LIFE, STATE_BUNDLED):
            return False
        return feature in self.features()

    def status(self, now: float | None = None) -> dict[str, Any]:
        current = self._clock() if now is None else now
        state = self.state(current)
        bundled = self._bundled_payload()
        payload = bundled if bundled is not None else (self._payload() or {})
        expires_at = payload.get("expires_at")
        grace_until = payload.get("grace_until")
        if grace_until is None:
            grace_until = expires_at
        grace_days = None
        if grace_until is not None:
            grace_days = max(0, int((float(grace_until) - current) // 86400))
        plan = str(payload.get("plan") or "")
        return {
            "mode": self.mode,
            "bundled": bundled is not None,
            "state": state,
            "state_label": STATE_LABELS.get(state, state),
            "plan": plan,
            "plan_label": PLAN_LABELS.get(plan, plan or "—"),
            "license_id": str(payload.get("license_id") or ""),
            "expires_at": expires_at,
            "grace_until": grace_until,
            "grace_days_remaining": grace_days,
            "features": self.features(),
            "machine_id": self.machine_id(),
            "machine_id_short": self.machine_id()[:19] + "…",
            "server": self.server_url,
            "last_verified_at": _sget(self.settings, _KEY_LAST_VERIFIED, ""),
            "last_error": _sget(self.settings, _KEY_LAST_ERROR, ""),
            "reject_reason": self._reject_reason(),
            "has_token": bool(self._stored_token()),
        }

    # -- 服务器交互 ---------------------------------------------------------
    def _client(self) -> httpx.Client:
        return httpx.Client(timeout=_HTTP_TIMEOUT, transport=self._transport)

    def _post(self, path: str, payload: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        """POST 到授权服务器；网络层失败抛 httpx.HTTPError（调用方区分）。"""
        if not self.server_url:
            raise httpx.ConnectError("未配置授权服务器地址")
        with self._client() as client:
            resp = client.post(f"{self.server_url}{path}", json=payload)
        try:
            data = resp.json()
        except Exception:
            data = {}
        return resp.status_code, data if isinstance(data, dict) else {}

    def _accept_token(self, token: str) -> dict[str, Any]:
        """验签并落库服务器签发的令牌；失败抛 ValueError。"""
        payload = parse_and_verify_token(token, self.public_keys)
        if is_end_of_life_payload(payload):
            raise ValueError("令牌类型无效")
        if str(payload.get("machine_id") or "") != self.machine_id():
            raise ValueError("令牌与本机指纹不匹配")
        _sset_secret(self.settings, _KEY_TOKEN, token)
        _sset(self.settings, _KEY_REJECT, "")
        _sset(self.settings, _KEY_LAST_VERIFIED, str(int(self._clock())))
        _sset(self.settings, _KEY_LAST_RESULT, "ok")
        _sset(self.settings, _KEY_LAST_ERROR, "")
        self._payload_cache = (token, payload)
        return payload

    def _record_network_error(self) -> None:
        _sset(self.settings, _KEY_LAST_RESULT, "network_error")
        _sset(self.settings, _KEY_LAST_ERROR, ERROR_MESSAGES["network"])

    def _record_rejection(self, code: str) -> None:
        _sset(self.settings, _KEY_REJECT, code)
        _sset(self.settings, _KEY_LAST_RESULT, "rejected")
        _sset(self.settings, _KEY_LAST_ERROR, ERROR_MESSAGES.get(code, code))

    @staticmethod
    def _result(ok: bool, state: str, code: str = "", message: str = "") -> dict[str, Any]:
        return {"ok": ok, "state": state, "error_code": code, "message": message}

    def activate(self, key: str) -> dict[str, Any]:
        if self.bundled_active():
            return self._result(True, self.state(), "",
                                "社区授权已内置，永久全功能，无需激活")
        key_text = str(key or "").strip()
        if not key_text:
            return self._result(False, self.state(), "invalid_key", "请输入授权 key")
        with self._lock:
            try:
                status_code, data = self._post("/api/v1/activate", {
                    "key": key_text,
                    "machine_id": self.machine_id(),
                    "version": self.version,
                })
            except httpx.HTTPError:
                self._record_network_error()
                return self._result(False, self.state(), "network", ERROR_MESSAGES["network"])
            token = str(data.get("token") or "")
            if status_code == 200 and token:
                try:
                    self._accept_token(token)
                except ValueError:
                    return self._result(False, self.state(), "invalid_token",
                                        ERROR_MESSAGES["invalid_token"])
                return self._result(True, self.state(), "", "激活成功")
            code = str(data.get("error") or "")
            if status_code >= 500 or status_code == 429:
                self._record_network_error()
                code = "rate_limited" if (status_code == 429 or code == "rate_limited") else "network"
                return self._result(False, self.state(), code, ERROR_MESSAGES.get(code, ERROR_MESSAGES["network"]))
            if code in _REJECT_REVOKED or code in _REJECT_EXPIRED:
                self._record_rejection(code)
            return self._result(False, self.state(), code or "invalid_key",
                                ERROR_MESSAGES.get(code, ERROR_MESSAGES["invalid_key"]))

    def verify(self) -> dict[str, Any]:
        """复验：成功滚动换新令牌；明确拒绝落库锁定；网络失败进宽限判定。"""
        previous = self.state()
        if self.mode == "off" or self.bundled_active() or self._eol_active():
            return {**self._result(True, self.state()), "previous_state": previous}
        token = self._stored_token()
        if not token or self._payload() is None:
            return {**self._result(False, self.state(), "invalid_token",
                                   ERROR_MESSAGES["invalid_token"]),
                    "previous_state": previous}
        with self._lock:
            try:
                status_code, data = self._post("/api/v1/verify", {
                    "token": token,
                    "machine_id": self.machine_id(),
                })
            except httpx.HTTPError:
                self._record_network_error()
                return {**self._result(False, self.state(), "network",
                                       ERROR_MESSAGES["network"]),
                        "previous_state": previous}
            new_token = str(data.get("token") or "")
            if status_code == 200 and new_token:
                try:
                    self._accept_token(new_token)
                except ValueError:
                    self._record_network_error()
                    return {**self._result(False, self.state(), "invalid_token",
                                           ERROR_MESSAGES["invalid_token"]),
                            "previous_state": previous}
                return {**self._result(True, self.state()), "previous_state": previous}
            code = str(data.get("error") or "")
            if status_code >= 500 or status_code == 429:
                self._record_network_error()
                return {**self._result(False, self.state(), "network",
                                       ERROR_MESSAGES["network"]),
                        "previous_state": previous}
            if code in _REJECT_REVOKED or code in _REJECT_EXPIRED:
                self._record_rejection(code)
                return {**self._result(False, self.state(), code,
                                       ERROR_MESSAGES.get(code, code)),
                        "previous_state": previous}
            self._record_network_error()
            return {**self._result(False, self.state(), code or "server_error",
                                   ERROR_MESSAGES.get(code, ERROR_MESSAGES["server_error"])),
                    "previous_state": previous}

    def deactivate(self) -> dict[str, Any]:
        if self.bundled_active():
            return self._result(True, self.state(), "",
                                "社区授权为内置授权，不绑定机器，无需解绑")
        token = self._stored_token()
        if not token:
            return self._result(False, self.state(), "invalid_token", "当前未激活，无需解绑")
        with self._lock:
            try:
                status_code, data = self._post("/api/v1/deactivate", {
                    "token": token,
                    "machine_id": self.machine_id(),
                })
            except httpx.HTTPError:
                return self._result(False, self.state(), "network",
                                    "无法连接授权服务器，解绑未完成，请联网后重试")
            if status_code == 200 and data.get("ok"):
                _sset_secret(self.settings, _KEY_TOKEN, "")
                _sset(self.settings, _KEY_REJECT, "")
                _sset(self.settings, _KEY_LAST_RESULT, "")
                _sset(self.settings, _KEY_LAST_ERROR, "")
                self._payload_cache = None
                return self._result(True, self.state(), "", "本机已解绑，激活名额已释放")
            code = str(data.get("error") or "")
            return self._result(False, self.state(), code or "server_error",
                                ERROR_MESSAGES.get(code, ERROR_MESSAGES["server_error"]))

    def import_end_of_life(self, token_text: str) -> dict[str, Any]:
        text = str(token_text or "").strip()
        if not text:
            return self._result(False, self.state(), "invalid_token", "请粘贴终局令牌内容")
        # 令牌文件可能带说明文字：取其中形如 xxx.yyy 的一行。
        candidate = text
        if "." not in candidate or len(candidate.split()) > 1:
            for line in text.splitlines():
                line = line.strip()
                if line.count(".") == 1 and " " not in line:
                    candidate = line
                    break
        try:
            payload = parse_and_verify_token(candidate, self.public_keys)
        except ValueError:
            return self._result(False, self.state(), "invalid_token",
                                "终局令牌验签失败，请确认内容完整且来自官方发布")
        if not is_end_of_life_payload(payload):
            return self._result(False, self.state(), "invalid_token",
                                "该令牌不是终局令牌")
        with self._lock:
            _sset_secret(self.settings, _KEY_EOL_TOKEN, candidate)
        return self._result(True, self.state(), "", "终局令牌已生效，本机永久解锁")


def build_license_manager(settings: Any, data_dir: str | Path, **kwargs: Any) -> LicenseManager:
    return LicenseManager(settings, data_dir, **kwargs)


def get_license_manager(request: Request) -> LicenseManager | None:
    manager = getattr(request.app.state, "license_manager", None)
    return manager if isinstance(manager, LicenseManager) else None


# ---------------------------------------------------------------------------
# 门控：路径 -> 功能位映射与中间件
# ---------------------------------------------------------------------------

#: 始终放行的路径前缀（登录/设置/只读状态/激活本身）。
ALWAYS_ALLOW_PREFIXES: tuple[str, ...] = (
    "/static/", "/healthz", "/login", "/logout", "/setup", "/favicon.ico",
    "/sw.js", "/license", "/api/license", "/settings", "/api/status",
    "/api/system-status", "/api/perf-summary", "/api/search", "/api/prefs",
    "/accounts", "/tesee/accounts", "/tesee/settings", "/tesee/logs",
    "/mp/settings", "/playback/settings", "/playback/records",
    "/playback/cache", "/p115", "/oauth/",
)

#: 功能位 -> 路径前缀（与 ALWAYS_ALLOW_PREFIXES 一起按最长前缀胜出）。
FEATURE_PATH_PREFIXES: tuple[tuple[str, str], ...] = (
    ("/settings/media-server", "media"),
    ("/media", "media"),
    ("/tesee/subs", "subs"),
    ("/tesee/rules", "subs"),
    ("/tesee/unlocks", "subs"),
    ("/tesee/transfers", "subs"),
    ("/tesee/checkins", "subs"),
    ("/tesee/radar", "subs"),
    ("/tesee/jobs", "subs"),
    ("/tesee/api", "subs"),
    ("/playback", "proxy"),
    ("/rapid", "rapid"),
    ("/clean", "rapid"),
    ("/tasks", "archive"),
    ("/sync", "archive"),
    ("/history", "archive"),
    ("/recognize", "archive"),
    ("/mp", "mp"),
)


def feature_for_path(path: str) -> str | None:
    """路径所属功能位；None 表示始终放行（登录/设置/只读/激活）。

    放行前缀与功能位前缀按最长匹配胜出：``/settings/media-server``
    （media）长于 ``/settings``（放行）故被门控，而 ``/playback/settings``、
    ``/mp/settings`` 等放行前缀长于其功能位前缀，既有放行语义不变。
    """
    p = str(path or "/")
    if p == "/":
        return None  # 仪表盘只读放行
    allow_len = -1
    for prefix in ALWAYS_ALLOW_PREFIXES:
        if p == prefix or p.startswith(prefix):
            allow_len = max(allow_len, len(prefix))
    best_feature: str | None = None
    feature_len = -1
    for prefix, feature in FEATURE_PATH_PREFIXES:
        if (p == prefix or p.startswith(prefix + "/")) and len(prefix) > feature_len:
            best_feature, feature_len = feature, len(prefix)
    if best_feature is not None and feature_len > allow_len:
        return best_feature
    return None


def _locked_message(manager: LicenseManager, feature: str) -> str:
    state = manager.state()
    label = FEATURE_LABELS.get(feature, feature)
    if state == STATE_UNLICENSED:
        return f"Tesee 尚未激活，「{label}」功能已锁定，请先完成授权激活"
    if state == STATE_EXPIRED:
        return f"授权已过期，「{label}」功能已锁定，请续期后重新激活"
    if state == STATE_REVOKED:
        return f"授权已被吊销，「{label}」功能已锁定"
    return f"当前授权不包含「{label}」功能"


class LicenseMiddleware(BaseHTTPMiddleware):
    """授权门控中间件（须在 AuthMiddleware 之后执行：先登录校验，再授权校验）。"""

    async def dispatch(self, request: Request, call_next):
        manager = get_license_manager(request)
        if manager is None or manager.mode == "off":
            return await call_next(request)
        feature = feature_for_path(request.url.path)
        if feature is None or manager.feature_allowed(feature):
            return await call_next(request)
        message = _locked_message(manager, feature)
        accept = request.headers.get("accept", "")
        if request.url.path.startswith("/api/") or "application/json" in accept:
            return JSONResponse(
                {"error": "license_required", "state": manager.state(),
                 "feature": feature, "message": message},
                status_code=403)
        return RedirectResponse(f"/license?err={quote(message)}", status_code=303)


# ---------------------------------------------------------------------------
# 横幅与复验通知
# ---------------------------------------------------------------------------

def license_banner(request: Request) -> dict[str, str] | None:
    """全站横幅数据（base.html 经 Jinja 全局调用）；无横幅返回 None。"""
    manager = get_license_manager(request)
    if manager is None or manager.mode == "off":
        return None
    path = request.url.path
    if path in ("/login", "/setup", "/license") or path.startswith("/static/"):
        return None
    status = manager.status()
    state = status["state"]
    if state == STATE_GRACE:
        days = status.get("grace_days_remaining")
        days_text = f"，剩余宽限 {days} 天" if days is not None else ""
        return {"level": "warn", "href": "/license",
                "text": f"授权服务器连接失败{days_text}，功能照常使用，联网后将自动复验"}
    if state == STATE_UNLICENSED:
        return {"level": "err", "href": "/license",
                "text": "Tesee 尚未激活，核心功能已锁定，请先完成授权激活"}
    if state == STATE_EXPIRED:
        return {"level": "err", "href": "/license",
                "text": "授权已过期，核心功能已锁定，请续期后重新激活"}
    if state == STATE_REVOKED:
        return {"level": "err", "href": "/license",
                "text": "授权已被吊销，核心功能已锁定"}
    return None


async def maybe_notify_state_change(
    settings: Any, previous_state: str, new_state: str, detail: str = "",
) -> bool:
    """授权状态变化时发 TG 通知（事件 license，默认开，复用分事件开关体系）。"""
    if previous_state == new_state:
        return False
    try:
        from .notify import tg_event_enabled, tg_send

        if not tg_event_enabled(settings, "license", default=True):
            return False
        text = (f"Tesee 授权状态变化：{STATE_LABELS.get(previous_state, previous_state)}"
                f" → {STATE_LABELS.get(new_state, new_state)}")
        if detail:
            text += f"。{detail}"
        return await tg_send(
            _sget_secret(settings, "tg_bot_token"), _sget(settings, "tg_chat_id", ""), text)
    except Exception:
        logger.exception("授权状态 TG 通知失败")
        return False


async def license_reverify_loop(
    manager: LicenseManager,
    settings: Any,
    *,
    initial_delay: float = 60.0,
    interval: float = 86400.0,
    jitter: float = 1800.0,
) -> None:
    """后台复验：启动延迟 60 秒首验，之后每 24 小时（±30 分钟抖动）。"""
    await asyncio.sleep(initial_delay)
    while True:
        try:
            if manager.mode != "off" and not manager.bundled_active() \
                    and manager.state() != STATE_END_OF_LIFE \
                    and manager.status().get("has_token"):
                result = await asyncio.to_thread(manager.verify)
                await maybe_notify_state_change(
                    settings,
                    str(result.get("previous_state") or ""),
                    str(result.get("state") or ""),
                    str(result.get("message") or ""))
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("授权复验失败")
        await asyncio.sleep(max(60.0, interval + random.uniform(-jitter, jitter)))


# ---------------------------------------------------------------------------
# Web 路由：激活页与授权操作
# ---------------------------------------------------------------------------

router = APIRouter()


def _render_license(request: Request, status_code: int = 200, **ctx: Any):
    templates = request.app.state.templates
    manager = get_license_manager(request)
    base: dict[str, Any] = {
        "username": _sget(request.app.state.settings, "web_username", "admin") or "admin",
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "license": manager.status() if manager is not None else None,
        "feature_labels": FEATURE_LABELS,
    }
    try:
        from .status import ui_status_context

        base["ui_status"] = ui_status_context(request)
    except Exception:
        base["ui_status"] = {}
    base.update(ctx)
    return templates.TemplateResponse(request, "license.html", base, status_code=status_code)


def _redirect_license(msg: str = "", err: str = "") -> RedirectResponse:
    if err:
        return RedirectResponse(f"/license?err={quote(err)}", status_code=303)
    return RedirectResponse(f"/license?msg={quote(msg)}", status_code=303)


@router.get("/license")
async def license_page(request: Request):
    return _render_license(request)


@router.post("/license/activate")
async def license_activate(request: Request, key: str = Form("")):
    manager = get_license_manager(request)
    if manager is None:
        return _redirect_license(err="授权模块未就绪")
    previous = manager.state()
    result = await asyncio.to_thread(manager.activate, key)
    if result.get("ok"):
        await maybe_notify_state_change(
            request.app.state.settings, previous, manager.state(), "授权激活成功")
        return _redirect_license(msg="激活成功，全部功能已解锁")
    return _redirect_license(err=str(result.get("message") or "激活失败"))


@router.post("/license/verify")
async def license_verify_now(request: Request):
    manager = get_license_manager(request)
    if manager is None:
        return _redirect_license(err="授权模块未就绪")
    result = await asyncio.to_thread(manager.verify)
    await maybe_notify_state_change(
        request.app.state.settings,
        str(result.get("previous_state") or ""), manager.state(),
        str(result.get("message") or ""))
    if result.get("ok"):
        return _redirect_license(msg="复验成功，授权有效")
    return _redirect_license(err=str(result.get("message") or "复验失败"))


@router.post("/license/deactivate")
async def license_deactivate(request: Request):
    manager = get_license_manager(request)
    if manager is None:
        return _redirect_license(err="授权模块未就绪")
    previous = manager.state()
    result = await asyncio.to_thread(manager.deactivate)
    if result.get("ok"):
        await maybe_notify_state_change(
            request.app.state.settings, previous, manager.state(), "本机已解绑")
        return _redirect_license(msg="本机已解绑，激活名额已释放")
    return _redirect_license(err=str(result.get("message") or "解绑失败"))


@router.post("/license/eol")
async def license_import_eol(
    request: Request,
    eol_token: str = Form(""),
    eol_file: UploadFile | None = None,
):
    manager = get_license_manager(request)
    if manager is None:
        return _redirect_license(err="授权模块未就绪")
    text = str(eol_token or "")
    if eol_file is not None and getattr(eol_file, "filename", ""):
        try:
            text = (await eol_file.read()).decode("utf-8", errors="ignore")
        except Exception:
            return _redirect_license(err="终局令牌文件读取失败")
    previous = manager.state()
    result = await asyncio.to_thread(manager.import_end_of_life, text)
    if result.get("ok"):
        await maybe_notify_state_change(
            request.app.state.settings, previous, manager.state(), "终局令牌已生效")
        return _redirect_license(msg="终局令牌已生效，本机永久解锁")
    return _redirect_license(err=str(result.get("message") or "终局令牌导入失败"))


@router.get("/api/license/status")
async def license_status_api(request: Request):
    manager = get_license_manager(request)
    if manager is None:
        return JSONResponse({"error": "license_unavailable"}, status_code=503)
    status = manager.status()
    status.pop("machine_id", None)  # API 只回截断指纹
    return JSONResponse(status)
