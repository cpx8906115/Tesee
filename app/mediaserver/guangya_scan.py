"""光鸭 API 扫描列表：不经 FUSE 挂载递归列光鸭目录，
产出与挂载遍历一致的逻辑路径清单，供 scanner 增量 diff 共用。

- 库根识别：库路径位于光鸭挂载前缀（设置 media_guangya_mount_prefix，
  默认 /media/光鸭云盘；另认 /CloudNAS/光鸭云盘）之下即光鸭库；
  逻辑路径去掉前缀即光鸭云内相对路径，条目 path 与挂载扫描完全一致，
  不产生重复条目。
- API 基底：挂载前缀与光鸭 API 目录基底成对映射（设置
  media_guangya_api_bases，JSON 对象）：/media/光鸭云盘 对应 API 的
  media 文件夹（基底 "media"），/CloudNAS/光鸭云盘 对应 API 根目录
  （基底 ""）。定位目录时先定位基底段再定位相对段；基底不存在抛
  GuangyaScanError 且消息写明基底与 rel，不静默回退根目录。
- 列表：GuangyaClient.list_dir 逐目录递归（客户端全局串行 + 0.35 秒
  节流、每页 100 条聚合分页）。请求数 ≈ 目录数 + Σ ceil(目录条目/100)。
- 增量快照：目录列表快照持久化（GuangyaSnapshotStore，data 目录
  JSON 文件，含每目录 utime/条目签名/条目清单/列举时间）。库根
  目录每轮新鲜列举 1 次（感知子树变化的入口），子目录 utime 与
  快照一致且快照未满 30 天时整棵子树复用快照零请求；光鸭 API
  实测目录 utime 恒为 0（无版本信号），此时改用条目签名复用：
  目录在父列举中的条目签名（id/name/size/is_dir/modified 哈希）
  与快照一致且快照年龄 < 1 小时才复用（与 115 无信号兜底对齐，
  深层变化靠短 TTL 兜底、根列举发现新增子目录、消失子目录在
  父目录重列时剔除其快照）。稳态每光鸭根每轮约 1 次请求。
  列举或 STRM 取源失败清相关快照自愈；快照复用的目录视为本轮
  已确认存在（删除语义不变）。
- 失败语义：任一目录列举失败（限流/超时/鉴权）抛 GuangyaScanError，
  调用方中止本轮扫描且不删除存量条目；成功列表下「文件消失」由
  db.ms_mark_missing_items 两轮缺失才删，双重防误删。
- 局部列举：``subtree`` 限定根内子树（目录递归 / 单文件只列
  父目录一层并过滤），子树目录已消失返回空清单（删除判定由
  调用方限定子树、两轮缺失才删）；``pause_checkpoint`` 逐目录
  暂停等待。
- STRM 源：新/变化的 .strm 经 direct_url 下载文本（download_text）；
  未变化的复用存量 source_path（scanner 侧判定），避免全量下载。
"""

from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable

from ..tesee.clients.common import FileEntry
from .scanner import SUBTITLE_EXTS, VIDEO_EXTS

logger = logging.getLogger("mymedia.mediaserver.guangya_scan")

#: 目录快照最长复用时长（秒）：到期强制重列该层。
SNAPSHOT_MAX_AGE_SEC = 30 * 24 * 3600

#: 无版本信号（utime=0）目录的快照复用 TTL（秒）：签名一致且
#: 年龄在此之内才复用。光鸭目录 utime 恒 0、深层变化无法由父
#: 签名感知，靠 TTL 兜底；取 24 小时与每日节奏对齐（6 小时
#: 定时扫描多数轮次零请求复用，深层新增最迟 24 小时内发现；
#: 根级变化由每轮新鲜列根即时发现）。
SNAPSHOT_NOVERSION_TTL_SEC = 3600


def _entry_to_dict(entry: Any) -> dict:
    return {
        "id": str(getattr(entry, "id", "") or ""),
        "name": str(getattr(entry, "name", "") or ""),
        "is_dir": bool(getattr(entry, "is_dir", False)),
        "size": int(getattr(entry, "size", 0) or 0),
        "modified": float(getattr(entry, "modified", 0.0) or 0.0),
        "parent_id": str(getattr(entry, "parent_id", "") or ""),
    }


