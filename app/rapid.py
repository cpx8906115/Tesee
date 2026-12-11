"""115 秒传与清理引擎。

秒传任务（run_rapid_task）语义：
- 递归扫描 source_dir 全部文件（跳过点文件/点目录且不记；不跟随目录符号链接）；
  0 字节文件记 failed（error="空文件"）后继续。
- 增量：rapid_states 中同 rel_path 且 size+mtime_ns 未变、状态为
  rapid_ok/uploaded/skipped_exists 的文件直接跳过（计入 run.skipped 与 total，
  不写 history，message 注明增量跳过数）；failed/need_upload 下次仍重试。
- 保持源目录相对结构：子目录在 115 侧逐级 mkdir（先 list_all 复用已有目录，
  cid 映射缓存）；同名检查按目标子目录清单，同名同大小 → skipped_exists。
- dry_run 只查命中（rapid_init，status 7 时算范围哈希重查一次），不上传、
  不建远端目录、不删源文件；状态 dry_hit/dry_miss/dry_exists。
- 非 dry_run 走 client.upload_file（hashed 透传本地哈希，
  rapid_only=not upload_fallback）；成功或已存在且 delete_source=1 时删源文件
  （删失败只附加 error，不改状态）。
- 单文件异常只记 failed，不中断整轮；run 有 failed 仍算 completed。
- run 计数映射：dry_hit→rapid_ok、dry_miss→need_upload、dry_exists→skipped，
  total 为本轮扫描到的非隐藏文件数（含增量跳过）。
- 同任务防并发重入（锁 + DB running 记录，遗留 running 标记 failed 后重开）。

清理任务（run_clean_task）安全边界：
- 只删 root_cid 子树内自底向上判定为空的目录，绝不删 root 本身；
- 深度上限 10、总目录数上限 5000（截断时未展开目录按非空处理）；
- 单轮删除 ≤ max_delete；删前逐个 list_dir 复查仍为空（count==0）才删；
- enabled=0 时强制 dry_run（只预演）；回收站整清（接口无部分清理）。
- last_run_date 只在 completed 时更新，失败下轮调度可重试。

依赖接口（子代理 A 实现，本模块延迟 import）：
- app.p115hash.hash_file / sha1_range
- app.p115code.make_code / parse_codes
- app.clients.p115.P115Client / P115Error
测试可通过 client_factory 注入假客户端，并 monkeypatch 本模块的
_hash_file/_sha1_range/_parse_codes/_make_code 包装函数。
"""

from __future__ import annotations

import inspect
import os
import threading
import time
from datetime import datetime, time as dtime, timedelta, timezone
from pathlib import Path

from .db import (
    RAPID_SUCCESS_STATUSES,
    Database,
    add_rapid_history,
    create_clean_run,
    create_rapid_run,
    get_clean_run,
    get_clean_task,
    get_rapid_run,
    get_rapid_state,
    get_rapid_task,
    get_running_clean_run,
    get_running_rapid_run,
    list_clean_tasks,
    list_rapid_exportable,
    list_rapid_tasks,
    now_iso,
    update_clean_run,
    update_clean_task,
    update_rapid_run,
    update_rapid_task,
    upsert_rapid_state,
)

try:  # A 未就位时用占位异常类，集成后自动使用真实 P115Error
    from .clients.p115 import P115Error
except Exception:  # noqa: BLE001

    class P115Error(Exception):  # type: ignore[no-redef]
        """115 客户端异常占位（真实实现见 app.clients.p115）。"""

        def __init__(self, message: str = "", errno: int | None = None) -> None:
            super().__init__(message)
            self.errno = errno


_MAX_CLEAN_DEPTH = 10
_MAX_CLEAN_DIRS = 5000


# ---------------------------------------------------------------------------
# 延迟 import 包装（测试可 monkeypatch）
# ---------------------------------------------------------------------------
def _hash_file(path: str | Path, progress_cb=None) -> dict:
    from .p115hash import hash_file

    return hash_file(path, progress_cb=progress_cb)


def _sha1_range(path: str | Path, start: int, end_inclusive: int) -> str:
    from .p115hash import sha1_range

    return sha1_range(path, start, end_inclusive)


def _parse_codes(text: str):
    from .p115code import parse_codes

    return parse_codes(text)


def _make_code(name: str, size: int, sha1: str, preid: str) -> str:
    from .p115code import make_code

    return make_code(name, size, sha1, preid)


# ---------------------------------------------------------------------------
# 客户端工厂与小工具
# ---------------------------------------------------------------------------
def make_client(settings):
    """用 settings 的 p115_cookie 构造 P115Client；无 cookie 抛 P115Error。"""
    cookie = ""
    if settings is not None:
        try:
            cookie = settings.get_secret("p115_cookie") or ""
        except Exception:
            cookie = ""
    if not str(cookie).strip():
        raise P115Error("115 未登录：请先在设置中填写 115 Cookie")
    from .clients.p115 import P115Client

    return P115Client(cookie)


