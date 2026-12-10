"""下载暂存上云（CD2 替代三期）：监视本地暂存目录，秒传到 115。

链路：下载整理工具 整理目标改为 NAS 本地暂存目录（settings
``staging_dir``，默认 /data/staging）→ 本模块周期扫描暂存 →
文件稳定后逐个秒传（rapid upload）到 115 ``staging_target_dir``
（默认 Tesee）→ 列表核实落盘（同名+大小一致）→ 删除本地暂存
文件 → 现有归档链路（API 列举 Tesee→识别→移动）照常处理。
CD2 挂载不再参与下载整理链路。

- 稳定门：mtime 距今超过 ``staging_stable_sec``（默认 120s），
  或大小+mtime 连续两轮扫描不变，才处理（避免 MP 整理未完成
  就上传）。隐藏文件与临时后缀（.part/.tmp/.!qB 等）跳过。
- 同名冲突：Tesee 已有同名同大小（sha1 可比时再比 sha1）
  视为已上传，删本地；同名不同大小改名加时间戳后缀上传，
  不覆盖云端。
- 失败重试：记 staging_uploads 表，指数退避（60s 起、翻倍、
  上限 30 分钟），达到 ``staging_max_attempts``（默认 5）标
  failed 并 TG 通知一次（设置页可手动重试重置）。单文件失败
  不阻塞后续文件；上传串行（并发 1），配合 115 全局节流。
- 空间守卫：暂存所在文件系统剩余空间低于
  ``staging_min_free_gb``（默认 5GB）时整轮暂停并 TG 告警
  一次（恢复后自动继续）；单文件大于剩余空间时跳过该文件
  并告警（同一告警周期只发一次）。
- 核实：上传后列表核实最多 3 次（间隔 1s）；核实不到视为
  失败走重试（下轮会先命中同名同大小判定，不重复上传流量
  ——秒传命中本身也不产生流量）。

115 请求经异步适配客户端（全局串行节流
``p115_min_interval_sec``）；OSS 数据传输不受节流影响。
"""

from __future__ import annotations

import asyncio
import logging
import os
import shutil
import time
from pathlib import Path
from typing import Any

from .db import now_iso

logger = logging.getLogger("mymedia.staging")

#: 下载器/整理过程的临时后缀（小写比对，含双后缀如 .mkv.part）。
TEMP_SUFFIXES = (
    ".part", ".tmp", ".temp", ".!qb", ".crdownload", ".download",
    ".aria2", ".bc!", ".td", ".xltd", ".opdownload", ".partial",
    ".incomplete", ".filepart", ".swp", ".downloading", ".unfinished",
)

_VERIFY_ATTEMPTS = 3
_VERIFY_DELAY_SEC = 1.0
_RETRY_BASE_SEC = 60.0
_RETRY_MAX_SEC = 1800.0
_DONE_KEEP_SEC = 7 * 24 * 3600


# ---------------------------------------------------------------------------
# 设置读取
# ---------------------------------------------------------------------------

def _sget(settings: Any, key: str, default: str = "") -> str:
    if settings is None:
        return default
    try:
        from .settings_center import sget

        return sget(settings, key, default)
    except Exception:
        try:
            value = settings.get(key, default)
        except Exception:
            return default
        return default if value is None else str(value)


def _sset(settings: Any, key: str, value: Any) -> None:
    if settings is None:
        return
    try:
        from .settings_center import sset

        sset(settings, key, value)
    except Exception:
        try:
            settings.set(key, value)
        except Exception:
            pass


def _sget_bool(settings: Any, key: str, default: bool) -> bool:
    raw = _sget(settings, key, "").strip().lower()
    if raw in ("1", "true", "yes", "on", "y"):
        return True
    if raw in ("0", "false", "no", "off", "n"):
        return False
    return default


def _sget_float(settings: Any, key: str, default: float) -> float:
    try:
        return float(_sget(settings, key, "") or default)
    except (TypeError, ValueError):
        return default


def _sget_int(settings: Any, key: str, default: int) -> int:
    try:
        return int(float(_sget(settings, key, "") or default))
    except (TypeError, ValueError):
        return default


