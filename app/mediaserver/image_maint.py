"""媒体图片维护：孤儿图片扫描/直接删除、图片统计、WebP 批量转换、
变体缓存容量治理（LRU 淘汰）。

孤儿判定：``data/media-images/`` 下的文件，未被数据库任何
``media-images/`` 引用字符串指向，且不属于下列保守保护类。
引用集合覆盖：

- ``ms_items.poster_path`` / ``backdrop_path``（含人物头像）；
- 全库所有文本列中包含 ``media-images/`` 的值（逐表逐列扫描，
  归一化为 ``media-images/<相对路径>``），避免漏掉其他引用来源。

保守保护（图片端点按文件路径取图，删错即 404，故宁可少删）：

- 尺寸变体（``variants/<stem>__w185|342|780.webp``，由
  ``?w=`` 端点按需生成、不落 DB 引用）：其基座原图存在且
  被 DB 引用时受保护；基座缺失或已无引用的变体才是孤儿；
- 库封面（``libraries/<库id>.webp|.jpg`` 及 ``.gen`` 边车，
  由库封面端点按库 id 生成、不落 DB 引用）：库仍存在时
  受保护；库已删除的封面才是孤儿；查不到库表时全部保护；
- 新鲜 ``.tmp``（下载/生成进行中）不计孤儿。

变体容量治理：变体总量超过 settings
``image_variant_max_bytes``（默认 2 GiB）时按 mtime 最旧
先淘汰（变体命中时节流 touch mtime，使 mtime≈最近使用），
淘汰清单落盘 manifest；纳入每日维护循环
（``image_variant_prune_enabled`` 可关）。

删除策略（用户 2026-12-10 定案）：直接删除，不隔离。删除前
把删除清单落盘 ``data/media-images-orphan-manifest-<时间>.json``
备查，删除后报告实际回收字节。删除前重新计算引用集合并逐个
校验目标不在引用集合内、且解析路径位于 media-images 目录内。

WebP 批量：对被引用的 jpg/png 逐个转 WebP（质量 80），转后
更小才替换并更新全部 DB 引用、删旧文件；进度落 settings
（``image_webp_progress``），可停（``image_webp_stop=1``）、
断点续跑（已转文件天然跳过）。启动先抽样最大 20 张报收益。
"""

from __future__ import annotations

import json
import logging
import re
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from .tmdb_meta import to_webp_bytes, webp_supported

logger = logging.getLogger("mymedia.mediaserver.image_maint")

IMAGES_DIRNAME = "media-images"
REF_MARKER = "media-images/"
#: 新鲜的 .tmp 视为下载进行中，不计孤儿（秒）
TMP_FRESH_SEC = 3600
#: 变体容量上限默认值（2 GiB），settings image_variant_max_bytes 可调
VARIANT_MAX_BYTES_DEFAULT = 2 * 1024 * 1024 * 1024
#: 变体淘汰时跳过最近生成的变体（秒），避免与端点生成竞态
VARIANT_PRUNE_GRACE_SEC = 300
#: 变体文件名：<基座stem>__w<宽度>.webp（runtime.image_variant 生成）
_VARIANT_RE = re.compile(r"^(.+)__w(185|342|780)\.webp$", re.I)
#: 基座原图候选扩展名（变体由同 stem 原图生成）
_BASE_EXTS = ("webp", "jpg", "jpeg", "png", "gif", "bmp", "avif")
_IDENT_RE = re.compile(r"^[A-Za-z0-9_]+$")


def human_bytes(n: int) -> str:
    size = float(max(0, int(n or 0)))
    for unit in ("B", "KB", "MB", "GB", "TB"):
        if size < 1024 or unit == "TB":
            return f"{size:.0f} {unit}" if unit == "B" else f"{size:.2f} {unit}"
        size /= 1024
    return f"{size:.2f} TB"


