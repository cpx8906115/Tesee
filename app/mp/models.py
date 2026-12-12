"""MP 子包数据表：缺集扫描缓存 / 字幕缺失与记录 / 下载归档日志 / 助手对话。

表名统一 ``mp_*`` 前缀。建表 SQL 同时写入 ``app/db.py`` 的 _SCHEMA（主应用
启动即建表），本模块的 :func:`ensure_tables` 幂等兜底，独立使用时也能建表。
"""

from __future__ import annotations

import json
from typing import Any

from ..db import now_iso

SCHEMA = """
CREATE TABLE IF NOT EXISTS mp_library_scan (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    scanned_at TEXT NOT NULL DEFAULT '',
    series_count INTEGER NOT NULL DEFAULT 0,
    missing_series_count INTEGER NOT NULL DEFAULT 0,
    missing_episodes_count INTEGER NOT NULL DEFAULT 0,
    report_json TEXT NOT NULL DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'done',
    error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_subtitle_missing (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    item_id TEXT NOT NULL UNIQUE,
    item_type TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    series_title TEXT NOT NULL DEFAULT '',
    season INTEGER,
    episode INTEGER,
    tmdb_id TEXT NOT NULL DEFAULT '',
    media_path TEXT NOT NULL DEFAULT '',
    missing_langs TEXT NOT NULL DEFAULT '',
    present_langs TEXT NOT NULL DEFAULT '',
    has_sidecar INTEGER NOT NULL DEFAULT 0,
    scanned_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_subtitle_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    item_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    season INTEGER,
    episode INTEGER,
    language TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    saved_path TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_download_archive_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    hash TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL DEFAULT '',
    category TEXT NOT NULL DEFAULT '',
    content_path TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_chat_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    role TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_pending_actions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tool TEXT NOT NULL DEFAULT '',
    args_json TEXT NOT NULL DEFAULT '{}',
    summary TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    result TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT '',
    decided_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_discover_cache (
    cache_key TEXT PRIMARY KEY,
    source TEXT NOT NULL DEFAULT '',
    media_type TEXT NOT NULL DEFAULT '',
    board TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'empty',
    error TEXT NOT NULL DEFAULT '',
    fetched_at TEXT NOT NULL DEFAULT '',
    attempted_at TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_mp_library_scan_at ON mp_library_scan(scanned_at);
CREATE INDEX IF NOT EXISTS idx_mp_subtitle_records_created ON mp_subtitle_records(created);
CREATE INDEX IF NOT EXISTS idx_mp_chat_created ON mp_chat_history(created);
CREATE INDEX IF NOT EXISTS idx_mp_pending_status ON mp_pending_actions(status);
"""


def ensure_tables(db: Any) -> None:
    """幂等建表（IF NOT EXISTS）；同一 db 对象只执行一次整段脚本，
    避免榜单读写路径每次都跑建表语句。"""
    if getattr(db, "_mp_tables_ensured", False):
        return
    fn = getattr(db, "executescript", None)
    if callable(fn):
        fn(SCHEMA)
    else:
        for stmt in SCHEMA.split(";"):
            stmt = stmt.strip()
            if stmt:
                db.execute(stmt)
    # 存量库迁移：mp_download_archive_log.attempts（归档重试计数）
    try:
        cols = {r["name"] for r in db.query_all(
            "PRAGMA table_info(mp_download_archive_log)")}
        if cols and "attempts" not in cols:
            db.execute(
                "ALTER TABLE mp_download_archive_log "
                "ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0")
    except Exception:
        pass
    try:
        db._mp_tables_ensured = True
    except Exception:
        pass


# ---------------------------------------------------------------------------
# 榜单发现缓存
# ---------------------------------------------------------------------------

def discover_cache_key(source: str, media_type: str, board: str) -> str:
    return f"{source}:{media_type}:{board}"


def get_discover_cache(db: Any, source: str, media_type: str, board: str) -> dict | None:
    ensure_tables(db)
    row = db.query_one(
        "SELECT * FROM mp_discover_cache WHERE cache_key=?",
        (discover_cache_key(source, media_type, board),),
    )
    if not row:
        return None
    out = dict(row)
    try:
        payload = json.loads(out.get("payload_json") or "[]")
    except (TypeError, ValueError):
        payload = []
    out["items"] = payload if isinstance(payload, list) else []
    return out


