"""目录监控与处理编排：稳定性判定 → 识别 → 归档 → 落库 → 通知。

稳定性：文件 size/mtime 两次扫描不变（stable_count>=1）才处理，
避免处理未写完的文件。每任务每轮处理上限 settings.max_files_per_run。
"""

from __future__ import annotations

import inspect
import json
import time
from dataclasses import asdict
from datetime import datetime, timezone
from pathlib import Path

from .ai import AIClient
from .archiver import VIDEO_EXTS, archive_file
from .config import SettingsStore
from .db import Database, add_history, get_file_state, list_tasks, mark_file_processed, upsert_file_state
from .notify import emby_refresh, tg_event_enabled, tg_send, tg_send_photo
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


# ---------------------------------------------------------------------------
# 归档完成通知（富文本分组版式）
# ---------------------------------------------------------------------------
def _human_size(total_bytes: int) -> str:
    size = float(max(0, int(total_bytes or 0)))
    if size >= 1024 ** 3:
        return f"{size / 1024 ** 3:.2f}G"
    if size >= 1024 ** 2:
        return f"{size / 1024 ** 2:.1f}M"
    if size >= 1024:
        return f"{size / 1024:.1f}K"
    return f"{int(size)}B"


def _human_elapsed(seconds: float) -> str:
    total = int(round(max(0.0, float(seconds or 0))))
    if total < 60:
        return f"{total}秒"
    return f"{total // 60}分{total % 60}秒"


def _quality_label(file_names: list[str]) -> str:
    """从文件名解析质量标签：HDR/杜比视界 + 分辨率（如 HDR 2160p）。"""
    text = " ".join(file_names).upper()
    res = ""
    for token, label in (("2160P", "2160p"), ("4K", "2160p"),
                         ("1080P", "1080p"), ("720P", "720p"),
                         ("480P", "480p")):
        if token in text:
            res = label
            break
    hdr = ""
    if "DOLBY VISION" in text or " DV " in text or ".DV." in text \
            or "杜比视界" in text:
        hdr = "杜比视界"
    elif "HDR" in text:
        hdr = "HDR"
    return " ".join(part for part in (hdr, res) if part)


def _episode_range(episodes: list[int]) -> str:
    eps = sorted(set(int(e) for e in episodes))
    if not eps:
        return ""
    if len(eps) == 1:
        return f"E{eps[0]:02d}"
    if eps == list(range(eps[0], eps[-1] + 1)):
        return f"E{eps[0]:02d}-E{eps[-1]:02d}"
    return "、".join(f"E{e:02d}" for e in eps[:10]) + (
        "…" if len(eps) > 10 else "")


def _category_for(db: Database, strm_path: str, media_type: str) -> str:
    """归类：优先按媒体库根目录匹配库名，其次按路径段推导。"""
    path = str(strm_path or "")
    try:
        for lib in db.ms_list_libraries():
            roots = lib.get("root_paths") or []
            if isinstance(roots, str):
                try:
                    roots = json.loads(roots)
                except ValueError:
                    roots = [roots]
            for root in roots or []:
                root = str(root or "").rstrip("/")
                if root and path.startswith(root + "/"):
                    return str(lib.get("name") or "")
    except Exception:
        pass
    for marker in ("/电视剧/", "/剧集/"):
        if marker in path:
            seg = path.split(marker, 1)[1].split("/", 1)[0]
            return seg or "国产剧"
    if "/动漫/" in path:
        return "国漫"
    if "/纪录片/" in path:
        return "纪录片"
    if "/电影/" in path or media_type == "movie":
        return "电影"
    return "电视剧" if media_type == "tv" else "电影"


def _archive_poster_url(group: list[dict]) -> str:
    """归档通知配图：TMDB 海报 w500 URL（无海报返回空串）。"""
    for item in group:
        match = item["recognition"].match
        poster = str(getattr(match, "poster_path", "") or "").strip()
        if poster:
            if poster.startswith("http"):
                return poster
            return f"https://image.tmdb.org/t/p/w500{poster}"
    return ""


