"""115 客户端（Tesee 融入适配层）。

与 MyMedia 秒传模块共用同一 115 账号会话：cookie 只存一份
（settings ``p115_cookie``），底层走合并后的同步客户端
``app.clients.p115.P115Client``（秒传 + 分享转存 + 离线）。
本层只做异步接口适配（``asyncio.to_thread``），不维护第二份登录态，
避免双登录互踢。

接口形态与 Tesee 原 ``app.clients.p115.P115Client`` 一致：
``start_qr_login`` / ``poll_qr_login`` / ``list_dir`` / ``get_dir_id`` /
``ensure_dir`` / ``share_snap`` / ``transfer_share`` / ``offline_add`` /
``offline_list`` / ``status``。
"""

from __future__ import annotations

import asyncio
import re
import time
from typing import Any

from ...clients.p115 import PRIORITY_BATCH, PRIORITY_PLAYBACK
from ...clients.p115 import P115Client as _SyncP115Client
from ...clients.p115 import P115Error, qr_login, qr_status, qr_token
from ..errors import ClientError
from .common import AccountStatus, FileEntry, QRSession, TransferResult
from functools import partial
from ...settings_util import get_field, sget, sset_secret
from ..errors import client_error

try:  # 分享链接解析（与转存引擎共用）
    from ..engine.links import parse_share_links
except Exception:  # pragma: no cover - 链接模块缺失时走正则兜底
    parse_share_links = None  # type: ignore[assignment]


_err = partial(client_error)


def _kind_of_errno(errno: Any) -> str:
    try:
        code = int(errno)
    except (TypeError, ValueError):
        return "unknown"
    if code == 99:
        return "auth"
    if code == 911:
        return "manual"
    if code == 10008:
        return "invalid"
    return "unknown"


def _wrap_error(exc: P115Error) -> ClientError:
    message = str(exc)
    kind = _kind_of_errno(exc.errno)
    status = getattr(exc, "http_status", None)
    if status == 429:
        kind = "throttle"
    elif status == 401:
        kind = "auth"
    elif status == 403 or (isinstance(status, int) and status >= 500):
        # 403/5xx 不判登录/链接失效：非终态可重试。
        kind = "network"
    elif kind == "unknown":
        if "未登录" in message or "登录已失效" in message:
            kind = "auth"
        elif "安全验证" in message or "验证码" in message:
            kind = "manual"
        elif "网络" in message or getattr(exc, "transient", False):
            kind = "network"
        elif any(h in message for h in ("分享已失效", "分享不存在", "链接已失效",
                                        "文件不存在", "已删除", "访问码错误",
                                        "提取码错误")):
            kind = "invalid"
        # 其余未知 errno 保持 unknown（非终态），不因含
        # 「分享/目录/链接/文件」就默认判链接失效永久放弃。
    return ClientError(message, kind=kind, provider_code=exc.errno,
                       status_code=status if isinstance(status, int) else None)


def _sget(settings: Any, key: str, default: str = "", secret: bool = False) -> str:
    return sget(settings, key, default, secret=secret, empty_default=True,
                retry_key_only=False)


def _sset_secret(settings: Any, key: str, value: str) -> None:
    sset_secret(settings, key, value, on_error="ignore", dict_mode="none",
                secret_fallback=True, sensitive_fallback=True)


def _first_obj(obj: Any, *names: str) -> Any:
    return get_field(obj, *names, truthy_only=True)


