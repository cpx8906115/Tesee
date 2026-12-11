"""全局搜索后端：跨模块关键词搜索（订阅/归档历史/任务/设置/播放记录）。

返回分组 JSON：``{query, groups: [{group, label, items: [{title,
subtitle, url}]}]}``，每组上限 5 条；空查询返回空 groups。
各分组查询互相独立降级（表不存在/异常时该组为空，不拖垮整体）。
LIKE 查询对 %/_ 做转义，避免通配符注入。
"""

from __future__ import annotations

import logging
from typing import Any

logger = logging.getLogger("mymedia.search")

GROUP_LIMIT = 5

#: 设置项搜索索引：(键名, 中文名, 设置页锚点, 额外关键词)
SETTINGS_SEARCH_INDEX: tuple[tuple[str, str, str, str], ...] = (
    ("web_username", "管理员用户名", "security", "账号 登录 用户名"),
    ("web_password_hash", "管理员密码", "security", "密码 改密码 登录"),
    ("backup_password", "备份口令", "system", "备份 加密 口令 自动备份"),
    ("last_backup_at", "最近备份时间", "system", "备份 恢复"),
    ("tmdb_api_key", "TMDB API Key", "media", "tmdb 识别 媒体"),
    ("emby_url", "Emby 地址", "media", "emby 服务器 媒体"),
    ("emby_api_key", "Emby API Key", "media", "emby 密钥"),
    ("ai_base_url", "AI 接口地址", "media", "ai 人工智能 识别"),
    ("ai_model", "AI 模型", "media", "ai 模型 千问"),
    ("ai_api_key", "AI API Key", "media", "ai 密钥"),
    ("opensubtitles_api_key", "OpenSubtitles API Key", "media", "字幕 opensubtitles"),
    ("subtitle_auto_enabled", "字幕自动补全", "media", "字幕 补全 自动"),
    ("qb_url", "qBittorrent 地址", "downloader", "qb 下载器"),
    ("qb_username", "qBittorrent 账号", "downloader", "qb 下载器 账号"),
    ("qb_archive_enabled", "下载完成自动归档", "downloader", "qb 归档 下载"),
    ("tg_bot_token", "Telegram Bot Token", "notify", "tg telegram 通知 机器人"),
    ("tg_chat_id", "Telegram Chat ID", "notify", "tg telegram 通知"),
    ("tg_notify_enabled", "Telegram 通知总开关", "notify", "tg 通知 开关"),
    ("ua_strategy", "直链 UA 策略", "playback", "ua 直链 播放"),
    ("ua_fixed", "固定 UA", "playback", "ua 直链"),
    ("url_cache_expire", "直链缓存时长", "playback", "缓存 直链"),
    ("prefetch_next_episode", "播放预热下一集", "playback", "预热 预取 下一集 播放"),
    ("drive_min_interval_sec", "网盘请求最小间隔", "playback", "网盘 限速 间隔"),
    ("auto_unlock", "自动解锁开关", "subs", "解锁 门控 订阅"),
    ("unlock_daily_max", "每日解锁上限", "subs", "解锁 上限 积分"),
    ("unlock_max_per_run", "单轮解锁上限", "subs", "解锁 上限"),
    ("daily_briefing_time", "每日追更简报时刻", "subs", "简报 追更 每日"),
    ("p115_cookie", "115 网盘登录", "pan-accounts", "115 网盘 cookie 登录"),
    ("guangya_refresh_token", "光鸭云盘登录", "pan-accounts", "光鸭 网盘 登录"),
    ("p123_token", "123 云盘登录", "pan-accounts", "123 网盘 登录"),
    ("hdhaven_access_token", "积分资源站 HDHaven 绑定", "pan-accounts", "hdhaven 积分资源站 解锁"),
    ("jying_token", "聚影登录", "pan-accounts", "聚影 登录"),
    ("poll_interval_sec", "归档轮询间隔", "system", "轮询 调度 间隔"),
    ("max_files_per_run", "每轮最大文件数", "system", "轮询 文件"),
    ("tesee_scheduler_enabled", "追更调度总开关", "system", "调度 追更 开关"),
    ("log_level", "日志级别", "system", "日志 级别"),
    ("log_retention_days", "日志保留天数", "system", "日志 保留"),
)


def _like_pattern(q: str) -> str:
    escaped = q.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")
    return f"%{escaped}%"