def _client(settings, client_factory=None):
    factory = client_factory or make_client
    try:
        params = inspect.signature(factory).parameters
        takes_arg = any(
            p.kind in (p.POSITIONAL_ONLY, p.POSITIONAL_OR_KEYWORD, p.VAR_POSITIONAL)
            for p in params.values()
        )
    except (TypeError, ValueError):
        takes_arg = True
    return factory(settings) if takes_arg else factory()


def _truthy(value: object, default: bool = False) -> bool:
    if value is None:
        return default
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        return value.strip().lower() in {"1", "true", "yes", "on", "y"}
    return bool(value)


def _to_int(value: object, default: int = 0) -> int:
    if value is None or value == "":
        return default
    if isinstance(value, bool):
        return int(value)
    if isinstance(value, int):
        return value  # 直接保留，避免 mtime_ns 等大整数经 float 丢精度
    try:
        return int(value)  # type: ignore[arg-type]
    except (TypeError, ValueError):
        pass
    try:
        return int(float(value))  # type: ignore[arg-type]
    except (TypeError, ValueError):
        return default


_locks_guard = threading.Lock()
_locks: dict[str, threading.Lock] = {}


def _lock_for(key: str) -> threading.Lock:
    with _locks_guard:
        lock = _locks.get(key)
        if lock is None:
            lock = threading.Lock()
            _locks[key] = lock
        return lock


def _login_error_message(client) -> str:
    """check_login 失败时返回提示文案；成功返回空串。异常也视为失败。"""
    try:
        result = client.check_login() or {}
    except Exception as exc:  # noqa: BLE001
        return f"115 登录检查失败（可能登录过期）：{exc}"
    if result.get("ok"):
        return ""
    msg = str(result.get("msg") or "").strip()
    suffix = f"：{msg}" if msg else ""
    return f"115 登录过期或未登录，请重新登录后重试{suffix}"


def _join_target(target_path: str, rel_path: str) -> str:
    base = str(target_path or "").rstrip("/")
    if base:
        return f"{base}/{rel_path}"
    return rel_path


# ---------------------------------------------------------------------------
# 秒传：源目录扫描
# ---------------------------------------------------------------------------
def _scan_source_files(root: Path) -> list[dict]:
    """递归收集 root 下文件（跳过点文件/点目录，不跟随目录符号链接）。

    返回 [{path, rel_path, name, size, mtime_ns, stat_error}]，按 rel_path 排序。
    单目录读取失败跳过该目录；单文件 stat 失败保留条目并带 stat_error，
    由处理阶段记 failed。
    """
    out: list[dict] = []
    stack: list[Path] = [root]
    while stack:
        current = stack.pop()
        try:
            entries = sorted(os.scandir(current), key=lambda e: e.name)
        except OSError:
            continue
        for entry in entries:
            if entry.name.startswith("."):
                continue
            try:
                if entry.is_dir(follow_symlinks=False):
                    stack.append(Path(entry.path))
                    continue
                if not entry.is_file():
                    continue
            except OSError:
                continue
            path = Path(entry.path)
            rel_path = path.relative_to(root).as_posix()
            try:
                st = entry.stat()
                out.append(
                    {
                        "path": path,
                        "rel_path": rel_path,
                        "name": entry.name,
                        "size": int(st.st_size),
                        "mtime_ns": int(st.st_mtime_ns),
                        "stat_error": "",
                    }
                )
            except OSError as exc:
                out.append(
                    {
                        "path": path,
                        "rel_path": rel_path,
                        "name": entry.name,
                        "size": 0,
                        "mtime_ns": 0,
                        "stat_error": str(exc),
                    }
                )
    out.sort(key=lambda item: item["rel_path"])
    return out


# ---------------------------------------------------------------------------
# 秒传：远端目录清单与建目录
# ---------------------------------------------------------------------------
def _listing(client, cache: dict, cid: str) -> dict:
    """取某 cid 的清单缓存：{"files": {name: item}, "dirs": {name: cid}}。"""
    key = str(cid)
    if key not in cache:
        files: dict[str, dict] = {}
        dirs: dict[str, str] = {}
        for item in client.list_all(cid) or []:
            name = str(item.get("name") or "")
            if not name:
                continue
            if _truthy(item.get("is_dir")):
                dirs[name] = str(item.get("fid") or "")
            else:
                files[name] = item
        cache[key] = {"files": files, "dirs": dirs}
    return cache[key]


