"""115 网盘客户端（cookie 家族）：二维码登录、列表、秒传与 OSS 分片上传。

传输层可注入以便测试全 mock：``transport(method, url, headers, data=None,
params=None, timeout=30) -> (status, headers, body_bytes)``，``data`` 为 dict
时按表单编码、为 bytes 时原样发送。默认实现走 httpx 同步客户端。

纪律：

- cookie / userkey / STS 密钥永不进日志与异常文本；异常只带 errno 与状态码。
- 所有 115 接口请求全局串行限速（跨实例共享节流状态，默认间隔
  0.3s）并对网络异常 / HTTP 5xx / 401 退避重试（1s、2s、4s，最多
  3 次重试）；HTTP 429 限流用更长退避（2s、5s、10s，最多 3 次）。
- 秒传命中（initupload status 2）不产生任何上传流量；status 1 才走 OSS
  分片，``rapid_only=True`` 时只报告 ``need_upload`` 不上传（dry-run 用）。
"""

from __future__ import annotations

import base64
import email.utils
import hashlib
import hmac
import json
import math
import os
import re
import threading
import time
from typing import Callable
from urllib.parse import quote

import httpx

from ..p115cipher import UA as UA_115DISK
from ..p115cipher import build_initupload_body, decrypt_response
from ..p115hash import hash_file, sha1_range

BROWSER_UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/126.0 Safari/537.36"
)

Transport = Callable[..., tuple[int, dict, bytes]]

_RETRY_BACKOFFS = (1, 2, 4)
_RATE_LIMIT_BACKOFFS = (2, 5, 10)

# 全局串行节流：115 请求跨实例共享同一把锁与上次请求时刻，避免
# 异步适配层每次新建同步客户端时节流状态清零。clock 对象变化
# （测试注入假时钟）时重置 last，避免跨时钟污染。
#
# 双通道优先级：播放通道（直链解析/登录校验等起播路径）插队于
# 批处理通道（扫描/归档/上传）之前；批处理防饿死（等待 ≥2s 或
# 等待期间播放已放行 ≥4 次则升级）；任意 10s 窗口内请求开始数
# ≤ ceil(10/批处理间隔)+4，插队只改顺序不突破总量（风控口径）。
PRIORITY_PLAYBACK = 0
PRIORITY_BATCH = 1
_BATCH_MAX_WAIT = 2.0
_BATCH_MAX_BURST = 4
_WINDOW_SEC = 10.0
_WINDOW_BURST = 4

_GLOBAL_REQUEST_LOCK = threading.Lock()
_GLOBAL_THROTTLE_LOCK = threading.Lock()
_GLOBAL_THROTTLE: dict = {"clock": None, "last": None, "starts": []}
_GLOBAL_PRIORITY_LOCK = threading.Lock()
_GLOBAL_PRIORITY: dict = {
    "playback_waiting": 0,
    "playback_grants": 0,
    "batch_starved": 0,
}


def _priority_acquire(priority: int, clock, sleeper) -> None:
    """占用全局请求槽：播放插队、批处理防饿死（见模块注释）。

    双向轮询（不用阻塞 acquire，避免已阻塞的播放线程抢在老化
    批处理之前）：批处理老化后置位 batch_starved，播放线程见
    标志即让行；批处理未老化时见播放等待即让行。
    """
    if priority == PRIORITY_PLAYBACK:
        with _GLOBAL_PRIORITY_LOCK:
            _GLOBAL_PRIORITY["playback_waiting"] += 1
        try:
            while True:
                with _GLOBAL_PRIORITY_LOCK:
                    starved = _GLOBAL_PRIORITY["batch_starved"]
                if starved == 0 and _GLOBAL_REQUEST_LOCK.acquire(
                        blocking=False):
                    return
                sleeper(0.005)
        finally:
            with _GLOBAL_PRIORITY_LOCK:
                _GLOBAL_PRIORITY["playback_waiting"] -= 1
                _GLOBAL_PRIORITY["playback_grants"] += 1
    wait_start = clock()
    with _GLOBAL_PRIORITY_LOCK:
        grants_at_start = _GLOBAL_PRIORITY["playback_grants"]
    flagged = False
    try:
        while True:
            with _GLOBAL_PRIORITY_LOCK:
                waiting = _GLOBAL_PRIORITY["playback_waiting"]
                grants = _GLOBAL_PRIORITY["playback_grants"]
            starved = (
                clock() - wait_start >= _BATCH_MAX_WAIT
                or grants - grants_at_start >= _BATCH_MAX_BURST
            )
            if starved and not flagged:
                with _GLOBAL_PRIORITY_LOCK:
                    _GLOBAL_PRIORITY["batch_starved"] += 1
                flagged = True
            if waiting == 0 or starved:
                if _GLOBAL_REQUEST_LOCK.acquire(blocking=False):
                    # 取得槽后复查：期间有播放请求到达则让行（防饿死除外）
                    with _GLOBAL_PRIORITY_LOCK:
                        waiting_now = _GLOBAL_PRIORITY["playback_waiting"]
                    if waiting_now > 0 and not starved:
                        _GLOBAL_REQUEST_LOCK.release()
                        sleeper(0.005)
                        continue
                    return
            sleeper(0.001 if flagged else 0.005)
    finally:
        if flagged:
            with _GLOBAL_PRIORITY_LOCK:
                _GLOBAL_PRIORITY["batch_starved"] -= 1


def _priority_release() -> None:
    _GLOBAL_REQUEST_LOCK.release()
_OSS_HOST_SUFFIX = "oss-cn-shenzhen.aliyuncs.com"
_STS_CACHE_SECONDS = 3600
_PART_SIZE_TARGET = 10 * 1024 * 1024
_PART_SIZE_GRANULARITY = 100 * 1024
_MAX_PARTS = 10000


class P115Error(Exception):
    """115 接口失败；``errno`` 为服务端错误码（未知时 None）。

    ``transient`` 表示网络抖动等可稍后重试的瞬时失败（二维码轮询据此
    继续等待而非终止）；``http_status`` 记录非 200 响应的状态码。
    """

    def __init__(
        self,
        message: str = "",
        errno=None,
        transient: bool = False,
        http_status: int | None = None,
    ) -> None:
        super().__init__(message)
        self.message = message
        self.errno = errno
        self.transient = bool(transient)
        self.http_status = http_status


_shared_sync_client: httpx.Client | None = None
_shared_sync_lock = threading.Lock()


def _get_shared_sync_client() -> httpx.Client:
    """模块级共享同步会话（连接池复用；httpx.Client 线程安全，
    超时按请求覆盖，不必逐请求新建/关闭客户端）。"""
    global _shared_sync_client
    with _shared_sync_lock:
        if _shared_sync_client is None or _shared_sync_client.is_closed:
            _shared_sync_client = httpx.Client(follow_redirects=True)
        return _shared_sync_client


def close_shared_sync_client() -> None:
    """关闭共享同步会话（测试清理/进程退出用）。"""
    global _shared_sync_client
    with _shared_sync_lock:
        if _shared_sync_client is not None:
            try:
                _shared_sync_client.close()
            except Exception:
                pass
            _shared_sync_client = None


def httpx_transport(method, url, headers, data=None, params=None, timeout=30):
    """默认传输实现：httpx 同步请求（共享会话复用连接池），返回 ``(status, headers, body)``。"""
    kwargs: dict = {"headers": headers or {}, "params": params, "timeout": timeout}
    if isinstance(data, dict):
        kwargs["data"] = data
    elif data is not None:
        kwargs["content"] = data
    resp = _get_shared_sync_client().request(method, url, **kwargs)
    return resp.status_code, dict(resp.headers), resp.content


