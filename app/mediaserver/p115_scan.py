"""115 API 原生列举：目录快照增量 + 逻辑路径合成。

路径口径（2026-12-10 实测）：115 API 根目录没有「115open」
文件夹，挂载 /CloudNAS/115open 即 115 根目录本身；媒体树在
「媒体/」下（媒体/电影、媒体/电视剧/国产剧 等），sylink 在根级。
故挂载前缀映射：/media/115open -> API 基底「媒体」，
/CloudNAS/115open -> API 基底「」（根）。库根
/media/115open/电影 <-> API 路径 媒体/电影。

逻辑路径与存量 ms_items 一致：云内视频文件 媒体/电影/A/A.mkv
映射为逻辑路径 /media/115open/电影/A/A.strm（扩展名换 .strm），
源路径合成为 /CloudNAS/115open/媒体/电影/A/A.mkv（与现有 STRM
文件内容一致，播放映射命中 115 根）。云内 .strm 文件逻辑路径
保持 .strm，源由下载文本取首行。字幕保留原扩展名。

cloud_file_id 语义：115 直链只认 pickcode（fid 无法取链），故
file_meta 的 file_id 存 pickcode（写入 ms_items.cloud_file_id 作
直链键；pickcode 在移动/重命名后不变），fid 另存于 meta["fid"]
供归档使用。

快照增量（仿光鸭）：库根每轮新鲜列举 1 次；子目录版本信号
（条目 te/tu/t/upt 最大值）与快照一致且未满 7 天时整棵子树
复用零请求。115 目录条目若无版本信号（版本为 0），改用条目
签名（name/size/pickcode/sha1/版本字段哈希）+ 短 TTL（1 小时）
复用，避免无信号时深层变化长期不可见；归档成功后按路径失效
目标/来源目录链快照，Tesee 驱动的变更立即可见。列举失败清
该目录快照并抛 P115ScanError（调用方中止本根且不删条目）。
局部列举：``subtree`` 限定根内子树（目录递归 / 单文件只列
父目录一层并过滤），子树目录已消失返回空清单（两轮缺失才
删、作用域限子树）；``pause_checkpoint`` 逐目录暂停等待。
"""

from __future__ import annotations

import hashlib
import json
import logging
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable

from ..tesee.clients.common import FileEntry
from .guangya_scan import cloud_rel_path
from .scanner import SUBTITLE_EXTS, VIDEO_EXTS
from ..settings_util import sget

logger = logging.getLogger(__name__)

SNAPSHOT_MAX_AGE_SEC = 30 * 24 * 3600
SNAPSHOT_NOVERSION_TTL_SEC = 3600

DEFAULT_P115_API_BASES = {
    "/media/115open": "媒体",
    "/CloudNAS/115open": "",
}


def _sget(settings: Any, key: str, default: str = "") -> str:
    return sget(settings, key, default, key_only_first=True)


class P115ScanError(Exception):
    """115 API 列举失败：调用方应中止本根扫描且不删除存量条目。"""


# ---------------------------------------------------------------------------
# 前缀 / 基底映射
# ---------------------------------------------------------------------------


def p115_mount_prefixes(settings: Any = None) -> list[str]:
    configured = _sget(
        settings, "media_p115_mount_prefix", "/media/115open").strip()
    prefixes: list[str] = []
    for candidate in (configured, "/media/115open", "/CloudNAS/115open"):
        normalized = "/" + str(candidate or "").strip().strip("/")
        if normalized != "/" and normalized not in prefixes:
            prefixes.append(normalized)
    return prefixes


def p115_api_bases(settings: Any = None) -> dict[str, str]:
    bases = dict(DEFAULT_P115_API_BASES)
    raw = _sget(settings, "media_p115_api_bases", "").strip()
    if raw:
        try:
            parsed = json.loads(raw)
        except (TypeError, ValueError):
            parsed = None
        if isinstance(parsed, dict):
            for key, value in parsed.items():
                normalized = "/" + str(key or "").strip().strip("/")
                if normalized != "/":
                    bases[normalized] = str(value or "").strip().strip("/")
    return bases