def _now_iso(now: float | None = None) -> str:
    ts = time.time() if now is None else float(now)
    return datetime.fromtimestamp(ts, tz=timezone.utc).isoformat()


def normalize_ref(value: Any) -> str | None:
    """把任意引用字符串归一化为 ``media-images/<相对路径>``。

    非 media-images 引用（TMDB 远程路径、http URL、空）返回 None。
    """
    text = str(value or "").strip().replace("\\", "/")
    idx = text.find(REF_MARKER)
    if idx < 0:
        return None
    rel = text[idx + len(REF_MARKER):]
    rel = rel.split("?")[0].split("#")[0].strip().strip('"\'')
    # JSON/日志文本中嵌套出现时在引号/空白/括号处截断，避免把
    # settings 缓存 JSON 的片段误判为引用（真实文件名不含这些字符）
    rel = re.split(r"[\s\"'<>{}\[\]]", rel)[0]
    rel = rel.lstrip("/")
    if not rel or ".." in rel.split("/"):
        return None
    if "." not in rel.rsplit("/", 1)[-1]:
        return None  # 目录名片段（如统计 JSON 的 by_dir 键）不是文件引用
    return REF_MARKER + rel


def _safe_ident(name: str) -> bool:
    return bool(_IDENT_RE.match(str(name or "")))


def collect_references(db: Any) -> dict[str, Any]:
    """收集全库 media-images 引用集合。

    返回 {refs: set[str], sources: {\"表.列\": 命中数}}。
    ms_items 的 poster/backdrop 显式计入 sources，其余表文本列
    以 LIKE '%media-images/%' 扫描（同一列重复命中不重复计数
    到 refs，但 sources 记该列命中的不同值数）。
    """
    refs: set[str] = set()
    sources: dict[str, int] = {}
    try:
        rows = db.query_all(
            "SELECT poster_path, backdrop_path FROM ms_items "
            "WHERE poster_path<>'' OR backdrop_path<>''")
    except Exception:
        rows = []
    hit = 0
    for row in rows or []:
        for col in ("poster_path", "backdrop_path"):
            rel = normalize_ref(row[col])
            if rel:
                refs.add(rel)
                hit += 1
    if hit:
        sources["ms_items.poster/backdrop"] = hit
    try:
        tables = [str(r["name"]) for r in db.query_all(
            "SELECT name FROM sqlite_master WHERE type='table'")]
    except Exception:
        tables = []
    for table in tables:
        if not _safe_ident(table) or table == "ms_items":
            continue
        try:
            cols = db.query_all(f"PRAGMA table_info({table})")
        except Exception:
            continue
        for col in cols or []:
            name = str(col["name"])
            ctype = str(col["type"] or "").upper()
            if not _safe_ident(name):
                continue
            if ctype and not any(
                    t in ctype for t in ("CHAR", "TEXT", "CLOB")):
                continue
            try:
                values = db.query_all(
                    f"SELECT DISTINCT {name} AS v FROM {table} "
                    f"WHERE {name} LIKE '%media-images/%'")
            except Exception:
                continue
            col_hit = 0
            for row in values or []:
                rel = normalize_ref(row["v"])
                if rel:
                    refs.add(rel)
                    col_hit += 1
            if col_hit:
                sources[f"{table}.{name}"] = col_hit
    return {"refs": refs, "sources": sources}


def list_image_files(
    data_dir: str | Path, now: float | None = None,
) -> dict[str, dict[str, Any]]:
    """列 media-images 全部文件：{rel: {size, mtime, fresh_tmp}}。"""
    base = Path(data_dir) / IMAGES_DIRNAME
    out: dict[str, dict[str, Any]] = {}
    if not base.is_dir():
        return out
    now_ts = time.time() if now is None else float(now)
    for path in base.rglob("*"):
        if not path.is_file():
            continue
        rel = REF_MARKER + path.relative_to(base).as_posix()
        try:
            st = path.stat()
        except OSError:
            continue
        # .tmp 与变体生成的 .tmp.webp 均视为进行中临时文件
        fresh_tmp = (path.name.endswith(".tmp")
                     or ".tmp." in path.name) and \
            (now_ts - st.st_mtime) < TMP_FRESH_SEC
        out[rel] = {"size": int(st.st_size), "mtime": float(st.st_mtime),
                    "fresh_tmp": bool(fresh_tmp)}
    return out


