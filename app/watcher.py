"""目录监控与处理编排：稳定性判定 → 识别 → 归档 → 落库 → 通知。

稳定性：文件 size/mtime 两次扫描不变（stable_count>=1）才处理，
避免处理未写完的文件。每任务每轮处理上限 settings.max_files_per_run。
"""

from __future__ import annotations

import inspect
import json
from dataclasses import asdict
from datetime import datetime, timezone
from pathlib import Path

from .ai import AIClient
from .archiver import VIDEO_EXTS, archive_file
from .config import SettingsStore
from .db import Database, add_history, get_file_state, list_tasks, mark_file_processed, upsert_file_state
from .notify import emby_refresh, tg_event_enabled, tg_send
from .parser import extract_tmdb_hint
from .recognize import Recognition, recognize
from .syncer import trigger_sync_for_path
from .tmdb import TMDBClient


# ---------------------------------------------------------------------------
# 设置读取小工具（兼容 SettingsStore 与 dict 式 mock）
# ---------------------------------------------------------------------------
def _setting(settings: object, key: str, default: str = "", secret: bool = False) -> str:
    if settings is None:
        return default
    if isinstance(settings, dict):
        value = settings.get(key, default)
        return default if value is None else str(value)
    methods = ("get_secret", "get") if secret else ("get", "get_secret")
    for name in methods:
        fn = getattr(settings, name, None)
        if callable(fn):
            try:
                value = fn(key, default)
            except TypeError:
                try:
                    value = fn(key)
                except Exception:
                    continue
            except Exception:
                continue
            return default if value is None else str(value)
    return default


def _setting_int(settings: object, key: str, default: int) -> int:
    fn = getattr(settings, "get_int", None)
    if callable(fn):
        try:
            return int(fn(key, default))
        except Exception:
            pass
    raw = _setting(settings, key, "")
    try:
        return int(float(raw)) if raw != "" else default
    except (TypeError, ValueError):
        return default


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


async def _resolve_factory(factory: object, builder) -> object:
    """工厂可以是：None（用 builder 构造）、客户端实例、或返回客户端的可调用对象。"""
    if factory is None:
        return builder()
    if callable(factory):
        produced = factory()
        if inspect.isawaitable(produced):
            produced = await produced
        return produced
    return factory


# ---------------------------------------------------------------------------
# 扫描
# ---------------------------------------------------------------------------
def scan_candidates(task: dict, db: Database) -> list[Path]:
    """递归扫描 watch_dir，更新 file_states，返回稳定且未处理的文件。

    首次见到文件记 stable_count=0；size/mtime 与上次一致则 stable_count+1，
    变化则重置为 0（并清除 processed）。返回 stable_count>=1 且未 processed 者。
    """
    watch_dir = Path(str(task.get("watch_dir") or ""))
    if not watch_dir.is_dir():
        return []

    candidates: list[Path] = []
    files = sorted(
        p for p in watch_dir.rglob("*")
        if p.is_file() and p.suffix.lower() in VIDEO_EXTS
    )
    for path in files:
        try:
            stat = path.stat()
        except OSError:
            continue
        size, mtime = int(stat.st_size), float(stat.st_mtime)
        key = str(path)
        row = get_file_state(db, key)
        if row is None:
            upsert_file_state(db, key, size, mtime, stable_count=0, processed=0)
            continue
        same = int(row.get("size") or 0) == size and float(row.get("mtime") or 0.0) == mtime
        if same:
            stable = int(row.get("stable_count") or 0) + 1
            processed = int(row.get("processed") or 0)
        else:
            stable = 0
            processed = 0
        upsert_file_state(db, key, size, mtime, stable_count=stable, processed=processed)
        if stable >= 1 and not processed:
            candidates.append(path)
    return candidates


# ---------------------------------------------------------------------------
# 处理
# ---------------------------------------------------------------------------
def _recognition_payload(recognition: Recognition) -> dict:
    return {
        "parsed": asdict(recognition.parsed),
        "ai_result": recognition.ai_result,
        "match": asdict(recognition.match) if recognition.match else None,
        "confidence": recognition.confidence,
        "used_ai": recognition.used_ai,
        "season": recognition.season,
        "episode": recognition.episode,
        "note": recognition.note,
    }


def _tg_text(recognition: Recognition) -> str:
    match = recognition.match
    title = match.title if match else recognition.parsed.title
    now = datetime.now(timezone.utc).astimezone().strftime("%Y-%m-%d %H:%M:%S")
    if match is not None and match.media_type == "tv":
        season = recognition.season if recognition.season is not None else 1
        episode = recognition.episode if recognition.episode is not None else 1
        return f"🎬 {title} S{int(season):02d}E{int(episode):02d} 已归档\n{now}"
    year_part = f" ({match.year})" if match is not None and match.year else ""
    return f"🎬 {title}{year_part} 已归档\n{now}"