def parse_115_link(link: Any) -> tuple[str, str]:
    """从 ShareLink/str 解析 (share_code, receive_code)。"""
    if link is not None and not isinstance(link, str):
        key = str(_first_obj(link, "key", "share_code", "shareCode", "id") or "")
        code = str(_first_obj(link, "code", "password", "receive_code", "pwd") or "")
        url = str(_first_obj(link, "url", "link", "raw") or "")
        if key:
            return key, code
        if url:
            return parse_115_link(url)
        raise _err("invalid", "无法从链接对象解析 115 分享码")
    text = str(link or "").strip()
    if not text:
        raise _err("invalid", "115 链接为空")
    if parse_share_links is not None:
        try:
            for item in parse_share_links(text):
                if getattr(item, "pan", "") == "115" and getattr(item, "key", ""):
                    return str(item.key), str(getattr(item, "code", "") or "")
        except Exception:
            pass
    share_code = ""
    match = re.search(r"(?:115\.com|115cdn\.com|anxia\.com)/s/([A-Za-z0-9_-]+)", text, re.I)
    if match:
        share_code = match.group(1)
    else:
        match = re.search(r"share\.115\.com/([A-Za-z0-9_-]+)", text, re.I)
        if match:
            share_code = match.group(1)
    receive_code = ""
    code_match = re.search(r"(?:访问码|提取码|password|pwd)[:：\s]*([A-Za-z0-9]{4,8})", text, re.I)
    if code_match:
        receive_code = code_match.group(1)
    if not share_code:
        raise _err("invalid", "无法解析 115 分享链接")
    return share_code, receive_code


def _to_entry(item: dict, parent_cid: str = "") -> FileEntry:
    try:
        modified = float(item.get("modified") or 0)
    except (TypeError, ValueError):
        modified = 0.0
    return FileEntry(
        id=str(item.get("fid") or ""),
        name=str(item.get("name") or ""),
        size=int(item.get("size") or 0),
        is_dir=bool(item.get("is_dir")),
        parent_id=str(item.get("pid") or parent_cid or ""),
        modified=modified,
        raw=dict(item.get("raw") or item),
    )


