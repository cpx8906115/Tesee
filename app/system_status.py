"""仪表盘系统情况：宿主机负载/内存/存储、容器、提取进度、隧道与 Tesee 自身状态。

所有数据源均可降级：文件、Docker socket 或指标端点不可用时，对应面板
显示「不可用」，不影响页面与接口返回。
"""

from __future__ import annotations

import asyncio
import copy
import json
import logging
import os
import re
import threading
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable

import httpx
from fastapi import APIRouter, Request

from .playback.runtime import today_play_stats
from .status import etag_json_response

logger = logging.getLogger("mymedia.system_status")

router = APIRouter()

from app import __version__ as APP_VERSION
CPU_LIMIT_CONSTRAINT_PCT = 29.0
DEFAULT_PROC_ROOT = "/proc"
DEFAULT_HOSTVOL1 = "/hostvol1"
DEFAULT_DOCKER_SOCKET = "/var/run/docker.sock"
LEVEL_ORDER = {"ok": 0, "running": 1, "warn": 2, "error": 3}
# 已知停止容器：有意停用保留回滚的旧服务，停止不算异常。
# 名单由 settings `system_known_stopped_containers`（逗号分隔）配置，默认空。
KNOWN_STOPPED_CONTAINERS: set[str] = set()


def _known_stopped_from_settings(settings: Any) -> set[str]:
    try:
        raw = str(settings.get("system_known_stopped_containers") or "")
    except Exception:
        return set()
    return {part.strip() for part in raw.split(",") if part.strip()}
_PROCESS_STARTED_MONOTONIC = time.monotonic()
_PROCESS_STARTED_AT = datetime.now(timezone.utc)

# ---------------------------------------------------------------------------
# 进程内 TTL 缓存（性能：系统状态聚合含 /proc 读取、statvfs、Docker
# inspect（逐容器请求）与指标抓取，仪表盘首屏与 30 秒轮询都会触发）。
# - 整体结果缓存 15 秒（system_status_from_request 层）；
# - Docker inspect 结果单独缓存 30 秒（fetch_containers_status 内），
#   容器 CPU 限额等低频变化数据无需每次重查。
# 并发请求经 asyncio.Lock 防击穿。测试可注入时钟或清缓存。
# ---------------------------------------------------------------------------

SYSTEM_STATUS_CACHE_TTL = 15.0
DOCKER_CACHE_TTL = 30.0
STATS_CACHE_TTL = 15.0

_system_clock: Callable[[], float] = time.monotonic
_system_store: dict[Any, tuple[float, dict[str, Any]]] = {}
_system_stale_store: dict[Any, dict[str, Any]] = {}
_system_refreshing: set[Any] = set()
_docker_store: dict[Any, tuple[float, dict[str, Any]]] = {}
_stats_store: dict[Any, tuple[float, dict[str, Any]]] = {}
_store_lock = threading.Lock()
# 按事件循环分开存放防击穿锁，避免跨 loop 复用已绑定的 Lock。
_system_async_locks: dict[int, asyncio.Lock] = {}
_docker_async_locks: dict[int, asyncio.Lock] = {}


def set_system_status_clock(clock: Callable[[], float] | None) -> None:
    """注入缓存时钟（测试用）；传 None 恢复 time.monotonic。"""
    global _system_clock
    _system_clock = clock or time.monotonic


def clear_system_status_cache() -> None:
    with _store_lock:
        _system_store.clear()
        _system_stale_store.clear()
        _docker_store.clear()
        _stats_store.clear()
    _system_refreshing.clear()


def _cache_get(store: dict[Any, tuple[float, dict[str, Any]]],
               key: Any) -> dict[str, Any] | None:
    now = _system_clock()
    with _store_lock:
        entry = store.get(key)
        if entry is None:
            return None
        expires_at, payload = entry
        if now >= expires_at:
            store.pop(key, None)
            return None
        return copy.deepcopy(payload)


def _cache_put(store: dict[Any, tuple[float, dict[str, Any]]],
               key: Any, payload: dict[str, Any], ttl: float) -> None:
    with _store_lock:
        if len(store) >= 128:  # 防多 app 场景下条目无限累积
            now = _system_clock()
            for stale in [k for k, (exp, _p) in store.items() if now >= exp]:
                store.pop(stale, None)
            if len(store) >= 128:
                store.clear()
        store[key] = (_system_clock() + ttl, copy.deepcopy(payload))


def _loop_lock(locks: dict[int, asyncio.Lock]) -> asyncio.Lock:
    loop_id = id(asyncio.get_running_loop())
    lock = locks.get(loop_id)
    if lock is None:
        lock = asyncio.Lock()
        locks[loop_id] = lock
    return lock


def _get_system_async_lock() -> asyncio.Lock:
    return _loop_lock(_system_async_locks)


def _get_docker_async_lock() -> asyncio.Lock:
    return _loop_lock(_docker_async_locks)