def _ensure_remote_dir(
    client, cache: dict, dir_cids: dict, target_cid: str, rel_dir: str, dry_run: bool
) -> tuple[str, bool]:
    """确保 115 侧存在 rel_dir（逐级 mkdir，复用已有目录）。

    返回 (cid, exists_remote)。dry_run 时不建目录：子目录远端不存在则返回
    最近的已存在祖先 cid 与 False（调用方据此跳过同名检查）。
    """
    if not rel_dir:
        return str(target_cid), True
    if rel_dir in dir_cids:
        return dir_cids[rel_dir], True
    cur_cid = str(target_cid)
    cur_rel = ""
    for part in rel_dir.split("/"):
        if not part:
            continue
        listing = _listing(client, cache, cur_cid)
        if part in listing["dirs"]:
            cur_cid = listing["dirs"][part]
            cur_rel = f"{cur_rel}/{part}" if cur_rel else part
            dir_cids[cur_rel] = cur_cid
            continue
        if dry_run:
            return cur_cid, False
        new_cid = str(client.mkdir(cur_cid, part))
        listing["dirs"][part] = new_cid
        cache[new_cid] = {"files": {}, "dirs": {}}
        cur_cid = new_cid
        cur_rel = f"{cur_rel}/{part}" if cur_rel else part
        dir_cids[cur_rel] = cur_cid
    return cur_cid, True


def _parse_sign_range(sign_check: object, size: int) -> tuple[int, int] | None:
    """解析 rapid_init 的 sign_check 范围（"start-end"），返回闭区间或 None。"""
    text = str(sign_check or "").strip()
    if not text:
        return None
    parts = text.replace(",", "-").split("-")
    if len(parts) != 2:
        return None
    try:
        start = int(parts[0].strip())
        end = int(parts[1].strip())
    except ValueError:
        return None
    if start < 0 or end < start:
        return None
    if size > 0:
        end = min(end, size - 1)
        if start > end:
            return None
    return start, end


def _dry_check(client, path: Path, name: str, size: int, sha1: str, cid: str):
    """dry-run 命中检查：rapid_init，status 7 时算范围哈希重查一次。

    返回 (status, pickcode, error)，status ∈ dry_hit/dry_miss/failed。
    """
    res = client.rapid_init(
        filename=name, size=size, sha1=sha1, pid=cid, sign_key="", sign_val=""
    ) or {}
    status = _to_int(res.get("status"), default=0)
    if status == 2:
        return "dry_hit", str(res.get("pickcode") or ""), ""
    if status == 1:
        return "dry_miss", "", ""
    if status == 7:
        sign_key = str(res.get("sign_key") or "")
        rng = _parse_sign_range(res.get("sign_check"), size)
        if rng is None:
            return "dry_miss", "", f"二次验证范围无法解析：{res.get('sign_check')}"
        sign_val = _sha1_range(path, rng[0], rng[1])
        res2 = client.rapid_init(
            filename=name, size=size, sha1=sha1, pid=cid,
            sign_key=sign_key, sign_val=sign_val,
        ) or {}
        status2 = _to_int(res2.get("status"), default=0)
        if status2 == 2:
            return "dry_hit", str(res2.get("pickcode") or ""), ""
        if status2 == 1:
            return "dry_miss", "", ""
        if status2 == 7:
            return "dry_miss", "", "二次验证未确认命中"
        return "failed", "", f"rapid_init 返回未知状态 {status2}"
    return "failed", "", f"rapid_init 返回未知状态 {status}"


# ---------------------------------------------------------------------------
# 秒传任务执行
# ---------------------------------------------------------------------------
def run_rapid_task(db: Database, settings, task_id: int, client_factory=None) -> dict:
    """执行一轮秒传任务，返回 rapid_runs 记录 dict。

    任务不存在抛 ValueError；同任务已在运行时返回已有 running 记录
    （附加 already_running=True）。登录过期/源目录无效等整轮问题落
    run status=failed 并在 message 说明，不抛异常。
    """
    task = get_rapid_task(db, task_id)
    if task is None:
        raise ValueError(f"秒传任务不存在：{task_id}")
    task_id = int(task["id"])
    lock = _lock_for(f"rapid:{task_id}")
    if not lock.acquire(blocking=False):
        existing = get_running_rapid_run(db, task_id)
        if existing is not None:
            return {**existing, "already_running": True}
        return {
            "id": None, "task_id": task_id, "status": "running",
            "message": "任务正在运行", "already_running": True,
        }
    try:
        stale = get_running_rapid_run(db, task_id)
        if stale is not None:
            update_rapid_run(
                db, int(stale["id"]), status="failed", finished_at=now_iso(),
                message="运行中断（进程重启或异常退出），已标记失败",
            )
        run_id = create_rapid_run(db, task_id)
        try:
            return _execute_rapid_run(db, settings, task, run_id, client_factory)
        except Exception as exc:  # noqa: BLE001 - 整轮兜底
            try:
                update_rapid_run(
                    db, run_id, status="failed", finished_at=now_iso(),
                    message=str(exc)[:500],
                )
                update_rapid_task(db, task_id, last_run_at=now_iso())
            except Exception:
                pass
            run = get_rapid_run(db, run_id)
            return run or {"id": run_id, "task_id": task_id, "status": "failed",
                           "message": str(exc)[:500]}
    finally:
        lock.release()


