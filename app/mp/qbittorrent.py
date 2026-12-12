"""qBittorrent WebUI API 客户端（/api/v2）。

登录 cookie 会话、任务列表、添加磁力/种子、暂停/继续/删除。
地址/用户名/密码来自 MP 设置（qb_url/qb_username/qb_password，密码加密
存储）；凭据只进请求体，永不进日志与异常文本。
"""

from __future__ import annotations

from typing import Any

import httpx

from .common import sget, sget_secret

TESEE_CATEGORY = "tesee"


class QBError(Exception):
    """qBittorrent 请求失败（消息不含凭据）。"""


_STATE_LABELS = {
    "downloading": "下载中",
    "stalledDL": "等待下载",
    "queuedDL": "排队下载",
    "metaDL": "获取元数据",
    "forcedDL": "强制下载",
    "uploading": "做种中",
    "stalledUP": "做种（无连接）",
    "queuedUP": "排队做种",
    "forcedUP": "强制做种",
    "pausedDL": "已暂停",
    "pausedUP": "已完成（暂停）",
    "stoppedDL": "已暂停",
    "stoppedUP": "已完成（暂停）",
    "checkingDL": "校验中",
    "checkingUP": "校验中",
    "checkingResumeData": "校验恢复数据",
    "moving": "移动中",
    "error": "错误",
    "missingFiles": "文件缺失",
    "unknown": "未知",
}

COMPLETED_STATES = {"uploading", "stalledUP", "queuedUP", "forcedUP", "pausedUP", "stoppedUP", "checkingUP"}

# 下载页状态分类：全部 qB state 归入五类，未知状态落「出错」不漏任务。
STATE_GROUPS = [
    ("downloading", "正在下载", {"downloading", "stalledDL", "metaDL", "forcedDL"}),
    ("completed", "已完成", {"uploading", "stalledUP", "queuedUP", "forcedUP", "pausedUP", "stoppedUP"}),
    ("paused", "已暂停", {"pausedDL", "stoppedDL"}),
    ("queued", "排队·检查", {"queuedDL", "checkingDL", "checkingUP", "checkingResumeData", "moving"}),
    ("error", "出错", {"error", "missingFiles", "unknown"}),
]
_GROUP_BY_STATE = {state: key for key, _label, states in STATE_GROUPS for state in states}


def state_group(state: str) -> str:
    """qB state → 下载页分类 key；未知/空状态归「出错」，保证不漏任务。"""
    return _GROUP_BY_STATE.get(str(state or ""), "error")


def torrent_group(torrent: dict) -> str:
    return str(torrent.get("group") or state_group(str(torrent.get("state") or "")))


def normalize_torrent(raw: dict) -> dict:
    progress = float(raw.get("progress") or 0.0)
    state = str(raw.get("state") or "")
    return {
        "hash": str(raw.get("hash") or ""),
        "name": str(raw.get("name") or ""),
        "progress": progress,
        "progress_pct": round(progress * 100, 1),
        "dlspeed": int(raw.get("dlspeed") or 0),
        "upspeed": int(raw.get("upspeed") or 0),
        "state": state,
        "state_label": _STATE_LABELS.get(state, state or "未知"),
        "category": str(raw.get("category") or ""),
        "save_path": str(raw.get("save_path") or ""),
        "content_path": str(raw.get("content_path") or ""),
        "size": int(raw.get("size") or 0),
        "eta": int(raw.get("eta") or 0),
        "completed": progress >= 1.0 or state in COMPLETED_STATES,
        "group": state_group(state),
        "is_tesee": str(raw.get("category") or "") == TESEE_CATEGORY,
    }