def _worst_level(levels: list[str]) -> str:
    worst = "ok"
    for level in levels:
        if LEVEL_ORDER.get(level, 0) > LEVEL_ORDER.get(worst, 0):
            worst = level
    return worst


def _pct_level(pct: float | None, *, warn: float = 80.0, error: float = 95.0) -> str:
    if pct is None:
        return "warn"
    if pct >= error:
        return "error"
    if pct >= warn:
        return "warn"
    return "ok"


def format_bytes(value: int | float | None) -> str:
    if value is None:
        return "—"
    amount = float(value)
    units = ("B", "KB", "MB", "GB", "TB", "PB")
    unit = units[0]
    for unit in units:
        if amount < 1024 or unit == units[-1]:
            break
        amount /= 1024
    if unit == "B":
        return f"{int(amount)} B"
    return f"{amount:.1f} {unit}"


def format_duration(seconds: float | int | None) -> str:
    if seconds is None:
        return "—"
    total = max(0, int(float(seconds)))
    days, rem = divmod(total, 86400)
    hours, rem = divmod(rem, 3600)
    minutes, secs = divmod(rem, 60)
    parts: list[str] = []
    if days:
        parts.append(f"{days} 天")
    if hours:
        parts.append(f"{hours} 小时")
    if minutes:
        parts.append(f"{minutes} 分钟")
    if not parts:
        parts.append(f"{secs} 秒")
    return " ".join(parts[:3])


def _read_text(path: Path) -> str:
    return path.read_text(encoding="utf-8", errors="ignore")


def parse_loadavg(text: str) -> tuple[float, float, float]:
    parts = str(text or "").split()
    values = []
    for part in parts[:3]:
        try:
            values.append(float(part))
        except ValueError:
            values.append(0.0)
    while len(values) < 3:
        values.append(0.0)
    return values[0], values[1], values[2]


def parse_meminfo(text: str) -> dict[str, int]:
    out: dict[str, int] = {}
    for line in str(text or "").splitlines():
        match = re.match(r"^([A-Za-z0-9_()]+):\s+(\d+)", line)
        if match:
            out[match.group(1)] = int(match.group(2)) * 1024
    return out


def _cpu_cores(cpu_count: int | None = None) -> int:
    if cpu_count:
        return max(1, int(cpu_count))
    try:
        return max(1, len(os.sched_getaffinity(0)))
    except Exception:
        return max(1, int(os.cpu_count() or 6))


def build_host_status(
    proc_root: str | Path = DEFAULT_PROC_ROOT,
    *,
    cpu_count: int | None = None,
) -> dict[str, Any]:
    root = Path(proc_root)
    cores = _cpu_cores(cpu_count)
    try:
        load1, load5, load15 = parse_loadavg(_read_text(root / "loadavg"))
        mem = parse_meminfo(_read_text(root / "meminfo"))
        uptime_text = _read_text(root / "uptime").split()
        uptime_sec = float(uptime_text[0]) if uptime_text else None
    except Exception:
        return {
            "available": False,
            "level": "warn",
            "cores": cores,
            "load": {"available": False},
            "memory": {"available": False},
            "uptime_seconds": None,
            "uptime_display": "不可用",
        }
    load_pct = load1 / cores * 100 if cores else None
    total = int(mem.get("MemTotal") or 0)
    available_mem = int(mem.get("MemAvailable") or mem.get("MemFree") or 0)
    used = max(0, total - available_mem) if total else 0
    mem_pct = used / total * 100 if total else None
    load_level = _pct_level(load_pct, warn=80, error=100)
    mem_level = _pct_level(mem_pct, warn=85, error=95)
    return {
        "available": True,
        "level": _worst_level([load_level, mem_level]),
        "cores": cores,
        "load": {
            "available": True,
            "load1": round(load1, 2),
            "load5": round(load5, 2),
            "load15": round(load15, 2),
            "pct1": round(load_pct, 1) if load_pct is not None else None,
            "pct5": round(load5 / cores * 100, 1) if cores else None,
            "pct15": round(load15 / cores * 100, 1) if cores else None,
            "pct1_display": f"{load_pct:.1f}%" if load_pct is not None else "—",
            "level": load_level,
        },
        "memory": {
            "available": bool(total),
            "total_bytes": total,
            "used_bytes": used,
            "free_bytes": available_mem,
            "total_display": format_bytes(total),
            "used_display": format_bytes(used),
            "free_display": format_bytes(available_mem),
            "pct": round(mem_pct, 1) if mem_pct is not None else None,
            "pct_display": f"{mem_pct:.1f}%" if mem_pct is not None else "—",
            "level": mem_level,
        },
        "uptime_seconds": int(uptime_sec) if uptime_sec is not None else None,
        "uptime_display": format_duration(uptime_sec),
    }


