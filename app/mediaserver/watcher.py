"""本地根实时监听：inotify（ctypes，无新依赖）+ mtime 轮询降级。

只监听本地文件系统根（115/光鸭云盘根由 runtime 过滤，不进
这里）。事件按库防抖合并（默认 5 秒静默期、最长延迟 60 秒
防持续写入饿死），合并后回调 ``callback(library_id, subtree)``
触发局部子树扫描：文件事件取所在目录，目录新建/移入取该
目录，目录删除/移出取父目录（扫描父目录才能清理其条目）；
祖先路径吸收后代路径。只关心媒体/字幕/NFO/图片文件与目录
增删，临时文件（点开头）忽略。

inotify 不可用（非 Linux / init 失败）时降级为 mtime 轮询：
周期快照本地根媒体文件 (mtime, size)，差异映射为父目录
触发；轮询间隔默认 10 秒（大根遍历有成本，仅降级路径）。
"""

from __future__ import annotations

import ctypes
import ctypes.util
import logging
import os
import select
import struct
import threading
import time
from pathlib import Path
from typing import Any, Callable

logger = logging.getLogger("mymedia.mediaserver.watcher")

#: 防抖静默期（秒）：窗口内事件合并为一次局部扫描。
WATCH_DEBOUNCE_SEC = 5.0
#: 防抖最长延迟（秒）：持续事件时不无限推迟触发。
WATCH_MAX_DELAY_SEC = 60.0
#: 轮询降级间隔（秒）。
WATCH_POLL_SEC = 10.0

_MEDIA_EXTS = {".strm", ".mp4", ".mkv", ".avi", ".mov", ".wmv",
               ".m4v", ".ts", ".webm"}
_INTEREST_EXTS = _MEDIA_EXTS | {
    ".srt", ".ass", ".ssa", ".vtt", ".nfo",
    ".jpg", ".jpeg", ".png", ".webp"}

# inotify 掩码（linux/inotify.h）
_IN_MODIFY = 0x00000002
_IN_ATTRIB = 0x00000004
_IN_MOVED_FROM = 0x00000040
_IN_MOVED_TO = 0x00000080
_IN_CREATE = 0x00000100
_IN_DELETE = 0x00000200
_IN_DELETE_SELF = 0x00000400
_IN_MOVE_SELF = 0x00000800
_IN_CLOSE_WRITE = 0x00000008
_IN_IGNORED = 0x00008000
_IN_ISDIR = 0x40000000
_IN_Q_OVERFLOW = 0x00004000
_WATCH_MASK = (
    _IN_CLOSE_WRITE | _IN_MOVED_FROM | _IN_MOVED_TO | _IN_CREATE
    | _IN_DELETE | _IN_DELETE_SELF | _IN_MOVE_SELF | _IN_ATTRIB)
_EVENT = struct.Struct("iIII")


def _load_libc() -> Any | None:
    try:
        name = ctypes.util.find_library("c") or "libc.so.6"
        libc = ctypes.CDLL(name, use_errno=True)
        if not hasattr(libc, "inotify_init1"):
            return None
        libc.inotify_init1.restype = ctypes.c_int
        libc.inotify_init1.argtypes = [ctypes.c_int]
        libc.inotify_add_watch.restype = ctypes.c_int
        libc.inotify_add_watch.argtypes = [
            ctypes.c_int, ctypes.c_char_p, ctypes.c_uint32]
        libc.inotify_rm_watch.restype = ctypes.c_int
        libc.inotify_rm_watch.argtypes = [ctypes.c_int, ctypes.c_int]
        return libc
    except Exception:
        logger.debug("inotify libc 加载失败，降级轮询", exc_info=True)
        return None


def merge_subtrees(paths: list[str]) -> list[str]:
    """合并子树路径：去重、祖先吸收后代、排序。"""
    uniq = sorted({str(p).rstrip("/") for p in paths if str(p).strip()},
                  key=lambda p: (p.count("/"), p))
    kept: list[str] = []
    for path in uniq:
        if any(path == k or path.startswith(k + "/") for k in kept):
            continue
        kept.append(path)
    return sorted(kept)