def parse_cookie(cookie_str) -> dict:
    """解析 ``UID=...; CID=...`` 形式的 cookie 串为 dict（保序）。"""
    result: dict = {}
    for part in str(cookie_str or "").split(";"):
        part = part.strip()
        if not part or "=" not in part:
            continue
        key, value = part.split("=", 1)
        key = key.strip()
        if key:
            result[key] = value.strip()
    return result


def build_cookie(cookie_dict) -> str:
    """把 cookie dict 拼成请求头串（UID/CID/SEID/KID 在前）。"""
    source = dict(cookie_dict or {})
    ordered = [k for k in ("UID", "CID", "SEID", "KID") if k in source]
    ordered += [k for k in source if k not in ordered]
    parts = []
    for key in ordered:
        value = source.get(key)
        if value is None:
            continue
        parts.append(f"{key}={value}")
    return "; ".join(parts)


def _errno_of(payload) -> int | None:
    if not isinstance(payload, dict):
        return None
    for key in ("errno", "errNo", "error_code"):
        value = payload.get(key)
        if value is None:
            continue
        try:
            return int(value)
        except (TypeError, ValueError):
            continue
    return None


def _msg_of(payload) -> str:
    if not isinstance(payload, dict):
        return ""
    for key in ("msg", "message", "error"):
        value = payload.get(key)
        if value:
            return str(value)
    return ""


def _header(headers, name: str) -> str:
    """大小写不敏感地取响应头。"""
    if not headers:
        return ""
    target = name.lower()
    for key, value in dict(headers).items():
        if str(key).lower() == target:
            return str(value)
    return ""


def _part_size_for(size: int) -> int:
    """OSS 分片大小：默认 10MB，片数超 10000 时放大到 100KB 的倍数。"""
    if size <= 0:
        return _PART_SIZE_TARGET
    if math.ceil(size / _PART_SIZE_TARGET) <= _MAX_PARTS:
        return _PART_SIZE_TARGET
    raw = math.ceil(size / _MAX_PARTS)
    return math.ceil(raw / _PART_SIZE_GRANULARITY) * _PART_SIZE_GRANULARITY


def _oss_subresource_query(subresources) -> str:
    """子资源串：空值只写 key（如 ``uploads``，写 ``uploads=`` 会签名不匹配）。"""
    parts = []
    for key, value in sorted(subresources or []):
        parts.append(key if value == "" else f"{key}={quote(str(value), safe='')}")
    return "&".join(parts)


def _oss_string_to_sign(method, content_type, date, oss_headers, bucket, obj, subresources) -> str:
    """拼 OSS V1 签名的 string-to-sign（子资源按 key 排序）。"""
    canonical_headers = "\n".join(
        f"{key}:{oss_headers[key]}" for key in sorted(oss_headers)
    )
    query = ""
    if subresources:
        query = "?" + _oss_subresource_query(subresources)
    resource = f"/{bucket}/{obj}{query}"
    return f"{method}\n\n{content_type}\n{date}\n{canonical_headers}\n{resource}"


def _oss_authorization(secret: str, access_key_id: str, string_to_sign: str) -> str:
    signature = base64.b64encode(
        hmac.new(secret.encode("utf-8"), string_to_sign.encode("utf-8"), hashlib.sha1).digest()
    ).decode("ascii")
    return f"OSS {access_key_id}:{signature}"