def _storage_one(path: str | Path, *, statvfs_func: Any = os.statvfs) -> dict[str, Any]:
    try:
        stat = statvfs_func(str(path))
        total = int(stat.f_blocks * stat.f_frsize)
        free = int(stat.f_bavail * stat.f_frsize)
        used = max(0, total - free)
        pct = used / total * 100 if total else None
        return {
            "available": True,
            "path": str(path),
            "total_bytes": total,
            "used_bytes": used,
            "free_bytes": free,
            "total_display": format_bytes(total),
            "used_display": format_bytes(used),
            "free_display": format_bytes(free),
            "pct": round(pct, 1) if pct is not None else None,
            "pct_display": f"{pct:.1f}%" if pct is not None else "—",
            "level": _pct_level(pct, warn=80, error=95),
        }
    except Exception:
        return {
            "available": False,
            "path": str(path),
            "total_bytes": None,
            "used_bytes": None,
            "free_bytes": None,
            "total_display": "—",
            "used_display": "—",
            "free_display": "—",
            "pct": None,
            "pct_display": "不可用",
            "level": "warn",
        }


def build_storage_status(
    hostvol1: str | Path = DEFAULT_HOSTVOL1,
    *,
    system_path: str | Path = "/hostroot",
    statvfs_func: Any = os.statvfs,
) -> dict[str, Any]:
    vol1 = _storage_one(hostvol1, statvfs_func=statvfs_func)
    # 宿主机系统盘须经 /hostroot 只读挂载读取；未挂载时标记不可用，
    # 避免把容器 overlay（实为 /vol1）误报为系统盘。
    if Path(system_path).exists() or statvfs_func is not os.statvfs:
        system = _storage_one(system_path, statvfs_func=statvfs_func)
    else:
        system = {"available": False, "path": str(system_path), "level": "warn"}
    return {
        "available": bool(vol1["available"] or system["available"]),
        "level": _worst_level([vol1["level"], system["level"]]),
        "vol1": vol1,
        "system": system,
    }


def _extract_task_view(raw: Any) -> dict[str, Any]:
    data = raw if isinstance(raw, dict) else {}
    pct = data.get("pct")
    if pct is None:
        pct = data.get("percent") or data.get("percentage") or data.get("progress")
    try:
        pct_value = float(pct) if pct not in (None, "") else None
    except (TypeError, ValueError):
        pct_value = None
    eta = str(data.get("eta") or data.get("eta_at") or data.get("finish_at") or "")
    rate = data.get("rate")
    if rate is None:
        rate = data.get("rate_pct_per_hour") or data.get("rate_per_hour")
    return {
        "pct": round(pct_value, 2) if pct_value is not None else None,
        "pct_display": f"{pct_value:.1f}%" if pct_value is not None else "—",
        "eta": eta,
        "eta_display": eta or "—",
        "rate": rate,
        "rate_display": f"{float(rate):.3f}%/小时" if isinstance(rate, (int, float)) else str(rate or "—"),
        "completed": bool(data.get("completed") or data.get("complete")),
        "status": str(data.get("status") or data.get("state") or ""),
    }


def build_extraction_status(hostvol1: str | Path = DEFAULT_HOSTVOL1) -> dict[str, Any]:
    path = Path(hostvol1) / "1000" / "docker" / "strm-guard" / "progress.json"
    try:
        data = json.loads(_read_text(path))
        if not isinstance(data, dict):
            raise ValueError("progress.json 不是对象")
    except Exception:
        return {
            "available": False,
            "level": "warn",
            "path": str(path),
            "guard_mode": "",
            "guard_mode_display": "不可用",
            "complete": False,
            "mediainfo": _extract_task_view({}),
            "fingerprint": _extract_task_view({}),
        }
    media_raw = data.get("mediainfo") or data.get("media_info") or {
        "pct": data.get("mediainfo_pct"), "eta": data.get("mediainfo_eta"),
        "rate": data.get("mediainfo_rate"),
    }
    finger_raw = data.get("fingerprint") or data.get("intro_fingerprint") or {
        "pct": data.get("fingerprint_pct"), "eta": data.get("fingerprint_eta"),
        "rate": data.get("fingerprint_rate"),
    }
    complete = bool(data.get("complete") or data.get("completed"))
    guard_mode = str(data.get("guard_mode") or data.get("mode") or "")
    level = "ok" if complete else ("warn" if guard_mode in ("paused", "throttled") else "running")
    return {
        "available": True,
        "level": level,
        "path": str(path),
        "guard_mode": guard_mode,
        "guard_mode_display": guard_mode or "normal",
        "complete": complete,
        "mediainfo": _extract_task_view(media_raw),
        "fingerprint": _extract_task_view(finger_raw),
        "updated_at": str(data.get("updated_at") or data.get("sampled_at") or ""),
    }


