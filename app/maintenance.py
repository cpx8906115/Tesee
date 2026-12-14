"""日志与数据清理：可清理项清单、预览、执行与每日自动维护。

可清理项（设置中心「系统 → 日志与数据清理」）：

- 应用日志文件：data 下 *.log 与 logs/ 目录；一键清理为原位
  截断（保留文件与正在写入的句柄兼容），每日任务对超过
  10MB 的日志做轮转（保留尾部 1MB）；
- 归档历史 history、转存记录 tesee_transfers、暂存记录
  staging_uploads（仅 done/failed 终态）、STRM 同步运行记录
  sync_runs（子系统已退役，留表清存量）、设置审计 settings_audit、
  设置快照 settings_snapshots（保留最新一份供回滚）、追更任务状态
  tesee_tasks（last_run/next_run 均过期才删）：按 log_retention_days
  （默认 90）删除保留期之前的行；保留天数 <=0 时不删历史类
  （settings_audit 中内部心跳键的存量行除外，属审计噪音可清）；
- 发现页缓存 mp_discover_cache：删过期行（expires_at 已过）；
- 直链缓存 url_cache：删过期行；
- 孤儿删除清单 manifest：删超过保留期的
  media-images-orphan-manifest-*.json。

安全边界：不触碰配置、密钥、媒体库条目与播放记录；history
只删早于保留期的行。日期比较按 ISO 日期前缀（substr 1,10），
恰好等于保留期截止日的行保留。
"""

from __future__ import annotations

import logging
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

logger = logging.getLogger("mymedia.maintenance")

LOG_ROTATE_MAX_BYTES = 10 * 1024 * 1024
LOG_ROTATE_KEEP_BYTES = 1 * 1024 * 1024
DEFAULT_RETENTION_DAYS = 90


def _now(now: float | None = None) -> datetime:
    ts = time.time() if now is None else float(now)
    return datetime.fromtimestamp(ts, tz=timezone.utc)


def retention_days(settings: Any) -> int:
    try:
        return int(settings.get_int("log_retention_days",
                                    DEFAULT_RETENTION_DAYS))
    except Exception:
        return DEFAULT_RETENTION_DAYS


def _cutoff_date(days: int, now: float | None = None) -> str:
    return (_now(now) - timedelta(days=int(days))).date().isoformat()


def log_files(data_dir: str | Path) -> list[Path]:
    base = Path(data_dir)
    out: list[Path] = []
    if base.is_dir():
        out.extend(p for p in base.glob("*.log") if p.is_file())
        logs_dir = base / "logs"
        if logs_dir.is_dir():
            out.extend(p for p in logs_dir.rglob("*") if p.is_file())
    return sorted(out)


def _count(db: Any, sql: str, params: tuple = ()) -> int:
    try:
        rows = db.query_all(sql, params)
        return int(rows[0]["c"]) if rows else 0
    except Exception:
        return 0


def _delete(db: Any, sql: str, params: tuple = ()) -> int:
    try:
        return int(db.execute(sql, params) or 0)
    except Exception:
        logger.debug("清理删除失败：%s", sql, exc_info=True)
        return 0


# 保留期表（key, 标签, 时间列, 额外 WHERE, 额外参数个数=1 表示再传 cutoff）：
# sync_runs 子系统已退役只清存量；settings_snapshots 保留最新一份
# （回滚入口）；tesee_tasks 是任务状态而非历史，last_run 与 next_run
# 都早于保留期才删，避免误删仍在调度的任务状态。
_RETENTION_TABLES = (
    ("sync_runs", "STRM 同步运行记录", "started_at", "", False),
    ("settings_audit", "设置变更审计", "ts", "", False),
    ("settings_snapshots", "设置导入快照", "ts",
     "AND id <> (SELECT COALESCE(MAX(id), -1) FROM settings_snapshots)",
     False),
    ("tesee_tasks", "追更任务状态", "last_run",
     "AND (next_run='' OR substr(next_run,1,10)<?)", True),
)


def _heartbeat_audit_where() -> tuple[str, tuple]:
    """settings_audit 心跳存量行条件（内部状态键本不应进审计）。"""
    try:
        from .config import AUDIT_EXEMPT_KEYS
    except Exception:
        return "", ()
    keys = sorted(AUDIT_EXEMPT_KEYS)
    if not keys:
        return "", ()
    marks = ",".join("?" for _ in keys)
    return f"key IN ({marks})", tuple(keys)