class QBittorrentClient:
    """qBittorrent WebUI 客户端（异步）。可注入 httpx.AsyncClient。"""

    def __init__(
        self,
        base_url: str,
        username: str = "",
        password: str = "",
        client: httpx.AsyncClient | None = None,
        timeout: float = 15.0,
    ) -> None:
        self.base_url = (base_url or "").strip().rstrip("/")
        self.username = (username or "").strip()
        self._password = password or ""
        self._client = client
        self._own_client: httpx.AsyncClient | None = None
        self._timeout = timeout
        self._logged_in = False

    @classmethod
    def from_settings(cls, settings: Any, client: httpx.AsyncClient | None = None) -> "QBittorrentClient":
        return cls(
            sget(settings, "qb_url", "http://127.0.0.1:9090"),
            username=sget(settings, "qb_username", ""),
            password=sget_secret(settings, "qb_password"),
            client=client,
        )

    @property
    def configured(self) -> bool:
        return bool(self.base_url)

    def _http(self) -> httpx.AsyncClient:
        if self._client is not None:
            return self._client
        if self._own_client is None:
            self._own_client = httpx.AsyncClient(timeout=self._timeout)
        return self._own_client

    async def aclose(self) -> None:
        if self._own_client is not None:
            await self._own_client.aclose()
            self._own_client = None

    async def _raw(self, method: str, path: str, **kwargs: Any) -> httpx.Response:
        if not self.base_url:
            raise QBError("qBittorrent 地址未配置")
        try:
            return await self._http().request(method, f"{self.base_url}{path}", **kwargs)
        except httpx.HTTPError:
            raise QBError("qBittorrent 网络请求失败") from None

    async def login(self) -> None:
        if self._logged_in:
            return
        resp = await self._raw(
            "POST", "/api/v2/auth/login",
            data={"username": self.username, "password": self._password},
        )
        if resp.status_code == 403:
            raise QBError("qBittorrent 登录被拒绝（IP 可能被临时封禁）")
        # qBittorrent 4.x 登录成功返回 200 "Ok."，5.x 返回 204 空体，均视为成功。
        if resp.status_code >= 400 or resp.text.strip() not in ("Ok.", ""):
            raise QBError("qBittorrent 登录失败，请检查用户名/密码")
        self._logged_in = True

    async def _call(self, method: str, path: str, **kwargs: Any) -> httpx.Response:
        await self.login()
        resp = await self._raw(method, path, **kwargs)
        if resp.status_code == 403:
            self._logged_in = False
            await self.login()
            resp = await self._raw(method, path, **kwargs)
        if resp.status_code >= 400:
            raise QBError(f"qBittorrent 接口错误（HTTP {resp.status_code}）")
        return resp

    async def list_torrents(self, category: str | None = None) -> list[dict]:
        params: dict[str, Any] = {}
        if category:
            params["category"] = category
        resp = await self._call("GET", "/api/v2/torrents/info", params=params)
        try:
            data = resp.json()
        except ValueError:
            raise QBError("qBittorrent 返回了非 JSON 响应") from None
        rows = data if isinstance(data, list) else []
        return [normalize_torrent(r) for r in rows if isinstance(r, dict)]

    async def get_torrent(self, torrent_hash: str) -> dict | None:
        for torrent in await self.list_torrents():
            if torrent["hash"] == torrent_hash:
                return torrent
        return None

    @staticmethod
    def _add_ok(resp: Any) -> bool:
        """添加种子成功判定：4.x 返回 Ok./空体，5.x 返回 JSON
        {"added_torrent_ids":[...],"success_count":1,"failure_count":0}
        （2026-12-11 实测：只认 Ok. 会把 5.x 的成功误报失败）。"""
        text = str(getattr(resp, "text", "") or "").strip()
        if text in ("Ok.", ""):
            return True
        try:
            data = resp.json()
        except Exception:
            return False
        if isinstance(data, dict):
            if int(data.get("success_count") or 0) >= 1:
                return True
            if data.get("added_torrent_ids"):
                return True
        return False

    async def add_magnet(
        self, url: str, *, category: str = TESEE_CATEGORY, savepath: str = ""
    ) -> None:
        data: dict[str, Any] = {"urls": url, "category": category}
        if savepath:
            data["savepath"] = savepath
        try:
            resp = await self._call("POST", "/api/v2/torrents/add", data=data)
        except QBError as exc:
            if "HTTP 409" in str(exc):
                return  # 种子已在 qB 中，视为已推送
            raise
        if not self._add_ok(resp):
            raise QBError(f"添加磁力失败：{resp.text.strip()[:120]}")

    async def add_torrent_file(
        self, content: bytes, filename: str, *,
        category: str = TESEE_CATEGORY, savepath: str = "",
    ) -> None:
        data: dict[str, Any] = {"category": category}
        if savepath:
            data["savepath"] = savepath
        try:
            resp = await self._call(
                "POST", "/api/v2/torrents/add",
                data=data,
                files={"torrents": (filename or "upload.torrent", content, "application/x-bittorrent")},
            )
        except QBError as exc:
            if "HTTP 409" in str(exc):
                return  # 种子已在 qB 中，视为已推送
            raise
        if not self._add_ok(resp):
            raise QBError(f"添加种子失败：{resp.text.strip()[:120]}")

    async def _post_renamed(self, new_path: str, old_path: str, torrent_hash: str) -> None:
        """qB 5.x 端点改名（pause→stop、resume→start，旧端点返回 404）：
        优先 5.x 新端点，404 时回退 4.x 旧端点兼容旧版 qB。"""
        try:
            await self._call("POST", new_path, data={"hashes": torrent_hash})
        except QBError as exc:
            if "HTTP 404" not in str(exc):
                raise
            await self._call("POST", old_path, data={"hashes": torrent_hash})

    async def pause(self, torrent_hash: str) -> None:
        await self._post_renamed(
            "/api/v2/torrents/stop", "/api/v2/torrents/pause", torrent_hash)

    async def resume(self, torrent_hash: str) -> None:
        await self._post_renamed(
            "/api/v2/torrents/start", "/api/v2/torrents/resume", torrent_hash)

    async def delete(self, torrent_hash: str, delete_files: bool = False) -> None:
        await self._call(
            "POST", "/api/v2/torrents/delete",
            data={"hashes": torrent_hash, "deleteFiles": "true" if delete_files else "false"},
        )

    async def delete_many(self, hashes: list[str], delete_files: bool = False) -> None:
        if not hashes:
            return
        await self._call(
            "POST", "/api/v2/torrents/delete",
            data={"hashes": "|".join(hashes), "deleteFiles": "true" if delete_files else "false"},
        )

    async def version(self) -> str:
        resp = await self._call("GET", "/api/v2/app/version")
        return resp.text.strip()