def _container_view(summary: dict[str, Any], inspect: dict[str, Any] | None, cores: int,
                    known_stopped: set[str] | None = None) -> dict[str, Any]:
    inspect = inspect or {}
    names = summary.get("Names") or []
    raw_name = str((names[0] if names else "") or inspect.get("Name") or summary.get("Id") or "")
    name = raw_name.lstrip("/") or "未命名容器"
    state_obj = inspect.get("State") if isinstance(inspect.get("State"), dict) else {}
    state = str(state_obj.get("Status") or summary.get("State") or "").lower()
    health_obj = state_obj.get("Health") if isinstance(state_obj.get("Health"), dict) else {}
    health = str(health_obj.get("Status") or "").lower()
    host_config = inspect.get("HostConfig") if isinstance(inspect.get("HostConfig"), dict) else {}
    nano = int(host_config.get("NanoCpus") or 0)
    cpu_cores = nano / 1_000_000_000 if nano else None
    if state in ("exited", "dead") and name in (known_stopped or KNOWN_STOPPED_CONTAINERS):
        # 已知停止优先于残留的 unhealthy 健康状态（带 healthcheck 的容器停后健康状态可能停留在 unhealthy）
        status_label = state
        level = "ok"
    elif health == "unhealthy":
        status_label = "unhealthy"
        level = "error"
    elif state == "running":
        status_label = "running"
        level = "ok" if health in ("", "healthy") else "warn"
    elif state in ("exited", "dead"):
        status_label = state
        # 已知停止（有意停用保留回滚的旧服务）不算异常
        level = "ok" if name in (known_stopped or KNOWN_STOPPED_CONTAINERS) else "error"
    elif state:
        status_label = state
        level = "warn"
    else:
        status_label = "未知"
        level = "warn"
    return {
        "id": str(summary.get("Id") or inspect.get("Id") or ""),
        "name": name,
        "state": state,
        "health": health,
        "status_label": status_label,
        "level": level,
        "cpu_limit_cores": round(cpu_cores, 3) if cpu_cores is not None else None,
        "cpu_limit_display": f"{cpu_cores:.2f} 核" if cpu_cores is not None else "未限制",
        "cpu_limit_pct": round(cpu_cores / cores * 100, 2) if cpu_cores is not None and cores else None,
        # 实时资源（stats 合并时填充；无 stats 时 stats_available=False，UI 隐藏）
        "stats_available": False,
        "cpu_pct": None,
        "cpu_pct_display": "—",
        "mem_used_bytes": None,
        "mem_limit_bytes": None,
        "mem_used_display": "—",
        "mem_limit_display": "—",
        "mem_pct": None,
        "mem_pct_display": "—",
        "mem_alert": False,
    }


async def fetch_containers_status(
    *,
    socket_path: str | Path = DEFAULT_DOCKER_SOCKET,
    client: httpx.AsyncClient | None = None,
    cores: int = 6,
    timeout: float = 10.0,
    known_stopped: set[str] | None = None,
) -> dict[str, Any]:
    """Docker 容器状态（30 秒 TTL 缓存：inspect 逐容器请求较贵）。

    缓存键含 client 对象本身（强引用防 id 复用）：生产路径
    client=None（自建连接）键稳定；测试注入不同 client 时互不串扰。
    """
    key = (str(socket_path), client, int(cores), frozenset(known_stopped or ()) )
    payload = _cache_get(_docker_store, key)
    if payload is not None:
        return payload
    async with _get_docker_async_lock():
        payload = _cache_get(_docker_store, key)
        if payload is None:
            payload = await _fetch_containers_status_uncached(
                socket_path=socket_path, client=client, cores=cores,
                timeout=timeout, known_stopped=known_stopped)
            # 不可用结果不缓存，socket 恢复后可立即重查
            if payload.get("available"):
                _cache_put(_docker_store, key, payload, DOCKER_CACHE_TTL)
    return payload