def _caption_fit(text: str, limit: int = 1024) -> str:
    """sendPhoto caption 上限 1024：优先截简介段，保住标题与关键行。"""
    if len(text) <= limit:
        return text
    marker = "📝 简介："
    head, sep, tail = text.partition(marker)
    if sep:
        budget = limit - len(head) - len(marker) - 1
        if budget > 20:
            return head + marker + tail[:budget] + "…"
    return text[: limit - 1] + "…"


def _archive_notify_text(
    db: Database,
    group: list[dict],
    storage_label: str,
) -> str:
    """一组同剧/同片归档成功的富文本通知（版式对齐用户给的样例）。"""
    first = group[0]
    recognition: Recognition = first["recognition"]
    match = recognition.match
    title = match.title if match else recognition.parsed.title
    year = match.year if match else None
    media_type = match.media_type if match else "movie"
    now = datetime.now(timezone.utc).astimezone().strftime("%Y-%m-%d %H:%M:%S")
    year_part = f" ({year})" if year else ""
    if media_type == "tv":
        season = recognition.season if recognition.season is not None else 1
        episodes = [
            int(g["recognition"].episode)
            for g in group if g["recognition"].episode is not None
        ]
        ep_part = _episode_range(episodes)
        head = f"🎬 {title}{year_part} S{int(season):02d}"
        head += f" {ep_part}" if ep_part else ""
        head += " 已归档"
    else:
        head = f"🎬 {title}{year_part} 已归档"
    rating = getattr(match, "rating", None) if match else None
    rating_text = f"{float(rating):.1f}" if rating else "暂无"
    category = _category_for(db, first.get("strm_path") or "", media_type)
    quality = _quality_label([g["file_name"] for g in group])
    total_size = sum(int(g.get("size") or 0) for g in group)
    elapsed = sum(float(g.get("elapsed") or 0) for g in group)
    lines = [
        head,
        "━━━━━━━━━━",
        f"⭐️ 评分：{rating_text}",
        f"🏷 归类：{category}",
    ]
    if quality:
        lines.append(f"✨ 质量：{quality}")
    lines += [
        "━━━━━━━━━━",
        f"📺 类型：{'电视' if media_type == 'tv' else '电影'}  ·  "
        f"💾 大小：{_human_size(total_size)}",
        f"💽 存储：{storage_label}  ·  📂 文件数：{len(group)}",
    ]
    if match is not None and match.id:
        lines.append(f"🍿 TMDB ID：{match.id}")
    lines += [
        f"⚡️ 用时：{_human_elapsed(elapsed)} ",
        f"🕒 时间：{now}",
    ]
    overview = str(getattr(match, "overview", "") or "").strip() if match else ""
    if overview:
        lines += ["", f"📝 简介：{overview[:500]}"]
    if "2160p" in quality:
        lines += ["", "✨🤔 检测到4K内容！具体规格品质待细品，超清细腻的视觉体验可期！"]
    return "\n".join(lines)


def _p115_snapshot_store(db: Database):
    """115 扫描快照存储（归档成功后失效目录链用；内存库返回 None）。"""
    db_path = str(getattr(db, "path", "") or "")
    if not db_path or db_path == ":memory:":
        return None
    from .mediaserver.p115_scan import P115SnapshotStore

    return P115SnapshotStore(
        Path(db_path).parent / "p115_dir_snapshots.json")