def _entry_sig(entry: Any) -> str:
    """目录条目签名：无版本信号（utime=0）时作子树失效判断。

    以目录在父列举中的条目稳定字段（id/name/size/is_dir/modified）
    哈希为准；字段集与快照落盘字段一致，签名在快照还原条目上
    重算结果不变。目录改名/条目字段变化 → 签名变化 → 重列该
    目录；目录内部深层变化由父列举新增/消失子项与短 TTL 兜底。
    """
    basis = "|".join([
        str(getattr(entry, "id", "") or ""),
        str(getattr(entry, "name", "") or ""),
        str(int(getattr(entry, "size", 0) or 0)),
        "1" if getattr(entry, "is_dir", False) else "0",
        f"{float(getattr(entry, 'modified', 0.0) or 0.0):.3f}",
    ])
    return hashlib.sha1(basis.encode("utf-8")).hexdigest()[:16]


def _entry_from_dict(data: dict) -> FileEntry:
    return FileEntry(
        id=str(data.get("id") or ""),
        name=str(data.get("name") or ""),
        size=int(data.get("size") or 0),
        is_dir=bool(data.get("is_dir")),
        parent_id=str(data.get("parent_id") or ""),
        modified=float(data.get("modified") or 0.0),
    )


class GuangyaSnapshotStore:
    """光鸭目录列表快照：dir_id -> {utime, listed_at, entries}。

    持久化为 data 目录单个 JSON 文件（原子写：临时文件 + replace）；
    另存库根定位缓存 resolve（"基底|rel" -> {root_id, root_utime,
    resolved_at}），免每轮逐段定位。线程锁保护内存结构与落盘，
    多库并发扫描共用同一实例安全。文件损坏/不可读时按空快照
    处理（全量列举自愈），不抛错。
    """

    def __init__(self, path: str | Path,
                 max_age_sec: float = SNAPSHOT_MAX_AGE_SEC) -> None:
        self.path = Path(path)
        self.max_age_sec = float(max_age_sec)
        self._lock = threading.Lock()
        self._dirs: dict[str, dict] = {}
        self._resolve: dict[str, dict] = {}
        self._loaded = False
        self._dirty = False

    def _load_locked(self) -> None:
        if self._loaded:
            return
        self._loaded = True
        try:
            raw = json.loads(self.path.read_text(encoding="utf-8"))
        except Exception:
            return
        if isinstance(raw, dict):
            dirs = raw.get("dirs")
            if isinstance(dirs, dict):
                self._dirs = {
                    str(k): v for k, v in dirs.items()
                    if isinstance(v, dict)}
            resolve = raw.get("resolve")
            if isinstance(resolve, dict):
                self._resolve = {
                    str(k): v for k, v in resolve.items()
                    if isinstance(v, dict)}

    def _fresh(self, listed_at: float, now: float) -> bool:
        return listed_at > 0 and (now - listed_at) <= self.max_age_sec

    def get_entries(
        self, dir_id: str, utime: float, sig: str = "",
        now: float | None = None,
    ) -> list[FileEntry] | None:
        """快照命中返回条目列表，否则 None（须新鲜列举）。

        有版本信号（utime>0）：utime 一致且未满 30 天才复用。
        无版本信号（utime<=0，光鸭实测恒为此）：条目签名一致
        且快照年龄 < 1 小时才复用；旧快照无 sig 字段时签名
        不一致判未命中，重列一次后由 put_entries 补写签名。
        API 根（dir_id 为空）恒新鲜列举，不走快照。
        """
        if not dir_id:
            return None
        now = time.time() if now is None else float(now)
        with self._lock:
            self._load_locked()
            snap = self._dirs.get(str(dir_id))
            if not snap:
                return None
            age = now - float(snap.get("listed_at") or 0.0)
            if age < 0 or age > self.max_age_sec:
                return None
            stored_utime = float(snap.get("utime") or 0.0)
            if float(utime or 0.0) > 0:
                if stored_utime != float(utime):
                    return None
            else:
                if stored_utime > 0:
                    return None
                if age > SNAPSHOT_NOVERSION_TTL_SEC:
                    return None
                if sig and str(snap.get("sig") or "") != sig:
                    return None
            entries = snap.get("entries")
            if not isinstance(entries, list):
                return None
            return [_entry_from_dict(e) for e in entries
                    if isinstance(e, dict)]

    def put_entries(
        self, dir_id: str, utime: float, entries: list[Any],
        sig: str = "", now: float | None = None,
    ) -> None:
        if not dir_id:
            return
        now = time.time() if now is None else float(now)
        with self._lock:
            self._load_locked()
            old = self._dirs.get(str(dir_id)) or {}
            new_dir_ids = {
                str(getattr(e, "id", "") or "") for e in entries
                if getattr(e, "is_dir", False)}
            # 父目录重列后消失的子目录：剔除其快照，避免残留
            # 快照在子目录同 id 复活时误复用旧内容。
            for old_entry in old.get("entries") or []:
                if not isinstance(old_entry, dict):
                    continue
                if not old_entry.get("is_dir"):
                    continue
                old_id = str(old_entry.get("id") or "")
                if old_id and old_id not in new_dir_ids:
                    self._dirs.pop(old_id, None)
            self._dirs[str(dir_id)] = {
                "utime": float(utime or 0.0),
                "sig": str(sig or ""),
                "listed_at": now,
                "entries": [_entry_to_dict(e) for e in entries],
            }
            self._dirty = True

    def invalidate(self, dir_id: str) -> None:
        if not dir_id:
            return
        with self._lock:
            self._load_locked()
            if self._dirs.pop(str(dir_id), None) is not None:
                self._dirty = True

    def invalidate_show_dirs(self, show_names: Any) -> int:
        """按剧/影目录名失效快照：命中目录及其子目录快照一并失效。

        光鸭目录无版本信号，目录内部新增文件不改变其在父列举中
        的签名，TTL 内扫描会复用旧列举漏掉新集（实测 E04 落盘
        2 小时未入库）。归档后按剧名失效，下轮扫描强制重列。
        返回失效的快照数。
        """
        names = {str(n or "").strip() for n in (show_names or [])}
        names.discard("")
        if not names:
            return 0
        removed = 0
        with self._lock:
            self._load_locked()
            hit_dir_ids: set[str] = set()
            for snap in list(self._dirs.values()):
                for entry in snap.get("entries") or []:
                    if not isinstance(entry, dict):
                        continue
                    if entry.get("is_dir") and \
                            str(entry.get("name") or "") in names:
                        hit_dir_ids.add(str(entry.get("id") or ""))
            hit_dir_ids.discard("")
            # 命中目录的子目录（季目录等）快照一并失效
            extra: set[str] = set()
            for dir_id in hit_dir_ids:
                snap = self._dirs.get(dir_id) or {}
                for entry in snap.get("entries") or []:
                    if isinstance(entry, dict) and entry.get("is_dir"):
                        extra.add(str(entry.get("id") or ""))
            for dir_id in hit_dir_ids | extra:
                if dir_id and self._dirs.pop(dir_id, None) is not None:
                    removed += 1
            if removed:
                self._dirty = True
        return removed

    def get_resolve(
        self, key: str, now: float | None = None,
    ) -> dict | None:
        now = time.time() if now is None else float(now)
        with self._lock:
            self._load_locked()
            hit = self._resolve.get(str(key))
            if not hit or not str(hit.get("root_id") or ""):
                return None
            if not self._fresh(float(hit.get("resolved_at") or 0.0), now):
                return None
            return dict(hit)

    def put_resolve(
        self, key: str, root_id: str, root_utime: float,
        root_sig: str = "", now: float | None = None,
    ) -> None:
        if not key or not root_id:
            return
        now = time.time() if now is None else float(now)
        with self._lock:
            self._load_locked()
            self._resolve[str(key)] = {
                "root_id": str(root_id),
                "root_utime": float(root_utime or 0.0),
                "root_sig": str(root_sig or ""),
                "resolved_at": now,
            }
            self._dirty = True

    def invalidate_resolve(self, key: str) -> None:
        with self._lock:
            self._load_locked()
            if self._resolve.pop(str(key), None) is not None:
                self._dirty = True

    def save(self) -> None:
        """有变更时原子落盘；失败只记日志（快照丢失仅退化为全量列举）。"""
        with self._lock:
            self._load_locked()
            if not self._dirty:
                return
            payload = {"dirs": self._dirs, "resolve": self._resolve}
            try:
                self.path.parent.mkdir(parents=True, exist_ok=True)
                tmp = self.path.with_suffix(self.path.suffix + ".tmp")
                tmp.write_text(
                    json.dumps(payload, ensure_ascii=False),
                    encoding="utf-8")
                tmp.replace(self.path)
                self._dirty = False
            except Exception:
                logger.warning("光鸭目录快照落盘失败：%s",
                               self.path, exc_info=True)