def _retention_where(table: str, column: str, extra: str,
                     extra_cutoff: bool, cutoff: str) -> tuple[str, tuple]:
    where = f"{column}<>'' AND substr({column},1,10)<?"
    params: tuple = (cutoff,)
    if extra:
        where += f" {extra}"
        if extra_cutoff:
            params = (cutoff, cutoff)
    if table == "settings_audit":
        hb_where, hb_params = _heartbeat_audit_where()
        if hb_where:
            where = f"(({where}) OR {hb_where})"
            params = params + hb_params
    return where, params


def cleanup_inventory(
    db: Any, data_dir: str | Path, settings: Any,
    now: float | None = None,
) -> list[dict[str, Any]]:
    """可清理项清单 + 将删预览（行数/字节）。"""
    days = retention_days(settings)
    cutoff = _cutoff_date(days, now) if days > 0 else ""
    now_iso = _now(now).isoformat()
    now_ts = _now(now).timestamp()
    logs = log_files(data_dir)
    log_bytes = 0
    for p in logs:
        try:
            log_bytes += p.stat().st_size
        except OSError:
            pass
    items: list[dict[str, Any]] = [{
        "key": "log_files", "label": "应用日志文件",
        "detail": f"{len(logs)} 个文件（data/*.log 与 logs/），"
                  "清理为原位截断",
        "count": len(logs), "bytes": log_bytes,
    }]
    history_old = _count(
        db, "SELECT COUNT(*) c FROM history WHERE created<>'' "
            "AND substr(created,1,10)<?", (cutoff,)) if cutoff else 0
    items.append({
        "key": "history", "label": "归档历史",
        "detail": f"保留 {days} 天，删 {cutoff} 之前" if cutoff
                  else "保留天数 0：不清理",
        "count": history_old, "bytes": 0,
    })
    transfers_old = _count(
        db, "SELECT COUNT(*) c FROM tesee_transfers WHERE ts<>'' "
            "AND substr(ts,1,10)<?", (cutoff,)) if cutoff else 0
    items.append({
        "key": "transfers", "label": "转存记录",
        "detail": f"保留 {days} 天，删 {cutoff} 之前" if cutoff
                  else "保留天数 0：不清理",
        "count": transfers_old, "bytes": 0,
    })
    staging_old = _count(
        db, "SELECT COUNT(*) c FROM staging_uploads "
            "WHERE status IN ('done','failed') AND created_at<>'' "
            "AND substr(created_at,1,10)<?", (cutoff,)) if cutoff else 0
    items.append({
        "key": "staging", "label": "暂存上云记录",
        "detail": "仅 done/failed 终态行，待处理行不动",
        "count": staging_old, "bytes": 0,
    })
    discover_expired = _count(
        db, "SELECT COUNT(*) c FROM mp_discover_cache "
            "WHERE expires_at<>'' AND expires_at<?", (now_iso,))
    items.append({
        "key": "discover_cache", "label": "发现页缓存（过期行）",
        "detail": "expires_at 已过期的榜单缓存行",
        "count": discover_expired, "bytes": 0,
    })
    url_cache_expired = _count(
        db, "SELECT COUNT(*) c FROM url_cache "
            "WHERE expires_at IS NOT NULL AND expires_at<?", (now_ts,))
    items.append({
        "key": "url_cache", "label": "直链缓存（过期行）",
        "detail": "已过期的网盘直链缓存行",
        "count": url_cache_expired, "bytes": 0,
    })
    manifests = sorted(Path(data_dir).glob(
        "media-images-orphan-manifest-*.json"))
    manifest_old = 0
    manifest_bytes = 0
    if cutoff:
        for p in manifests:
            try:
                mdate = datetime.fromtimestamp(
                    p.stat().st_mtime, tz=timezone.utc).date().isoformat()
                manifest_bytes += p.stat().st_size
                if mdate < cutoff:
                    manifest_old += 1
            except OSError:
                continue
    slow_old = _count(
        db, "SELECT COUNT(*) c FROM slow_requests WHERE created<>'' "
            "AND substr(created,1,10)<?", (cutoff,)) if cutoff else 0
    items.append({
        "key": "slow_requests", "label": "慢请求记录",
        "detail": f"保留 {days} 天，删 {cutoff} 之前" if cutoff
                  else "保留天数 0：不清理",
        "count": slow_old, "bytes": 0,
    })
    for key, label, column, extra, extra_cutoff in _RETENTION_TABLES:
        if cutoff:
            where, params = _retention_where(
                key, column, extra, extra_cutoff, cutoff)
            count = _count(
                db, f"SELECT COUNT(*) c FROM {key} WHERE {where}", params)
            detail = f"保留 {days} 天，删 {cutoff} 之前"
            if key == "settings_snapshots":
                detail += "（最新一份保留）"
            elif key == "settings_audit":
                detail += "（含心跳存量行）"
        elif key == "settings_audit":
            hb_where, hb_params = _heartbeat_audit_where()
            count = _count(
                db, f"SELECT COUNT(*) c FROM settings_audit WHERE {hb_where}",
                hb_params) if hb_where else 0
            detail = "保留天数 0：仅清心跳存量行"
        else:
            count, detail = 0, "保留天数 0：不清理"
        items.append({"key": key, "label": label, "detail": detail,
                      "count": count, "bytes": 0})
    items.append({
        "key": "orphan_manifests", "label": "孤儿删除清单",
        "detail": f"共 {len(manifests)} 份 manifest，删保留期之前的",
        "count": manifest_old, "bytes": manifest_bytes,
    })
    return items