def _event_subtree(dir_path: str, name: str, mask: int) -> str | None:
    """inotify 事件 -> 待扫子树路径；不关心返回 None。"""
    if mask & _IN_Q_OVERFLOW:
        return dir_path  # 队列溢出：整目录重扫兜底
    if mask & (_IN_DELETE_SELF | _IN_MOVE_SELF):
        return str(Path(dir_path).parent)
    if not name or name.startswith("."):
        return None
    full = f"{dir_path.rstrip('/')}/{name}"
    if mask & _IN_ISDIR:
        if mask & (_IN_CREATE | _IN_MOVED_TO):
            return full
        if mask & (_IN_DELETE | _IN_MOVED_FROM):
            return dir_path
        return None
    if Path(name).suffix.lower() not in _INTEREST_EXTS:
        return None
    return dir_path


def _poll_snapshot(roots: list[str]) -> dict[str, tuple[float, int]]:
    """轮询快照：媒体/字幕/NFO/图片文件 path -> (mtime, size)。"""
    snap: dict[str, tuple[float, int]] = {}
    for root in roots:
        for dirpath, dirnames, filenames in os.walk(root):
            dirnames[:] = [d for d in dirnames if not d.startswith(".")]
            for name in filenames:
                if name.startswith("."):
                    continue
                if Path(name).suffix.lower() not in _INTEREST_EXTS:
                    continue
                full = str(Path(dirpath) / name)
                try:
                    stat = os.stat(full)
                except OSError:
                    continue
                snap[full] = (stat.st_mtime, stat.st_size)
    return snap


def _poll_diff_subtrees(
        old: dict[str, tuple[float, int]],
        new: dict[str, tuple[float, int]]) -> list[str]:
    """快照差异 -> 待扫父目录清单。"""
    changed = [p for p in set(old) | set(new)
               if old.get(p) != new.get(p)]
    return merge_subtrees([str(Path(p).parent) for p in changed])