def save_discover_cache(
    db: Any,
    *,
    source: str,
    media_type: str,
    board: str,
    items: list[dict] | None = None,
    status: str = "ok",
    error: str = "",
    fetched_at: str = "",
    attempted_at: str = "",
    expires_at: str = "",
) -> dict:
    """保存榜单缓存；失败时保留旧条目，只更新状态与下次重试时间。"""
    ensure_tables(db)
    key = discover_cache_key(source, media_type, board)
    existing = get_discover_cache(db, source, media_type, board)
    now = attempted_at or now_iso()
    if items is None:
        items = list((existing or {}).get("items") or [])
    if status == "ok":
        fetched_at = fetched_at or now
    else:
        fetched_at = fetched_at or str((existing or {}).get("fetched_at") or "")
    values = {
        "cache_key": key,
        "source": source,
        "media_type": media_type,
        "board": board,
        "payload_json": json.dumps(items, ensure_ascii=False),
        "status": status,
        "error": str(error or "")[:500],
        "fetched_at": fetched_at,
        "attempted_at": now,
        "expires_at": expires_at,
    }
    if existing:
        db.execute(
            "UPDATE mp_discover_cache SET source=?, media_type=?, board=?, payload_json=?, "
            "status=?, error=?, fetched_at=?, attempted_at=?, expires_at=? WHERE cache_key=?",
            (
                values["source"], values["media_type"], values["board"],
                values["payload_json"], values["status"], values["error"],
                values["fetched_at"], values["attempted_at"], values["expires_at"], key,
            ),
        )
    else:
        db.insert("mp_discover_cache", values)
    return get_discover_cache(db, source, media_type, board) or values


# ---------------------------------------------------------------------------
# 全库缺集扫描缓存
# ---------------------------------------------------------------------------

def save_library_scan(db: Any, report: dict, status: str = "done", error: str = "") -> int:
    ensure_tables(db)
    return db.insert(
        "mp_library_scan",
        {
            "scanned_at": now_iso(),
            "series_count": int(report.get("series_count") or 0),
            "missing_series_count": int(report.get("missing_series_count") or 0),
            "missing_episodes_count": int(report.get("missing_episodes_count") or 0),
            "report_json": json.dumps(report, ensure_ascii=False),
            "status": status,
            "error": error,
        },
    )


def latest_library_scan(db: Any) -> dict | None:
    ensure_tables(db)
    row = db.query_one("SELECT * FROM mp_library_scan ORDER BY id DESC LIMIT 1")
    if not row:
        return None
    out = dict(row)
    try:
        out["report"] = json.loads(out.get("report_json") or "{}")
    except (TypeError, ValueError):
        out["report"] = {}
    return out


# ---------------------------------------------------------------------------
# 字幕缺失清单 / 补全记录
# ---------------------------------------------------------------------------

def replace_subtitle_missing(db: Any, items: list[dict]) -> int:
    """整表替换缺字幕清单（扫描后调用），返回条数。"""
    ensure_tables(db)
    db.execute("DELETE FROM mp_subtitle_missing")
    now = now_iso()
    for item in items:
        db.insert(
            "mp_subtitle_missing",
            {
                "item_id": str(item.get("item_id") or ""),
                "item_type": str(item.get("item_type") or ""),
                "title": str(item.get("title") or ""),
                "series_title": str(item.get("series_title") or ""),
                "season": item.get("season"),
                "episode": item.get("episode"),
                "tmdb_id": str(item.get("tmdb_id") or ""),
                "media_path": str(item.get("media_path") or ""),
                "missing_langs": ",".join(item.get("missing_langs") or []),
                "present_langs": ",".join(item.get("present_langs") or []),
                "has_sidecar": 1 if item.get("has_sidecar") else 0,
                "scanned_at": now,
            },
        )
    return len(items)


def list_subtitle_missing(db: Any, limit: int = 500) -> list[dict]:
    ensure_tables(db)
    return db.query_all(
        "SELECT * FROM mp_subtitle_missing ORDER BY series_title, title, season, episode LIMIT ?",
        (int(limit),),
    )


def get_subtitle_missing(db: Any, item_id: str) -> dict | None:
    ensure_tables(db)
    return db.query_one("SELECT * FROM mp_subtitle_missing WHERE item_id=?", (str(item_id),))


def delete_subtitle_missing(db: Any, item_id: str) -> None:
    ensure_tables(db)
    db.execute("DELETE FROM mp_subtitle_missing WHERE item_id=?", (str(item_id),))


def add_subtitle_record(
    db: Any,
    *,
    item_id: str = "",
    title: str = "",
    season: int | None = None,
    episode: int | None = None,
    language: str = "",
    provider: str = "",
    status: str = "",
    saved_path: str = "",
    error: str = "",
) -> int:
    ensure_tables(db)
    return db.insert(
        "mp_subtitle_records",
        {
            "item_id": str(item_id or ""),
            "title": str(title or ""),
            "season": season,
            "episode": episode,
            "language": str(language or ""),
            "provider": str(provider or ""),
            "status": str(status or ""),
            "saved_path": str(saved_path or ""),
            "error": str(error or "")[:500],
            "created": now_iso(),
        },
    )