def _finish_rapid_run(db: Database, task: dict, run_id: int, status: str,
                      message: str, counters: dict | None = None) -> dict:
    fields: dict = {
        "status": status,
        "finished_at": now_iso(),
        "message": message,
    }
    if counters:
        fields.update(counters)
    update_rapid_run(db, run_id, fields)
    try:
        update_rapid_task(db, int(task["id"]), last_run_at=now_iso())
    except Exception:
        pass
    run = get_rapid_run(db, run_id)
    return run or {"id": run_id, "task_id": int(task["id"]), "status": status,
                   "message": message}


def _execute_rapid_run(db: Database, settings, task: dict, run_id: int,
                       client_factory=None) -> dict:
    task_id = int(task["id"])
    dry_run = _truthy(task.get("dry_run"), default=True)
    delete_source = _truthy(task.get("delete_source"))
    upload_fallback = _truthy(task.get("upload_fallback"), default=True)
    target_cid = str(task.get("target_cid") or "")
    target_path = str(task.get("target_path") or "")

    try:
        client = _client(settings, client_factory)
    except Exception as exc:  # noqa: BLE001
        return _finish_rapid_run(
            db, task, run_id, "failed",
            f"115 未登录或客户端初始化失败（可能登录过期）：{exc}",
        )

    login_error = _login_error_message(client)
    if login_error:
        return _finish_rapid_run(db, task, run_id, "failed", login_error)

    source_raw = str(task.get("source_dir") or "").strip()
    if not source_raw:
        return _finish_rapid_run(db, task, run_id, "failed", "任务未配置 source_dir")
    source_root = Path(source_raw)
    if not source_root.is_dir():
        return _finish_rapid_run(
            db, task, run_id, "failed", f"源目录不存在或不是目录：{source_raw}"
        )
    source_root = source_root.resolve()
    if not target_cid:
        return _finish_rapid_run(db, task, run_id, "failed", "任务未配置 target_cid")

    listing_cache: dict = {}
    dir_cids: dict[str, str] = {"": target_cid}
    try:
        _listing(client, listing_cache, target_cid)  # 预取根清单，失败整轮失败
    except Exception as exc:  # noqa: BLE001
        return _finish_rapid_run(
            db, task, run_id, "failed", f"目标目录清单获取失败：{exc}"
        )

    files = _scan_source_files(source_root)
    counters = {"total": 0, "rapid_ok": 0, "uploaded": 0,
                "skipped": 0, "need_upload": 0, "failed": 0}
    incremental_skipped = 0
    counter_map = {
        "rapid_ok": "rapid_ok", "dry_hit": "rapid_ok",
        "uploaded": "uploaded",
        "skipped_exists": "skipped", "dry_exists": "skipped",
        "need_upload": "need_upload", "dry_miss": "need_upload",
        "failed": "failed",
    }

    def record(item: dict, status: str, sha1: str, preid: str,
               pickcode: str, error: str, duration_ms: int) -> None:
        counters[counter_map.get(status, "failed")] += 1
        add_rapid_history(
            db,
            run_id=run_id,
            task_id=task_id,
            file_name=item["name"],
            rel_path=item["rel_path"],
            size=item["size"],
            sha1=sha1,
            preid=preid,
            status=status,
            target_path=_join_target(target_path, item["rel_path"]),
            pickcode=pickcode,
            duration_ms=duration_ms,
            error=error,
        )
        upsert_rapid_state(
            db, task_id, item["rel_path"],
            size=item["size"], mtime_ns=item["mtime_ns"],
            sha1=sha1, preid=preid, status=status,
        )

    for item in files:
        counters["total"] += 1
        started = time.monotonic()
        sha1 = ""
        preid = ""

        def duration_ms(started: float = started) -> int:
            return int((time.monotonic() - started) * 1000)

        # 增量跳过：已成功且未变化的文件不写 history
        state = get_rapid_state(db, task_id, item["rel_path"])
        if (
            state is not None
            and state.get("status") in RAPID_SUCCESS_STATUSES
            and _to_int(state.get("size"), default=-1) == item["size"]
            and _to_int(state.get("mtime_ns"), default=-1) == item["mtime_ns"]
            and not item["stat_error"]
        ):
            counters["skipped"] += 1
            incremental_skipped += 1
            continue

        try:
            if item["stat_error"]:
                raise OSError(item["stat_error"])
            if item["size"] == 0:
                record(item, "failed", "", "", "", "空文件", duration_ms())
                continue

            hashed = _hash_file(item["path"]) or {}
            sha1 = str(hashed.get("sha1") or "")
            preid = str(hashed.get("preid") or "")
            if not sha1:
                raise RuntimeError("哈希计算未返回 sha1")

            rel_dir = item["rel_path"].rsplit("/", 1)[0] if "/" in item["rel_path"] else ""
            sub_cid, dir_exists = _ensure_remote_dir(
                client, listing_cache, dir_cids, target_cid, rel_dir, dry_run
            )

            status = ""
            pickcode = ""
            error = ""
            if dir_exists:
                existing = _listing(client, listing_cache, sub_cid)["files"].get(item["name"])
                if existing is not None and _to_int(existing.get("size"), default=-1) == item["size"]:
                    status = "dry_exists" if dry_run else "skipped_exists"
                    pickcode = str(existing.get("pickcode") or "")

            if not status:
                if dry_run:
                    status, pickcode, error = _dry_check(
                        client, item["path"], item["name"], item["size"], sha1, sub_cid
                    )
                else:
                    result = client.upload_file(
                        str(item["path"]), sub_cid,
                        hashed=hashed, rapid_only=not upload_fallback,
                    ) or {}
                    mode = str(result.get("mode") or "")
                    pickcode = str(result.get("pickcode") or "")
                    sha1 = str(result.get("sha1") or sha1)
                    preid = str(result.get("preid") or preid)
                    if mode == "rapid":
                        status = "rapid_ok"
                    elif mode == "uploaded":
                        status = "uploaded"
                    elif mode == "need_upload":
                        status = "need_upload"
                    else:
                        status = "failed"
                        error = f"upload_file 返回未知 mode：{mode or '（空）'}"
                    if status in ("rapid_ok", "uploaded"):
                        _listing(client, listing_cache, sub_cid)["files"][item["name"]] = {
                            "name": item["name"], "size": item["size"],
                            "pickcode": pickcode, "sha1": sha1,
                        }

            if (
                status in ("rapid_ok", "uploaded", "skipped_exists")
                and delete_source
                and not dry_run
            ):
                try:
                    os.remove(item["path"])
                except OSError as exc:
                    note = f"源文件删除失败：{exc}"
                    error = f"{error}；{note}" if error else note

            record(item, status, sha1, preid, pickcode, error, duration_ms())
        except Exception as exc:  # noqa: BLE001 - 单文件失败不中断整轮
            record(item, "failed", sha1, preid, "", str(exc)[:500], duration_ms())

    prefix = "预演：" if dry_run else ""
    message = (
        f"{prefix}共 {counters['total']} 个文件：秒传 {counters['rapid_ok']}，"
        f"上传 {counters['uploaded']}，跳过 {counters['skipped']}"
        f"（含增量跳过 {incremental_skipped}），待上传 {counters['need_upload']}，"
        f"失败 {counters['failed']}"
    )
    if counters["failed"]:
        message += f"；有 {counters['failed']} 个文件失败，详见历史记录"
    return _finish_rapid_run(db, task, run_id, "completed", message, counters)