def staging_enabled(settings: Any) -> bool:
    return _sget_bool(settings, "staging_enabled", True)


def staging_interval_sec(settings: Any) -> float:
    return max(10.0, _sget_float(settings, "staging_interval_sec", 60.0))


# ---------------------------------------------------------------------------
# 文件判定
# ---------------------------------------------------------------------------

def is_temp_name(name: str) -> bool:
    """隐藏文件或临时后缀（下载/整理中间产物）→ 跳过。"""
    base = str(name or "")
    if not base or base.startswith("."):
        return True
    lower = base.lower()
    if lower.endswith("~"):
        return True
    return any(lower.endswith(suffix) for suffix in TEMP_SUFFIXES)


def _iter_staging_files(root: Path) -> list[Path]:
    files: list[Path] = []
    if not root.is_dir():
        return files
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if not d.startswith(".")]
        for name in filenames:
            if is_temp_name(name):
                continue
            path = Path(dirpath) / name
            try:
                if path.is_symlink() or not path.is_file():
                    continue
            except OSError:
                continue
            files.append(path)
    return sorted(files)


# ---------------------------------------------------------------------------
# staging_uploads 表
# ---------------------------------------------------------------------------

def ensure_table(db: Any) -> None:
    db.executescript(
        """
        CREATE TABLE IF NOT EXISTS staging_uploads (
            id             INTEGER PRIMARY KEY AUTOINCREMENT,
            path           TEXT NOT NULL UNIQUE,
            rel_path       TEXT NOT NULL DEFAULT '',
            name           TEXT NOT NULL DEFAULT '',
            size           INTEGER NOT NULL DEFAULT 0,
            sha1           TEXT NOT NULL DEFAULT '',
            status         TEXT NOT NULL DEFAULT 'pending',
            attempts       INTEGER NOT NULL DEFAULT 0,
            last_error     TEXT NOT NULL DEFAULT '',
            next_retry_at  REAL NOT NULL DEFAULT 0,
            first_seen_at  REAL NOT NULL DEFAULT 0,
            last_size      INTEGER NOT NULL DEFAULT -1,
            last_mtime     REAL NOT NULL DEFAULT 0,
            cloud_name     TEXT NOT NULL DEFAULT '',
            pickcode       TEXT NOT NULL DEFAULT '',
            notified       INTEGER NOT NULL DEFAULT 0,
            created_at     TEXT NOT NULL DEFAULT '',
            updated_at     TEXT NOT NULL DEFAULT ''
        );
        """
    )


def _row_for(db: Any, path: str) -> dict | None:
    return db.query_one(
        "SELECT * FROM staging_uploads WHERE path=?", (path,))


def _upsert_row(db: Any, path: str, rel_path: str, name: str,
                size: int, mtime: float, now: float) -> dict:
    row = _row_for(db, path)
    ts = now_iso()
    if row is None:
        db.execute(
            "INSERT INTO staging_uploads (path, rel_path, name, size,"
            " status, first_seen_at, last_size, last_mtime,"
            " created_at, updated_at) VALUES (?,?,?,?, 'pending',"
            " ?,?,?,?,?)",
            (path, rel_path, name, size, now, size, mtime, ts, ts),
        )
        return _row_for(db, path) or {}
    # 大小或 mtime 变了说明文件还在写：重置稳定判定与退避
    changed = (int(row.get("last_size") or -1) != size
               or float(row.get("last_mtime") or 0) != mtime)
    if changed:
        db.execute(
            "UPDATE staging_uploads SET size=?, last_size=?,"
            " last_mtime=?, first_seen_at=?, updated_at=?"
            " WHERE path=?",
            (size, size, mtime, now, ts, path),
        )
    else:
        db.execute(
            "UPDATE staging_uploads SET size=?, updated_at=?"
            " WHERE path=?",
            (size, ts, path),
        )
    return _row_for(db, path) or {}