def infer_kind(rel: str) -> str:
    name = rel.rsplit("/", 1)[-1].lower()
    if "person" in name:
        return "profile"
    for kind in ("poster", "backdrop", "still", "logo", "profile"):
        if f"-{kind}." in name or f"-{kind}-" in name:
            return kind
    return "other"


def is_variant_rel(rel: str) -> bool:
    """是否为尺寸变体：位于 variants/ 目录且文件名匹配变体命名。"""
    parts = rel[len(REF_MARKER):].split("/") if rel.startswith(REF_MARKER) \
        else rel.split("/")
    if len(parts) < 2 or parts[-2] != "variants":
        return False
    return bool(_VARIANT_RE.match(parts[-1]))


def variant_base_candidates(rel: str) -> list[str]:
    """变体的基座原图候选 rel 列表（variants 的上一级目录 + 同 stem）。"""
    inner = rel[len(REF_MARKER):] if rel.startswith(REF_MARKER) else rel
    parts = inner.split("/")
    if len(parts) < 2 or parts[-2] != "variants":
        return []
    match = _VARIANT_RE.match(parts[-1])
    if not match:
        return []
    stem = match.group(1)
    parent = "/".join(parts[:-2])
    prefix = f"{REF_MARKER}{parent}/" if parent else REF_MARKER
    return [f"{prefix}{stem}.{ext}" for ext in _BASE_EXTS]


def classify_image_rel(rel: str) -> str:
    """图片构成分类：variant/library_cover/profile/poster/backdrop/
    still/logo/other（变体与库封面优先于按文件名推断的类型）。"""
    inner = rel[len(REF_MARKER):] if rel.startswith(REF_MARKER) else rel
    if is_variant_rel(rel):
        return "variant"
    if inner.startswith("libraries/"):
        return "library_cover"
    return infer_kind(rel)


def _library_ids(db: Any) -> set[int] | None:
    """现存媒体库 id 集合；查不到库表返回 None（调用方保守全保护）。"""
    try:
        rows = db.query_all("SELECT id FROM ms_libraries")
    except Exception:
        return None
    out: set[int] = set()
    for row in rows or []:
        try:
            out.add(int(row["id"]))
        except Exception:
            continue
    return out


def _cover_library_id(rel: str) -> int | None:
    """库封面文件对应的库 id（libraries/<id>.webp|.jpg|.gen 等）。"""
    inner = rel[len(REF_MARKER):] if rel.startswith(REF_MARKER) else rel
    if not inner.startswith("libraries/"):
        return None
    name = inner.rsplit("/", 1)[-1]
    stem = name.split(".", 1)[0]
    return int(stem) if stem.isdigit() else None


def protection_reason(
    rel: str, refs: set[str], files: dict[str, Any],
    library_ids: set[int] | None,
) -> str:
    """非 DB 直引文件的保守保护判定；返回保护原因，空串=不保护。

    - 变体：基座原图存在且被引用 → 保护（删了端点会重生成，
      但无谓 churn；基座已删/无引用的变体才算孤儿）；
    - 库封面：库存在（或库表查不到）→ 保护；
    - 其余文件不保护（是否孤儿由 DB 引用决定）。
    """
    category = classify_image_rel(rel)
    if category == "variant":
        for base in variant_base_candidates(rel):
            if base in files and base in refs:
                return "variant_base_referenced"
            # 基座是库封面：库存在即保护（封面不落 DB 引用）
            if base in files and classify_image_rel(base) == "library_cover":
                lid = _cover_library_id(base)
                if library_ids is None or (lid is not None
                                           and lid in library_ids):
                    return "variant_base_library_cover"
        return ""
    if category == "library_cover":
        if library_ids is None:
            return "library_cover_unverifiable"
        lid = _cover_library_id(rel)
        if lid is not None and lid in library_ids:
            return "library_cover_active"
        return ""
    return ""