# ---------------------------------------------------------------------------
# 秒传码导入 / 导出
# ---------------------------------------------------------------------------
def import_codes(db: Database, settings, text: str, target_cid: str,
                 target_path: str, client_factory=None) -> dict:
    """导入秒传码：逐条 rapid_init 查命中并落历史（task_id/run_id 为空）。

    返回 {"results": [{name,size,sha1,preid,status,pickcode,error}...],
    "errors": [...]}。登录过期时 results 为空、errors 含登录提示。
    status 7（需二次验证）无本地文件无法算 sign_val → need_upload。
    """
    codes, errors = _parse_codes(text or "")
    errors = [str(e) for e in (errors or [])]
    results: list[dict] = []

    try:
        client = _client(settings, client_factory)
    except Exception as exc:  # noqa: BLE001
        return {"results": [], "errors": [*errors, f"115 未登录或客户端初始化失败：{exc}"]}

    login_error = _login_error_message(client)
    if login_error:
        return {"results": [], "errors": [*errors, login_error]}

    for code in codes or []:
        name = str(code.get("name") or "")
        size = _to_int(code.get("size"))
        sha1 = str(code.get("sha1") or "")
        preid = str(code.get("preid") or "")
        started = time.monotonic()
        status = "failed"
        pickcode = ""
        error = ""
        try:
            res = client.rapid_init(
                filename=name, size=size, sha1=sha1, pid=str(target_cid),
                sign_key="", sign_val="",
            ) or {}
            st = _to_int(res.get("status"), default=0)
            if st == 2:
                status = "rapid_ok"
                pickcode = str(res.get("pickcode") or "")
            elif st == 1:
                status = "need_upload"
            elif st == 7:
                status = "need_upload"
                error = "需二次验证，无本地文件无法完成"
            else:
                status = "failed"
                error = f"rapid_init 返回未知状态 {st}"
        except Exception as exc:  # noqa: BLE001
            status = "failed"
            error = str(exc)[:500]
        duration_ms = int((time.monotonic() - started) * 1000)
        add_rapid_history(
            db,
            run_id=None,
            task_id=None,
            file_name=name,
            rel_path=name,
            size=size,
            sha1=sha1,
            preid=preid,
            status=status,
            target_path=_join_target(str(target_path or ""), name),
            pickcode=pickcode,
            duration_ms=duration_ms,
            error=error,
        )
        results.append(
            {
                "name": name, "size": size, "sha1": sha1, "preid": preid,
                "status": status, "pickcode": pickcode, "error": error,
            }
        )
    return {"results": results, "errors": errors}