def _truncate_log(path: Path, keep_tail: int = 0) -> int:
    """原位截断日志，返回回收字节；keep_tail>0 时保留尾部字节。"""
    try:
        size = path.stat().st_size
    except OSError:
        return 0
    if size <= keep_tail:
        return 0
    try:
        if keep_tail > 0:
            with path.open("rb") as fh:
                fh.seek(size - keep_tail)
                tail = fh.read()
            with path.open("r+b") as fh:
                fh.seek(0)
                fh.write(tail)
                fh.truncate(len(tail))
            return size - len(tail)
        with path.open("r+b") as fh:
            fh.truncate(0)
        return size
    except OSError:
        logger.debug("日志截断失败：%s", path, exc_info=True)
        return 0


def rotate_logs(data_dir: str | Path) -> dict[str, int]:
    """每日轮转：超过 10MB 的日志保留尾部 1MB。"""
    rotated = 0
    reclaimed = 0
    for path in log_files(data_dir):
        try:
            if path.stat().st_size > LOG_ROTATE_MAX_BYTES:
                got = _truncate_log(path, keep_tail=LOG_ROTATE_KEEP_BYTES)
                if got:
                    rotated += 1
                    reclaimed += got
        except OSError:
            continue
    return {"rotated": rotated, "bytes_reclaimed": reclaimed}