async def _fetch_containers_status_uncached(
    *,
    socket_path: str | Path = DEFAULT_DOCKER_SOCKET,
    client: httpx.AsyncClient | None = None,
    cores: int = 6,
    timeout: float = 10.0,
    known_stopped: set[str] | None = None,
) -> dict[str, Any]:
    try:
        if client is None:
            client = _docker_client_for(socket_path, timeout)
        resp = await asyncio.wait_for(client.get("/containers/json", params={"all": "1"}), timeout=timeout)
        resp.raise_for_status()
        summaries = resp.json()
        if not isinstance(summaries, list):
            raise ValueError("Docker 容器列表格式异常")

        async def inspect_one(summary: dict[str, Any]) -> dict[str, Any]:
            cid = str(summary.get("Id") or "")
            if not cid:
                return {}
            try:
                item_resp = await asyncio.wait_for(
                    client.get(f"/containers/{cid}/json"), timeout=timeout
                )
                item_resp.raise_for_status()
                data = item_resp.json()
                return data if isinstance(data, dict) else {}
            except Exception:
                return {}

        inspected = await asyncio.wait_for(
            asyncio.gather(*(inspect_one(item) for item in summaries if isinstance(item, dict))),
            timeout=timeout + 2,
        )
        valid_summaries = [item for item in summaries if isinstance(item, dict)]
        items = [
            _container_view(summary, inspect, cores, known_stopped)
            for summary, inspect in zip(valid_summaries, inspected)
        ]
        items.sort(key=lambda item: item["name"].lower())
        total_cores = sum(
            float(item["cpu_limit_cores"] or 0)
            for item in items if item["state"] == "running")
        total_pct = total_cores / cores * 100 if cores else None
        levels = [item["level"] for item in items]
        if total_pct is not None and total_pct > CPU_LIMIT_CONSTRAINT_PCT:
            levels.append("warn")
        return {
            "available": True,
            "level": _worst_level(levels) if levels else "ok",
            "items": items,
            "total_count": len(items),
            "running_count": sum(1 for item in items if item["state"] == "running"),
            "abnormal_count": sum(1 for item in items if item["level"] in ("warn", "error")),
            "cpu_limit_total_cores": round(total_cores, 3),
            "cpu_limit_total_display": f"{total_cores:.2f} 核",
            "cpu_limit_pct": round(total_pct, 1) if total_pct is not None else None,
            "cpu_limit_pct_display": f"{total_pct:.1f}%" if total_pct is not None else "—",
            "cpu_limit_constraint_pct": CPU_LIMIT_CONSTRAINT_PCT,
            "cpu_limit_constraint_display": "29%",
        }
    except Exception:
        return {
            "available": False,
            "level": "warn",
            "items": [],
            "total_count": 0,
            "running_count": 0,
            "abnormal_count": 0,
            "cpu_limit_total_cores": None,
            "cpu_limit_total_display": "不可用",
            "cpu_limit_pct": None,
            "cpu_limit_pct_display": "不可用",
            "cpu_limit_constraint_pct": CPU_LIMIT_CONSTRAINT_PCT,
            "cpu_limit_constraint_display": "29%",
        }
    finally:
        # 共享客户端不在此关闭（连接池跨请求复用）；注入的 client 归调用方所有。
        pass


def _docker_client_for(socket_path: str | Path, timeout: float) -> httpx.AsyncClient:
    """Docker UDS 共享客户端（按 socket 路径分开，连接池跨请求复用）。"""
    if not Path(socket_path).exists():
        raise FileNotFoundError("docker.sock 不存在")
    from .http_pool import get_shared_client

    transport = httpx.AsyncHTTPTransport(uds=str(socket_path))
    return get_shared_client(
        f"docker-uds:{socket_path}",
        transport=transport, base_url="http://docker", timeout=timeout,
        trust_env=False,
    )


def parse_docker_stats(payload: Any) -> dict[str, Any] | None:
    """解析 Docker stats（stream=false 单帧）→ CPU%/内存占用。

    CPU% = (cpu_delta / system_delta) * online_cpus * 100（Docker CLI 口径）；
    内存已用 = usage - cache（cgroup v1 stats.cache / v2 inactive_file）。
    字段缺失或增量为 0 时对应值为 None/0，不抛异常。
    """
    if not isinstance(payload, dict):
        return None
    cpu_stats = payload.get("cpu_stats") if isinstance(payload.get("cpu_stats"), dict) else {}
    precpu = payload.get("precpu_stats") if isinstance(payload.get("precpu_stats"), dict) else {}
    mem_stats = payload.get("memory_stats") if isinstance(payload.get("memory_stats"), dict) else {}
    if not cpu_stats and not mem_stats:
        return None

    def _num(value: Any) -> float:
        try:
            return float(value or 0)
        except (TypeError, ValueError):
            return 0.0

    cpu_pct: float | None = None
    cpu_usage = cpu_stats.get("cpu_usage") if isinstance(cpu_stats.get("cpu_usage"), dict) else {}
    pre_usage = precpu.get("cpu_usage") if isinstance(precpu.get("cpu_usage"), dict) else {}
    cpu_delta = _num(cpu_usage.get("total_usage")) - _num(pre_usage.get("total_usage"))
    system_delta = _num(cpu_stats.get("system_cpu_usage")) - _num(precpu.get("system_cpu_usage"))
    online = cpu_stats.get("online_cpus")
    if not online:
        percpu = cpu_usage.get("percpu_usage")
        online = len(percpu) if isinstance(percpu, list) and percpu else 1
    if cpu_delta > 0 and system_delta > 0:
        cpu_pct = cpu_delta / system_delta * float(online) * 100.0
    elif cpu_stats:
        cpu_pct = 0.0

    mem_used: int | None = None
    mem_limit: int | None = None
    mem_pct: float | None = None
    if mem_stats:
        usage = _num(mem_stats.get("usage"))
        stats_detail = mem_stats.get("stats") if isinstance(mem_stats.get("stats"), dict) else {}
        cache = _num(stats_detail.get("cache") or stats_detail.get("inactive_file"))
        mem_used = int(max(0.0, usage - cache))
        limit_value = _num(mem_stats.get("limit"))
        mem_limit = int(limit_value) if limit_value > 0 else None
        if mem_limit:
            mem_pct = mem_used / mem_limit * 100.0
    return {
        "cpu_pct": round(cpu_pct, 1) if cpu_pct is not None else None,
        "mem_used_bytes": mem_used,
        "mem_limit_bytes": mem_limit,
        "mem_pct": round(mem_pct, 1) if mem_pct is not None else None,
    }