def _is_stable(row: dict, size: int, mtime: float, now: float,
               stable_sec: float) -> bool:
    if size <= 0:
        return False
    if now - mtime >= stable_sec:
        return True
    # 两轮不变：上一轮记录的 size+mtime 与本轮一致，且首次
    # 发现不在本轮（first_seen_at < now 由调用方保证语义：
    # _upsert_row 对变化文件会把 first_seen_at 刷到本轮）
    return (
        int(row.get("last_size") or -1) == size
        and float(row.get("last_mtime") or 0) == mtime
        and float(row.get("first_seen_at") or 0) < now
    )


def _mark(db: Any, path: str, **fields: Any) -> None:
    if not fields:
        return
    fields["updated_at"] = now_iso()
    cols = ", ".join(f"{key}=?" for key in fields)
    db.execute(
        f"UPDATE staging_uploads SET {cols} WHERE path=?",
        (*fields.values(), path),
    )


def _retry_delay(attempts: int) -> float:
    return min(_RETRY_BASE_SEC * (2 ** max(0, attempts - 1)),
               _RETRY_MAX_SEC)


def list_uploads(db: Any, limit: int = 100) -> list[dict]:
    ensure_table(db)
    return db.query_all(
        "SELECT * FROM staging_uploads ORDER BY"
        " CASE status WHEN 'failed' THEN 0 WHEN 'pending' THEN 1"
        " WHEN 'uploading' THEN 2 ELSE 3 END, updated_at DESC"
        " LIMIT ?",
        (int(limit),),
    )


def reset_failed(db: Any, upload_id: int | None = None) -> int:
    """手动重试：重置 failed 行的 attempts/退避/通知标记。"""
    ensure_table(db)
    if upload_id:
        return db.execute(
            "UPDATE staging_uploads SET status='pending', attempts=0,"
            " next_retry_at=0, notified=0, last_error='', updated_at=?"
            " WHERE id=? AND status='failed'",
            (now_iso(), int(upload_id)),
        )
    return db.execute(
        "UPDATE staging_uploads SET status='pending', attempts=0,"
        " next_retry_at=0, notified=0, last_error='', updated_at=?"
        " WHERE status='failed'",
        (now_iso(),),
    )


# ---------------------------------------------------------------------------
# 通知
# ---------------------------------------------------------------------------

async def _default_notifier(settings: Any, text: str) -> bool:
    try:
        from .notify import tg_event_enabled, tg_send
        from .settings_center import sget, sget_secret

        if not tg_event_enabled(settings, "download"):
            return False
        return await tg_send(
            sget_secret(settings, "tg_bot_token"),
            sget(settings, "tg_chat_id", ""),
            text,
        )
    except Exception:
        logger.exception("暂存上云 TG 通知失败")
        return False


# ---------------------------------------------------------------------------
# 云端核对
# ---------------------------------------------------------------------------

def _entry_name(entry: Any) -> str:
    return str(getattr(entry, "name", "") or "")


def _entry_size(entry: Any) -> int:
    try:
        return int(getattr(entry, "size", 0) or 0)
    except (TypeError, ValueError):
        return 0


def _entry_is_dir(entry: Any) -> bool:
    return bool(getattr(entry, "is_dir", False))


def _entry_sha1(entry: Any) -> str:
    raw = getattr(entry, "raw", None)
    if isinstance(raw, dict):
        return str(raw.get("sha1") or "").upper()
    return ""


def _find_cloud_file(entries: list, name: str) -> Any | None:
    for entry in entries:
        if not _entry_is_dir(entry) and _entry_name(entry) == name:
            return entry
    return None


def _same_cloud_file(entry: Any, size: int, sha1: str = "") -> bool:
    if _entry_size(entry) != size:
        return False
    cloud_sha1 = _entry_sha1(entry)
    if sha1 and cloud_sha1:
        return cloud_sha1 == sha1.upper()
    return True


def _renamed_cloud_name(name: str, taken: set[str], now: float) -> str:
    stem, dot, suffix = name.rpartition(".")
    if not dot or not stem:
        stem, suffix = name, ""
    else:
        suffix = "." + suffix
    stamp = time.strftime("%Y%m%d%H%M%S", time.localtime(now))
    candidate = f"{stem} (staging-{stamp}){suffix}"
    counter = 2
    while candidate in taken:
        candidate = f"{stem} (staging-{stamp}-{counter}){suffix}"
        counter += 1
    return candidate