def run_cleanup(
    db: Any, data_dir: str | Path, settings: Any,
    keys: list[str] | None = None, now: float | None = None,
) -> dict[str, dict[str, int]]:
    """执行清理（keys 为空=全部）；返回每项 {deleted, bytes}。"""
    days = retention_days(settings)
    cutoff = _cutoff_date(days, now) if days > 0 else ""
    now_iso = _now(now).isoformat()
    now_ts = _now(now).timestamp()
    wanted = set(keys) if keys else None

    def take(key: str) -> bool:
        return wanted is None or key in wanted

    results: dict[str, dict[str, int]] = {}
    if take("log_files"):
        freed = 0
        count = 0
        for path in log_files(data_dir):
            got = _truncate_log(path)
            if got:
                count += 1
                freed += got
        results["log_files"] = {"deleted": count, "bytes": freed}
    if take("history") and cutoff:
        results["history"] = {"deleted": _delete(
            db, "DELETE FROM history WHERE created<>'' "
                "AND substr(created,1,10)<?", (cutoff,)), "bytes": 0}
    if take("transfers") and cutoff:
        results["transfers"] = {"deleted": _delete(
            db, "DELETE FROM tesee_transfers WHERE ts<>'' "
                "AND substr(ts,1,10)<?", (cutoff,)), "bytes": 0}
    if take("staging") and cutoff:
        results["staging"] = {"deleted": _delete(
            db, "DELETE FROM staging_uploads "
                "WHERE status IN ('done','failed') AND created_at<>'' "
                "AND substr(created_at,1,10)<?", (cutoff,)), "bytes": 0}
    if take("discover_cache"):
        results["discover_cache"] = {"deleted": _delete(
            db, "DELETE FROM mp_discover_cache "
                "WHERE expires_at<>'' AND expires_at<?", (now_iso,)),
            "bytes": 0}
    if take("url_cache"):
        deleted = 0
        prune = getattr(db, "url_cache_prune_expired", None)
        if callable(prune):
            try:
                deleted = int(prune(now_ts) or 0)
            except Exception:
                deleted = 0
        else:
            deleted = _delete(
                db, "DELETE FROM url_cache "
                    "WHERE expires_at IS NOT NULL AND expires_at<?",
                (now_ts,))
        results["url_cache"] = {"deleted": deleted, "bytes": 0}
    if take("slow_requests") and cutoff:
        results["slow_requests"] = {"deleted": _delete(
            db, "DELETE FROM slow_requests WHERE created<>'' "
                "AND substr(created,1,10)<?", (cutoff,)), "bytes": 0}
    for key, _label, column, extra, extra_cutoff in _RETENTION_TABLES:
        if not take(key):
            continue
        if cutoff:
            where, params = _retention_where(
                key, column, extra, extra_cutoff, cutoff)
            results[key] = {"deleted": _delete(
                db, f"DELETE FROM {key} WHERE {where}", params), "bytes": 0}
        elif key == "settings_audit":
            hb_where, hb_params = _heartbeat_audit_where()
            if hb_where:
                results[key] = {"deleted": _delete(
                    db, f"DELETE FROM settings_audit WHERE {hb_where}",
                    hb_params), "bytes": 0}
    if take("orphan_manifests") and cutoff:
        deleted = 0
        freed = 0
        for path in Path(data_dir).glob(
                "media-images-orphan-manifest-*.json"):
            try:
                mdate = datetime.fromtimestamp(
                    path.stat().st_mtime, tz=timezone.utc).date().isoformat()
                if mdate < cutoff:
                    freed += path.stat().st_size
                    path.unlink()
                    deleted += 1
            except OSError:
                continue
        results["orphan_manifests"] = {"deleted": deleted, "bytes": freed}
    logger.info("数据清理完成：%s", results)
    return results


def maintenance_daily(
    db: Any, data_dir: str | Path, settings: Any,
    now: float | None = None,
) -> dict[str, Any]:
    """每日自动维护：日志轮转 + 保留期清理 + 图片统计缓存刷新。"""
    summary: dict[str, Any] = {"ran_at": _now(now).isoformat()}
    summary["log_rotate"] = rotate_logs(data_dir)
    summary["cleanup"] = run_cleanup(
        db, data_dir, settings,
        keys=["history", "transfers", "staging", "discover_cache",
              "url_cache", "slow_requests", "orphan_manifests",
              *[key for key, *_ in _RETENTION_TABLES]], now=now)
    try:
        from .mediaserver.image_maint import (
            prune_variants, refresh_image_stats_cache)

        # 变体缓存容量治理：超上限按 mtime LRU 淘汰（可关），
        # 淘汰后刷新统计使缓存与磁盘一致
        variant_result = prune_variants(db, data_dir, settings, now=now)
        summary["image_variants"] = {
            "files": variant_result.get("variant_files_before", 0),
            "bytes_before": variant_result.get("bytes_before", 0),
            "deleted": variant_result.get("deleted", 0),
            "bytes_reclaimed": variant_result.get("bytes_reclaimed", 0),
            "bytes_after": variant_result.get("bytes_after", 0),
            "cap_bytes": variant_result.get("cap_bytes", 0),
        }
        stats = refresh_image_stats_cache(db, data_dir, settings)
        summary["image_orphans"] = {
            "files": stats.get("orphan_files", 0),
            "bytes": stats.get("orphan_bytes", 0),
        }
    except Exception:
        logger.debug("每日图片统计刷新失败", exc_info=True)
    try:
        settings.set("maintenance_last_run", summary["ran_at"])
    except Exception:
        pass
    return summary