DEFAULT_MOUNT_PREFIX = "/media/光鸭云盘"
ALT_MOUNT_PREFIX = "/CloudNAS/光鸭云盘"

# 挂载前缀 -> 光鸭 API 目录基底（相对 API 根，""=根目录本身）。
# 实测结构：挂载 /media/光鸭云盘 对应 API 的 media 文件夹；
# 挂载 /CloudNAS/光鸭云盘 对应 API 根目录（来自：分享 在根级）。
DEFAULT_API_BASES: dict[str, str] = {
    "/media/光鸭云盘": "media",
    "/CloudNAS/光鸭云盘": "",
}


class GuangyaScanError(RuntimeError):
    """光鸭 API 列表失败：本轮扫描应中止且不删除存量条目。

    kind 沿用客户端错误分类（network/throttle/auth/invalid），
    供上层区分瞬时失败与定位失效。
    """

    def __init__(self, message: str, kind: str = "") -> None:
        super().__init__(message)
        self.kind = str(kind or "")


@dataclass
class ApiListing:
    """一次 API 递归列表结果（逻辑路径口径与挂载遍历一致）。"""

    media_files: list[str]
    subtitles: dict[str, list[str]]
    file_meta: dict[str, dict]  # path -> {file_id, size, mtime}
    meta_files: dict[str, list[str]] = field(default_factory=dict)
    dir_count: int = 0
    request_count: int = 0
    cache_hits: int = 0  # 快照复用的目录数
    _client: Any = field(default=None, repr=False)
    _snapshot_store: Any = field(default=None, repr=False)
    _dir_id_by_path: dict[str, str] = field(default_factory=dict, repr=False)

    async def fetch_source(self, path: str) -> str:
        """下载 .strm 文本取源路径（失败返回空串，条目仍入库待下轮补）。

        取源失败清所在目录快照：文件可能已被移动/删除，下轮重列
        该目录自愈，避免快照长期掩盖变化。
        """
        meta = self.file_meta.get(path) or {}
        # 视频文件映射的 .strm 条目：源路径已合成，无需下载
        synthesized = str(meta.get("source") or "")
        if synthesized:
            return synthesized
        file_id = str(meta.get("file_id") or "")
        if not file_id or self._client is None:
            return ""
        try:
            text = await self._client.download_text(file_id)
        except Exception:
            logger.warning("光鸭 STRM 内容下载失败：%s", path, exc_info=True)
            if self._snapshot_store is not None:
                parent_dir = str(Path(path).parent)
                dir_id = self._dir_id_by_path.get(parent_dir, "")
                if dir_id:
                    self._snapshot_store.invalidate(dir_id)
                    self._snapshot_store.save()
            return ""
        for line in str(text or "").splitlines():
            line = line.strip()
            if line:
                return line
        return ""