def _query(db: Any, sql: str, params: tuple) -> list[dict[str, Any]]:
    try:
        rows = db.query_all(sql, params)
    except Exception:
        return []
    out: list[dict[str, Any]] = []
    for row in rows or []:
        if isinstance(row, dict):
            out.append(row)
    return out


def _search_subs(db: Any, pattern: str) -> list[dict[str, Any]]:
    rows = _query(
        db,
        "SELECT id, title, year, state FROM tesee_subs "
        "WHERE title LIKE ? ESCAPE '\\' ORDER BY id DESC LIMIT ?",
        (pattern, GROUP_LIMIT))
    items = []
    for row in rows:
        subtitle_parts = [str(row.get("year") or ""), str(row.get("state") or "")]
        items.append({
            "title": str(row.get("title") or ""),
            "subtitle": " · ".join(p for p in subtitle_parts if p),
            "url": f"/tesee/subs/{int(row.get('id') or 0)}",
        })
    return items


def _search_history(db: Any, pattern: str) -> list[dict[str, Any]]:
    rows = _query(
        db,
        "SELECT id, title, file_name, target_path, status, created FROM history "
        "WHERE title LIKE ? ESCAPE '\\' OR file_name LIKE ? ESCAPE '\\' "
        "OR target_path LIKE ? ESCAPE '\\' OR source_path LIKE ? ESCAPE '\\' "
        "ORDER BY id DESC LIMIT ?",
        (pattern, pattern, pattern, pattern, GROUP_LIMIT))
    items = []
    for row in rows:
        title = str(row.get("title") or row.get("file_name") or "")
        subtitle = str(row.get("target_path") or row.get("status") or "")
        items.append({"title": title, "subtitle": subtitle, "url": "/history"})
    return items


def _search_tasks(db: Any, pattern: str) -> list[dict[str, Any]]:
    items: list[dict[str, Any]] = []
    specs = (
        ("归档任务", "tasks", "/tasks/{id}/edit"),
        ("同步任务", "sync_tasks", "/sync/{id}/edit"),
        ("秒传任务", "rapid_tasks", "/rapid/{id}/edit"),
    )
    for label, table, url_template in specs:
        rows = _query(
            db,
            f"SELECT id, name FROM {table} WHERE name LIKE ? ESCAPE '\\' "
            "ORDER BY id DESC LIMIT ?",
            (pattern, GROUP_LIMIT))
        for row in rows:
            items.append({
                "title": str(row.get("name") or ""),
                "subtitle": label,
                "url": url_template.format(id=int(row.get("id") or 0)),
            })
    return items[:GROUP_LIMIT]


def _search_settings(q: str) -> list[dict[str, Any]]:
    needle = q.strip().lower()
    items: list[dict[str, Any]] = []
    for key, label, anchor, keywords in SETTINGS_SEARCH_INDEX:
        haystack = f"{key} {label} {keywords}".lower()
        if needle in haystack:
            items.append({
                "title": label,
                "subtitle": key,
                "url": f"/settings#{anchor}",
            })
        if len(items) >= GROUP_LIMIT:
            break
    return items


def _search_play_records(db: Any, pattern: str) -> list[dict[str, Any]]:
    rows = _query(
        db,
        "SELECT id, item_name, result, created FROM redia_play_records "
        "WHERE item_name LIKE ? ESCAPE '\\' ORDER BY id DESC LIMIT ?",
        (pattern, GROUP_LIMIT))
    items = []
    for row in rows:
        subtitle = " · ".join(
            p for p in (str(row.get("result") or ""), str(row.get("created") or "")) if p)
        items.append({
            "title": str(row.get("item_name") or ""),
            "subtitle": subtitle,
            "url": "/playback/records",
        })
    return items


def search_all(db: Any, q: str) -> dict[str, Any]:
    """跨模块搜索。空查询返回空 groups；每组上限 5 条。"""
    query = str(q or "").strip()
    if not query:
        return {"query": "", "groups": []}
    pattern = _like_pattern(query)
    groups = [
        {"group": "subs", "label": "订阅", "items": _search_subs(db, pattern)},
        {"group": "archive_history", "label": "归档历史",
         "items": _search_history(db, pattern)},
        {"group": "tasks", "label": "任务", "items": _search_tasks(db, pattern)},
        {"group": "settings", "label": "设置", "items": _search_settings(query)},
        {"group": "play_records", "label": "播放记录",
         "items": _search_play_records(db, pattern)},
    ]
    return {"query": query, "groups": groups}