# ---------------------------------------------------------------------------
# 主流程
# ---------------------------------------------------------------------------

async def run_staging_once(
    db: Any,
    settings: Any,
    *,
    client: Any = None,
    notifier: Any = None,
    now: float | None = None,
    disk_usage_fn: Any = None,
    verify_delay_sec: float = _VERIFY_DELAY_SEC,
) -> dict[str, Any]:
    """跑一轮暂存扫描+上传，返回汇总 dict（不抛异常）。"""
    now = time.time() if now is None else float(now)
    summary: dict[str, Any] = {
        "scanned": 0, "uploaded": 0, "already": 0, "unstable": 0,
        "failed": 0, "skipped_retry_wait": 0, "paused_space": False,
        "skipped_space": 0, "errors": [],
    }
    if not staging_enabled(settings):
        summary["disabled"] = True
        return summary

    ensure_table(db)
    root = Path(_sget(settings, "staging_dir", "/data/staging")
                or "/data/staging")
    target_dir = _sget(settings, "staging_target_dir", "Tesee") or "Tesee"
    stable_sec = max(0.0, _sget_float(settings, "staging_stable_sec", 120.0))
    min_free_gb = max(0.0, _sget_float(settings, "staging_min_free_gb", 5.0))
    max_attempts = max(1, _sget_int(settings, "staging_max_attempts", 5))
    usage_fn = disk_usage_fn or shutil.disk_usage
    notify = notifier or (
        lambda text: _default_notifier(settings, text))

    try:
        root.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        summary["errors"].append(f"暂存目录不可用：{exc}")
        _finish_run(settings, summary)
        return summary

    # 清理过期 done 行与本地已不存在的 pending 行
    _prune_rows(db, root, now)

    # 空间守卫（整轮）
    try:
        free_bytes = int(usage_fn(str(root)).free)
    except Exception:
        free_bytes = -1
    if free_bytes >= 0 and free_bytes < min_free_gb * 1024 ** 3:
        summary["paused_space"] = True
        await _space_alert(settings, notify, active=True,
                           free_bytes=free_bytes,
                           min_free_gb=min_free_gb)
        _finish_run(settings, summary)
        return summary
    await _space_alert(settings, notify, active=False,
                       free_bytes=max(free_bytes, 0),
                       min_free_gb=min_free_gb)

    files = _iter_staging_files(root)
    summary["scanned"] = len(files)
    if not files:
        _finish_run(settings, summary)
        return summary

    if client is None:
        from .tesee.clients.p115 import P115Client

        client = P115Client(settings)

    target_cid: str | None = None
    cloud_entries: list | None = None

    for path in files:
        try:
            stat = path.stat()
        except OSError:
            continue
        size, mtime = int(stat.st_size), float(stat.st_mtime)
        rel_path = str(path.relative_to(root))
        row = _upsert_row(db, str(path), rel_path, path.name,
                          size, mtime, now)
        status = str(row.get("status") or "pending")
        if status == "done":
            continue
        if status == "failed":
            continue
        if float(row.get("next_retry_at") or 0) > now:
            summary["skipped_retry_wait"] += 1
            continue
        if not _is_stable(row, size, mtime, now, stable_sec):
            summary["unstable"] += 1
            continue
        # 单文件大于剩余空间：跳过并告警（同一周期一次）
        if free_bytes >= 0 and size > free_bytes:
            summary["skipped_space"] += 1
            await _space_alert(
                settings, notify, active=True, free_bytes=free_bytes,
                min_free_gb=min_free_gb,
                detail=f"文件「{path.name}」（{size / 1024 ** 3:.2f}GB）"
                       f"大于暂存盘剩余空间，已跳过")
            continue

        try:
            if target_cid is None:
                target_cid = await client.get_dir_id(target_dir)
                cloud_entries = await client.list_dir(target_cid)
            outcome = await _upload_one(
                db, client, path, size, target_cid,
                cloud_entries or [], now, verify_delay_sec)
            if outcome["cloud_entries"] is not None:
                cloud_entries = outcome["cloud_entries"]
        except Exception as exc:  # 单文件失败不阻塞后续
            outcome = {"ok": False, "error": str(exc)[:300],
                       "cloud_entries": None}

        if outcome["ok"] and not _delete_local(path, root):
            outcome = {"ok": False, "error": "云端已落盘但本地删除失败",
                       "cloud_entries": outcome.get("cloud_entries")}

        if outcome["ok"]:
            summary["uploaded" if outcome.get("uploaded") else "already"] += 1
            _mark(db, str(path), status="done", last_error="",
                  cloud_name=outcome.get("cloud_name") or path.name,
                  pickcode=outcome.get("pickcode") or "",
                  sha1=outcome.get("sha1") or "")
            continue

        attempts = int(row.get("attempts") or 0) + 1
        error = outcome.get("error") or "上传失败"
        if attempts >= max_attempts:
            _mark(db, str(path), status="failed", attempts=attempts,
                  last_error=error, next_retry_at=0)
            summary["failed"] += 1
            if not int(row.get("notified") or 0):
                sent = await notify(
                    f"Tesee 暂存上云失败：{path.name}\n"
                    f"已重试 {attempts} 次仍失败：{error}\n"
                    "文件保留在暂存目录，可在设置中心「下载暂存上云」"
                    "手动重试。")
                _mark(db, str(path), notified=1 if sent else 0)
        else:
            _mark(db, str(path), status="pending", attempts=attempts,
                  last_error=error,
                  next_retry_at=now + _retry_delay(attempts))
            summary["failed"] += 1

    _finish_run(settings, summary)
    return summary