class P115Client:
    """115 cookie 客户端。``cookie`` 形如 ``UID=...; CID=...; SEID=...; KID=...``。"""

    def __init__(
        self,
        cookie: str,
        transport=None,
        min_interval: float = 0.3,
        sleeper=time.sleep,
        clock=time.time,
        playback_min_interval: float = 0.15,
        priority: int = PRIORITY_BATCH,
    ) -> None:
        self.cookie = str(cookie or "")
        self._transport = transport or httpx_transport
        self._min_interval = float(min_interval)
        self._playback_min_interval = float(playback_min_interval)
        self._priority = (PRIORITY_PLAYBACK
                          if int(priority) == PRIORITY_PLAYBACK
                          else PRIORITY_BATCH)
        self._sleeper = sleeper
        self._clock = clock
        self._userkey: str | None = None
        self._sts: dict | None = None
        self._sts_expires_at: float = 0.0

    # -- 基础 -------------------------------------------------------------
    @property
    def userid(self) -> int:
        """cookie 中 UID 的 ``_`` 前部分（int）。"""
        uid = parse_cookie(self.cookie).get("UID", "")
        head = str(uid).split("_", 1)[0]
        try:
            return int(head)
        except ValueError as exc:
            raise P115Error("cookie 缺少有效的 UID") from exc

    def _headers(self, ua: str = BROWSER_UA, extra: dict | None = None) -> dict:
        headers = {"Cookie": self.cookie, "User-Agent": ua}
        if extra:
            headers.update(extra)
        return headers

    def _throttle(self, priority: int = PRIORITY_BATCH) -> None:
        """全局串行节流：跨实例共享上次请求时刻（见模块级状态）。

        间隔按通道取（播放 ``playback_min_interval``、批处理
        ``min_interval``）；任意 10s 窗口开始数封顶为
        ``ceil(10/min_interval)+4``，插队不突破总量。
        """
        interval = (self._playback_min_interval
                    if priority == PRIORITY_PLAYBACK else self._min_interval)
        with _GLOBAL_THROTTLE_LOCK:
            if _GLOBAL_THROTTLE["clock"] is not self._clock:
                _GLOBAL_THROTTLE["clock"] = self._clock
                _GLOBAL_THROTTLE["last"] = None
                _GLOBAL_THROTTLE["starts"] = []
            while True:
                now = self._clock()
                wait = 0.0
                if interval > 0:
                    last = _GLOBAL_THROTTLE["last"]
                    if last is not None:
                        wait = max(wait, interval - (now - last))
                if self._min_interval > 0:
                    cap = math.ceil(_WINDOW_SEC / self._min_interval) \
                        + _WINDOW_BURST
                    starts = [t for t in _GLOBAL_THROTTLE["starts"]
                              if t > now - _WINDOW_SEC]
                    _GLOBAL_THROTTLE["starts"] = starts
                    if len(starts) >= cap:
                        wait = max(wait, starts[0] + _WINDOW_SEC - now)
                if wait <= 1e-9:
                    break
                self._sleeper(wait)
            _GLOBAL_THROTTLE["last"] = self._clock()
            _GLOBAL_THROTTLE["starts"].append(_GLOBAL_THROTTLE["last"])

    def _request(self, method, url, headers=None, data=None, params=None, timeout=30,
                 priority: int | None = None):
        """全局串行 + 限速 + 退避重试的请求；重试耗尽后抛 ``P115Error``。

        HTTP 429（限流）用更长退避（2s、5s、10s）；401/5xx 与网络
        异常用常规退避（1s、2s、4s）；两类均最多重试 3 次。
        ``priority`` 缺省用实例优先级（批处理）；播放路径传
        PRIORITY_PLAYBACK 插队。
        """
        effective_priority = self._priority if priority is None else (
            PRIORITY_PLAYBACK if int(priority) == PRIORITY_PLAYBACK
            else PRIORITY_BATCH)
        last_error: Exception | None = None
        last_status: int | None = None
        rate_limited = False
        for attempt in range(len(_RETRY_BACKOFFS) + 1):
            if attempt:
                backoffs = _RATE_LIMIT_BACKOFFS if rate_limited \
                    else _RETRY_BACKOFFS
                self._sleeper(backoffs[attempt - 1])
            _priority_acquire(effective_priority, self._clock, self._sleeper)
            try:
                self._throttle(effective_priority)
                status, resp_headers, body = self._transport(
                    method, url, headers or {}, data=data,
                    params=params, timeout=timeout,
                )
            except Exception as exc:  # 网络层失败：退避重试
                last_error = exc
                last_status = None
                rate_limited = False
                continue
            finally:
                _priority_release()
            if status == 429:
                last_status = int(status)
                last_error = None
                rate_limited = True
                continue
            if status == 401 or status >= 500:
                last_status = int(status)
                last_error = None
                rate_limited = False
                continue
            return int(status), resp_headers or {}, body or b""
        if last_status is not None:
            raise P115Error(
                f"115 请求失败：HTTP {last_status}（重试耗尽）",
                transient=True, http_status=last_status)
        raise P115Error(f"115 网络请求失败：{last_error}", transient=True)

    def _request_json(self, method, url, headers=None, data=None, params=None, timeout=30,
                      priority: int | None = None) -> dict:
        status, _resp_headers, body = self._request(
            method, url, headers=headers, data=data, params=params, timeout=timeout,
            priority=priority,
        )
        if status != 200:
            raise P115Error(f"115 请求失败：HTTP {status}")
        try:
            payload = json.loads(body.decode("utf-8"))
        except (ValueError, UnicodeDecodeError) as exc:
            raise P115Error("115 响应不是有效 JSON") from exc
        if not isinstance(payload, dict):
            raise P115Error("115 响应 JSON 不是对象")
        return payload

    # -- 登录与目录 ---------------------------------------------------------
    def check_login(self, priority: int = PRIORITY_PLAYBACK) -> dict:
        """检查登录态（``ok=False`` 不抛异常）。

        判定：errno 99 → 登录过期；data 带 user_id/userid → 登录有效
        （wechatmini 槽位 cookie 在 check/sso 返回 state=0 但带 user_id，
        实测 webapi 正常，不能只看 state）；state 真值亦有效；皆无 → 未登录。
        """
        payload = self._request_json(
            "GET",
            "https://passportapi.115.com/app/1.0/web/1.0/check/sso",
            headers=self._headers(),
            priority=priority,
        )
        errno = _errno_of(payload)
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        userid_value = (
            data.get("userid") or data.get("user_id")
            or payload.get("userid") or payload.get("user_id") or ""
        )
        if errno == 99:
            ok = False
        elif userid_value:
            ok = True
        elif payload.get("state"):
            ok = True
        else:
            ok = False
        if not userid_value and ok:
            try:
                userid_value = str(self.userid)
            except P115Error:
                userid_value = ""
        return {
            "ok": ok,
            "userid": str(userid_value or ""),
            "errno": errno,
            "msg": _msg_of(payload),
        }

    # -- 每日签到（枫叶） ---------------------------------------------------
    def _points_headers(self) -> dict:
        return self._headers(extra={
            "Accept": "application/json",
            "Referer": "https://115.com/",
            "Origin": "https://115.com",
        })

    def _points_json(self, method: str, url: str, data: dict | None = None):
        """签到接口请求：返回 (http_status, payload)。非 JSON 时 payload 为 {}。"""
        status, _headers, body = self._request(
            method, url, headers=self._points_headers(), data=data)
        try:
            payload = json.loads(body.decode("utf-8"))
        except (ValueError, UnicodeDecodeError):
            payload = {}
        return status, payload if isinstance(payload, dict) else {}

    def _points_balance(self) -> int | None:
        try:
            status, payload = self._points_json(
                "GET", "https://points.115.com/api/1.0/web/1.0/user/balance")
        except P115Error:
            return None
        if status != 200:
            return None
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        try:
            return int(float(data.get("balance")))
        except (TypeError, ValueError):
            return None

    def checkin(self) -> dict:
        """115 每日签到（枫叶）：先查状态，已签到不重复 POST。

        返回 ``{status, points_num, continuous_day, balance, message}``，
        status ∈ ok / already / needs_login / failed。登录失效与网络
        失败都收敛为结果 dict，不抛异常（网络重试由 ``_request``
        内部退避完成）。接口 2026-12-11 NAS 实测。
        """
        base = {"status": "failed", "points_num": None,
                "continuous_day": None, "balance": None, "message": ""}
        if not self.cookie.strip():
            return {**base, "status": "needs_login",
                    "message": "115 未登录，请先扫码登录"}
        sign_url = "https://proapi.115.com/android/2.0/user/points_sign"

        def _auth_or_failed(status: int, payload: dict, fallback: str) -> dict:
            errno = _errno_of(payload)
            msg = _msg_of(payload)
            if status in (401, 403, 405) or errno in (99, 40101032) or any(
                    h in msg for h in ("登录", "未登录", "失效", "重新登录")):
                return {**base, "status": "needs_login",
                        "message": "115 登录失效，请重新扫码登录"}
            return {**base, "message": (msg or fallback)[:200]}

        try:
            status, payload = self._points_json("GET", sign_url)
        except P115Error as exc:
            return {**base, "message": str(exc)[:200]}
        if status != 200 or not payload.get("state"):
            return _auth_or_failed(status, payload, "115 签到状态查询失败")
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}

        def _int_or_none(value: Any) -> int | None:
            try:
                return int(float(value))
            except (TypeError, ValueError):
                return None

        continuous = _int_or_none(data.get("continuous_day"))
        if _int_or_none(data.get("is_sign_today")):
            message = "今日已签到"
            if continuous:
                message += f"，连续 {continuous} 天"
            return {**base, "status": "already", "continuous_day": continuous,
                    "balance": self._points_balance(), "message": message}
        try:
            uid = self.userid
        except P115Error:
            return {**base, "status": "needs_login",
                    "message": "115 登录失效，请重新扫码登录"}
        token_time = int(self._clock())
        token = hashlib.sha1(
            f"{uid}-Points_Sign@#115-{token_time}".encode("utf-8")).hexdigest()
        try:
            status, payload = self._points_json(
                "POST", sign_url, data={"token": token, "token_time": token_time})
        except P115Error as exc:
            return {**base, "message": str(exc)[:200]}
        if status != 200 or not payload.get("state"):
            msg = _msg_of(payload)
            if "已签到" in msg or "已经签到" in msg:
                return {**base, "status": "already", "continuous_day": continuous,
                        "balance": self._points_balance(), "message": "今日已签到"}
            return _auth_or_failed(status, payload, "115 签到失败")
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        points_num = _int_or_none(data.get("points_num"))
        continuous = _int_or_none(data.get("continuous_day")) or continuous
        message = "签到成功"
        if continuous:
            message += f"，连续 {continuous} 天"
        return {**base, "status": "ok", "points_num": points_num,
                "continuous_day": continuous,
                "balance": self._points_balance(), "message": message}

    def list_dir(self, cid, offset: int = 0, limit: int = 1000) -> dict:
        """列目录一页，返回 ``{"count", "items"}``（字段已归一化）。"""
        payload = self._request_json(
            "GET",
            "https://webapi.115.com/files",
            headers=self._headers(),
            params={
                "aid": 1,
                "cid": str(cid),
                "show_dir": 1,
                "offset": int(offset),
                "limit": int(limit),
                "o": "file_name",
                "asc": 1,
                "cur": 1,
            },
        )
        if not payload.get("state"):
            raise P115Error(_msg_of(payload) or "115 列目录失败", errno=_errno_of(payload))
        try:
            count = int(payload.get("count") or 0)
        except (TypeError, ValueError):
            count = 0
        items = []
        for raw in payload.get("data") or []:
            if not isinstance(raw, dict):
                continue
            fc = raw.get("fc")
            if fc is None:
                is_dir = "fid" not in raw
            else:
                try:
                    is_dir = int(fc) == 0
                except (TypeError, ValueError):
                    is_dir = "fid" not in raw
            fid_value = raw.get("cid") if is_dir else raw.get("fid")
            if fid_value is None:
                fid_value = raw.get("fid") if is_dir else raw.get("cid")
            try:
                size = int(raw.get("s") or 0)
            except (TypeError, ValueError):
                size = 0
            # 修改时间：115 条目时间字段在不同接口下命名不一
            # （te/tu/t/upt），取最大值作版本信号；皆无则 0.0。
            modified = 0.0
            for key in ("te", "tu", "t", "upt"):
                try:
                    modified = max(modified, float(raw.get(key) or 0))
                except (TypeError, ValueError):
                    continue
            items.append(
                {
                    "fid": str(fid_value or ""),
                    "name": str(raw.get("n") or ""),
                    "is_dir": bool(is_dir),
                    "size": size,
                    "pid": str(raw.get("pid") or ""),
                    "pickcode": str(raw.get("pc") or ""),
                    "sha1": str(raw.get("sha1") or "").upper(),
                    "modified": modified,
                }
            )
        return {"count": count, "items": items}

    def list_all(self, cid) -> list[dict]:
        """分页拉全目录（每页 1000）。"""
        items: list[dict] = []
        offset = 0
        while True:
            page = self.list_dir(cid, offset=offset, limit=1000)
            batch = page["items"]
            if not batch:
                break
            items.extend(batch)
            offset += len(batch)
            if len(items) >= page["count"]:
                break
        return items

    def mkdir(self, pid, name) -> str:
        """在 ``pid`` 下建目录，返回新目录 cid。"""
        payload = self._request_json(
            "POST",
            "https://webapi.115.com/files/add",
            headers=self._headers(),
            data={"pid": str(pid), "cname": str(name)},
        )
        if not payload.get("state"):
            raise P115Error(_msg_of(payload) or "115 建目录失败", errno=_errno_of(payload))
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        cid_value = data.get("cid") or payload.get("cid")
        if not cid_value:
            raise P115Error("115 建目录响应缺少 cid", errno=_errno_of(payload))
        return str(cid_value)

    def move_files(self, fids: list, target_cid) -> dict:
        """把文件/目录移动到目标目录（webapi files/move）。

        仅校验 state；落点由调用方列表核实（移动接口返回不带
        逐项结果）。errno 99/911 按登录失效/安全验证分类抛错。
        """
        fid_list = [str(fid) for fid in (fids or []) if str(fid or "")]
        if not fid_list:
            raise ValueError("move_files 的 fids 不能为空")
        form = {"pid": str(target_cid)}
        form.update(
            {f"fid[{index}]": fid for index, fid in enumerate(fid_list)})
        payload = self._request_json(
            "POST",
            "https://webapi.115.com/files/move",
            headers=self._headers(),
            data=form,
        )
        errno = _errno_of(payload)
        if errno == 99:
            raise P115Error("115 登录已失效，请重新扫码登录", errno=99)
        if errno == 911:
            raise P115Error("115 需要安全验证，请在网页完成验证码后重试",
                            errno=911, transient=True)
        if not payload.get("state"):
            raise P115Error(_msg_of(payload) or "115 移动文件失败",
                            errno=errno)
        return payload

    def move_file(self, fid, target_cid) -> dict:
        """单文件移动（move_files 的单元素形态）。"""
        return self.move_files([fid], target_cid)

    def rename_file(self, fid, new_name) -> dict:
        """重命名文件/目录（webapi files/edit，file_name 为新名）。"""
        name = str(new_name or "").strip()
        if not name:
            raise ValueError("rename_file 的 new_name 不能为空")
        payload = self._request_json(
            "POST",
            "https://webapi.115.com/files/edit",
            headers=self._headers(),
            data={"fid": str(fid), "file_name": name},
        )
        errno = _errno_of(payload)
        if errno == 99:
            raise P115Error("115 登录已失效，请重新扫码登录", errno=99)
        if errno == 911:
            raise P115Error("115 需要安全验证，请在网页完成验证码后重试",
                            errno=911, transient=True)
        if not payload.get("state"):
            raise P115Error(_msg_of(payload) or "115 重命名失败",
                            errno=errno)
        return payload

    def download_text(self, pickcode, max_bytes: int = 65536) -> str:
        """按 pickcode 下载小文本文件内容（云内 .strm 取源用）。

        先 files/download 换直链再拉内容；只保留前 max_bytes 字节。
        大文件直链有大小限制，本方法只用于小文本。
        """
        pc = str(pickcode or "").strip()
        if not pc:
            raise P115Error("download_text 缺少 pickcode")
        payload = self._request_json(
            "GET",
            "https://webapi.115.com/files/download",
            headers=self._headers(),
            params={"pickcode": pc},
        )
        errno = _errno_of(payload)
        if errno == 99:
            raise P115Error("115 登录已失效，请重新扫码登录", errno=99)
        if errno == 911:
            raise P115Error("115 需要安全验证，请在网页完成验证码后重试",
                            errno=911, transient=True)
        url = ""
        data = payload.get("data")
        if isinstance(data, dict):
            url = str(data.get("url") or "")
        if not url:
            url = str(payload.get("url") or "")
        if not url:
            raise P115Error(_msg_of(payload) or "115 下载地址获取失败",
                            errno=errno)
        status, _headers, body = self._request(
            "GET", url, headers={"User-Agent": BROWSER_UA})
        if status != 200:
            raise P115Error(f"115 文本下载失败：HTTP {status}",
                            transient=True, http_status=status)
        return body[: int(max_bytes)].decode("utf-8", errors="replace")

    def delete_items(self, fids: list) -> dict:
        """批量删除（进回收站），返回服务端响应 dict。"""
        fid_list = [str(fid) for fid in (fids or [])]
        if not fid_list:
            raise ValueError("delete_items 的 fids 不能为空")
        form = {f"fid[{index}]": fid for index, fid in enumerate(fid_list)}
        return self._request_json(
            "POST",
            "https://webapi.115.com/rb/delete",
            headers=self._headers(),
            data=form,
        )

    def recycle_count(self) -> int:
        """回收站条目数。"""
        payload = self._request_json(
            "GET",
            "https://webapi.115.com/files",
            headers=self._headers(),
            params={"aid": 7, "cid": 0, "offset": 0, "limit": 1},
        )
        if not payload.get("state"):
            raise P115Error(_msg_of(payload) or "115 查回收站失败", errno=_errno_of(payload))
        try:
            return int(payload.get("count") or 0)
        except (TypeError, ValueError):
            return 0

    def recycle_clean(self) -> dict:
        """清空回收站，返回服务端响应 dict。"""
        return self._request_json(
            "POST",
            "https://proapi.115.com/open/rb/del",
            headers=self._headers(),
            data={"password": "000000"},
        )

    # -- 秒传 ---------------------------------------------------------------
    # -- 分享转存 / 离线（Tesee 融入：与秒传共用同一 cookie 会话） -------------
    def _state_ok(self, payload: dict) -> bool:
        return bool(payload.get("state")) and _errno_of(payload) != 99

    def _snap_error(self, payload: dict, receive_code: str = "") -> P115Error:
        errno = _errno_of(payload)
        message = _msg_of(payload)
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        shareinfo = data.get("shareinfo") if isinstance(data.get("shareinfo"), dict) else {}
        if errno == 99:
            return P115Error("115 登录已失效，请重新扫码登录", errno=99)
        if errno == 911:
            return P115Error("115 需要安全验证，请在网页完成验证码后重试", errno=911)
        if shareinfo.get("have_vio_file") or shareinfo.get("forbid_reason"):
            return P115Error("该 115 分享含违规内容，无法转存")
        if any(h in message for h in ("请输入访问码", "访问码不能为空", "需要访问码", "请输入提取码")) or (
            not receive_code and any(h in message for h in ("访问码", "提取码", "密码"))
        ):
            return P115Error("该 115 分享需要访问码")
        if any(h in message for h in ("访问码错误", "提取码错误", "密码错误", "访问码不正确")):
            return P115Error("115 分享访问码错误")
        if any(h in message for h in ("分享不存在", "已失效", "已过期", "失效", "不存在", "已删除")):
            return P115Error("115 分享链接已失效")
        return P115Error(f"115 分享读取失败：{message or errno or '未知错误'}", errno=errno)

    def share_snap(self, share_code: str, receive_code: str = "", cid: str = "") -> dict:
        """读取分享快照，返回 ``{shareinfo, files, count}``（files 为归一 dict 列表）。"""
        payload = self._request_json(
            "GET",
            "https://webapi.115.com/share/snap",
            headers=self._headers(),
            params={"share_code": share_code, "receive_code": receive_code or "",
                    "cid": cid or "", "offset": 0, "limit": 1000},
        )
        if not self._state_ok(payload):
            raise self._snap_error(payload, receive_code)
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        shareinfo = data.get("shareinfo") if isinstance(data.get("shareinfo"), dict) else {}
        if shareinfo.get("have_vio_file") or shareinfo.get("forbid_reason"):
            raise P115Error("该 115 分享含违规内容，无法转存")
        files = []
        for raw in data.get("list") or []:
            if not isinstance(raw, dict):
                continue
            fid = raw.get("fid") or raw.get("cid") or raw.get("id") or ""
            files.append({
                "fid": str(fid),
                "name": str(raw.get("n") or raw.get("name") or ""),
                "is_dir": "fid" not in raw,
                "size": int(raw.get("s") or 0) if str(raw.get("s") or "").isdigit() else 0,
                "sha1": str(raw.get("sha") or raw.get("sha1") or "").upper(),
                "raw": raw,
            })
        try:
            count = int(data.get("count") or len(files))
        except (TypeError, ValueError):
            count = len(files)
        return {"shareinfo": shareinfo, "files": files, "count": count}

    def share_create(self, file_ids) -> dict:
        """创建自己的分享（POST /share/send），返回 ``{share_code, receive_code}``。"""
        if isinstance(file_ids, (int, str)):
            ids = str(file_ids)
        else:
            ids = ",".join(str(i) for i in file_ids)
        payload = self._request_json(
            "POST",
            "https://webapi.115.com/share/send",
            headers=self._headers(),
            data={"file_ids": ids, "ignore_warn": 1, "is_asc": 1, "order": "file_name"},
        )
        if not self._state_ok(payload):
            raise P115Error(_msg_of(payload) or "115 创建分享失败", errno=_errno_of(payload))
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        share_code = str(data.get("share_code") or payload.get("share_code") or "")
        if not share_code:
            raise P115Error("115 创建分享响应缺少 share_code")
        return {
            "share_code": share_code,
            "receive_code": str(data.get("receive_code") or payload.get("receive_code") or ""),
        }

    def share_cancel(self, share_code: str) -> dict:
        """取消自己的分享（POST /share/updateshare action=cancel）。"""
        payload = self._request_json(
            "POST",
            "https://webapi.115.com/share/updateshare",
            headers=self._headers(),
            data={"share_code": share_code, "action": "cancel"},
        )
        if not self._state_ok(payload):
            raise P115Error(_msg_of(payload) or "115 取消分享失败", errno=_errno_of(payload))
        return {"ok": True}

    def ensure_dir_path(self, path: str) -> str:
        """按路径定位或逐级创建目录，返回 cid。"""
        text = str(path or "").strip()
        if not text or text == "0":
            return "0"
        if text.isdigit():
            return text
        current = "0"
        for segment in [s for s in text.split("/") if s]:
            found = ""
            for item in self.list_all(current):
                if item["is_dir"] and item["name"] == segment:
                    found = item["fid"]
                    break
            if not found:
                found = self.mkdir(current, segment)
            current = found
        return current

    def get_dir_id_path(self, path: str) -> str:
        """按路径定位目录 cid（不存在抛错）。"""
        segments = [s for s in str(path or "").split("/") if s]
        if not segments:
            return "0"
        current = "0"
        for segment in segments:
            found = ""
            for item in self.list_all(current):
                if item["is_dir"] and item["name"] == segment:
                    found = item["fid"]
                    break
            if not found:
                raise P115Error(f"115 目录「{segment}」不存在")
            current = found
        return current

    def _verify_landed(self, target_cid: str, expected_names: list[str]) -> list[str]:
        landed: list[str] = []
        for attempt in range(3):
            names = {item["name"] for item in self.list_all(target_cid)}
            landed = [n for n in expected_names if n in names]
            if len(landed) == len(expected_names):
                return landed
            if attempt < 2:
                self._sleeper(0.5)
        return landed

    def transfer_share(self, share_code: str, receive_code: str = "",
                       target_dir: str = "MyHaven") -> dict:
        """分享转存：snap 枚举 -> 幂等核对 -> receive -> 列目录验证。

        返回 ``{ok, status, detail, target_dir, landed_names}``。
        """
        if not self.cookie:
            raise P115Error("115 未登录", errno=99)
        snap = self.share_snap(share_code, receive_code, "")
        root_files = snap["files"]
        if not root_files:
            raise P115Error("115 分享内没有可转存的文件")
        target_text = str(target_dir or "0")
        target_cid = target_text if target_text.isdigit() else self.ensure_dir_path(target_text)
        existing = self.list_all(target_cid)
        existing_keys = {(i["name"], i["sha1"]) for i in existing}
        existing_names = {i["name"] for i in existing}

        def _already(entry: dict) -> bool:
            if entry["sha1"]:
                return (entry["name"], entry["sha1"]) in existing_keys
            return entry["name"] in existing_names

        pending = [e for e in root_files if e["fid"] and not _already(e)]
        expected_names = [e["name"] for e in root_files if e["name"]]
        if not pending:
            return {"ok": True, "status": "exists", "detail": "目标目录已有同名文件，跳过转存",
                    "target_dir": target_text, "landed_names": expected_names}
        try:
            payload = self._request_json(
                "POST",
                "https://webapi.115.com/share/receive",
                headers=self._headers(),
                data={"share_code": share_code, "receive_code": receive_code or "",
                      "file_id": ",".join(e["fid"] for e in pending), "cid": target_cid},
            )
        except P115Error:
            # receive 非幂等：异常时先核对是否已落盘
            landed = self._verify_landed(target_cid, expected_names)
            if landed:
                return {"ok": True, "status": "ok", "detail": "转存成功（异常后核对确认）",
                        "target_dir": target_text, "landed_names": landed}
            raise
        errno = _errno_of(payload)
        if errno == 99:
            raise P115Error("115 登录已失效，请重新扫码登录", errno=99)
        if errno == 911:
            raise P115Error("115 需要安全验证，请在网页完成验证码后重试", errno=911)
        if not self._state_ok(payload):
            raise self._snap_error(payload, receive_code)
        landed = self._verify_landed(target_cid, expected_names)
        if landed and len(landed) == len(expected_names):
            return {"ok": True, "status": "ok", "detail": "转存成功",
                    "target_dir": target_text, "landed_names": landed}
        if landed:
            return {"ok": False, "status": "failed",
                    "detail": f"部分文件已落盘（{len(landed)}/{len(expected_names)}）",
                    "target_dir": target_text, "landed_names": landed}
        raise P115Error("115 转存后未在目标目录确认到文件")

    def _offline_sign_time(self) -> tuple[str, str, str]:
        cached = getattr(self, "_offline_sign", None)
        if cached and self._clock() - float(cached.get("ts") or 0) < 300:
            return str(cached["uid"]), str(cached["sign"]), str(cached["time"])
        payload = self._request_json(
            "GET", "https://115.com/", headers=self._headers(),
            params={"ct": "offline", "ac": "space", "_": int(self._clock() * 1000)},
        )
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        sign = str(payload.get("sign") or data.get("sign") or "")
        time_value = str(payload.get("time") or data.get("time") or "")
        uid = ""
        try:
            uid = str(self.userid)
        except P115Error:
            aq = self._request_json(
                "GET", "https://my.115.com/", headers=self._headers(),
                params={"ct": "ajax", "ac": "get_user_aq"},
            )
            aq_data = aq.get("data") if isinstance(aq.get("data"), dict) else {}
            uid = str(aq_data.get("uid") or aq_data.get("user_id") or aq.get("uid") or "")
        if not sign or not time_value:
            raise P115Error("115 离线签名获取失败，请稍后重试")
        self._offline_sign = {"uid": uid, "sign": sign, "time": time_value, "ts": self._clock()}
        return uid, sign, time_value

    def offline_add(self, url: str, target_dir: str = "") -> dict:
        """添加离线下载任务（magnet/ed2k/http），返回任务信息 dict。"""
        if not self.cookie:
            raise P115Error("115 未登录", errno=99)
        url = str(url or "").strip()
        if not url:
            raise P115Error("离线链接为空")
        dest = str(target_dir or "")
        if dest and not dest.isdigit():
            dest = self.ensure_dir_path(dest)
        uid, sign, time_value = self._offline_sign_time()
        payload = self._request_json(
            "POST", "https://115.com/web/lixian/", headers=self._headers(),
            params={"ct": "lixian", "ac": "add_task_url"},
            data={"url": url, "uid": uid, "sign": sign, "time": time_value,
                  "wp_path_id": dest, "savepath": ""},
        )
        errno = _errno_of(payload)
        message = _msg_of(payload)
        if errno == 99:
            raise P115Error("115 登录已失效，请重新扫码登录", errno=99)
        if errno == 911 or "验证码" in message or "安全验证" in message:
            raise P115Error("115 需要安全验证，请在网页完成验证码后重试", errno=911)
        if errno == 10008:
            raise P115Error("115 离线链接无效", errno=10008)
        if self._state_ok(payload):
            return {"ok": True, "name": str(payload.get("name") or ""), "url": url,
                    "info_hash": str(payload.get("info_hash") or payload.get("hash") or ""),
                    "deduped": False}
        if any(h in message for h in ("已存在", "任务已存在", "重复", "existed", "exist")):
            return {"ok": True, "name": str(payload.get("name") or ""), "url": url,
                    "info_hash": str(payload.get("info_hash") or payload.get("hash") or ""),
                    "deduped": True, "message": "离线任务已存在"}
        if any(h in message for h in ("配额", "次数", "quota", "no times")):
            raise P115Error(f"115 离线配额不足：{message}")
        raise P115Error(f"115 离线添加失败：{message or errno or '未知错误'}", errno=errno)

    def offline_list(self, page: int = 1) -> list[dict]:
        """离线任务列表（归一 dict 列表）。"""
        if not self.cookie:
            raise P115Error("115 未登录", errno=99)
        payload = self._request_json(
            "GET", "https://lixian.115.com/lixian/", headers=self._headers(),
            params={"ct": "lixian", "ac": "task_lists", "page": page},
        )
        if _errno_of(payload) == 99:
            raise P115Error("115 登录已失效，请重新扫码登录", errno=99)
        out: list[dict] = []
        for task in payload.get("tasks") or []:
            if not isinstance(task, dict):
                continue
            try:
                size = int(task.get("size") or 0)
            except (TypeError, ValueError):
                size = 0
            out.append({
                "info_hash": str(task.get("info_hash") or ""),
                "name": str(task.get("name") or ""),
                "size": size,
                "status": task.get("status"),
                "percent": task.get("percentDone"),
                "file_id": str(task.get("file_id") or ""),
                "url": str(task.get("url") or ""),
                "raw": task,
            })
        return out

    def status_dict(self) -> dict:
        """账号状态 dict：``{ok, configured, message, needs_login}``。"""
        if not self.cookie:
            return {"ok": False, "configured": False, "message": "115 未登录", "needs_login": True}
        try:
            info = self.check_login()
        except P115Error as exc:
            return {"ok": False, "configured": True, "message": f"115 状态异常：{exc}",
                    "needs_login": exc.errno == 99}
        if info["ok"]:
            return {"ok": True, "configured": True, "message": "115 已登录", "needs_login": False}
        return {"ok": False, "configured": True, "message": "115 登录已失效，请重新扫码",
                "needs_login": True}

    def get_userkey(self) -> str:
        """取上传 userkey（实例内缓存）。"""
        if self._userkey:
            return self._userkey
        payload = self._request_json(
            "GET",
            "https://proapi.115.com/android/2.0/user/upload_key",
            headers=self._headers(ua=UA_115DISK),
        )
        if payload.get("state") is False:
            raise P115Error(_msg_of(payload) or "115 取 userkey 失败", errno=_errno_of(payload))
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        userkey = data.get("userkey") or payload.get("userkey")
        if not userkey:
            raise P115Error("115 取 userkey 响应缺少 userkey", errno=_errno_of(payload))
        self._userkey = str(userkey)
        return self._userkey

    def rapid_init(self, filename, size, sha1, pid, sign_key="", sign_val="") -> dict:
        """秒传初始化；返回归一化 dict（status 2 命中 / 1 需上传 / 7 挑战）。"""
        userkey = self.get_userkey()
        k_ec, data_b64 = build_initupload_body(
            filename=str(filename),
            fileid=str(sha1),
            filesize=int(size),
            pid=pid,
            userid=self.userid,
            userkey=userkey,
            sign_key=sign_key or "",
            sign_val=sign_val or "",
        )
        url = "https://uplb.115.com/4.0/initupload.php?k_ec=" + quote(k_ec, safe="")
        # 请求体为裸密文字节（与 p115client 一致）；发表单 data=base64 会被
        # 服务端判 402（userid/filesize/target/pickcode invalid，NAS 实测）。
        status, _resp_headers, body = self._request(
            "POST",
            url,
            headers=self._headers(
                ua=UA_115DISK,
                extra={"Content-Type": "application/x-www-form-urlencoded"},
            ),
            data=base64.b64decode(data_b64),
        )
        if status != 200:
            raise P115Error(f"115 秒传初始化失败：HTTP {status}")
        try:
            raw = decrypt_response(body)
        except Exception as exc:
            raise P115Error("115 秒传初始化响应解密失败") from exc
        try:
            status_code = int(raw.get("status") or 0)
        except (TypeError, ValueError):
            status_code = 0
        if not raw.get("state") and status_code not in (1, 2, 7):
            raise P115Error(
                _msg_of(raw) or "115 秒传初始化失败", errno=_errno_of(raw)
            )
        if status_code not in (1, 2, 7):
            raise P115Error(
                _msg_of(raw) or f"115 秒传初始化未知状态：{status_code}",
                errno=_errno_of(raw),
            )
        data = raw.get("data") if isinstance(raw.get("data"), dict) else {}
        callback = data.get("callback") or raw.get("callback")
        return {
            "status": status_code,
            "pickcode": str(raw.get("pickcode") or data.get("pickcode") or ""),
            "bucket": str(data.get("bucket") or raw.get("bucket") or ""),
            "object": str(data.get("object") or raw.get("object") or ""),
            "callback": callback if isinstance(callback, dict) else None,
            "sign_key": str(raw.get("sign_key") or data.get("sign_key") or ""),
            "sign_check": str(raw.get("sign_check") or data.get("sign_check") or ""),
            "raw": raw,
        }

    # -- OSS 分片上传 ---------------------------------------------------------
    def _get_sts(self) -> dict:
        """取 OSS 临时凭证（缓存 1 小时）。"""
        if self._sts and self._clock() < self._sts_expires_at:
            return self._sts
        payload = self._request_json(
            "GET",
            "https://uplb.115.com/3.0/gettoken.php",
            headers=self._headers(ua=UA_115DISK),
        )
        candidates = [payload]
        if isinstance(payload.get("data"), dict):
            candidates.append(payload["data"])
        sts = None
        for candidate in candidates:
            if candidate.get("AccessKeyId") and candidate.get("AccessKeySecret"):
                sts = {
                    "AccessKeyId": str(candidate["AccessKeyId"]),
                    "AccessKeySecret": str(candidate["AccessKeySecret"]),
                    "SecurityToken": str(candidate.get("SecurityToken") or ""),
                    "Expiration": str(candidate.get("Expiration") or ""),
                }
                break
        if sts is None:
            raise P115Error("115 取 OSS 临时凭证失败", errno=_errno_of(payload))
        self._sts = sts
        self._sts_expires_at = self._clock() + _STS_CACHE_SECONDS
        return sts

    def _oss_request(self, method, bucket, obj, subresources, sts, body=None, content_type="", extra_oss_headers=None):
        """发一个 OSS V1 签名请求，返回 ``(status, headers, body)``。"""
        date = email.utils.formatdate(usegmt=True)
        oss_headers = {"x-oss-security-token": sts["SecurityToken"]}
        if extra_oss_headers:
            oss_headers.update(extra_oss_headers)
        string_to_sign = _oss_string_to_sign(
            method, content_type, date, oss_headers, bucket, obj, subresources
        )
        headers = {
            "User-Agent": BROWSER_UA,
            "Date": date,
            "Authorization": _oss_authorization(
                sts["AccessKeySecret"], sts["AccessKeyId"], string_to_sign
            ),
        }
        headers.update(oss_headers)
        if content_type:
            headers["Content-Type"] = content_type
        host = f"{bucket}.{_OSS_HOST_SUFFIX}"
        url = f"http://{host}/" + quote(obj, safe="/")
        if subresources:
            url += "?" + _oss_subresource_query(subresources)
        return self._request(method, url, headers=headers, data=body, timeout=120)

    def oss_upload(self, path, init: dict, progress_cb=None) -> dict:
        """用 ``rapid_init`` 的 status 1 结果做 OSS 分片上传，返回 pickcode。"""
        bucket = str((init or {}).get("bucket") or "")
        obj = str((init or {}).get("object") or "").lstrip("/")
        if not bucket or not obj:
            raise P115Error("OSS 上传缺少 bucket/object")
        callback = (init or {}).get("callback") or {}
        if not isinstance(callback, dict):
            callback = {}
        sts = self._get_sts()
        size = os.path.getsize(path)
        part_size = _part_size_for(size)
        part_count = max(1, math.ceil(size / part_size)) if size else 1

        callback_headers: dict = {}
        if callback.get("callback"):
            callback_headers["x-oss-callback"] = base64.b64encode(
                str(callback["callback"]).encode("utf-8")
            ).decode("ascii")
        if callback.get("callback_var"):
            callback_headers["x-oss-callback-var"] = base64.b64encode(
                str(callback["callback_var"]).encode("utf-8")
            ).decode("ascii")

        if part_count == 1:
            # 单片走简单 PUT（与 p115oss 默认一致）；分片 complete 的回调
            # 校验在 115 侧对小文件会报「校验文件失败」（NAS 实测），简单
            # PUT 的回调校验正常。
            with open(path, "rb") as fh:
                chunk = fh.read()
            status, _headers, body = self._oss_request(
                "PUT",
                bucket,
                obj,
                [],
                sts,
                body=chunk,
                content_type="application/octet-stream",
                extra_oss_headers=callback_headers,
            )
            return self._oss_finish(init, status, body, "OSS 上传失败")

        status, _headers, body = self._oss_request(
            "POST", bucket, obj, [("uploads", "")], sts
        )
        if status != 200:
            raise P115Error(f"OSS 初始化分片失败：HTTP {status}")
        match = re.search(rb"<UploadId>([^<]+)</UploadId>", body or b"")
        if not match:
            raise P115Error("OSS 初始化分片响应缺少 UploadId")
        upload_id = match.group(1).decode("utf-8", "replace").strip()

        parts: list[tuple[int, str]] = []
        done = 0
        with open(path, "rb") as fh:
            for part_number in range(1, part_count + 1):
                chunk = fh.read(part_size)
                if part_number < part_count and not chunk:
                    raise P115Error("OSS 分片读取文件提前结束")
                status, resp_headers, _body = self._oss_request(
                    "PUT",
                    bucket,
                    obj,
                    [("partNumber", str(part_number)), ("uploadId", upload_id)],
                    sts,
                    body=chunk,
                    content_type="application/octet-stream",
                )
                if status != 200:
                    raise P115Error(f"OSS 分片 {part_number} 上传失败：HTTP {status}")
                # ETag 保留服务端返回的原始形式（带引号），与 p115oss 一致。
                etag = _header(resp_headers, "ETag").strip()
                if not etag:
                    raise P115Error(f"OSS 分片 {part_number} 响应缺少 ETag")
                parts.append((part_number, etag))
                done += len(chunk)
                if progress_cb is not None:
                    progress_cb(done, size)

        complete_body = (
            b"<CompleteMultipartUpload>"
            + b"".join(
                f"<Part><PartNumber>{number}</PartNumber><ETag>{etag}</ETag></Part>".encode("utf-8")
                for number, etag in parts
            )
            + b"</CompleteMultipartUpload>"
        )
        status, _headers, body = self._oss_request(
            "POST",
            bucket,
            obj,
            [("uploadId", upload_id)],
            sts,
            body=complete_body,
            content_type="text/xml",
            extra_oss_headers=callback_headers,
        )
        return self._oss_finish(init, status, body, "OSS 完成分片失败")

    def _oss_finish(self, init: dict, status: int, body, label: str) -> dict:
        """校验 OSS 上传的 115 回调结果并返回 pickcode。

        回调 JSON ``state:false``（如校验文件失败 code 10002）必须报错，
        不能当成功——此前只查 HTTP 与 XML Error 会把未落盘误报为已上传。
        """
        if status != 200 or b"<Error>" in (body or b""):
            raise P115Error(f"{label}：HTTP {status}")
        pickcode = str((init or {}).get("pickcode") or "")
        try:
            payload = json.loads((body or b"").decode("utf-8"))
        except (ValueError, UnicodeDecodeError):
            payload = None
        if isinstance(payload, dict):
            if payload.get("state") is False:
                raise P115Error(
                    f"{label}：115 回调校验失败（{_msg_of(payload) or 'state=false'}）"
                )
            data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
            found = (
                payload.get("pickcode") or payload.get("pick_code")
                or data.get("pickcode") or data.get("pick_code")
            )
            if found:
                pickcode = str(found)
        return {"pickcode": pickcode}

    def upload_file(
        self,
        path,
        pid,
        progress_cb=None,
        allow_rapid: bool = True,
        hashed: dict | None = None,
        rapid_only: bool = False,
        filename: str | None = None,
    ) -> dict:
        """上传文件：秒传命中直接返回，否则按需 OSS 上传。

        ``hashed`` 可传预先算好的 :func:`app.p115hash.hash_file` 结果免重算。
        status 7 挑战最多处理 2 轮；``rapid_only=True`` 或
        ``allow_rapid=False`` 时 status 1 返回 ``need_upload``（含 ``init``，
        调用方可稍后自行 ``oss_upload``）而不产生上传流量。
        返回 ``{"mode", "pickcode", "sha1", "preid", "size"}``，
        mode 为 ``rapid`` / ``uploaded`` / ``need_upload``。

        ``filename`` 非空时以该名落盘（同名冲突改名上传用），
        本地文件本身不改名；缺省用本地文件名。
        """
        filename = str(filename or "").strip() or os.path.basename(str(path))
        info = hashed or hash_file(path)
        sha1 = str(info["sha1"]).upper()
        preid = str(info["preid"]).upper()
        size = int(info["size"])
        sign_key = ""
        sign_val = ""
        init: dict | None = None
        for round_index in range(3):
            init = self.rapid_init(
                filename, size, sha1, pid, sign_key=sign_key, sign_val=sign_val
            )
            if init["status"] == 2:
                return {
                    "mode": "rapid",
                    "pickcode": init["pickcode"],
                    "sha1": sha1,
                    "preid": preid,
                    "size": size,
                }
            if init["status"] == 7:
                if round_index >= 2:
                    raise P115Error("115 秒传二次验证次数超限")
                check = str(init.get("sign_check") or "")
                pieces = check.split("-", 1)
                if len(pieces) != 2:
                    raise P115Error("115 秒传二次验证区间格式非法")
                try:
                    start, end = int(pieces[0]), int(pieces[1])
                except ValueError as exc:
                    raise P115Error("115 秒传二次验证区间格式非法") from exc
                sign_val = sha1_range(path, start, end)
                sign_key = str(init.get("sign_key") or "")
                continue
            break
        assert init is not None  # status 1 才会走到这里
        if rapid_only or not allow_rapid:
            return {
                "mode": "need_upload",
                "pickcode": init["pickcode"],
                "sha1": sha1,
                "preid": preid,
                "size": size,
                "init": init,
            }
        result = self.oss_upload(path, init, progress_cb=progress_cb)
        return {
            "mode": "uploaded",
            "pickcode": result.get("pickcode") or init["pickcode"],
            "sha1": sha1,
            "preid": preid,
            "size": size,
        }