def scan_orphans(
    db: Any, data_dir: str | Path, now: float | None = None,
) -> dict[str, Any]:
    """孤儿扫描报告（只读，不删任何文件）。

    孤儿 = 无 DB 引用、不在保守保护类（变体基座被引用/库封面
    库仍存在）、非新鲜 .tmp 的文件。报告含构成盘点 by_category
    （每类 files/bytes/orphan_files/orphan_bytes）与变体总量。
    """
    refs_info = collect_references(db)
    refs: set[str] = refs_info["refs"]
    files = list_image_files(data_dir, now=now)
    library_ids = _library_ids(db)
    orphans: list[dict[str, Any]] = []
    referenced_files = 0
    referenced_bytes = 0
    protected_files = 0
    protected_bytes = 0
    by_dir: dict[str, dict[str, int]] = {}
    by_kind: dict[str, dict[str, int]] = {}
    by_category: dict[str, dict[str, int]] = {}
    total_bytes = 0
    for rel, info in files.items():
        total_bytes += info["size"]
        kind_bucket = by_kind.setdefault(infer_kind(rel),
                                         {"files": 0, "bytes": 0})
        kind_bucket["files"] += 1
        kind_bucket["bytes"] += info["size"]
        category = classify_image_rel(rel)
        cat_bucket = by_category.setdefault(
            category, {"files": 0, "bytes": 0,
                       "orphan_files": 0, "orphan_bytes": 0})
        cat_bucket["files"] += 1
        cat_bucket["bytes"] += info["size"]
        if rel in refs:
            referenced_files += 1
            referenced_bytes += info["size"]
            continue
        if info["fresh_tmp"]:
            continue
        reason = protection_reason(rel, refs, files, library_ids)
        if reason:
            protected_files += 1
            protected_bytes += info["size"]
            continue
        orphans.append({"path": rel, "size": info["size"],
                        "mtime": info["mtime"], "category": category,
                        "reason": "no_reference"})
        cat_bucket["orphan_files"] += 1
        cat_bucket["orphan_bytes"] += info["size"]
        parent = rel.rsplit("/", 1)[0] if "/" in rel[len(REF_MARKER):] \
            else REF_MARKER.rstrip("/")
        bucket = by_dir.setdefault(parent, {"files": 0, "bytes": 0})
        bucket["files"] += 1
        bucket["bytes"] += info["size"]
    orphans.sort(key=lambda x: -int(x["size"]))
    missing = sorted(refs - set(files))
    variant_bucket = by_category.get("variant") or {"files": 0, "bytes": 0}
    return {
        "scanned_at": _now_iso(now),
        "total_files": len(files),
        "total_bytes": total_bytes,
        "referenced_files": referenced_files,
        "referenced_bytes": referenced_bytes,
        "referenced_refs": len(refs),
        "protected_files": protected_files,
        "protected_bytes": protected_bytes,
        "orphan_files": len(orphans),
        "orphan_bytes": sum(int(o["size"]) for o in orphans),
        "orphans": orphans,
        "by_dir": by_dir,
        "by_kind": by_kind,
        "by_category": by_category,
        "variant_files": int(variant_bucket["files"]),
        "variant_bytes": int(variant_bucket["bytes"]),
        "missing_referenced": len(missing),
        "reference_sources": refs_info["sources"],
    }


def _summary(report: dict[str, Any]) -> dict[str, Any]:
    return {k: report[k] for k in (
        "scanned_at", "total_files", "total_bytes", "referenced_files",
        "referenced_bytes", "referenced_refs", "orphan_files",
        "orphan_bytes", "by_dir", "by_kind", "missing_referenced",
        "reference_sources", "protected_files", "protected_bytes",
        "by_category", "variant_files", "variant_bytes")
        if k in report}