def export_codes(db: Database, task_id: int | None = None, limit: int = 500) -> str:
    """导出秒传码文本：成功记录（sha1/preid 齐全、按 sha1 去重）每行一条。"""
    rows = list_rapid_exportable(db, task_id=task_id, limit=limit)
    lines: list[str] = []
    for row in rows:
        lines.append(
            _make_code(
                str(row.get("file_name") or ""),
                _to_int(row.get("size")),
                str(row.get("sha1") or ""),
                str(row.get("preid") or ""),
            )
        )
    return "\n".join(lines) + ("\n" if lines else "")


# ---------------------------------------------------------------------------
# 清理任务执行
# ---------------------------------------------------------------------------
def run_clean_task(db: Database, settings, task_id: int, dry_run: bool = False,
                   client_factory=None) -> dict:
    """执行一轮清理任务，返回 clean_runs 记录 dict。

    dry_run 参数为真或任务 enabled=0 时强制预演（不删任何东西）。
    任务不存在抛 ValueError；同任务已在运行时返回已有 running 记录。
    """
    task = get_clean_task(db, task_id)
    if task is None:
        raise ValueError(f"清理任务不存在：{task_id}")
    task_id = int(task["id"])
    effective_dry = bool(dry_run) or not _truthy(task.get("enabled"))
    lock = _lock_for(f"clean:{task_id}")
    if not lock.acquire(blocking=False):
        existing = get_running_clean_run(db, task_id)
        if existing is not None:
            return {**existing, "already_running": True}
        return {
            "id": None, "task_id": task_id, "status": "running",
            "message": "任务正在运行", "already_running": True,
        }
    try:
        stale = get_running_clean_run(db, task_id)
        if stale is not None:
            update_clean_run(
                db, int(stale["id"]), status="failed", finished_at=now_iso(),
                message="运行中断（进程重启或异常退出），已标记失败",
            )
        run_id = create_clean_run(db, task_id, dry_run=1 if effective_dry else 0)
        try:
            return _execute_clean_run(db, settings, task, run_id, effective_dry, client_factory)
        except Exception as exc:  # noqa: BLE001
            try:
                update_clean_run(
                    db, run_id, status="failed", finished_at=now_iso(),
                    message=str(exc)[:500],
                )
            except Exception:
                pass
            run = get_clean_run(db, run_id)
            return run or {"id": run_id, "task_id": task_id, "status": "failed",
                           "message": str(exc)[:500]}
    finally:
        lock.release()


def _finish_clean_run(db: Database, task: dict, run_id: int, status: str,
                      message: str, counts: dict | None = None) -> dict:
    fields: dict = {"status": status, "finished_at": now_iso(), "message": message}
    if counts:
        fields.update(counts)
    update_clean_run(db, run_id, fields)
    if status == "completed":
        try:
            update_clean_task(
                db, int(task["id"]),
                last_run_date=datetime.now().astimezone().date().isoformat(),
            )
        except Exception:
            pass
    run = get_clean_run(db, run_id)
    return run or {"id": run_id, "task_id": int(task["id"]), "status": status,
                   "message": message}


def _collect_remote_dirs(client, root_cid: str):
    """遍历 root 子树收集目录信息，返回 (dirs, truncated, errors)。

    dirs: cid -> {cid,parent,name,depth,path,files,children:[cid...]}。
    深度上限 10、总目录数上限 5000；未展开的子目录不进 dirs，
    父目录的空判定因此为假（保守不删）。root 清单失败抛异常（整轮失败）。
    """
    dirs: dict[str, dict] = {}
    errors: list[str] = []
    truncated = False
    stack: list[tuple[str, str, int, str]] = [(str(root_cid), "", 0, "")]
    queued = 1
    while stack:
        cid, parent, depth, path = stack.pop()
        if cid in dirs:
            continue
        try:
            items = client.list_all(cid) or []
        except Exception as exc:  # noqa: BLE001
            if cid == str(root_cid):
                raise
            errors.append(f"目录 {path or cid} 清单获取失败，已按非空处理：{exc}")
            dirs[cid] = {
                "cid": cid, "parent": parent, "name": path.rsplit("/", 1)[-1],
                "depth": depth, "path": path, "files": 1, "children": [],
            }
            continue
        files = 0
        children: list[tuple[str, str]] = []
        for item in items:
            if _truthy(item.get("is_dir")):
                children.append((str(item.get("fid") or ""), str(item.get("name") or "")))
            else:
                files += 1
        dirs[cid] = {
            "cid": cid, "parent": parent,
            "name": path.rsplit("/", 1)[-1] if path else "",
            "depth": depth, "path": path, "files": files,
            "children": [child_cid for child_cid, _ in children],
        }
        if depth >= _MAX_CLEAN_DEPTH:
            if children:
                truncated = True
            continue
        for child_cid, child_name in children:
            if not child_cid:
                truncated = True
                continue
            if queued >= _MAX_CLEAN_DIRS:
                truncated = True
                continue
            queued += 1
            child_path = f"{path}/{child_name}" if path else child_name
            stack.append((child_cid, cid, depth + 1, child_path))
    return dirs, truncated, errors