async def fetch_container_stats(
    container_ids: list[str],
    *,
    socket_path: str | Path = DEFAULT_DOCKER_SOCKET,
    client: httpx.AsyncClient | None = None,
    timeout: float = 10.0,
) -> dict[str, dict[str, Any]]:
    """逐容器取 stats（15 秒缓存）。无 docker.sock/请求失败时返回 {}（降级隐藏）。"""
    ids = [str(cid) for cid in container_ids if cid]
    if not ids:
        return {}
    key = (str(socket_path), client, tuple(sorted(ids)))
    cached = _cache_get(_stats_store, key)
    if cached is not None:
        return cached
    try:
        if client is None:
            client = _docker_client_for(socket_path, timeout)

        async def stats_one(cid: str) -> tuple[str, dict[str, Any] | None]:
            try:
                resp = await asyncio.wait_for(
                    client.get(f"/containers/{cid}/stats", params={"stream": "false"}),
                    timeout=timeout)
                resp.raise_for_status()
                return cid, parse_docker_stats(resp.json())
            except Exception:
                return cid, None

        results = await asyncio.wait_for(
            asyncio.gather(*(stats_one(cid) for cid in ids)), timeout=timeout + 2)
        stats_map = {cid: stats for cid, stats in results if stats is not None}
    except Exception:
        return {}
    _cache_put(_stats_store, key, stats_map, STATS_CACHE_TTL)
    return stats_map


def _merge_container_stats(containers: dict[str, Any],
                           stats_map: dict[str, dict[str, Any]]) -> dict[str, Any]:
    """把 stats 合并进容器分区：内存 >90% 标异常（level 至少 warn + mem_alert）。"""
    if not containers.get("available"):
        return containers
    for item in containers.get("items") or []:
        stats = stats_map.get(str(item.get("id") or ""))
        if not stats:
            continue
        item["stats_available"] = True
        item["cpu_pct"] = stats.get("cpu_pct")
        item["cpu_pct_display"] = (
            f"{stats['cpu_pct']:.1f}%" if stats.get("cpu_pct") is not None else "—")
        item["mem_used_bytes"] = stats.get("mem_used_bytes")
        item["mem_limit_bytes"] = stats.get("mem_limit_bytes")
        item["mem_used_display"] = format_bytes(stats.get("mem_used_bytes"))
        item["mem_limit_display"] = format_bytes(stats.get("mem_limit_bytes"))
        item["mem_pct"] = stats.get("mem_pct")
        item["mem_pct_display"] = (
            f"{stats['mem_pct']:.1f}%" if stats.get("mem_pct") is not None else "—")
        if stats.get("mem_pct") is not None and float(stats["mem_pct"]) > 90.0:
            item["mem_alert"] = True
            if LEVEL_ORDER.get(str(item.get("level") or "ok"), 0) < LEVEL_ORDER["warn"]:
                item["level"] = "warn"
    containers["abnormal_count"] = sum(
        1 for item in containers.get("items") or []
        if item.get("level") in ("warn", "error"))
    levels = [str(item.get("level") or "ok") for item in containers.get("items") or []]
    total_pct = containers.get("cpu_limit_pct")
    if total_pct is not None and float(total_pct) > CPU_LIMIT_CONSTRAINT_PCT:
        levels.append("warn")
    containers["level"] = _worst_level(levels) if levels else "ok"
    containers["stats_available"] = bool(stats_map)
    return containers