async def _upload_one(
    db: Any, client: Any, path: Path, size: int, target_cid: str,
    cloud_entries: list, now: float, verify_delay_sec: float,
) -> dict[str, Any]:
    """单文件：同名判定 → 上传 → 核实。返回 outcome dict。"""
    name = path.name
    existing = _find_cloud_file(cloud_entries, name)
    if existing is not None and _same_cloud_file(existing, size):
        return {"ok": True, "uploaded": False, "cloud_name": name,
                "pickcode": "", "sha1": _entry_sha1(existing),
                "cloud_entries": cloud_entries}

    cloud_name = name
    if existing is not None:
        taken = {_entry_name(e) for e in cloud_entries}
        cloud_name = _renamed_cloud_name(name, taken, now)

    _mark(db, str(path), status="uploading", cloud_name=cloud_name)
    result = await client.upload_file(
        str(path), target_cid,
        filename=cloud_name if cloud_name != name else None)
    sha1 = str((result or {}).get("sha1") or "").upper()
    pickcode = str((result or {}).get("pickcode") or "")

    # 列表核实落盘（同名+大小一致，最多 3 次）
    entries = cloud_entries
    for attempt in range(_VERIFY_ATTEMPTS):
        entries = await client.list_dir(target_cid)
        landed = _find_cloud_file(entries, cloud_name)
        if landed is not None and _same_cloud_file(landed, size, sha1):
            return {"ok": True, "uploaded": True,
                    "cloud_name": cloud_name, "pickcode": pickcode,
                    "sha1": sha1, "cloud_entries": entries}
        if attempt < _VERIFY_ATTEMPTS - 1 and verify_delay_sec > 0:
            await asyncio.sleep(verify_delay_sec)
    return {"ok": False, "error": "上传后列表核实未落盘",
            "cloud_entries": entries}


def _delete_local(path: Path, root: Path) -> bool:
    try:
        path.unlink()
    except OSError:
        logger.warning("暂存文件删除失败：%s", path)
        return False
    parent = path.parent
    while parent != root and root in parent.parents:
        try:
            parent.rmdir()  # 仅空目录成功
        except OSError:
            break
        parent = parent.parent
    return True