async def process_task(
    task: dict,
    db: Database,
    settings: SettingsStore,
    tmdb_factory=None,
    ai_factory=None,
) -> list[dict]:
    """处理单个任务一轮：取候选 → 逐个识别归档 → 写 history → 成功通知。

    返回结果 dict 列表（含 archive_file 的 status/target_path/strm_path/error
    及 source_path/file_name/history_id）。dry_run 不发通知、不刷 Emby；
    仅 success 标记 file_states.processed=1。
    """
    max_files = _setting_int(settings, "max_files_per_run", 20)
    candidates = scan_candidates(task, db)[: max(0, max_files)]
    if not candidates:
        return []

    tmdb = await _resolve_factory(
        tmdb_factory,
        lambda: TMDBClient(_setting(settings, "tmdb_api_key", secret=True)),
    )
    use_ai = _truthy(task.get("use_ai"), default=True)
    ai = None
    if use_ai:
        ai = await _resolve_factory(
            ai_factory,
            lambda: AIClient(
                _setting(settings, "ai_base_url"),
                _setting(settings, "ai_model"),
                _setting(settings, "ai_api_key", secret=True),
            ),
        )

    results: list[dict] = []
    for source in candidates:
        recognition: Recognition | None = None
        try:
            hint = extract_tmdb_hint(str(source))
            recognition = await recognize(
                source.name, hint, tmdb, ai, use_ai=use_ai
            )
            result = archive_file(task, source, recognition, db)
        except Exception as exc:  # noqa: BLE001 - 单文件失败不中断整轮
            result = {
                "status": "failed",
                "target_path": "",
                "strm_path": "",
                "error": str(exc),
            }

        match = recognition.match if recognition else None
        history_id = add_history(
            db,
            task_id=task.get("id"),
            source_path=str(source),
            file_name=source.name,
            status=result["status"],
            recognition_json=(
                json.dumps(_recognition_payload(recognition), ensure_ascii=False, default=str)
                if recognition
                else None
            ),
            tmdb_id=match.id if match else None,
            title=match.title if match else (recognition.parsed.title if recognition else source.stem),
            season=recognition.season if recognition else None,
            episode=recognition.episode if recognition else None,
            target_path=result["target_path"],
            strm_path=result["strm_path"],
            used_ai=1 if (recognition and recognition.used_ai) else 0,
            error=result["error"],
        )

        if result["status"] in ("success", "dry_run", "skipped_conflict", "unmatched"):
            # 终态标记 processed，避免 dry-run/冲突/未匹配文件每轮重复处理；
            # failed 不标记，下一轮自动重试；手动重试走历史页。
            mark_file_processed(db, str(source))

        if result["status"] == "success":
            await emby_refresh(
                _setting(settings, "emby_url"),
                _setting(settings, "emby_api_key", secret=True),
            )
            if recognition is not None and tg_event_enabled(settings, "archive"):
                await tg_send(
                    _setting(settings, "tg_bot_token", secret=True),
                    _setting(settings, "tg_chat_id"),
                    _tg_text(recognition),
                )
            # 归档联动：触发覆盖目标文件的 STRM 同步任务（后台运行，失败不影响归档）
            try:
                trigger_sync_for_path(db, result["target_path"])
            except Exception:
                pass

        results.append(
            {
                **result,
                "source_path": str(source),
                "file_name": source.name,
                "history_id": history_id,
                "task_id": task.get("id"),
                "title": match.title if match else None,
                "tmdb_id": match.id if match else None,
                "season": recognition.season if recognition else None,
                "episode": recognition.episode if recognition else None,
                "used_ai": bool(recognition.used_ai) if recognition else False,
                "confidence": recognition.confidence if recognition else 0.0,
            }
        )
    return results


async def run_once(db: Database, settings: SettingsStore, tmdb_factory=None, ai_factory=None) -> dict:
    """遍历全部 enabled 任务各处理一轮，返回汇总 dict。"""
    summary: dict = {
        "tasks": 0,
        "processed": 0,
        "success": 0,
        "skipped_conflict": 0,
        "failed": 0,
        "dry_run": 0,
        "unmatched": 0,
        "results": [],
    }
    for task in list_tasks(db):
        if not _truthy(task.get("enabled"), default=False):
            continue
        summary["tasks"] += 1
        results = await process_task(
            task, db, settings, tmdb_factory=tmdb_factory, ai_factory=ai_factory
        )
        for result in results:
            summary["processed"] += 1
            status = result.get("status")
            if status in summary:
                summary[status] += 1
            summary["results"].append(result)
    return summary