def _normalize_prefix(prefix: Any) -> str:
    text = str(prefix or "").strip()
    return "/" + text.strip("/") if text.strip("/") else ""


def guangya_mount_prefixes(settings: Any) -> list[str]:
    prefixes: list[str] = []
    configured = ""
    try:
        configured = str(settings.get(
            "media_guangya_mount_prefix", DEFAULT_MOUNT_PREFIX) or "")
    except Exception:
        configured = ""
    for prefix in (configured, DEFAULT_MOUNT_PREFIX, ALT_MOUNT_PREFIX):
        prefix = _normalize_prefix(prefix)
        if prefix and prefix not in prefixes:
            prefixes.append(prefix)
    return prefixes


def guangya_api_bases(settings: Any = None) -> dict[str, str]:
    """挂载前缀 -> API 基底映射：默认映射打底，设置 JSON 覆盖/扩展。

    设置 media_guangya_api_bases 为 JSON 对象（如
    {"/media/光鸭云盘": "media", "/CloudNAS/光鸭云盘": ""}）；
    解析失败或非对象时只用默认映射。键按挂载前缀归一化，
    值去掉首尾斜杠（"" 表示 API 根目录）。
    """
    bases = dict(DEFAULT_API_BASES)
    raw: Any = None
    if settings is not None:
        try:
            raw = settings.get("media_guangya_api_bases", "")
        except Exception:
            raw = None
    parsed: Any = raw
    if isinstance(raw, str) and raw.strip():
        try:
            parsed = json.loads(raw)
        except (TypeError, ValueError):
            parsed = None
    if isinstance(parsed, dict):
        for key, value in parsed.items():
            prefix = _normalize_prefix(key)
            if prefix:
                bases[prefix] = str(value or "").strip().strip("/")
    return bases