class P115Client:
    """异步适配：所有调用经 ``asyncio.to_thread`` 走合并后的同步客户端。"""

    def __init__(self, settings: Any, client: Any = None,
                 transport: Any = None, **_kw: Any) -> None:
        self.settings = settings
        self._transport = transport
        self._qr_sessions: dict[str, dict] = {}

    # -- 基础 -------------------------------------------------------------
    def _sync_client(self, priority: int = PRIORITY_BATCH) -> _SyncP115Client:
        cookie = _sget(self.settings, "p115_cookie", "", secret=True).strip()
        try:
            min_interval = float(_sget(self.settings, "p115_min_interval_sec", "0.35") or 0.35)
        except ValueError:
            min_interval = 0.35
        try:
            playback_interval = float(
                _sget(self.settings, "p115_playback_min_interval_sec", "0.15") or 0.15)
        except ValueError:
            playback_interval = 0.15
        return _SyncP115Client(
            cookie, transport=self._transport, min_interval=min_interval,
            playback_min_interval=playback_interval, priority=priority)

    def _cookie(self) -> str:
        return _sget(self.settings, "p115_cookie", "", secret=True).strip()

    def _require_cookie(self) -> str:
        cookie = self._cookie()
        if not cookie:
            raise _err("auth", "115 未登录，请先扫码登录")
        return cookie

    async def aclose(self) -> None:
        return None

    async def __aenter__(self) -> "P115Client":
        return self

    async def __aexit__(self, *exc: object) -> None:
        return None

    # -- 二维码登录（wechatmini 槽位，与秒传模块同一流程） ------------------
    async def start_qr_login(self) -> QRSession:
        try:
            data = await asyncio.to_thread(qr_token, self._transport)
        except P115Error as exc:
            raise _wrap_error(exc) from exc
        uid = str(data.get("uid") or "")
        session_id = uid or str(int(time.time() * 1000))
        self._qr_sessions[session_id] = {
            "uid": uid,
            "sign": str(data.get("sign") or ""),
            "time": data.get("time") or 0,
        }
        return QRSession(
            session_id=session_id,
            qr_content=str(data.get("qrcode") or ""),
            status="waiting",
            message="请用 115 手机端扫码",
            expires_at=time.time() + 300,
        )

    async def poll_qr_login(self, session_id: str) -> QRSession:
        session = self._qr_sessions.get(str(session_id))
        if session is None:
            return QRSession(session_id=str(session_id), qr_content="",
                             status="failed", message="二维码会话不存在，请重新获取")
        try:
            status_data = await asyncio.to_thread(
                qr_status, session["uid"], session["time"], session["sign"], self._transport)
        except P115Error as exc:
            raise _wrap_error(exc) from exc
        state = status_data.get("status")
        try:
            state_int = int(state)
        except (TypeError, ValueError):
            state_int = 0
        if state_int == 2:  # 已确认登录
            try:
                cookie = await asyncio.to_thread(qr_login, session["uid"], self._transport)
            except P115Error as exc:
                raise _wrap_error(exc) from exc
            if cookie:
                _sset_secret(self.settings, "p115_cookie", cookie)
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content="",
                             status="confirmed", message="115 登录成功")
        if state_int == 1:
            return QRSession(session_id=str(session_id), qr_content="",
                             status="scanned", message="已扫码，请在手机上确认")
        if state_int in (-1, -2):
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content="",
                             status="expired", message="二维码已过期，请重新获取")
        return QRSession(session_id=str(session_id), qr_content="",
                         status="waiting", message="等待扫码")

    # -- 目录 -------------------------------------------------------------
    async def list_dir(self, cid: str = "0",
                       priority: int = PRIORITY_BATCH) -> list[FileEntry]:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            items = await asyncio.to_thread(client.list_all, str(cid or "0"))
        except P115Error as exc:
            raise _wrap_error(exc) from exc
        return [_to_entry(item, str(cid or "0")) for item in items]

    async def get_dir_id(self, name: str,
                         priority: int = PRIORITY_BATCH) -> str:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            return await asyncio.to_thread(client.get_dir_id_path, str(name or ""))
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    async def ensure_dir(self, name: str,
                         priority: int = PRIORITY_BATCH) -> FileEntry:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            cid = await asyncio.to_thread(client.ensure_dir_path, str(name or ""))
        except P115Error as exc:
            raise _wrap_error(exc) from exc
        segments = [s for s in str(name or "").split("/") if s]
        return FileEntry(id=cid, name=segments[-1] if segments else "", is_dir=True)

    async def ensure_dir_path(self, path: str,
                              priority: int = PRIORITY_BATCH) -> str:
        """确保 API 目录路径存在，返回其 cid（归档建目标目录用）。"""
        entry = await self.ensure_dir(path, priority)
        return entry.id

    async def upload_file(self, path: str, pid: str,
                          filename: str | None = None,
                          priority: int = PRIORITY_BATCH) -> dict:
        """秒传/真实上传本地文件到目录 ``pid``（暂存上云用）。

        返回同步客户端的 ``{"mode", "pickcode", "sha1", "preid",
        "size"}``（mode: rapid/uploaded）；``filename`` 非空时以
        该名落盘（同名冲突改名用）。API 调用走全局串行节流，
        OSS 数据传输不受节流影响。
        """
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            return await asyncio.to_thread(
                client.upload_file, str(path), str(pid), filename=filename)
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    async def move_file(self, file_id: str, target_cid: str,
                        priority: int = PRIORITY_BATCH) -> None:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            await asyncio.to_thread(
                client.move_file, str(file_id or ""), str(target_cid or "0"))
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    async def rename_file(self, file_id: str, new_name: str,
                          priority: int = PRIORITY_BATCH) -> None:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            await asyncio.to_thread(
                client.rename_file, str(file_id or ""), str(new_name or ""))
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    async def delete_file(self, file_id: str,
                          priority: int = PRIORITY_BATCH) -> None:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            await asyncio.to_thread(client.delete_items, [str(file_id or "")])
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    async def download_text(self, pickcode: str,
                            max_bytes: int = 65536,
                            priority: int = PRIORITY_BATCH) -> str:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            return await asyncio.to_thread(
                client.download_text, str(pickcode or ""), int(max_bytes))
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    # -- 分享转存 -----------------------------------------------------------
    async def share_snap(self, share_code: str, receive_code: str = "",
                         cid: str = "",
                         priority: int = PRIORITY_BATCH) -> dict:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            snap = await asyncio.to_thread(client.share_snap, share_code, receive_code, cid)
        except P115Error as exc:
            raise _wrap_error(exc) from exc
        return {
            "shareinfo": snap["shareinfo"],
            "files": [_to_entry(f, cid or "") for f in snap["files"]],
            "count": snap["count"],
        }

    async def transfer_share(self, link: Any, target_dir: str = "",
                             priority: int = PRIORITY_BATCH) -> TransferResult:
        self._require_cookie()
        share_code, receive_code = parse_115_link(link)
        client = self._sync_client(priority)
        dest = str(target_dir or "").strip() or _sget(self.settings, "p115_target_dir", "MyHaven")
        try:
            result = await asyncio.to_thread(
                client.transfer_share, share_code, receive_code, dest)
        except P115Error as exc:
            raise _wrap_error(exc) from exc
        return TransferResult(
            ok=bool(result.get("ok")),
            status=str(result.get("status") or "failed"),
            detail=str(result.get("detail") or ""),
            error="" if result.get("ok") else str(result.get("detail") or ""),
            target_dir=str(result.get("target_dir") or dest),
            landed_names=list(result.get("landed_names") or []),
        )

    # -- 离线下载 -----------------------------------------------------------
    async def offline_add(self, url: str, save_dir_cid: str = "",
                          target_dir: str | None = None,
                          priority: int = PRIORITY_BATCH) -> dict:
        self._require_cookie()
        dest = str(target_dir if target_dir is not None else save_dir_cid or "")
        client = self._sync_client(priority)
        try:
            return await asyncio.to_thread(client.offline_add, str(url or ""), dest)
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    async def offline_list(self, page: int = 1,
                           priority: int = PRIORITY_BATCH) -> list[dict]:
        self._require_cookie()
        client = self._sync_client(priority)
        try:
            return await asyncio.to_thread(client.offline_list, int(page))
        except P115Error as exc:
            raise _wrap_error(exc) from exc

    # -- 每日签到（枫叶） ---------------------------------------------------
    async def checkin(self) -> dict:
        """115 每日签到：返回引擎口径 dict（ok/points/total/message）。

        未登录直接返回 needs_login 结果不抛异常；请求走同步客户端的
        全局串行节流（``_sync_client`` 批处理通道）。
        """
        if not self._cookie():
            return {"ok": False, "status": "needs_login", "points": None,
                    "total": None, "continuous_day": None,
                    "message": "115 未登录，请先扫码登录"}
        client = self._sync_client()
        try:
            result = await asyncio.to_thread(client.checkin)
        except P115Error as exc:
            wrapped = _wrap_error(exc)
            return {"ok": False,
                    "status": "needs_login" if wrapped.kind == "auth" else "failed",
                    "points": None, "total": None, "continuous_day": None,
                    "message": wrapped.message}
        status = str(result.get("status") or "failed")
        return {
            "ok": status in ("ok", "already"),
            "status": status,
            "points": result.get("points_num"),
            "total": result.get("balance"),
            "continuous_day": result.get("continuous_day"),
            "message": str(result.get("message") or ("签到成功" if status == "ok" else "签到失败")),
        }

    # -- 状态 -------------------------------------------------------------
    async def status(self, priority: int = PRIORITY_PLAYBACK) -> AccountStatus:
        if not self._cookie():
            return AccountStatus(ok=False, configured=False, message="115 未登录",
                                 needs_login=True)
        client = self._sync_client(priority)
        try:
            info = await asyncio.to_thread(client.status_dict)
        except P115Error as exc:
            wrapped = _wrap_error(exc)
            return AccountStatus(ok=False, configured=True,
                                 message=f"115 状态异常：{wrapped.message}",
                                 needs_login=wrapped.kind == "auth",
                                 needs_manual=wrapped.kind == "manual")
        return AccountStatus(
            ok=bool(info.get("ok")),
            configured=bool(info.get("configured", True)),
            message=str(info.get("message") or ""),
            needs_login=bool(info.get("needs_login")),
        )