def build_app_status(
    db: Any,
    settings: Any = None,
    *,
    started_monotonic: float | None = None,
    started_at: datetime | None = None,
    tesee_runtime: Any = None,
    watcher_enabled: bool = False,
    proxies_enabled: bool = True,
) -> dict[str, Any]:
    started_mono = _PROCESS_STARTED_MONOTONIC if started_monotonic is None else started_monotonic
    started = _PROCESS_STARTED_AT if started_at is None else started_at
    uptime = max(0.0, time.monotonic() - started_mono)
    scheduler_running = False
    scheduler_enabled = True
    try:
        scheduler_enabled = bool(settings.get_bool("tesee_scheduler_enabled", True))
    except Exception:
        try:
            scheduler_enabled = str(settings.get("tesee_scheduler_enabled", "1")).lower() in (
                "1", "true", "yes", "on"
            )
        except Exception:
            scheduler_enabled = True
    if tesee_runtime is not None:
        scheduler = getattr(tesee_runtime, "scheduler", None)
        scheduler_running = bool(getattr(scheduler, "_running", False))
        thread = getattr(tesee_runtime, "_thread", None)
        if thread is not None and thread.is_alive():
            scheduler_running = True
    try:
        playback = today_play_stats(db)
    except Exception:
        playback = {"total": 0, "hit_rate": None, "hit_rate_display": "—", "failures": 0}
    scheduler_label = "运行中" if scheduler_running else ("已启用待启动" if scheduler_enabled else "已关闭")
    level = "running" if scheduler_running or watcher_enabled else "ok"
    try:
        last_backup_at = str(settings.get("last_backup_at", "") or "")
    except Exception:
        last_backup_at = ""
    return {
        "available": True,
        "level": level,
        "version": APP_VERSION,
        "last_backup_at": last_backup_at,
        "started_at": started.astimezone(timezone.utc).isoformat(timespec="seconds"),
        "uptime_seconds": int(uptime),
        "uptime_display": format_duration(uptime),
        "scheduler": {
            "running": scheduler_running,
            "enabled": scheduler_enabled,
            "label": scheduler_label,
            "watcher_enabled": bool(watcher_enabled),
            "proxies_enabled": bool(proxies_enabled),
        },
        "playback": {
            "today_total": int(playback.get("total") or 0),
            "hit_rate": playback.get("hit_rate"),
            "hit_rate_display": playback.get("hit_rate_display") or "—",
            "today_failures": int(playback.get("failures") or 0),
        },
    }


async def build_system_status(
    db: Any,
    settings: Any,
    *,
    proc_root: str | Path = DEFAULT_PROC_ROOT,
    hostvol1: str | Path = DEFAULT_HOSTVOL1,
    docker_socket: str | Path = DEFAULT_DOCKER_SOCKET,
    docker_client: httpx.AsyncClient | None = None,
    cpu_count: int | None = None,
    started_monotonic: float | None = None,
    started_at: datetime | None = None,
    tesee_runtime: Any = None,
    watcher_enabled: bool = False,
    proxies_enabled: bool = True,
    statvfs_func: Any = os.statvfs,
    perf_metrics: Any = None,
) -> dict[str, Any]:
    # 同步文件 IO（/proc 读取、statvfs、progress.json）与同步 DB 查询
    # 放线程池执行，不阻塞事件循环；Docker/指标抓取本就是异步 httpx。
    host, storage = await asyncio.gather(
        asyncio.to_thread(build_host_status, proc_root, cpu_count=cpu_count),
        asyncio.to_thread(build_storage_status, hostvol1,
                          statvfs_func=statvfs_func),
    )
    containers = await fetch_containers_status(
        socket_path=docker_socket, client=docker_client, cores=host["cores"],
        known_stopped=_known_stopped_from_settings(settings)
    )
    # 容器实时资源：stats 单独 15 秒缓存合并（无 docker.sock 时降级隐藏）
    if containers.get("available"):
        running_ids = [
            str(item.get("id") or "") for item in containers.get("items") or []
            if item.get("state") == "running" and item.get("id")
        ]
        stats_map = await fetch_container_stats(
            running_ids, socket_path=docker_socket, client=docker_client)
        containers = _merge_container_stats(containers, stats_map)
    app_status = await asyncio.to_thread(
        build_app_status,
        db,
        settings,
        started_monotonic=started_monotonic,
        started_at=started_at,
        tesee_runtime=tesee_runtime,
        watcher_enabled=watcher_enabled,
        proxies_enabled=proxies_enabled,
    )
    level = _worst_level([
        host["level"], storage["level"], containers["level"],
        app_status["level"],
    ])
    # 性能观测：近 1 小时慢请求数（落表）+ 请求数/平均耗时（内存计数器）
    from .perf import slow_count_1h

    perf_section: dict[str, Any] = {
        "slow_1h": slow_count_1h(db), "requests_1h": 0, "avg_ms": None}
    if perf_metrics is not None:
        try:
            metrics_summary = perf_metrics.summary()
            perf_section["requests_1h"] = int(metrics_summary.get("requests_1h") or 0)
            perf_section["avg_ms"] = metrics_summary.get("avg_ms")
        except Exception:
            pass
    return {
        "ok": True,
        "generated_at": datetime.now().astimezone().strftime("%m-%d %H:%M:%S"),
        "level": level,
        "host": host,
        "storage": storage,
        "containers": containers,
        "app": app_status,
        "perf": perf_section,
        "slow_1h": perf_section["slow_1h"],
        "last_backup_at": app_status.get("last_backup_at") or "",
    }