def p115_api_base(mount_prefix: str, settings: Any = None) -> str:
    prefix = "/" + str(mount_prefix or "").strip().strip("/")
    bases = p115_api_bases(settings)
    if prefix in bases:
        return bases[prefix]
    return "媒体" if prefix == "/media/115open" else ""


def detect_p115_prefix(path: str, settings: Any = None) -> str | None:
    normalized = "/" + str(path or "").strip().strip("/")
    best: str | None = None
    for prefix in p115_mount_prefixes(settings):
        if normalized == prefix or normalized.startswith(prefix + "/"):
            if best is None or len(prefix) > len(best):
                best = prefix
    return best


def _entry_pickcode(entry: Any) -> str:
    raw = getattr(entry, "raw", None) or {}
    if isinstance(raw, dict):
        return str(raw.get("pickcode") or "")
    return ""


def _entry_sha1(entry: Any) -> str:
    raw = getattr(entry, "raw", None) or {}
    if isinstance(raw, dict):
        return str(raw.get("sha1") or "")
    return ""


def _entry_version(entry: Any) -> float:
    try:
        return float(getattr(entry, "modified", 0.0) or 0.0)
    except (TypeError, ValueError):
        return 0.0


def _entry_sig(entry: Any) -> str:
    """目录条目签名：无版本信号时作子树失效判断（父列举字段哈希）。"""
    basis = "|".join([
        str(getattr(entry, "name", "") or ""),
        str(int(getattr(entry, "size", 0) or 0)),
        _entry_pickcode(entry),
        _entry_sha1(entry),
        f"{_entry_version(entry):.3f}",
    ])
    return hashlib.sha1(basis.encode("utf-8")).hexdigest()[:16]


def _entry_to_dict(entry: Any) -> dict:
    return {
        "fid": str(getattr(entry, "id", "") or ""),
        "name": str(getattr(entry, "name", "") or ""),
        "is_dir": bool(getattr(entry, "is_dir", False)),
        "size": int(getattr(entry, "size", 0) or 0),
        "pickcode": _entry_pickcode(entry),
        "sha1": _entry_sha1(entry),
        "version": _entry_version(entry),
    }


def _dict_to_entry(data: dict) -> FileEntry:
    return FileEntry(
        id=str(data.get("fid") or ""),
        name=str(data.get("name") or ""),
        size=int(data.get("size") or 0),
        is_dir=bool(data.get("is_dir")),
        modified=float(data.get("version") or 0.0),
        raw={
            "fid": str(data.get("fid") or ""),
            "pickcode": str(data.get("pickcode") or ""),
            "sha1": str(data.get("sha1") or ""),
            "modified": float(data.get("version") or 0.0),
        },
    )


# ---------------------------------------------------------------------------
# 目录快照存储
# ---------------------------------------------------------------------------