# -- 二维码登录 -------------------------------------------------------------
_QR_RETRY_BACKOFFS = (1, 2)
_QR_TRANSPORT_KEYWORDS = (
    "timeout", "timed out", "connect", "ssl", "handshake", "eof",
    "reset", "broken pipe", "network", "dns", "name resolution",
    "temporarily unavailable",
)


def _is_qr_transport_failure(exc: BaseException) -> bool:
    """判断是否为传输层瞬时失败（超时/连接/TLS 握手卡死等）。"""
    if isinstance(exc, (httpx.TransportError, TimeoutError, ConnectionError, OSError)):
        return True
    name = type(exc).__name__.lower()
    message = str(exc).lower()
    return any(key in name or key in message for key in _QR_TRANSPORT_KEYWORDS)


def _qr_json(method, url, transport=None, data=None, params=None,
             timeout=15, sleeper=time.sleep) -> dict:
    """二维码接口请求：传输层失败自动重试（共 3 次，间隔 1s/2s）。

    NAS 出口到 115 WAF 的 TLS 握手会间歇性卡死，重试前关闭共享
    httpx 客户端丢弃坏连接（下次请求自动重建）。HTTP 非 200 与
    业务错误（state=false）不重试，立即抛出。
    """
    caller = transport or httpx_transport
    last_exc: Exception | None = None
    for attempt in range(len(_QR_RETRY_BACKOFFS) + 1):
        if attempt:
            close_shared_sync_client()
            sleeper(_QR_RETRY_BACKOFFS[attempt - 1])
        try:
            status, _headers, body = caller(
                method, url, {"User-Agent": BROWSER_UA},
                data=data, params=params, timeout=timeout,
            )
        except Exception as exc:
            if not _is_qr_transport_failure(exc):
                raise P115Error("115 二维码请求失败") from exc
            last_exc = exc
            continue
        status = int(status)
        if status != 200:
            raise P115Error(
                f"115 二维码请求失败：HTTP {status}",
                transient=status == 429 or status >= 500,
                http_status=status,
            )
        try:
            payload = json.loads((body or b"").decode("utf-8"))
        except (ValueError, UnicodeDecodeError) as exc:
            raise P115Error("115 二维码响应不是有效 JSON") from exc
        if not isinstance(payload, dict):
            raise P115Error("115 二维码响应 JSON 不是对象")
        return payload
    raise P115Error(
        "115 二维码网络连接不稳定，请稍后重试", transient=True
    ) from last_exc