async def system_status_from_request(request: Request) -> dict[str, Any]:
    state = request.app.state
    proc_root = getattr(state, "system_status_proc_root", DEFAULT_PROC_ROOT)
    hostvol1 = getattr(state, "system_status_hostvol1", DEFAULT_HOSTVOL1)
    docker_socket = getattr(state, "system_status_docker_socket", DEFAULT_DOCKER_SOCKET)
    docker_client = getattr(state, "system_status_docker_client", None)
    # 15 秒 TTL 缓存：仪表盘首屏与 /api/system-status 轮询共用同一结果，
    # 并发未命中经锁防击穿。键含数据源标识，避免多 app（测试）串数据。
    # 用对象本身作键（而非 id()），避免对象回收后 id 复用误命中旧缓存
    key = (
        getattr(state, "db", None), str(proc_root), str(hostvol1),
        str(docker_socket), docker_client,
    )
    payload = _cache_get(_system_store, key)
    if payload is not None:
        return payload

    async def _rebuild() -> dict[str, Any]:
        built = await build_system_status(
            state.db,
            state.settings,
            proc_root=proc_root,
            hostvol1=hostvol1,
            docker_socket=docker_socket,
            docker_client=docker_client,
            started_monotonic=getattr(state, "started_monotonic", None),
            started_at=getattr(state, "started_at", None),
            tesee_runtime=getattr(state, "tesee", None),
            watcher_enabled=bool(getattr(state, "watcher_enabled", False)),
            proxies_enabled=bool(getattr(state, "proxies_enabled", True)),
            perf_metrics=getattr(state, "perf_metrics", None),
        )
        _cache_put(_system_store, key, built, SYSTEM_STATUS_CACHE_TTL)
        with _store_lock:
            _system_stale_store[key] = copy.deepcopy(built)
        return built

    # stale-while-revalidate：有旧值时立即返回旧值并后台刷新，
    # 轮询请求不再周期性等 docker stats 的冷构建（数秒）
    with _store_lock:
        stale = _system_stale_store.get(key)
        stale = copy.deepcopy(stale) if stale is not None else None
    if stale is not None:
        if key not in _system_refreshing:
            _system_refreshing.add(key)

            async def _refresh() -> None:
                try:
                    async with _get_system_async_lock():
                        if _cache_get(_system_store, key) is None:
                            await _rebuild()
                except Exception:
                    logger.exception("系统状态后台刷新失败")
                finally:
                    _system_refreshing.discard(key)

            asyncio.create_task(_refresh())
        return stale
    async with _get_system_async_lock():
        payload = _cache_get(_system_store, key)
        if payload is None:
            payload = await _rebuild()
    return payload


async def warm_system_status_cache(state: Any) -> None:
    """启动预热：后台先构建一次系统状态填充 stale 缓存，
    使重启后首个仪表盘请求走 stale 先行而非同步冷建（约 1.7 秒）。"""
    proc_root = getattr(state, "system_status_proc_root", DEFAULT_PROC_ROOT)
    hostvol1 = getattr(state, "system_status_hostvol1", DEFAULT_HOSTVOL1)
    docker_socket = getattr(
        state, "system_status_docker_socket", DEFAULT_DOCKER_SOCKET)
    docker_client = getattr(state, "system_status_docker_client", None)
    key = (
        getattr(state, "db", None), str(proc_root), str(hostvol1),
        str(docker_socket), docker_client,
    )
    if _cache_get(_system_store, key) is not None:
        return
    built = await build_system_status(
        state.db,
        state.settings,
        proc_root=proc_root,
        hostvol1=hostvol1,
        docker_socket=docker_socket,
        docker_client=docker_client,
        started_monotonic=getattr(state, "started_monotonic", None),
        started_at=getattr(state, "started_at", None),
        tesee_runtime=getattr(state, "tesee", None),
        watcher_enabled=bool(getattr(state, "watcher_enabled", False)),
        proxies_enabled=bool(getattr(state, "proxies_enabled", True)),
        perf_metrics=getattr(state, "perf_metrics", None),
    )
    _cache_put(_system_store, key, built, SYSTEM_STATUS_CACHE_TTL)
    with _store_lock:
        _system_stale_store[key] = copy.deepcopy(built)


@router.get("/api/system-status")
async def api_system_status(request: Request):
    try:
        payload = await system_status_from_request(request)
    except Exception:
        logger.exception("系统状态聚合失败")
        payload = {
            "ok": True,
            "generated_at": datetime.now().astimezone().strftime("%m-%d %H:%M:%S"),
            "level": "warn",
            "host": {"available": False, "level": "warn"},
            "storage": {"available": False, "level": "warn"},
            "containers": {"available": False, "level": "warn", "items": []},
            "app": {"available": False, "level": "warn"},
            "perf": {"slow_1h": 0, "requests_1h": 0, "avg_ms": None},
            "slow_1h": 0,
            "last_backup_at": "",
        }
    return etag_json_response(request, payload)