def delete_orphans(
    db: Any, data_dir: str | Path, now: float | None = None,
) -> dict[str, Any]:
    """直接删除孤儿图片：先落盘 manifest，再逐个删除并校验。

    删除前重新扫描（引用集合现算）；每个目标删除前复核：
    不在引用集合内、解析路径位于 media-images 目录内。
    返回 {deleted, bytes_reclaimed, failed, manifest, report}。
    """
    data_path = Path(data_dir)
    report = scan_orphans(db, data_path, now=now)
    stamp = datetime.fromtimestamp(
        time.time() if now is None else float(now),
        tz=timezone.utc).strftime("%Y%m%d-%H%M%S")
    manifest_path = data_path / f"media-images-orphan-manifest-{stamp}.json"
    manifest = {
        "created_at": report["scanned_at"],
        "action": "delete_orphans",
        "orphan_files": report["orphan_files"],
        "orphan_bytes": report["orphan_bytes"],
        "referenced_refs": report["referenced_refs"],
        "reference_sources": report["reference_sources"],
        "items": report["orphans"],
    }
    manifest_path.parent.mkdir(parents=True, exist_ok=True)
    manifest_path.write_text(
        json.dumps(manifest, ensure_ascii=False, indent=1),
        encoding="utf-8")
    refs = collect_references(db)["refs"]
    files_now = list_image_files(data_path, now=now)
    library_ids = _library_ids(db)
    base = (data_path / IMAGES_DIRNAME).resolve()
    deleted = 0
    reclaimed = 0
    failed: list[dict[str, str]] = []
    for item in report["orphans"]:
        rel = str(item["path"])
        if rel in refs:
            failed.append({"path": rel, "error": "删除前复核发现仍被引用，已跳过"})
            continue
        if protection_reason(rel, refs, files_now, library_ids):
            failed.append({"path": rel,
                           "error": "删除前复核发现属保护类（变体/库封面），已跳过"})
            continue
        target = (data_path / rel).resolve()
        if base not in target.parents and target != base:
            failed.append({"path": rel, "error": "路径不在 media-images 目录内，已跳过"})
            continue
        try:
            size = target.stat().st_size if target.is_file() else 0
            target.unlink()
            deleted += 1
            reclaimed += int(size)
        except FileNotFoundError:
            continue
        except OSError as exc:
            failed.append({"path": rel, "error": str(exc)})
    result = {
        "deleted": deleted,
        "bytes_reclaimed": reclaimed,
        "failed": failed,
        "manifest": str(manifest_path),
        "report": _summary(report),
    }
    logger.info("孤儿图片直接删除完成：删 %s 个，回收 %s 字节，失败 %s",
                deleted, reclaimed, len(failed))
    return result


def image_stats(db: Any, data_dir: str | Path,
                now: float | None = None) -> dict[str, Any]:
    """图片统计：总数/大小/按类型/按扩展名/孤儿（一次扫描产出）。"""
    report = scan_orphans(db, data_dir, now=now)
    by_ext: dict[str, dict[str, int]] = {}
    files = list_image_files(data_dir, now=now)
    for rel, info in files.items():
        ext = rel.rsplit(".", 1)[-1].lower() if "." in rel else "(无)"
        bucket = by_ext.setdefault(ext, {"files": 0, "bytes": 0})
        bucket["files"] += 1
        bucket["bytes"] += info["size"]
    stats = _summary(report)
    stats["by_ext"] = by_ext
    return stats


def refresh_image_stats_cache(
    db: Any, data_dir: str | Path, settings: Any,
) -> dict[str, Any]:
    """重算图片统计并写入 settings 缓存（设置页只读缓存）。"""
    stats = image_stats(db, data_dir)
    try:
        settings.set_json("image_stats_cache", stats)
    except Exception:
        logger.debug("图片统计缓存写入失败", exc_info=True)
    return stats