def _execute_clean_run(db: Database, settings, task: dict, run_id: int,
                       dry_run: bool, client_factory=None) -> dict:
    root_cid = str(task.get("root_cid") or "")
    max_delete = _to_int(task.get("max_delete"), default=200)
    if max_delete < 0:
        max_delete = 0
    counts = {"recycle_count": 0, "recycle_cleaned": 0,
              "empty_dirs_found": 0, "empty_dirs_deleted": 0}
    notes: list[str] = []
    prefix = "预演：" if dry_run else ""

    try:
        client = _client(settings, client_factory)
    except Exception as exc:  # noqa: BLE001
        return _finish_clean_run(
            db, task, run_id, "failed",
            f"115 未登录或客户端初始化失败（可能登录过期）：{exc}", counts,
        )

    login_error = _login_error_message(client)
    if login_error:
        return _finish_clean_run(db, task, run_id, "failed", login_error, counts)

    if not root_cid:
        return _finish_clean_run(db, task, run_id, "failed", "任务未配置 root_cid", counts)

    # ---- 回收站 ----
    if _truthy(task.get("clean_recycle"), default=True):
        try:
            recycle_n = _to_int(client.recycle_count())
            counts["recycle_count"] = recycle_n
            if not dry_run and recycle_n > 0:
                client.recycle_clean()
                counts["recycle_cleaned"] = recycle_n
            notes.append(
                f"回收站 {recycle_n} 项"
                + (f"，已清空 {counts['recycle_cleaned']} 项" if counts["recycle_cleaned"] else "")
            )
        except Exception as exc:  # noqa: BLE001
            notes.append(f"回收站处理失败：{exc}")
    else:
        notes.append("回收站清理未启用")

    # ---- 空目录 ----
    if _truthy(task.get("clean_empty_dirs"), default=True):
        try:
            dirs, truncated, collect_errors = _collect_remote_dirs(client, root_cid)
        except Exception as exc:  # noqa: BLE001
            notes.append(f"空目录扫描失败：{exc}")
            return _finish_clean_run(
                db, task, run_id, "failed", prefix + "；".join(notes), counts
            )
        notes.extend(collect_errors)
        if truncated:
            notes.append(
                f"目录扫描达到上限（深度 {_MAX_CLEAN_DEPTH} / 总数 {_MAX_CLEAN_DIRS}），"
                "未展开目录按非空处理"
            )
        empty: dict[str, bool] = {}
        for cid in sorted(dirs, key=lambda c: -dirs[c]["depth"]):
            info = dirs[cid]
            empty[cid] = info["files"] == 0 and all(
                empty.get(child, False) for child in info["children"]
            )
        candidates = [
            dirs[cid] for cid in dirs
            if cid != root_cid and empty.get(cid)
        ]
        candidates.sort(key=lambda d: (-d["depth"], d["path"]))
        counts["empty_dirs_found"] = len(candidates)

        if dry_run:
            would = min(len(candidates), max_delete)
            notes.append(f"发现空目录 {len(candidates)} 个，预演将删除 {would} 个")
            if len(candidates) > max_delete:
                notes.append(f"超过单轮上限 {max_delete} 个，剩余下轮处理")
        else:
            deleted = 0
            recheck_skipped = 0
            for info in candidates:
                if deleted >= max_delete:
                    break
                cid = info["cid"]
                if cid == root_cid:
                    continue  # 安全边界：绝不删 root 本身
                try:
                    recheck = client.list_dir(cid) or {}
                    recheck_count = recheck.get("count")
                    if recheck_count is None:
                        recheck_count = len(recheck.get("items") or [])
                    if _to_int(recheck_count, default=1) != 0:
                        recheck_skipped += 1
                        continue
                    client.delete_items([cid])
                    deleted += 1
                except Exception as exc:  # noqa: BLE001
                    notes.append(f"删除空目录 {info['path'] or cid} 失败：{exc}")
            counts["empty_dirs_deleted"] = deleted
            notes.append(
                f"发现空目录 {len(candidates)} 个，已删除 {deleted} 个"
            )
            if recheck_skipped:
                notes.append(f"{recheck_skipped} 个目录复查时已非空，未删除")
            if len(candidates) > max_delete:
                notes.append(
                    f"空目录数超过单轮上限 {max_delete} 个，剩余下轮处理"
                )
    else:
        notes.append("空目录清理未启用")

    return _finish_clean_run(db, task, run_id, "completed", prefix + "；".join(notes), counts)