def qr_token(transport=None, sleeper=time.sleep) -> dict:
    """取二维码登录 token，返回 data（``uid``/``sign``/``time``/``qrcode``）。"""
    payload = _qr_json(
        "GET", "https://qrcodeapi.115.com/api/1.0/web/1.0/token/",
        transport=transport, timeout=20, sleeper=sleeper,
    )
    if payload.get("state") is False:
        raise P115Error(_msg_of(payload) or "115 取二维码失败", errno=_errno_of(payload))
    data = payload.get("data")
    if not isinstance(data, dict) or not data.get("uid"):
        raise P115Error("115 取二维码响应缺少 uid", errno=_errno_of(payload))
    return data


def qr_status(uid, time_, sign, transport=None, sleeper=time.sleep) -> dict:
    """查二维码状态，返回 data（含 ``status``：0 等待/1 已扫/2 确认/负数终止）。"""
    payload = _qr_json(
        "GET",
        "https://qrcodeapi.115.com/get/status/",
        transport=transport,
        params={"uid": uid, "time": time_, "sign": sign},
        timeout=10,
        sleeper=sleeper,
    )
    data = payload.get("data")
    if isinstance(data, dict):
        return data
    raise P115Error(_msg_of(payload) or "115 查二维码状态失败", errno=_errno_of(payload))


def qr_login(uid, transport=None, sleeper=time.sleep) -> str:
    """二维码确认后换 cookie，返回 ``UID=...; CID=...; SEID=...; KID=...``。"""
    payload = _qr_json(
        "POST",
        "https://passportapi.115.com/app/1.0/wechatmini/1.0/login/qrcode/",
        transport=transport,
        data={"app": "wechatmini", "account": uid},
        timeout=20,
        sleeper=sleeper,
    )
    if payload.get("state") is False:
        raise P115Error(_msg_of(payload) or "115 二维码登录失败", errno=_errno_of(payload))
    data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
    cookie = data.get("cookie")
    if not isinstance(cookie, dict) or not cookie.get("UID"):
        raise P115Error("115 二维码登录响应缺少 cookie", errno=_errno_of(payload))
    return build_cookie(cookie)