def list_subtitle_records(db: Any, limit: int = 100) -> list[dict]:
    ensure_tables(db)
    return db.query_all(
        "SELECT * FROM mp_subtitle_records ORDER BY id DESC LIMIT ?", (int(limit),)
    )


def count_subtitle_filled_today(db: Any) -> int:
    ensure_tables(db)
    from ..db import today_str

    row = db.query_one(
        "SELECT COUNT(*) AS c FROM mp_subtitle_records "
        "WHERE status='ok' AND substr(created,1,10)=?",
        (today_str(),),
    )
    return int((row or {}).get("c") or 0)


# ---------------------------------------------------------------------------
# 下载归档联动日志
# ---------------------------------------------------------------------------

def get_download_archive_log(db: Any, torrent_hash: str) -> dict | None:
    ensure_tables(db)
    return db.query_one(
        "SELECT * FROM mp_download_archive_log WHERE hash=?", (str(torrent_hash),)
    )


def upsert_download_archive_log(
    db: Any,
    torrent_hash: str,
    *,
    name: str = "",
    category: str = "",
    content_path: str = "",
    status: str = "",
    detail: str = "",
    attempts: int | None = None,
) -> int:
    ensure_tables(db)
    existing = get_download_archive_log(db, torrent_hash)
    now = now_iso()
    if existing:
        db.execute(
            "UPDATE mp_download_archive_log SET name=?, category=?, content_path=?, "
            "status=?, detail=?, attempts=?, updated=? WHERE hash=?",
            (name, category, content_path, status, str(detail or "")[:1000],
             int(existing.get("attempts") or 0) if attempts is None else int(attempts),
             now, str(torrent_hash)),
        )
        return int(existing["id"])
    return db.insert(
        "mp_download_archive_log",
        {
            "hash": str(torrent_hash),
            "name": name,
            "category": category,
            "content_path": content_path,
            "status": status,
            "detail": str(detail or "")[:1000],
            "attempts": 0 if attempts is None else int(attempts),
            "created": now,
            "updated": now,
        },
    )


def list_download_archive_logs(db: Any, limit: int = 100) -> list[dict]:
    ensure_tables(db)
    return db.query_all(
        "SELECT * FROM mp_download_archive_log ORDER BY id DESC LIMIT ?", (int(limit),)
    )


# ---------------------------------------------------------------------------
# AI 助手对话历史 / 待确认动作
# ---------------------------------------------------------------------------

def add_chat_message(db: Any, role: str, content: str, tool_name: str = "") -> int:
    ensure_tables(db)
    return db.insert(
        "mp_chat_history",
        {
            "role": str(role or ""),
            "content": str(content or ""),
            "tool_name": str(tool_name or ""),
            "created": now_iso(),
        },
    )


def list_chat_history(db: Any, limit: int = 100) -> list[dict]:
    ensure_tables(db)
    rows = db.query_all(
        "SELECT * FROM mp_chat_history ORDER BY id DESC LIMIT ?", (int(limit),)
    )
    return list(reversed(rows))


def create_pending_action(db: Any, tool: str, args: dict, summary: str) -> int:
    ensure_tables(db)
    return db.insert(
        "mp_pending_actions",
        {
            "tool": str(tool or ""),
            "args_json": json.dumps(args or {}, ensure_ascii=False),
            "summary": str(summary or ""),
            "status": "pending",
            "result": "",
            "created": now_iso(),
            "decided_at": "",
        },
    )


def get_pending_action(db: Any, action_id: int) -> dict | None:
    ensure_tables(db)
    row = db.query_one("SELECT * FROM mp_pending_actions WHERE id=?", (int(action_id),))
    if not row:
        return None
    out = dict(row)
    try:
        out["args"] = json.loads(out.get("args_json") or "{}")
    except (TypeError, ValueError):
        out["args"] = {}
    return out


def list_pending_actions(db: Any, status: str = "pending", limit: int = 50) -> list[dict]:
    ensure_tables(db)
    rows = db.query_all(
        "SELECT * FROM mp_pending_actions WHERE status=? ORDER BY id DESC LIMIT ?",
        (status, int(limit)),
    )
    out = []
    for row in rows:
        d = dict(row)
        try:
            d["args"] = json.loads(d.get("args_json") or "{}")
        except (TypeError, ValueError):
            d["args"] = {}
        out.append(d)
    return out


def decide_pending_action(db: Any, action_id: int, status: str, result: str = "") -> None:
    ensure_tables(db)
    db.execute(
        "UPDATE mp_pending_actions SET status=?, result=?, decided_at=? WHERE id=?",
        (status, str(result or "")[:1000], now_iso(), int(action_id)),
    )
