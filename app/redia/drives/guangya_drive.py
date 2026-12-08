"""光鸭直链驱动（适配层）：令牌、刷新、短信登录与取链统一走 Tesee 光鸭客户端。

合并约定：
- 令牌只存 Tesee 的设置键（``guangya_access_token`` /
  ``guangya_refresh_token`` / ``guangya_token_expires_at`` /
  ``guangya_device_id`` / ``guangya_smid``），播放与追更转存共用同一会话；
- 过期刷新走 ``GuangyaClient.ensure_token``（单飞 + refresh_token 轮换）；
- 运行时优先复用 Tesee 运行时的同一客户端实例，避免双实例刷新竞态；
  独立构造时（测试）自建客户端，``transport`` 供注入 mock；
- 短信登录入口在播放设置页，写入同一令牌键。

本模块只做 DriveClient 契约适配（FileRef/DirectUrl/DriveError），
协议实现全部在 ``app.tesee.clients.guangya``。
"""

from __future__ import annotations

from typing import Any

import httpx

from ...tesee.clients.guangya import GuangyaClient
from ...tesee.errors import ClientError
from .base import DirectUrl, DriveEntry, DriveError, FileRef, split_cloud_path

_KIND_MAP = {
    "auth": "auth",
    "not_configured": "auth",
    "throttle": "throttle",
    "network": "network",
    "not_found": "not_found",
    "invalid": "invalid",
    "manual": "invalid",
}


def _to_drive_error(exc: BaseException) -> DriveError:
    if isinstance(exc, DriveError):
        return exc
    if isinstance(exc, ClientError):
        kind = _KIND_MAP.get(str(getattr(exc, "kind", "") or ""), "invalid")
        message = str(getattr(exc, "message", "") or exc)
        return DriveError(message, kind=kind)
    return DriveError(f"光鸭请求失败：{type(exc).__name__}", kind="network")


class GuangyaDrive:
    """光鸭直链客户端（适配 Tesee GuangyaClient）。"""

    name = "guangya"

    def __init__(self, settings: Any,
                 transport: httpx.AsyncBaseTransport | None = None,
                 timeout: float = 15.0,
                 client: GuangyaClient | None = None) -> None:
        self.settings = settings
        self.client = client or GuangyaClient(
            settings, transport=transport, timeout=timeout)

    async def aclose(self) -> None:
        await self.client.aclose()

    # -- 令牌（统一走 Tesee 客户端） --------------------------------------
    def configured(self) -> bool:
        try:
            access = str(self.settings.get_secret("guangya_access_token", "") or "")
            legacy = str(self.settings.get_secret("guangya_token", "") or "")
            refresh = str(self.settings.get_secret("guangya_refresh_token", "") or "")
        except Exception:
            return False
        return bool(access or legacy or refresh)

    async def ensure_token(self) -> str:
        try:
            return await self.client.ensure_token()
        except Exception as exc:
            raise _to_drive_error(exc) from exc

    async def refresh_token(self) -> str:
        try:
            return await self.client.refresh_token()
        except Exception as exc:
            raise _to_drive_error(exc) from exc

    # -- 短信登录（写入 Tesee 令牌键） -------------------------------------
    async def send_sms_code(self, phone: str) -> dict:
        try:
            result = await self.client.send_sms_code(phone)
        except Exception as exc:
            raise _to_drive_error(exc) from exc
        digits = "".join(ch for ch in str(phone or "") if ch.isdigit())
        if digits.startswith("86") and len(digits) == 13:
            digits = digits[2:]
        try:
            self.settings.set("guangya_phone", f"+86 {digits}" if digits else "")
        except Exception:
            pass
        return result

    async def login_sms(self, session_id: str, code: str) -> dict:
        try:
            return await self.client.login_sms(session_id, code)
        except Exception as exc:
            raise _to_drive_error(exc) from exc

    # -- 账号与目录 --------------------------------------------------------
    async def check_login(self) -> dict:
        if not self.configured():
            return {"ok": False, "configured": False, "message": "光鸭未登录"}
        try:
            status = await self.client.status()
        except Exception as exc:
            err = _to_drive_error(exc)
            return {"ok": False, "configured": True,
                    "message": f"光鸭状态异常：{err}"}
        ok = bool(getattr(status, "ok", False))
        message = str(getattr(status, "message", "") or "")
        if ok:
            try:
                from datetime import datetime, timezone

                self.settings.set(
                    "guangya_verified_at",
                    datetime.now(timezone.utc).isoformat(timespec="seconds"))
            except Exception:
                pass
            return {"ok": True, "configured": True, "message": message or "光鸭已登录"}
        if getattr(status, "needs_login", False):
            return {"ok": False, "configured": True,
                    "message": message or "光鸭登录已失效，请重新登录"}
        return {"ok": False, "configured": True,
                "message": message or "光鸭状态异常"}

    async def list_dir(self, parent_id: str = "") -> list[DriveEntry]:
        try:
            entries = await self.client.list_dir(parent_id)
        except Exception as exc:
            raise _to_drive_error(exc) from exc
        return [
            DriveEntry(id=str(e.id), name=str(e.name),
                       is_dir=bool(e.is_dir), size=int(e.size or 0))
            for e in entries
        ]

    async def list_root(self) -> list[DriveEntry]:
        return await self.list_dir("")

    # -- 路径解析与直链 ------------------------------------------------------
    async def resolve(self, cloud_path: str) -> FileRef:
        segments = split_cloud_path(cloud_path)
        if not segments:
            raise DriveError("云盘路径为空", kind="invalid")
        parent = ""
        entry: DriveEntry | None = None
        for index, segment in enumerate(segments):
            entries = await self.list_dir(parent)
            entry = next((e for e in entries if e.name == segment), None)
            if entry is None:
                raise DriveError(f"光鸭中未找到：{cloud_path}", kind="not_found")
            if index < len(segments) - 1:
                if not entry.is_dir:
                    raise DriveError(
                        f"光鸭路径中间段不是目录：{segment}", kind="not_found")
                parent = entry.id
        assert entry is not None
        if entry.is_dir:
            raise DriveError(
                f"光鸭路径指向目录而非文件：{cloud_path}", kind="not_found")
        return FileRef(drive=self.name, cloud_path="/".join(segments),
                       file_id=entry.id, name=entry.name, size=entry.size)

    async def direct_url(self, ref: FileRef, ua: str = "") -> DirectUrl:
        try:
            url, ttl = await self.client.direct_url(ref.file_id)
        except Exception as exc:
            raise _to_drive_error(exc) from exc
        return DirectUrl(url=url, ttl_seconds=ttl)