class P115SnapshotStore:
    """115 目录快照持久化（data/p115_dir_snapshots.json）。

    dirs: cid -> {version, sig, path, listed_at, entries}；
    resolve: "基底|rel" -> {root_id, root_version, root_sig,
    resolved_at}。文件 mtime 变化时自动重载（归档侧失效写入
    能被扫描侧实例感知）；损坏自愈为空快照。
    """

    def __init__(self, path: str | Path) -> None:
        self._path = Path(path)
        self._lock = threading.Lock()
        self._loaded = False
        self._file_mtime: float | None = None
        self._dirty = False
        self._dirs: dict[str, dict] = {}
        self._resolve: dict[str, dict] = {}

    def _load_locked(self) -> None:
        try:
            mtime = self._path.stat().st_mtime
        except OSError:
            mtime = None
        if self._loaded and mtime == self._file_mtime:
            return
        self._loaded = True
        self._file_mtime = mtime
        self._dirs = {}
        self._resolve = {}
        if mtime is None:
            return
        try:
            payload = json.loads(self._path.read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            logger.warning("115 快照文件损坏，按空快照重建：%s", exc)
            return
        if isinstance(payload, dict):
            dirs = payload.get("dirs")
            if isinstance(dirs, dict):
                self._dirs = {
                    str(k): v for k, v in dirs.items()
                    if isinstance(v, dict)}
            resolve = payload.get("resolve")
            if isinstance(resolve, dict):
                self._resolve = {
                    str(k): v for k, v in resolve.items()
                    if isinstance(v, dict)}

    def get_entries(
        self, cid: str, version: float, sig: str,
        now: float | None = None,
    ) -> list[FileEntry] | None:
        """快照命中返回条目列表，否则 None。

        有版本信号（version>0）：版本一致且未满 7 天才复用。
        无版本信号：签名一致且快照年龄 < 1 小时才复用（无信号
        时深层变化靠短 TTL 兜底，归档失效另行覆盖）。
        """
        now = time.time() if now is None else float(now)
        cid = str(cid or "0")
        with self._lock:
            self._load_locked()
            record = self._dirs.get(cid)
            if record is None:
                return None
            age = now - float(record.get("listed_at") or 0.0)
            if age < 0 or age > SNAPSHOT_MAX_AGE_SEC:
                return None
            stored_version = float(record.get("version") or 0.0)
            if float(version or 0.0) > 0:
                if stored_version != float(version):
                    return None
            else:
                if stored_version > 0:
                    return None
                if age > SNAPSHOT_NOVERSION_TTL_SEC:
                    return None
                if sig and str(record.get("sig") or "") != sig:
                    return None
            entries = record.get("entries")
            if not isinstance(entries, list):
                return None
            return [_dict_to_entry(e) for e in entries
                    if isinstance(e, dict)]

    def put_entries(
        self, cid: str, version: float, sig: str, path: str,
        entries: list[FileEntry], now: float | None = None,
    ) -> None:
        now = time.time() if now is None else float(now)
        cid = str(cid or "0")
        with self._lock:
            self._load_locked()
            self._dirs[cid] = {
                "version": float(version or 0.0),
                "sig": str(sig or ""),
                "path": str(path or ""),
                "listed_at": now,
                "entries": [_entry_to_dict(e) for e in entries],
            }
            self._dirty = True

    def invalidate(self, cid: str) -> None:
        with self._lock:
            self._load_locked()
            if self._dirs.pop(str(cid or "0"), None) is not None:
                self._dirty = True

    def invalidate_path(self, path: str) -> None:
        """按逻辑/API 路径失效目录快照（归档成功后失效目录链用）。"""
        target = str(path or "").strip().strip("/")
        if not target:
            return
        with self._lock:
            self._load_locked()
            for cid, record in list(self._dirs.items()):
                if str(record.get("path") or "").strip("/") == target:
                    del self._dirs[cid]
                    self._dirty = True

    def get_resolve(
        self, key: str, now: float | None = None,
    ) -> dict | None:
        now = time.time() if now is None else float(now)
        with self._lock:
            self._load_locked()
            record = self._resolve.get(str(key))
            if record is None:
                return None
            age = now - float(record.get("resolved_at") or 0.0)
            if age < 0 or age > SNAPSHOT_MAX_AGE_SEC:
                return None
            return dict(record)

    def put_resolve(
        self, key: str, root_id: str, root_version: float,
        root_sig: str = "", now: float | None = None,
    ) -> None:
        now = time.time() if now is None else float(now)
        with self._lock:
            self._load_locked()
            self._resolve[str(key)] = {
                "root_id": str(root_id or "0"),
                "root_version": float(root_version or 0.0),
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
        with self._lock:
            if not self._dirty:
                return
            payload = {"dirs": self._dirs, "resolve": self._resolve}
            try:
                self._path.parent.mkdir(parents=True, exist_ok=True)
                tmp = self._path.with_suffix(".tmp")
                tmp.write_text(
                    json.dumps(payload, ensure_ascii=False),
                    encoding="utf-8")
                tmp.replace(self._path)
                try:
                    self._file_mtime = self._path.stat().st_mtime
                except OSError:
                    self._file_mtime = None
                self._dirty = False
            except OSError as exc:
                logger.warning("115 快照落盘失败：%s", exc)


# ---------------------------------------------------------------------------
# 列举
# ---------------------------------------------------------------------------

@dataclass
class P115ApiListing:
    """115 API 列举结果：与光鸭 ApiListing 同形供扫描器消费。

    media_files 为逻辑 .strm 路径（云视频扩展名已换 .strm）；
    file_meta 的 file_id 为 pickcode（直链键），fid 另存；
    fetch_source：云视频返回合成源路径，云 .strm 下载文本。
    """

    media_files: list[str] = field(default_factory=list)
    subtitles: dict[str, list[str]] = field(default_factory=dict)
    file_meta: dict[str, dict] = field(default_factory=dict)
    meta_files: dict[str, list[str]] = field(default_factory=dict)
    dir_count: int = 0
    file_count: int = 0
    request_count: int = 0
    cache_hits: int = 0
    collisions: int = 0
    mount_prefix: str = ""
    api_base: str = ""
    root_id: str = ""
    _client: Any = field(default=None, repr=False)
    _snapshot_store: Any = field(default=None, repr=False)
    _dir_id_by_path: dict[str, str] = field(
        default_factory=dict, repr=False)

    async def fetch_source(self, path: str) -> str:
        meta = self.file_meta.get(str(path)) or {}
        source = str(meta.get("source") or "")
        if source:
            return source
        pickcode = str(meta.get("pickcode") or "")
        if not pickcode or self._client is None:
            logger.warning("115 云 STRM 缺少 pickcode：%s", path)
            return ""
        try:
            text = await self._client.download_text(pickcode)
        except Exception:
            # 单文件取源失败不中止整根/整库（曾使同库光鸭根
            # 多轮从未扫到）：清所在目录快照，条目先入库待
            # 下轮补源，与光鸭 fetch_source 口径一致。
            logger.warning(
                "115 云 STRM 下载失败，下轮补源：%s", path,
                exc_info=True)
            self._invalidate_dir_of(path)
            return ""
        for line in str(text or "").splitlines():
            line = line.strip()
            if line:
                return line
        self._invalidate_dir_of(path)
        logger.warning("115 云 STRM 内容为空，下轮补源：%s", path)
        return ""

    def _invalidate_dir_of(self, path: str) -> None:
        store = self._snapshot_store
        if store is None:
            return
        parent = str(path).rsplit("/", 1)[0]
        cid = self._dir_id_by_path.get(parent)
        if cid:
            store.invalidate(cid)
            store.save()


class _ListStats:
    def __init__(self) -> None:
        self.requests = 0
        self.cache_hits = 0
        self.dirs_done = 0


async def _list_dir_cached(
    client: Any, cid: str, version: float, sig: str, path: str,
    store: P115SnapshotStore | None, stats: _ListStats,
    now: float | None = None, force_fresh: bool = False,
) -> list[FileEntry]:
    cid = str(cid or "0")
    if store is not None and not force_fresh:
        cached = store.get_entries(cid, version, sig, now=now)
        if cached is not None:
            stats.cache_hits += 1
            return cached
    try:
        entries = await client.list_dir(cid)
    except P115ScanError:
        raise
    except Exception as exc:
        if store is not None:
            store.invalidate(cid)
        raise P115ScanError(
            f"115 目录列举失败（cid={cid}）：{exc}") from exc
    stats.requests += 1
    entries = list(entries or [])
    if store is not None:
        store.put_entries(cid, version, sig, path, entries, now=now)
    return entries


async def _resolve_dir_id_version(
    client: Any, rel_path: str, api_base: str = "",
    store: P115SnapshotStore | None = None,
    stats: _ListStats | None = None, now: float | None = None,
) -> tuple[str, float, str]:
    """逐段定位目录，返回 (cid, 版本, 签名)。

    定位途中的父目录列举走快照；API 根（cid 0）无版本信号，
    恒新鲜列举（resolve 缓存避免重复定位）。
    """
    stats = stats or _ListStats()
    base = str(api_base or "").strip().strip("/")
    segments = [s for s in base.split("/") if s] + [
        s for s in str(rel_path or "").split("/") if s]
    parent = "0"
    parent_version = 0.0
    parent_sig = ""
    walked: list[str] = []
    for segment in segments:
        entries = await _list_dir_cached(
            client, parent, parent_version, parent_sig,
            "/".join(walked), store, stats, now=now)
        found = next(
            (e for e in entries if e.is_dir and e.name == segment), None)
        if found is None:
            raise P115ScanError(
                f"115 目录不存在：基底「{base or '根'}」下 "
                f"rel「{rel_path}」缺「{segment}」")
        parent = str(found.id)
        parent_version = _entry_version(found)
        parent_sig = _entry_sig(found)
        walked.append(segment)
    return parent, parent_version, parent_sig


async def list_p115_library(
    client: Any, library: dict, mount_prefix: str,
    settings: Any = None, api_base: str | None = None,
    snapshot_store: P115SnapshotStore | None = None,
    on_progress: Callable[[int, int], None] | None = None,
    now: float | None = None, subtree: str | None = None,
    pause_checkpoint: Callable[[], Any] | None = None,
) -> P115ApiListing:
    """递归列 115 库：产出逻辑 .strm 路径清单 + pickcode/大小/时间。

    快照增量：库根定位走 resolve 缓存，库根目录每轮新鲜列举
    1 次；子目录版本一致（或无版本时签名一致且快照 <1h）整棵
    子树复用。任一目录列举失败抛 P115ScanError 且清相关快照；
    已列目录快照在 finally 落盘。on_progress(dirs_done,
    requests) 每处理完一个目录回调一次。
    """
    lib_root = "/" + str(library.get("path") or "").strip().strip("/")
    subtree_norm = ("/" + str(subtree).strip().strip("/")
                    if str(subtree or "").strip().strip("/") else "")
    subtree_is_file = bool(subtree_norm) and \
        Path(subtree_norm).suffix.lower() in VIDEO_EXTS
    start_root = (str(Path(subtree_norm).parent) if subtree_is_file
                  else subtree_norm or lib_root)
    rel_root = cloud_rel_path(start_root, mount_prefix)
    base = (p115_api_base(mount_prefix, settings)
            if api_base is None
            else str(api_base or "").strip().strip("/"))
    api_root_rel = "/".join(
        s for s in (base, rel_root) if s)
    stats = _ListStats()
    store = snapshot_store
    resolve_key = f"{base}|{rel_root}"
    root_id = "0"
    root_version = 0.0
    root_sig = ""
    root_entries: list[FileEntry] | None = None
    media_files: list[str] = []
    subtitles: dict[str, list[str]] = {}
    meta_files: dict[str, list[str]] = {}
    file_meta: dict[str, dict] = {}
    dir_id_by_path: dict[str, str] = {}
    seen_logical: set[str] = set()
    collisions = 0
    file_count = 0
    try:
        cached_resolve = store.get_resolve(resolve_key, now=now) \
            if store is not None else None
        if cached_resolve is not None:
            root_id = str(cached_resolve.get("root_id") or "0")
            root_version = float(
                cached_resolve.get("root_version") or 0.0)
            root_sig = str(cached_resolve.get("root_sig") or "")
            try:
                root_entries = await _list_dir_cached(
                    client, root_id, root_version, root_sig,
                    api_root_rel, store, stats, now=now,
                    force_fresh=True)
            except P115ScanError:
                store.invalidate_resolve(resolve_key)
                store.invalidate(root_id)
                root_id, root_version, root_sig = "0", 0.0, ""
                root_entries = None
        if root_entries is None:
            try:
                root_id, root_version, root_sig = \
                    await _resolve_dir_id_version(
                        client, rel_root, api_base=base, store=store,
                        stats=stats, now=now)
            except P115ScanError as exc:
                if subtree_norm and "目录不存在" in str(exc):
                    # 局部扫描的子树已消失：空清单（两轮缺失才删，
                    # 作用域限子树）；全量扫描根消失仍抛错保护。
                    return P115ApiListing(
                        media_files=[], subtitles={}, file_meta={},
                        meta_files={}, dir_count=0,
                        request_count=stats.requests,
                        cache_hits=stats.cache_hits,
                        mount_prefix=mount_prefix, api_base=base,
                        _client=client, _snapshot_store=store,
                        _dir_id_by_path={})
                raise
            except Exception as exc:
                raise P115ScanError(f"115 库根定位失败：{exc}") from exc
            if store is not None:
                store.put_resolve(
                    resolve_key, root_id, root_version, root_sig,
                    now=now)
            root_entries = await _list_dir_cached(
                client, root_id, root_version, root_sig,
                api_root_rel, store, stats, now=now, force_fresh=True)

        dir_id_by_path[start_root] = root_id
        # (cid, version, sig, logical_dir, api_rel_dir, 预列条目)
        stack: list[tuple[str, float, str, str, str,
                          list[FileEntry] | None]] = [
            (root_id, root_version, root_sig, start_root,
             api_root_rel, root_entries)]
        while stack:
            if pause_checkpoint is not None:
                await pause_checkpoint()
            cid, version, sig, logical_dir, api_dir, entries = \
                stack.pop()
            if entries is None:
                entries = await _list_dir_cached(
                    client, cid, version, sig, api_dir, store, stats,
                    now=now)
            stats.dirs_done += 1
            if on_progress is not None:
                try:
                    on_progress(stats.dirs_done, stats.requests)
                except Exception:
                    logger.debug("115 列举进度回调失败", exc_info=True)
            subdirs: list[tuple[str, float, str, str, str, None]] = []
            for entry in sorted(entries, key=lambda e: e.name):
                name = str(entry.name or "")
                if not name or name.startswith("."):
                    continue
                logical = f"{logical_dir}/{name}"
                api_rel = f"{api_dir}/{name}" if api_dir else name
                if entry.is_dir:
                    dir_id_by_path[logical] = str(entry.id)
                    subdirs.append((
                        str(entry.id), _entry_version(entry),
                        _entry_sig(entry), logical, api_rel, None))
                    continue
                file_count += 1
                ext = Path(name).suffix.lower()
                pickcode = _entry_pickcode(entry)
                meta = {
                    "file_id": pickcode,
                    "fid": str(entry.id or ""),
                    "pickcode": pickcode,
                    "size": int(entry.size or 0),
                    "mtime": _entry_version(entry),
                    "source": "",
                }
                if ext in VIDEO_EXTS:
                    if ext == ".strm":
                        logical_file = logical
                    else:
                        logical_file = (
                            f"{logical_dir}/"
                            f"{Path(name).stem}.strm")
                        meta["source"] = (
                            f"/CloudNAS/115open/{api_rel}")
                    if logical_file in seen_logical:
                        collisions += 1
                        continue
                    seen_logical.add(logical_file)
                    media_files.append(logical_file)
                    file_meta[logical_file] = meta
                elif ext in SUBTITLE_EXTS:
                    subtitles.setdefault(logical_dir, []).append(logical)
                    file_meta[logical] = meta
                elif ext == ".nfo" or ext in (".jpg", ".jpeg", ".png", ".webp"):
                    meta_files.setdefault(logical_dir, []).append(logical)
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
        "115 API 列表完成：%s 目录 %d（快照命中 %d），媒体 %d，请求 %d",
        start_root, stats.dirs_done, stats.cache_hits,
        len(media_files), stats.requests)
    return P115ApiListing(
        media_files=media_files, subtitles=subtitles,
        file_meta=file_meta, meta_files=meta_files,
        dir_count=stats.dirs_done,
        file_count=file_count, request_count=stats.requests,
        cache_hits=stats.cache_hits, collisions=collisions,
        mount_prefix=mount_prefix, api_base=base, root_id=root_id,
        _client=client, _snapshot_store=store,
        _dir_id_by_path=dir_id_by_path)