def _prune_rows(db: Any, root: Path, now: float) -> None:
    try:
        rows = db.query_all(
            "SELECT path, status, updated_at FROM staging_uploads")
    except Exception:
        return
    for row in rows:
        path = str(row.get("path") or "")
        status = str(row.get("status") or "")
        if status == "done":
            # done 行保留 7 天供状态页查看（updated_at 为 ISO 串，
            # 用文件不存在+年龄近似：done 且本地文件已删即可清，
            # 这里按 created 距今粗判不可靠，改查 first_seen_at）
            continue
        if path and not Path(path).exists():
            db.execute("DELETE FROM staging_uploads WHERE path=?",
                       (path,))
    # done 行按 first_seen_at 清理超过保留期的
    db.execute(
        "DELETE FROM staging_uploads WHERE status='done'"
        " AND first_seen_at > 0 AND first_seen_at < ?",
        (now - _DONE_KEEP_SEC,),
    )


async def _space_alert(settings: Any, notify: Any, *, active: bool,
                       free_bytes: int, min_free_gb: float,
                       detail: str = "") -> None:
    """空间告警一次/恢复清标记（settings 持久化跨重启）。"""
    was_active = _sget_bool(settings, "staging_space_alert_active", False)
    if active and not was_active:
        _sset(settings, "staging_space_alert_active", "1")
        text = (
            "Tesee 暂存上云空间告警：暂存盘剩余 "
            f"{free_bytes / 1024 ** 3:.2f}GB，低于下限 "
            f"{min_free_gb:g}GB，上传已暂停（空间恢复后自动继续）。")
        if detail:
            text += f"\n{detail}"
        await notify(text)
    elif not active and was_active:
        _sset(settings, "staging_space_alert_active", "0")
        await notify(
            "Tesee 暂存上云空间已恢复：剩余 "
            f"{free_bytes / 1024 ** 3:.2f}GB，上传自动继续。")


def _finish_run(settings: Any, summary: dict[str, Any]) -> None:
    _sset(settings, "staging_last_run_at", now_iso())
    if summary.get("paused_space"):
        text = "空间不足，上传暂停"
    elif summary.get("disabled"):
        text = "已关闭"
    else:
        text = (
            f"扫描 {summary.get('scanned', 0)}，上传 "
            f"{summary.get('uploaded', 0)}，已存在 "
            f"{summary.get('already', 0)}，未稳定 "
            f"{summary.get('unstable', 0)}，失败 "
            f"{summary.get('failed', 0)}")
    _sset(settings, "staging_last_result", text)
    logger.info("暂存上云一轮完成：%s", text)


def staging_status(db: Any, settings: Any) -> dict[str, Any]:
    """设置页状态：开关/目录/空间/待处理与失败列表。"""
    root = Path(_sget(settings, "staging_dir", "/data/staging")
                or "/data/staging")
    free_gb: float | None = None
    try:
        if root.is_dir():
            free_gb = shutil.disk_usage(str(root)).free / 1024 ** 3
    except Exception:
        free_gb = None
    rows = list_uploads(db)
    pending = [r for r in rows if r.get("status") in ("pending", "uploading")]
    failed = [r for r in rows if r.get("status") == "failed"]
    done = [r for r in rows if r.get("status") == "done"]
    return {
        "enabled": staging_enabled(settings),
        "dir": str(root),
        "dir_exists": root.is_dir(),
        "target_dir": _sget(settings, "staging_target_dir", "Tesee"),
        "interval_sec": staging_interval_sec(settings),
        "stable_sec": _sget_float(settings, "staging_stable_sec", 120.0),
        "min_free_gb": _sget_float(settings, "staging_min_free_gb", 5.0),
        "max_attempts": _sget_int(settings, "staging_max_attempts", 5),
        "free_gb": free_gb,
        "space_alert": _sget_bool(
            settings, "staging_space_alert_active", False),
        "last_run_at": _sget(settings, "staging_last_run_at", ""),
        "last_result": _sget(settings, "staging_last_result", ""),
        "pending": pending,
        "failed": failed,
        "done_recent": done[:10],
        "pending_count": len(pending),
        "failed_count": len(failed),
    }