def guangya_api_base(prefix: str, settings: Any = None) -> str:
    """命中挂载前缀对应的 API 基底（未映射的前缀按根目录 ""）。"""
    return guangya_api_bases(settings).get(_normalize_prefix(prefix), "")


def detect_guangya_prefix(library_path: str, settings: Any) -> str | None:
    """库路径属于光鸭时返回命中的挂载前缀，否则 None。"""
    path = "/" + str(library_path or "").strip().strip("/")
    for prefix in guangya_mount_prefixes(settings):
        if path == prefix or path.startswith(prefix + "/"):
            return prefix
    return None


def cloud_rel_path(logical_path: str, mount_prefix: str) -> str:
    path = "/" + str(logical_path or "").strip().strip("/")
    prefix = "/" + str(mount_prefix or "").strip().strip("/")
    if path == prefix:
        return ""
    if path.startswith(prefix + "/"):
        return path[len(prefix) + 1:]
    return path.lstrip("/")


class _ListStats:
    """单次列举的请求/快照命中计数（内部用）。"""

    def __init__(self) -> None:
        self.requests = 0
        self.cache_hits = 0
        self.dirs_done = 0


async def _list_dir_cached(
    client: Any, dir_id: str, dir_utime: float,
    store: GuangyaSnapshotStore | None, stats: _ListStats,
    now: float | None = None, force_fresh: bool = False,
    dir_sig: str = "",
) -> list[FileEntry]:
    """列一个目录：快照命中（utime 一致，或 utime=0 时签名一致
    且未超短 TTL）零请求复用，否则新鲜列举并更新快照。列举
    失败清该目录快照后抛 GuangyaScanError（调用方中止本根且
    不删条目）。
    """
    dir_id = str(dir_id or "")
    if store is not None and not force_fresh:
        cached = store.get_entries(dir_id, dir_utime, sig=dir_sig, now=now)
        if cached is not None:
            stats.cache_hits += 1
            return cached
    # 瞬时失败（超时/网络）有限重试：单个子目录一次超时曾中止
    # 整根扫描、国产剧根多轮无推进。退避拉长且次数封顶，客户端
    # 0.35 秒节流不变；限流/鉴权/失效不重试（防风控）。
    entries = None
    for attempt, backoff in enumerate((0.0, 2.0, 5.0)):
        if backoff:
            await asyncio.sleep(backoff)
        try:
            entries = await client.list_dir(dir_id)
            break
        except GuangyaScanError:
            raise
        except Exception as exc:
            kind = str(getattr(exc, "kind", "") or "")
            if kind == "network" and attempt < 2:
                logger.warning(
                    "光鸭目录列举瞬时失败，重试 %d/2（dir=%s）：%s",
                    attempt + 1, dir_id or "根", exc)
                continue
            # 瞬时/限流失败保留旧快照（TTL 到期自然重列），只在
            # 确认失效时清，避免根快照被一次超时抹掉后无从推进。
            if store is not None and kind in ("invalid", "auth"):
                store.invalidate(dir_id)
            raise GuangyaScanError(
                f"光鸭目录列举失败（dir={dir_id or '根'}）：{exc}",
                kind=kind) from exc
    stats.requests += 1
    entries = list(entries or [])
    if store is not None:
        store.put_entries(dir_id, dir_utime, entries, sig=dir_sig, now=now)
    return entries