def load_image_stats_cache(settings: Any) -> dict[str, Any]:
    try:
        cached = settings.get_json("image_stats_cache", None)
    except Exception:
        cached = None
    return cached if isinstance(cached, dict) else {}


# ---------------------------------------------------------------------------
# 变体缓存容量治理（LRU 淘汰）
# ---------------------------------------------------------------------------

def _settings_int(settings: Any, key: str, default: int) -> int:
    if settings is None:
        return default
    getter = getattr(settings, "get_int", None)
    if callable(getter):
        try:
            return int(getter(key, default))
        except Exception:
            return default
    getter = getattr(settings, "get", None)
    if callable(getter):
        try:
            raw = getter(key, "")
            return int(float(raw)) if str(raw).strip() else default
        except Exception:
            return default
    if isinstance(settings, dict):
        try:
            return int(float(settings.get(key, default)))
        except Exception:
            return default
    return default


def _settings_bool(settings: Any, key: str, default: bool = True) -> bool:
    if settings is None:
        return default
    getter = getattr(settings, "get", None)
    raw: Any = None
    if callable(getter):
        try:
            raw = getter(key, None)
        except Exception:
            raw = None
    elif isinstance(settings, dict):
        raw = settings.get(key)
    if raw is None or raw == "":
        return default
    if isinstance(raw, bool):
        return raw
    return str(raw).strip().lower() in ("1", "true", "yes", "on", "y", "是", "开")


def variant_cap_bytes(settings: Any) -> int:
    """变体容量上限（settings image_variant_max_bytes，默认 2 GiB；<=0=不限）。"""
    return _settings_int(settings, "image_variant_max_bytes",
                         VARIANT_MAX_BYTES_DEFAULT)


def prune_variants(
    db: Any, data_dir: str | Path, settings: Any,
    now: float | None = None,
) -> dict[str, Any]:
    """变体 LRU 淘汰：总量超上限时按 mtime 最旧先删，直至不超限。

    只删变体文件本身（基座原图不动，端点下次请求会按需重生成）；
    跳过新鲜 .tmp 与最近 VARIANT_PRUNE_GRACE_SEC 内生成的变体。
    实际删除时落盘 manifest（media-images-variant-prune-manifest-*）。
    返回 {enabled, cap_bytes, variant_files_before, bytes_before,
    deleted, bytes_reclaimed, bytes_after, manifest}。
    """
    data_path = Path(data_dir)
    cap = variant_cap_bytes(settings)
    enabled = _settings_bool(settings, "image_variant_prune_enabled", True)
    now_ts = time.time() if now is None else float(now)
    files = list_image_files(data_path, now=now)
    variants = [(rel, info) for rel, info in files.items()
                if classify_image_rel(rel) == "variant"]
    bytes_before = sum(int(info["size"]) for _rel, info in variants)
    result: dict[str, Any] = {
        "enabled": enabled, "cap_bytes": cap,
        "variant_files_before": len(variants),
        "bytes_before": bytes_before,
        "deleted": 0, "bytes_reclaimed": 0,
        "bytes_after": bytes_before, "manifest": "",
    }
    if not enabled or cap <= 0 or bytes_before <= cap:
        return result
    # LRU：mtime 最旧先淘汰（命中 touch 使 mtime≈最近使用）
    ordered = sorted(variants, key=lambda kv: float(kv[1]["mtime"]))
    base = (data_path / IMAGES_DIRNAME).resolve()
    to_delete: list[dict[str, Any]] = []
    remaining = bytes_before
    for rel, info in ordered:
        if remaining <= cap:
            break
        if info["fresh_tmp"]:
            continue
        if now_ts - float(info["mtime"]) < VARIANT_PRUNE_GRACE_SEC:
            continue
        to_delete.append({"path": rel, "size": int(info["size"]),
                          "mtime": float(info["mtime"])})
        remaining -= int(info["size"])
    if not to_delete:
        return result
    stamp = datetime.fromtimestamp(now_ts, tz=timezone.utc).strftime(
        "%Y%m%d-%H%M%S")
    manifest_path = data_path / f"media-images-variant-prune-manifest-{stamp}.json"
    manifest = {
        "created_at": _now_iso(now),
        "action": "prune_variants",
        "cap_bytes": cap,
        "bytes_before": bytes_before,
        "items": to_delete,
    }
    manifest_path.parent.mkdir(parents=True, exist_ok=True)
    manifest_path.write_text(
        json.dumps(manifest, ensure_ascii=False, indent=1),
        encoding="utf-8")
    result["manifest"] = str(manifest_path)
    for item in to_delete:
        rel = str(item["path"])
        if not is_variant_rel(rel):
            continue
        target = (data_path / rel).resolve()
        if base not in target.parents and target != base:
            continue
        try:
            size = target.stat().st_size if target.is_file() else 0
            target.unlink()
            result["deleted"] += 1
            result["bytes_reclaimed"] += int(size)
        except FileNotFoundError:
            continue
        except OSError:
            continue
    result["bytes_after"] = bytes_before - int(result["bytes_reclaimed"])
    logger.info("变体 LRU 淘汰完成：删 %s 个，回收 %s 字节（上限 %s）",
                result["deleted"], result["bytes_reclaimed"], cap)
    return result