# ---------------------------------------------------------------------------
# 到期判定与调度汇总
# ---------------------------------------------------------------------------
def _parse_iso(value: object) -> datetime | None:
    if value is None or value == "":
        return None
    if isinstance(value, datetime):
        return value if value.tzinfo else value.replace(tzinfo=timezone.utc)
    try:
        parsed = datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=timezone.utc)


def _now_instant(now: datetime | None) -> datetime:
    """把 now 归一为 aware 时刻：naive 按本地时区解释。"""
    if now is None:
        return datetime.now(timezone.utc)
    if now.tzinfo is None:
        return now.astimezone(timezone.utc)
    return now


def _now_local(now: datetime | None) -> datetime:
    """把 now 归一为本地墙钟时间：naive 原样视为本地时间。"""
    if now is None:
        return datetime.now().astimezone()
    if now.tzinfo is None:
        return now
    return now.astimezone()


def is_rapid_due(task: dict, now: datetime | None = None) -> bool:
    """秒传到期判定：enabled 且 interval_minutes>0，且距 last_run_at 已达间隔。"""
    if not _truthy(task.get("enabled")):
        return False
    interval = _to_int(task.get("interval_minutes"))
    if interval <= 0:
        return False
    last = _parse_iso(task.get("last_run_at"))
    if last is None:
        return True
    return _now_instant(now) >= last + timedelta(minutes=interval)


def _parse_daily_time(value: object) -> dtime | None:
    text = str(value or "").strip()
    if not text:
        return None
    parts = text.split(":")
    try:
        hour = int(parts[0])
        minute = int(parts[1]) if len(parts) > 1 else 0
        second = int(parts[2]) if len(parts) > 2 else 0
    except (ValueError, IndexError):
        return None
    if not (0 <= hour <= 23 and 0 <= minute <= 59 and 0 <= second <= 59):
        return None
    return dtime(hour, minute, second)


def is_clean_due(task: dict, now: datetime | None = None) -> bool:
    """清理到期判定：enabled 且当前本地时间 ≥ daily_time 且今日未运行。"""
    if not _truthy(task.get("enabled")):
        return False
    daily = _parse_daily_time(task.get("daily_time"))
    if daily is None:
        return False
    local_now = _now_local(now)
    if str(task.get("last_run_date") or "") == local_now.date().isoformat():
        return False
    return local_now.time() >= daily


def due_rapid_tasks(db: Database, now: datetime | None = None) -> list[dict]:
    """当前到期的秒传任务列表（enabled 且达到间隔）。"""
    return [task for task in list_rapid_tasks(db) if is_rapid_due(task, now)]


def due_clean_tasks(db: Database, now: datetime | None = None) -> list[dict]:
    """当前到期的清理任务列表（enabled 且过 daily_time 且今日未跑）。"""
    return [task for task in list_clean_tasks(db) if is_clean_due(task, now)]


def run_due(db: Database, settings, client_factory=None,
            now: datetime | None = None) -> dict:
    """跑所有到期任务（秒传 + 清理），返回汇总 dict（供调度线程调用）。

    单任务异常不影响其他任务；每项结果为对应 run 记录 dict。
    """
    current = now or datetime.now().astimezone()
    rapid_results: list[dict] = []
    for task in due_rapid_tasks(db, current):
        try:
            rapid_results.append(
                run_rapid_task(db, settings, int(task["id"]), client_factory=client_factory)
            )
        except Exception as exc:  # noqa: BLE001
            rapid_results.append(
                {"task_id": task.get("id"), "status": "failed", "message": str(exc)[:500]}
            )
    clean_results: list[dict] = []
    for task in due_clean_tasks(db, current):
        try:
            clean_results.append(
                run_clean_task(db, settings, int(task["id"]), client_factory=client_factory)
            )
        except Exception as exc:  # noqa: BLE001
            clean_results.append(
                {"task_id": task.get("id"), "status": "failed", "message": str(exc)[:500]}
            )
    return {
        "rapid": rapid_results,
        "clean": clean_results,
        "rapid_ran": len(rapid_results),
        "clean_ran": len(clean_results),
        "ran": len(rapid_results) + len(clean_results),
    }


def rapid_scheduler_loop(db: Database, settings, stop_event: threading.Event,
                         tick_sec: float = 60.0, client_factory=None) -> None:
    """后台调度线程：周期调用 run_due。stop_event 置位即退出。"""
    while not stop_event.is_set():
        try:
            run_due(db, settings, client_factory=client_factory)
        except Exception:
            pass  # 调度异常不退出线程，下一轮重试
        stop_event.wait(tick_sec)