async def _resolve_dir_id_utime(
    client: Any, rel_path: str, api_base: str = "",
    store: GuangyaSnapshotStore | None = None,
    stats: _ListStats | None = None, now: float | None = None,
) -> tuple[str, float, str]:
    """逐段定位目录并返回 (dir_id, 该目录 utime, 该目录条目签名)。

    定位途中的父目录列举同样走快照（父 utime/签名由上一层列举
    给出）；API 根（""）无 utime，恒新鲜列举。
    """
    stats = stats or _ListStats()
    base = str(api_base or "").strip().strip("/")
    base_segments = [s for s in base.split("/") if s]
    rel_segments = [s for s in str(rel_path or "").split("/") if s]
    parent = ""
    parent_utime = 0.0
    parent_sig = ""
    for segment in base_segments:
        entries = await _list_dir_cached(
            client, parent, parent_utime, store, stats, now=now,
            dir_sig=parent_sig)
        found = next(
            (e for e in entries if e.is_dir and e.name == segment), None)
        if found is None:
            raise GuangyaScanError(
                f"光鸭 API 基底目录不存在：基底「{base}」缺「{segment}」"
                f"（rel={rel_path or '根'}）")
        parent = str(found.id)
        parent_utime = float(getattr(found, "modified", 0.0) or 0.0)
        parent_sig = _entry_sig(found)
    for segment in rel_segments:
        entries = await _list_dir_cached(
            client, parent, parent_utime, store, stats, now=now,
            dir_sig=parent_sig)
        found = next(
            (e for e in entries if e.is_dir and e.name == segment), None)
        if found is None:
            raise GuangyaScanError(
                f"光鸭目录不存在：基底「{base or '根'}」下 "
                f"rel「{rel_path}」缺「{segment}」")
        parent = str(found.id)
        parent_utime = float(getattr(found, "modified", 0.0) or 0.0)
        parent_sig = _entry_sig(found)
    return parent, parent_utime, parent_sig


async def _resolve_dir_id(
    client: Any, rel_path: str, api_base: str = "",
) -> str:
    """按「API 基底段 + 云内相对路径」逐段定位目录 id（根为空串）。

    基底段缺失与相对段缺失分别抛 GuangyaScanError，消息写明基底
    与 rel，便于面板定位；不静默回退根目录。
    """
    dir_id, _utime, _sig = await _resolve_dir_id_utime(
        client, rel_path, api_base=api_base)
    return dir_id