class LibraryWatcher:
    """多库本地根监听器（单后台线程）。

    ``set_libraries({library_id: [local_roots]})`` 声明期望
    监听集（空根/不存在的根不监听）；``start()`` 起线程，
    ``stop()`` 停线程并释放 inotify fd。回调在监听线程执行，
    调用方负责切回事件循环。防抖参数可调（测试注入短窗口，
    生产默认 5 秒）。
    """

    def __init__(
            self, callback: Callable[[int, str], None],
            debounce_sec: float = WATCH_DEBOUNCE_SEC,
            max_delay_sec: float = WATCH_MAX_DELAY_SEC,
            poll_sec: float = WATCH_POLL_SEC) -> None:
        self._callback = callback
        self.debounce_sec = float(debounce_sec)
        self.max_delay_sec = float(max_delay_sec)
        self.poll_sec = float(poll_sec)
        self._lock = threading.Lock()
        self._desired: dict[int, list[str]] = {}
        self._thread: threading.Thread | None = None
        self._stop = threading.Event()
        self._wake_r, self._wake_w = os.pipe()
        os.set_blocking(self._wake_r, False)
        os.set_blocking(self._wake_w, False)
        self._libc = _load_libc()
        self.backend = "inotify" if self._libc is not None else "poll"
        self._fd: int | None = None
        # wd -> {(library_id, dir)}：多库同根时 inotify 返回
        # 同一 wd，事件须触发全部所属库
        self._wd_to_dir: dict[int, set[tuple[int, str]]] = {}
        self._dir_to_wd: dict[tuple[int, str], int] = {}
        self._watching_roots: dict[int, list[str]] = {}
        self._pending: dict[int, dict[str, Any]] = {}
        self._poll_snaps: dict[int, dict[str, tuple[float, int]]] = {}
        self._last_poll = 0.0
        self.last_error = ""

    # -- 期望集 / 状态 -----------------------------------------------------
    def set_libraries(self, desired: dict[int, list[str]]) -> None:
        with self._lock:
            self._desired = {
                int(k): [str(r).rstrip("/") for r in v if str(r).strip()]
                for k, v in (desired or {}).items()}
        self._wake()

    def status(self) -> dict[int, dict[str, Any]]:
        with self._lock:
            return {
                lid: {
                    "roots": list(roots),
                    "watching": bool(self._watching_roots.get(lid)),
                    "watched_roots": list(
                        self._watching_roots.get(lid) or []),
                    "backend": self.backend,
                    "pending": sorted(
                        (self._pending.get(lid) or {}).get("paths")
                        or []),
                }
                for lid, roots in self._desired.items()
            }

    @property
    def running(self) -> bool:
        return self._thread is not None and self._thread.is_alive()

    def start(self) -> bool:
        if self.running:
            return False
        if self._wake_r < 0:
            self._wake_r, self._wake_w = os.pipe()
            os.set_blocking(self._wake_r, False)
            os.set_blocking(self._wake_w, False)
        self._stop.clear()
        self._thread = threading.Thread(
            target=self._run, name="media-library-watcher",
            daemon=True)
        self._thread.start()
        return True

    def stop(self) -> None:
        self._stop.set()
        self._wake()
        thread, self._thread = self._thread, None
        if thread is not None:
            thread.join(timeout=5)
        self._close_fd()
        for fd in (self._wake_r, self._wake_w):
            if fd >= 0:
                try:
                    os.close(fd)
                except OSError:
                    pass
        self._wake_r = self._wake_w = -1
        with self._lock:
            self._watching_roots = {}
            self._pending = {}

    def _wake(self) -> None:
        if self._wake_w < 0:
            return
        try:
            os.write(self._wake_w, b"w")
        except (BlockingIOError, OSError):
            pass

    # -- inotify 基础 --------------------------------------------------------
    def _open_fd(self) -> bool:
        if self._libc is None:
            return False
        if self._fd is not None:
            return True
        # IN_NONBLOCK=0o4000, IN_CLOEXEC=0o2000000
        fd = self._libc.inotify_init1(0o4000 | 0o2000000)
        if fd < 0:
            errno = ctypes.get_errno()
            self.last_error = f"inotify_init1 失败 errno={errno}"
            logger.warning("%s，降级轮询", self.last_error)
            self._libc = None
            self.backend = "poll"
            return False
        self._fd = int(fd)
        return True

    def _close_fd(self) -> None:
        if self._fd is not None:
            try:
                os.close(self._fd)
            except OSError:
                pass
            self._fd = None
        self._wd_to_dir = {}
        self._dir_to_wd = {}

    def _add_watch_tree(self, library_id: int, root: str) -> bool:
        """递归给目录树加 watch；根不存在返回 False。"""
        if not Path(root).is_dir():
            return False
        added_root = False
        stack = [root]
        while stack:
            current = stack.pop()
            key = (library_id, current)
            if key not in self._dir_to_wd:
                wd = self._libc.inotify_add_watch(
                    self._fd, os.fsencode(current), _WATCH_MASK)
                if wd < 0:
                    errno = ctypes.get_errno()
                    self.last_error = (
                        f"inotify_add_watch 失败 {current} "
                        f"errno={errno}")
                    logger.warning("%s", self.last_error)
                    if current == root:
                        return False
                    continue
                self._wd_to_dir.setdefault(int(wd), set()).add(key)
                self._dir_to_wd[key] = int(wd)
                if current == root:
                    added_root = True
            try:
                entries = list(os.scandir(current))
            except OSError:
                continue
            for entry in entries:
                try:
                    if entry.is_dir(follow_symlinks=False) \
                            and not entry.name.startswith("."):
                        stack.append(entry.path)
                except OSError:
                    continue
        return added_root or (library_id, root) in self._dir_to_wd

    def _remove_watches(self, library_id: int,
                        keep_roots: list[str]) -> None:
        for (lid, dir_path), wd in list(self._dir_to_wd.items()):
            if lid != library_id:
                continue
            if any(dir_path == r or dir_path.startswith(r + "/")
                   for r in keep_roots):
                continue
            self._dir_to_wd.pop((lid, dir_path), None)
            owners = self._wd_to_dir.get(wd) or set()
            owners.discard((lid, dir_path))
            if owners:
                self._wd_to_dir[wd] = owners
                continue  # 其他库仍在监听同一目录
            self._wd_to_dir.pop(wd, None)
            if self._libc is not None and self._fd is not None:
                try:
                    self._libc.inotify_rm_watch(self._fd, wd)
                except Exception:
                    pass

    def _reconcile(self) -> None:
        """按期望集增删 watch（根增删/开关变化时调用）。"""
        with self._lock:
            desired = {k: list(v) for k, v in self._desired.items()}
        if self.backend == "inotify" and self._open_fd():
            watching: dict[int, list[str]] = {}
            for lid, roots in desired.items():
                self._remove_watches(lid, roots)
                ok_roots = [r for r in roots
                            if self._add_watch_tree(lid, r)]
                if ok_roots:
                    watching[lid] = ok_roots
            for lid in list(self._watching_roots):
                if lid not in desired:
                    self._remove_watches(lid, [])
            with self._lock:
                self._watching_roots = watching
        else:
            # 轮询降级：记录存在根并建初始快照（不触发存量）
            watching = {}
            for lid, roots in desired.items():
                ok_roots = [r for r in roots if Path(r).is_dir()]
                if ok_roots:
                    watching[lid] = ok_roots
                    if lid not in self._poll_snaps:
                        self._poll_snaps[lid] = _poll_snapshot(ok_roots)
            for lid in list(self._poll_snaps):
                if lid not in desired:
                    self._poll_snaps.pop(lid, None)
            with self._lock:
                self._watching_roots = watching

    # -- 事件 / 防抖 ---------------------------------------------------------
    def _queue(self, library_id: int, subtree: str) -> None:
        now = time.monotonic()
        with self._lock:
            entry = self._pending.get(library_id)
            if entry is None:
                entry = {"paths": [], "first": now, "last": now}
                self._pending[library_id] = entry
            entry["paths"] = merge_subtrees(
                [*entry["paths"], subtree])
            entry["last"] = now

    def _flush_due(self) -> None:
        now = time.monotonic()
        due: list[tuple[int, list[str]]] = []
        with self._lock:
            for lid, entry in list(self._pending.items()):
                deadline = min(
                    entry["last"] + self.debounce_sec,
                    entry["first"] + self.max_delay_sec)
                if now >= deadline:
                    due.append((lid, list(entry["paths"])))
                    self._pending.pop(lid, None)
        for lid, paths in due:
            for path in paths:
                try:
                    self._callback(lid, path)
                except Exception:
                    logger.exception(
                        "监听触发局部扫描失败 library=%s path=%s",
                        lid, path)

    def _next_timeout(self) -> float:
        now = time.monotonic()
        timeout = 1.0
        with self._lock:
            for entry in self._pending.values():
                deadline = min(
                    entry["last"] + self.debounce_sec,
                    entry["first"] + self.max_delay_sec)
                timeout = min(timeout, max(0.02, deadline - now))
        if self.backend == "poll":
            timeout = min(
                timeout,
                max(0.02, self._last_poll + self.poll_sec - now))
        return timeout

    def _handle_inotify_events(self) -> None:
        try:
            data = os.read(self._fd, 65536)
        except (BlockingIOError, OSError):
            return
        offset = 0
        while offset + _EVENT.size <= len(data):
            wd, mask, _cookie, name_len = _EVENT.unpack_from(
                data, offset)
            offset += _EVENT.size
            raw_name = data[offset:offset + name_len]
            offset += name_len
            name = raw_name.split(b"\x00", 1)[0].decode(
                "utf-8", errors="surrogateescape")
            targets = list(self._wd_to_dir.get(int(wd)) or [])
            if mask & _IN_IGNORED:
                for target in targets:
                    self._dir_to_wd.pop(target, None)
                self._wd_to_dir.pop(int(wd), None)
                continue
            for library_id, dir_path in targets:
                subtree = _event_subtree(dir_path, name, int(mask))
                if subtree:
                    self._queue(library_id, subtree)
                # 新建/移入目录：给新子树加 watch（文件可能已在内，
                # 上面的目录子树扫描会一并入库）
                if (mask & _IN_ISDIR) and name \
                        and mask & (_IN_CREATE | _IN_MOVED_TO):
                    full = f"{dir_path.rstrip('/')}/{name}"
                    if Path(full).is_dir():
                        self._add_watch_tree(library_id, full)

    def _poll_once(self) -> None:
        with self._lock:
            watching = {k: list(v)
                        for k, v in self._watching_roots.items()}
        for lid, roots in watching.items():
            snap = _poll_snapshot(roots)
            old = self._poll_snaps.get(lid)
            self._poll_snaps[lid] = snap
            if old is None:
                continue
            for subtree in _poll_diff_subtrees(old, snap):
                self._queue(lid, subtree)

    def _run(self) -> None:
        try:
            self._reconcile()
            self._last_poll = time.monotonic()
            while not self._stop.is_set():
                fds = [self._wake_r]
                if self.backend == "inotify" and self._fd is not None:
                    fds.append(self._fd)
                try:
                    readable, _, _ = select.select(
                        fds, [], [], self._next_timeout())
                except (OSError, ValueError):
                    readable = []
                if self._wake_r in readable:
                    try:
                        os.read(self._wake_r, 4096)
                    except (BlockingIOError, OSError):
                        pass
                    self._reconcile()
                if self._fd is not None and self._fd in readable:
                    self._handle_inotify_events()
                if self.backend == "poll" and \
                        time.monotonic() - self._last_poll \
                        >= self.poll_sec:
                    self._last_poll = time.monotonic()
                    self._poll_once()
                self._flush_due()
        except Exception:
            logger.exception("媒体库监听线程异常退出")
            self.last_error = "监听线程异常退出"
        finally:
            self._close_fd()