async def process_task(
    task: dict,
    db: Database,
    settings: SettingsStore,
    tmdb_factory=None,
    ai_factory=None,
    guangya_factory=None,
    p115_factory=None,
) -> list[dict]:
    """处理单个任务一轮：取候选 → 逐个识别归档 → 写 history → 成功通知。

    返回结果 dict 列表（含 archive_file 的 status/target_path/strm_path/error
    及 source_path/file_name/history_id）。dry_run 不发通知、不刷 Emby；
    仅 success 标记 file_states.processed=1。

    光鸭任务且 archive_api_guangya 开启时走光鸭 API 模式；115
    任务且 archive_api_115 开启时走 115 API 模式（列表/移动/
    重命名经 115 API，归档成功失效扫描快照）；API 列表失败时
    本轮直接返回空（不处理、不误判），下一轮重试。
    """
    from .guangya_archive import api_mode_enabled
    from .p115_archive import api_mode_enabled as p115_api_mode_enabled

    max_files = _setting_int(settings, "max_files_per_run", 20)
    gy_prefix = api_mode_enabled(task, settings)
    p115_prefix = p115_api_mode_enabled(task, settings) \
        if gy_prefix is None else None
    gy_client = None
    gy_dir_index: dict[str, str] = {}
    p115_client = None
    p115_dir_index: dict[str, str] = {}
    candidates: list[dict] = []
    if gy_prefix is not None:
        from .guangya_archive import scan_candidates_api
        from .mediaserver.guangya_scan import GuangyaScanError

        from .tesee.clients.guangya import GuangyaClient

        gy_client = await _resolve_factory(
            guangya_factory, lambda: GuangyaClient(settings))
        try:
            api_candidates, gy_dir_index = await scan_candidates_api(
                task, db, gy_client, gy_prefix, settings=settings)
        except GuangyaScanError:
            return []
        candidates = [
            {"path": Path(info["path"]), "file_id": info["file_id"],
             "size": int(info.get("size") or 0)}
            for info in api_candidates
        ][: max(0, max_files)]
    elif p115_prefix is not None:
        from .mediaserver.p115_scan import P115ScanError
        from .p115_archive import scan_candidates_api as p115_scan_candidates
        from .tesee.clients.p115 import P115Client

        p115_client = await _resolve_factory(
            p115_factory, lambda: P115Client(settings))
        try:
            api_candidates, p115_dir_index = await p115_scan_candidates(
                task, db, p115_client, p115_prefix, settings=settings)
        except P115ScanError:
            return []
        candidates = [
            {"path": Path(info["path"]), "file_id": info["file_id"],
             "size": int(info.get("size") or 0)}
            for info in api_candidates
        ][: max(0, max_files)]
    else:
        candidates = [
            {"path": p, "file_id": "",
             "size": (p.stat().st_size if p.exists() else 0)}
            for p in scan_candidates(task, db)
        ][: max(0, max_files)]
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
    successes: list[dict] = []
    for candidate in candidates:
        source = candidate["path"]
        recognition: Recognition | None = None
        started = time.monotonic()
        try:
            hint = extract_tmdb_hint(str(source))
            recognition = await recognize(
                source.name, hint, tmdb, ai, use_ai=use_ai
            )
            if gy_prefix is not None and gy_client is not None:
                from .guangya_archive import archive_file_api

                result = await archive_file_api(
                    task, str(source), candidate["file_id"],
                    recognition, gy_client, gy_prefix, gy_dir_index,
                    settings=settings)
            elif p115_prefix is not None and p115_client is not None:
                from .p115_archive import archive_file_api as p115_archive_file

                result = await p115_archive_file(
                    task, str(source), candidate["file_id"],
                    recognition, p115_client, p115_prefix,
                    p115_dir_index, settings=settings,
                    snapshot_store=_p115_snapshot_store(db))
            else:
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
            if recognition is not None:
                successes.append({
                    "recognition": recognition,
                    "file_name": source.name,
                    "size": int(candidate.get("size") or 0),
                    "elapsed": time.monotonic() - started,
                    "strm_path": result.get("strm_path") or "",
                    "target_path": result.get("target_path") or "",
                })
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

    # 归档完成通知：同剧（同季）/同片合并一条富文本，避免逐集刷屏。
    if successes and tg_event_enabled(settings, "archive"):
        if gy_prefix is not None:
            storage_label = "光鸭云盘"
        elif p115_prefix is not None or "115open" in str(
                task.get("watch_dir") or ""):
            storage_label = "115网盘"
        else:
            storage_label = "光鸭云盘"
        groups: dict[tuple, list[dict]] = {}
        for item in successes:
            rec = item["recognition"]
            match = rec.match
            key = (
                match.id if match else rec.parsed.title,
                match.media_type if match else "movie",
                rec.season if rec.season is not None else 1,
            )
            groups.setdefault(key, []).append(item)
        for group in groups.values():
            try:
                token = _setting(settings, "tg_bot_token", secret=True)
                chat_id = _setting(settings, "tg_chat_id")
                text = _archive_notify_text(db, group, storage_label)
                poster_url = _archive_poster_url(group)
                sent = False
                if poster_url:
                    sent = await tg_send_photo(
                        token, chat_id, poster_url,
                        _caption_fit(text),
                    )
                if not sent:
                    await tg_send(token, chat_id, text)
            except Exception:
                pass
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