async def list_guangya_library(
    client: Any, library: dict, mount_prefix: str,
    settings: Any = None, api_base: str | None = None,
    snapshot_store: GuangyaSnapshotStore | None = None,
    on_progress: Callable[[int, int], None] | None = None,
    now: float | None = None, subtree: str | None = None,
    pause_checkpoint: Callable[[], Any] | None = None,
) -> ApiListing:
    """递归列光鸭库：产出逻辑路径媒体清单 + file_id/大小/修改时间。

    API 基底取 api_base（显式传入优先），否则按 mount_prefix 查
    media_guangya_api_bases 映射（settings 缺省时用默认映射）。

    快照增量（snapshot_store 非空时）：库根定位走 resolve 缓存
    （免逐段定位），库根目录本身每轮新鲜列举 1 次以感知子树
    变化；子目录 utime 与快照一致（utime=0 时条目签名一致且
    快照未超 1 小时短 TTL）时整棵子树复用快照零请求。稳态
    每根约 1 次请求。任一目录列举失败抛 GuangyaScanError 且清
    相关快照；已列目录的快照在 finally 中落盘，部分进度不
    浪费。on_progress(dirs_done, requests) 每处理完一个目录
    回调一次（供扫描状态展示）。
    """
    lib_root = "/" + str(library.get("path") or "").strip().strip("/")
    subtree_norm = ("/" + str(subtree).strip().strip("/")
                    if str(subtree or "").strip().strip("/") else "")
    subtree_is_file = bool(subtree_norm) and \
        Path(subtree_norm).suffix.lower() in VIDEO_EXTS
    start_root = (str(Path(subtree_norm).parent) if subtree_is_file
                  else subtree_norm or lib_root)
    rel_root = cloud_rel_path(start_root, mount_prefix)
    base = (guangya_api_base(mount_prefix, settings)
            if api_base is None else str(api_base or "").strip().strip("/"))
    stats = _ListStats()
    store = snapshot_store
    resolve_key = f"{base}|{rel_root}"
    root_id = ""
    root_utime = 0.0
    root_sig = ""
    root_entries: list[FileEntry] | None = None
    try:
        cached_resolve = store.get_resolve(resolve_key, now=now) \
            if store is not None else None
        if cached_resolve is not None and \
                not str(cached_resolve.get("root_sig") or ""):
            # 旧定位缓存无根签名：逐段重定位一次补齐，之后根
            # 快照带 sig（无版本信号复用判定依赖它）。
            cached_resolve = None
        if cached_resolve is not None:
            root_id = str(cached_resolve.get("root_id") or "")
            root_utime = float(cached_resolve.get("root_utime") or 0.0)
            root_sig = str(cached_resolve.get("root_sig") or "")
            try:
                root_entries = await _list_dir_cached(
                    client, root_id, root_utime, store, stats,
                    now=now, force_fresh=True, dir_sig=root_sig)
            except GuangyaScanError as exc:
                if exc.kind not in ("invalid", "auth"):
                    # 瞬时失败：保留定位缓存与根快照，本轮中止，
                    # 下轮按原定位重试（不额外逐段列举）。
                    raise
                # 定位缓存失效（根被删/移动/鉴权变化）：清缓存后
                # 走逐段定位，定位失败按原语义抛错中止本根。
                store.invalidate_resolve(resolve_key)
                store.invalidate(root_id)
                root_id, root_utime, root_sig = "", 0.0, ""
                root_entries = None
        if root_entries is None:
            try:
                root_id, root_utime, root_sig = \
                    await _resolve_dir_id_utime(
                        client, rel_root, api_base=base, store=store,
                        stats=stats, now=now)
            except GuangyaScanError as exc:
                if subtree_norm and "目录不存在" in str(exc):
                    # 局部扫描的子树已消失：空清单（两轮缺失才删，
                    # 作用域限子树）；全量扫描根消失仍抛错保护。
                    return ApiListing(
                        media_files=[], subtitles={}, file_meta={},
                        meta_files={}, dir_count=0,
                        request_count=stats.requests,
                        cache_hits=stats.cache_hits,
                        _client=client, _snapshot_store=store,
                        _dir_id_by_path={})
                raise
            except Exception as exc:
                raise GuangyaScanError(f"光鸭库根定位失败：{exc}") from exc
            if store is not None:
                store.put_resolve(resolve_key, root_id, root_utime,
                                  root_sig=root_sig, now=now)
            root_entries = await _list_dir_cached(
                client, root_id, root_utime, store, stats,
                now=now, force_fresh=True, dir_sig=root_sig)

        media_files: list[str] = []
        subtitles: dict[str, list[str]] = {}
        meta_files: dict[str, list[str]] = {}
        file_meta: dict[str, dict] = {}
        seen_logical: set[str] = set()
        dir_id_by_path: dict[str, str] = {start_root: root_id}
        # (dir_id, dir_utime, logical_dir, 预列条目或 None, dir_sig)
        stack: list[tuple[str, float, str, list[FileEntry] | None, str]] = [
            (root_id, root_utime, start_root, root_entries, root_sig)]
        while stack:
            if pause_checkpoint is not None:
                await pause_checkpoint()
            dir_id, dir_utime, logical_dir, entries, dir_sig = stack.pop()
            if entries is None:
                entries = await _list_dir_cached(
                    client, dir_id, dir_utime, store, stats, now=now,
                    dir_sig=dir_sig)
            stats.dirs_done += 1
            if on_progress is not None:
                try:
                    on_progress(stats.dirs_done, stats.requests)
                except Exception:
                    logger.debug("光鸭列举进度回调失败", exc_info=True)
            subdirs: list[tuple[str, float, str, None, str]] = []
            for entry in sorted(entries, key=lambda e: e.name):
                name = str(entry.name or "")
                if not name or name.startswith("."):
                    continue
                logical = f"{logical_dir}/{name}"
                if entry.is_dir:
                    dir_id_by_path[logical] = str(entry.id)
                    subdirs.append((
                        str(entry.id),
                        float(getattr(entry, "modified", 0.0) or 0.0),
                        logical, None, _entry_sig(entry)))
                    continue
                ext = Path(name).suffix.lower()
                if ext in VIDEO_EXTS:
                    # 与 115 口径一致：视频文件映射为同 stem 的 .strm
                    # 逻辑路径（与本地 STRM 树/导入条目同键，避免重复条目），
                    # file_meta 以 .strm 路径登记视频 file_id。
                    if ext == ".strm":
                        logical_file = logical
                    else:
                        logical_file = f"{logical_dir}/{Path(name).stem}.strm"
                    if logical_file in seen_logical:
                        stats.collisions = getattr(stats, "collisions", 0) + 1
                        continue
                    seen_logical.add(logical_file)
                    media_files.append(logical_file)
                    meta = {
                        "file_id": str(entry.id),
                        "size": int(entry.size or 0),
                        "mtime": float(getattr(entry, "modified", 0.0) or 0.0),
                    }
                    if ext != ".strm":
                        api_rel = "/".join(part for part in (
                            base, cloud_rel_path(logical, mount_prefix))
                            if part)
                        meta["source"] = f"/CloudNAS/光鸭云盘/{api_rel}"
                    file_meta[logical_file] = meta
                elif ext in SUBTITLE_EXTS:
                    subtitles.setdefault(logical_dir, []).append(logical)
                    file_meta[logical] = {
                        "file_id": str(entry.id),
                        "size": int(entry.size or 0),
                        "mtime": float(getattr(entry, "modified", 0.0) or 0.0),
                    }
                elif ext == ".nfo" or ext in (".jpg", ".jpeg", ".png", ".webp"):
                    # NFO/本地图片列举放行（仅登记，不下载内容，防风控）
                    meta_files.setdefault(logical_dir, []).append(logical)
            # 逆序入栈保持与排序一致的深度优先处理顺序；
            # 单文件子树只列父目录一层，不 descend 兄弟目录
            if not subtree_is_file:
                stack.extend(reversed(subdirs))
    finally:
        if store is not None:
            store.save()
    if subtree_is_file:
        stem = subtree_norm[:-len(Path(subtree_norm).suffix)]
        media_files = [f for f in media_files
                       if f in (subtree_norm, stem + ".strm")]
        keep = set(media_files) | {
            p for v in subtitles.values() for p in v}
        file_meta = {k: v for k, v in file_meta.items() if k in keep}
    media_files.sort()
    logger.info(
        "光鸭 API 列表完成：%s 目录 %d（快照命中 %d），媒体 %d，请求 %d",
        start_root, stats.dirs_done, stats.cache_hits,
        len(media_files), stats.requests)
    return ApiListing(
        media_files=media_files, subtitles=subtitles,
        file_meta=file_meta, meta_files=meta_files,
        dir_count=stats.dirs_done,
        request_count=stats.requests, cache_hits=stats.cache_hits,
        _client=client, _snapshot_store=store,
        _dir_id_by_path=dir_id_by_path)