# ---------------------------------------------------------------------------
# WebP 批量转换
# ---------------------------------------------------------------------------

def _webp_progress(settings: Any) -> dict[str, Any]:
    try:
        prog = settings.get_json("image_webp_progress", None)
    except Exception:
        prog = None
    return prog if isinstance(prog, dict) else {}


def _save_webp_progress(settings: Any, prog: dict[str, Any]) -> None:
    prog["updated_at"] = _now_iso()
    try:
        settings.set_json("image_webp_progress", prog)
    except Exception:
        logger.debug("WebP 进度写入失败", exc_info=True)


def sample_webp_savings(
    db: Any, data_dir: str | Path, sample_n: int = 20,
) -> dict[str, Any]:
    """抽样最大 N 张被引用图片测 WebP 收益（只读，不落盘）。"""
    if not webp_supported():
        return {"supported": False, "sampled": 0,
                "bytes_before": 0, "bytes_after": 0, "saved_pct": 0.0}
    refs = collect_references(db)["refs"]
    files = list_image_files(data_dir)
    candidates = sorted(
        ((rel, info["size"]) for rel, info in files.items()
         if rel in refs and not rel.lower().endswith(".webp")),
        key=lambda x: -x[1])[:max(1, int(sample_n))]
    before = after = sampled = 0
    for rel, _size in candidates:
        try:
            data = (Path(data_dir) / rel).read_bytes()
        except OSError:
            continue
        converted = to_webp_bytes(data)
        if not converted:
            continue
        sampled += 1
        before += len(data)
        after += min(len(converted), len(data))
    saved = (before - after) / before * 100 if before else 0.0
    return {"supported": True, "sampled": sampled,
            "bytes_before": before, "bytes_after": after,
            "saved_pct": round(saved, 1)}


def _update_references(db: Any, old_rel: str, new_rel: str) -> int:
    """把全库指向 old_rel 的引用改到 new_rel（WebP 替换后同步）。"""
    updated = 0
    for col in ("poster_path", "backdrop_path"):
        try:
            rows = db.query_all(
                f"SELECT id FROM ms_items WHERE {col}=?", (old_rel,))
            for row in rows or []:
                db.ms_update_item(int(row["id"]), {col: new_rel})
                updated += 1
        except Exception:
            logger.debug("ms_items 引用更新失败：%s", col, exc_info=True)
    try:
        tables = [str(r["name"]) for r in db.query_all(
            "SELECT name FROM sqlite_master WHERE type='table'")]
    except Exception:
        tables = []
    for table in tables:
        if not _safe_ident(table) or table == "ms_items":
            continue
        try:
            cols = db.query_all(f"PRAGMA table_info({table})")
        except Exception:
            continue
        for col in cols or []:
            name = str(col["name"])
            ctype = str(col["type"] or "").upper()
            if not _safe_ident(name):
                continue
            if ctype and not any(
                    t in ctype for t in ("CHAR", "TEXT", "CLOB")):
                continue
            try:
                updated += int(db.execute(
                    f"UPDATE {table} SET {name}=? WHERE {name}=?",
                    (new_rel, old_rel)) or 0)
            except Exception:
                continue
    return updated


def run_webp_batch(
    db: Any, data_dir: str | Path, settings: Any,
    max_files: int | None = None, delay_sec: float = 0.01,
) -> dict[str, Any]:
    """存量图片批量转 WebP：抽样 → 逐个转（更小才替换）→ 报收益。

    限速（每文件 delay_sec）、可停（settings image_webp_stop=1
    时在下一文件前停）、断点续跑（已 .webp 跳过，重启续跑）。
    进度与抽样结果写 settings image_webp_progress。
    """
    data_path = Path(data_dir)
    prog = _webp_progress(settings)
    prog.update({"running": True, "error": "", "stopped": False})
    _save_webp_progress(settings, prog)
    if not webp_supported():
        prog.update({"running": False,
                     "error": "Pillow 无 WebP 支持，批量转换已跳过"})
        _save_webp_progress(settings, prog)
        return prog
    prog["sample"] = sample_webp_savings(db, data_path)
    _save_webp_progress(settings, prog)
    try:
        settings.set("image_webp_stop", "0")
    except Exception:
        pass
    refs = sorted(collect_references(db)["refs"])
    files = list_image_files(data_path)
    targets = [rel for rel in refs
               if rel in files and not rel.lower().endswith(".webp")]
    if max_files is not None:
        targets = targets[:max(0, int(max_files))]
    processed = converted = skipped = failed = 0
    bytes_before = bytes_after = 0
    for rel in targets:
        try:
            if str(settings.get("image_webp_stop", "0")).strip() == "1":
                prog["stopped"] = True
                break
        except Exception:
            pass
        processed += 1
        src = data_path / rel
        try:
            data = src.read_bytes()
        except OSError:
            failed += 1
            continue
        converted_data = to_webp_bytes(data)
        if not converted_data or len(converted_data) >= len(data):
            skipped += 1
            continue
        new_rel = rel.rsplit(".", 1)[0] + ".webp"
        dest = data_path / new_rel
        try:
            tmp = dest.with_suffix(dest.suffix + ".tmp")
            tmp.write_bytes(converted_data)
            tmp.replace(dest)
        except OSError:
            failed += 1
            continue
        _update_references(db, rel, new_rel)
        try:
            src.unlink()
        except OSError:
            pass
        converted += 1
        bytes_before += len(data)
        bytes_after += len(converted_data)
        if processed % 50 == 0:
            prog.update({"processed": processed, "converted": converted,
                         "skipped": skipped, "failed": failed,
                         "bytes_before": bytes_before,
                         "bytes_after": bytes_after, "current": rel,
                         "total_targets": len(targets)})
            _save_webp_progress(settings, prog)
        if delay_sec > 0:
            time.sleep(delay_sec)
    prog.update({
        "running": False, "processed": processed, "converted": converted,
        "skipped": skipped, "failed": failed,
        "bytes_before": bytes_before, "bytes_after": bytes_after,
        "bytes_reclaimed": max(bytes_before - bytes_after, 0),
        "total_targets": len(targets),
        "finished_at": _now_iso(),
    })
    _save_webp_progress(settings, prog)
    logger.info("WebP 批量转换完成：转 %s 张，回收 %s 字节",
                converted, prog["bytes_reclaimed"])
    return prog
