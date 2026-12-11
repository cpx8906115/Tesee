"""PT 站点模块数据表：站点 / PT 订阅 / 下载记录。

表名统一 ``pt_*`` 前缀。建表 SQL 同时写入 ``app/db.py`` 的 _SCHEMA（主应用
启动即建表），本模块的 :func:`ensure_tables` 幂等兜底。

站点 Cookie 不落本表：经 SettingsStore 的 secret 机制加密存储，键名为
``pt_site_cookie_{site_id}``（与其它凭据同一加密通道，页面不回显明文）。
"""

from __future__ import annotations

import json
from typing import Any

from ..db import now_iso
from ..mp.common import sget_secret, sset_secret

SCHEMA = """
CREATE TABLE IF NOT EXISTS pt_sites (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL DEFAULT '',
    base_url TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    priority INTEGER NOT NULL DEFAULT 100,
    category TEXT NOT NULL DEFAULT 'tesee',
    cat_movie TEXT NOT NULL DEFAULT '',
    cat_tv TEXT NOT NULL DEFAULT '',
    last_check_at TEXT NOT NULL DEFAULT '',
    last_check_ok INTEGER NOT NULL DEFAULT 0,
    last_check_msg TEXT NOT NULL DEFAULT '',
    last_stats_json TEXT NOT NULL DEFAULT '{}',
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS pt_subs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    title TEXT NOT NULL DEFAULT '',
    media_type TEXT NOT NULL DEFAULT 'tv',
    tmdb_id TEXT NOT NULL DEFAULT '',
    year TEXT NOT NULL DEFAULT '',
    season INTEGER NOT NULL DEFAULT 1,
    total_eps INTEGER NOT NULL DEFAULT 0,
    keywords TEXT NOT NULL DEFAULT '',
    target_res TEXT NOT NULL DEFAULT '',
    min_seeders INTEGER NOT NULL DEFAULT 0,
    site_ids TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    state TEXT NOT NULL DEFAULT 'following',
    state_reason TEXT NOT NULL DEFAULT '',
    missing_eps_json TEXT NOT NULL DEFAULT '[]',
    owned_eps_json TEXT NOT NULL DEFAULT '[]',
    last_check TEXT NOT NULL DEFAULT '',
    search_backoff_streak INTEGER NOT NULL DEFAULT 0,
    next_search_at TEXT NOT NULL DEFAULT '',
    last_search_sig TEXT NOT NULL DEFAULT '',
    last_search_at TEXT NOT NULL DEFAULT '',
    tmdb_checked_at TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS pt_downloads (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sub_id INTEGER REFERENCES pt_subs(id) ON DELETE SET NULL,
    site_id INTEGER NOT NULL DEFAULT 0,
    torrent_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    episodes_json TEXT NOT NULL DEFAULT '[]',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    free INTEGER NOT NULL DEFAULT 0,
    seeders INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT '',
    UNIQUE(site_id, torrent_id)
);
CREATE INDEX IF NOT EXISTS idx_pt_subs_enabled ON pt_subs(enabled);
CREATE INDEX IF NOT EXISTS idx_pt_downloads_sub ON pt_downloads(sub_id);
CREATE TABLE IF NOT EXISTS pt_checkins (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id INTEGER NOT NULL DEFAULT 0,
    date TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    bonus TEXT NOT NULL DEFAULT '',
    bonus_value REAL,
    streak_days INTEGER,
    message TEXT NOT NULL DEFAULT '',
    checked_at TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT '',
    UNIQUE(site_id, date)
);
CREATE INDEX IF NOT EXISTS idx_pt_checkins_site_date ON pt_checkins(site_id, date);
"""


def ensure_tables(db: Any) -> None:
    """幂等建表（IF NOT EXISTS）+ 旧库退避列幂等补列。"""
    fn = getattr(db, "executescript", None)
    if callable(fn):
        fn(SCHEMA)
    else:
        for stmt in SCHEMA.split(";"):
            stmt = stmt.strip()
            if stmt:
                db.execute(stmt)
    # 签到重试计数列（旧库补列，幂等）
    try:
        checkin_cols = {str(r["name"]) for r in
                        db.query_all("PRAGMA table_info(pt_checkins)")}
        if checkin_cols and "attempts" not in checkin_cols:
            db.execute("ALTER TABLE pt_checkins ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0")
    except Exception:
        pass
    # 订阅请求量治理列（旧库补列，幂等）
    try:
        existing = {str(r["name"]) for r in
                    db.query_all("PRAGMA table_info(pt_subs)")}
        for column, ddl in {
            "search_backoff_streak": "INTEGER NOT NULL DEFAULT 0",
            "next_search_at": "TEXT NOT NULL DEFAULT ''",
            "last_search_sig": "TEXT NOT NULL DEFAULT ''",
            "last_search_at": "TEXT NOT NULL DEFAULT ''",
            "tmdb_checked_at": "TEXT NOT NULL DEFAULT ''",
        }.items():
            if existing and column not in existing:
                db.execute(f"ALTER TABLE pt_subs ADD COLUMN {column} {ddl}")
    except Exception:
        pass


# ---------------------------------------------------------------------------
# 站点
# ---------------------------------------------------------------------------

def cookie_key(site_id: int) -> str:
    return f"pt_site_cookie_{int(site_id)}"


def get_site_cookie(settings: Any, site_id: int) -> str:
    return sget_secret(settings, cookie_key(site_id))


def set_site_cookie(settings: Any, site_id: int, cookie: str) -> None:
    sset_secret(settings, cookie_key(site_id), cookie or "")


def _site_view(row: dict, settings: Any = None) -> dict:
    out = dict(row)
    try:
        stats = json.loads(out.get("last_stats_json") or "{}")
    except (TypeError, ValueError):
        stats = {}
    out["stats"] = stats if isinstance(stats, dict) else {}
    out["cookie_set"] = bool(get_site_cookie(settings, out["id"])) if settings is not None else False
    return out


def list_sites(db: Any, settings: Any = None, *, enabled_only: bool = False) -> list[dict]:
    ensure_tables(db)
    sql = "SELECT * FROM pt_sites"
    if enabled_only:
        sql += " WHERE enabled=1"
    sql += " ORDER BY priority, id"
    return [_site_view(r, settings) for r in db.query_all(sql)]


def get_site(db: Any, site_id: int, settings: Any = None) -> dict | None:
    ensure_tables(db)
    row = db.query_one("SELECT * FROM pt_sites WHERE id=?", (int(site_id),))
    return _site_view(row, settings) if row else None


def save_site(
    db: Any,
    settings: Any,
    *,
    site_id: int = 0,
    name: str = "",
    base_url: str = "",
    cookie: str = "",
    enabled: bool = True,
    priority: int = 100,
    category: str = "tesee",
    cat_movie: str = "",
    cat_tv: str = "",
) -> int:
    """新建/更新站点；cookie 非空才写入（留空保留原值）。返回站点 id。"""
    ensure_tables(db)
    now = now_iso()
    values = {
        "name": str(name or "").strip()[:80],
        "base_url": str(base_url or "").strip().rstrip("/")[:300],
        "enabled": 1 if enabled else 0,
        "priority": int(priority or 100),
        "category": str(category or "tesee").strip()[:40] or "tesee",
        "cat_movie": str(cat_movie or "").strip()[:40],
        "cat_tv": str(cat_tv or "").strip()[:40],
        "updated": now,
    }
    if site_id:
        db.execute(
            "UPDATE pt_sites SET name=?, base_url=?, enabled=?, priority=?, category=?, "
            "cat_movie=?, cat_tv=?, updated=? WHERE id=?",
            (values["name"], values["base_url"], values["enabled"], values["priority"],
             values["category"], values["cat_movie"], values["cat_tv"], now, int(site_id)),
        )
        sid = int(site_id)
    else:
        values["created"] = now
        sid = int(db.insert("pt_sites", values))
    if cookie:
        set_site_cookie(settings, sid, cookie.strip())
    return sid


def delete_site(db: Any, settings: Any, site_id: int) -> None:
    ensure_tables(db)
    db.execute("DELETE FROM pt_sites WHERE id=?", (int(site_id),))
    db.execute("DELETE FROM pt_checkins WHERE site_id=?", (int(site_id),))
    set_site_cookie(settings, site_id, "")


def update_site_check(db: Any, site_id: int, *, ok: bool, message: str,
                      stats: dict | None = None) -> None:
    ensure_tables(db)
    db.execute(
        "UPDATE pt_sites SET last_check_at=?, last_check_ok=?, last_check_msg=?, "
        "last_stats_json=?, updated=? WHERE id=?",
        (now_iso(), 1 if ok else 0, str(message or "")[:300],
         json.dumps(stats or {}, ensure_ascii=False), now_iso(), int(site_id)),
    )


# ---------------------------------------------------------------------------
# PT 订阅
# ---------------------------------------------------------------------------

def _sub_view(row: dict) -> dict:
    out = dict(row)
    for key in ("missing_eps_json", "owned_eps_json"):
        try:
            parsed = json.loads(out.get(key) or "[]")
        except (TypeError, ValueError):
            parsed = []
        out[key.replace("_json", "")] = [int(e) for e in parsed if str(e).isdigit()] \
            if isinstance(parsed, list) else []
    raw_ids = str(out.get("site_ids") or "").strip()
    out["site_id_list"] = [int(x) for x in raw_ids.split(",") if x.strip().isdigit()]
    return out


def list_subs(db: Any, *, enabled_only: bool = False) -> list[dict]:
    ensure_tables(db)
    sql = "SELECT * FROM pt_subs"
    if enabled_only:
        sql += " WHERE enabled=1"
    sql += " ORDER BY id DESC"
    return [_sub_view(r) for r in db.query_all(sql)]


def get_sub(db: Any, sub_id: int) -> dict | None:
    ensure_tables(db)
    row = db.query_one("SELECT * FROM pt_subs WHERE id=?", (int(sub_id),))
    return _sub_view(row) if row else None


def create_sub(
    db: Any,
    *,
    title: str,
    media_type: str = "tv",
    tmdb_id: str = "",
    year: str = "",
    season: int = 1,
    total_eps: int = 0,
    keywords: str = "",
    target_res: str = "",
    min_seeders: int = 0,
    site_ids: list[int] | None = None,
    enabled: bool = True,
) -> int:
    ensure_tables(db)
    now = now_iso()
    return int(db.insert("pt_subs", {
        "title": str(title or "").strip()[:120],
        "media_type": media_type if media_type in ("movie", "tv") else "tv",
        "tmdb_id": str(tmdb_id or "").strip()[:20],
        "year": str(year or "").strip()[:4],
        "season": max(1, int(season or 1)),
        "total_eps": max(0, int(total_eps or 0)),
        "keywords": str(keywords or "").strip()[:200],
        "target_res": str(target_res or "").strip()[:20],
        "min_seeders": max(0, int(min_seeders or 0)),
        "site_ids": ",".join(str(int(x)) for x in (site_ids or [])),
        "enabled": 1 if enabled else 0,
        "state": "following",
        "created": now,
        "updated": now,
    }))


def update_sub(db: Any, sub_id: int, fields: dict) -> None:
    ensure_tables(db)
    allowed = {
        "title", "media_type", "tmdb_id", "year", "season", "total_eps", "keywords",
        "target_res", "min_seeders", "site_ids", "enabled", "state", "state_reason",
        "missing_eps_json", "owned_eps_json", "last_check",
        "search_backoff_streak", "next_search_at", "last_search_sig",
        "last_search_at", "tmdb_checked_at",
    }
    sets = {k: v for k, v in (fields or {}).items() if k in allowed}
    if not sets:
        return
    sets["updated"] = now_iso()
    assignments = ", ".join(f"{k}=?" for k in sets)
    db.execute(f"UPDATE pt_subs SET {assignments} WHERE id=?",
               (*sets.values(), int(sub_id)))


def delete_sub(db: Any, sub_id: int) -> None:
    ensure_tables(db)
    db.execute("DELETE FROM pt_subs WHERE id=?", (int(sub_id),))


# ---------------------------------------------------------------------------
# 下载记录（去重与集数覆盖依据）
# ---------------------------------------------------------------------------

def get_download(db: Any, site_id: int, torrent_id: str) -> dict | None:
    ensure_tables(db)
    return db.query_one(
        "SELECT * FROM pt_downloads WHERE site_id=? AND torrent_id=?",
        (int(site_id), str(torrent_id)),
    )


def record_download(
    db: Any,
    *,
    sub_id: int | None,
    site_id: int,
    torrent_id: str,
    title: str = "",
    episodes: list[int] | None = None,
    size_bytes: int = 0,
    free: bool = False,
    seeders: int = 0,
    status: str = "pushed",
    error: str = "",
) -> int:
    ensure_tables(db)
    now = now_iso()
    existing = get_download(db, site_id, torrent_id)
    values = (
        sub_id, str(title or "")[:300],
        json.dumps(sorted({int(e) for e in (episodes or []) if int(e) > 0})),
        int(size_bytes or 0), 1 if free else 0, int(seeders or 0),
        str(status or "")[:40], str(error or "")[:500], now,
    )
    if existing:
        db.execute(
            "UPDATE pt_downloads SET sub_id=?, title=?, episodes_json=?, size_bytes=?, "
            "free=?, seeders=?, status=?, error=?, updated=? WHERE id=?",
            (*values, int(existing["id"])),
        )
        return int(existing["id"])
    return int(db.insert("pt_downloads", {
        "sub_id": sub_id, "site_id": int(site_id), "torrent_id": str(torrent_id),
        "title": values[1], "episodes_json": values[2], "size_bytes": values[3],
        "free": values[4], "seeders": values[5], "status": values[6],
        "error": values[7], "created": now, "updated": now,
    }))


def downloaded_episodes(db: Any, sub_id: int) -> set[int]:
    """该订阅已成功推送下载覆盖的集数（status=pushed）。"""
    ensure_tables(db)
    rows = db.query_all(
        "SELECT episodes_json FROM pt_downloads WHERE sub_id=? AND status='pushed'",
        (int(sub_id),),
    )
    eps: set[int] = set()
    for row in rows:
        try:
            parsed = json.loads(row.get("episodes_json") or "[]")
        except (TypeError, ValueError):
            parsed = []
        if isinstance(parsed, list):
            eps.update(int(e) for e in parsed if str(e).isdigit())
    return eps


def list_downloads(db: Any, *, sub_id: int | None = None, limit: int = 50) -> list[dict]:
    ensure_tables(db)
    if sub_id is not None:
        rows = db.query_all(
            "SELECT * FROM pt_downloads WHERE sub_id=? ORDER BY id DESC LIMIT ?",
            (int(sub_id), int(limit)),
        )
    else:
        rows = db.query_all(
            "SELECT * FROM pt_downloads ORDER BY id DESC LIMIT ?", (int(limit),))
    out = []
    for row in rows:
        d = dict(row)
        try:
            parsed = json.loads(d.get("episodes_json") or "[]")
        except (TypeError, ValueError):
            parsed = []
        d["episodes"] = [int(e) for e in parsed if str(e).isdigit()] if isinstance(parsed, list) else []
        out.append(d)
    return out


# ---------------------------------------------------------------------------
# 每日签到记录（site+date 唯一，留历史）
# ---------------------------------------------------------------------------

def checkin_today() -> str:
    """签到日期口径：本地日期（站点多按本地时区零点重置）。"""
    from datetime import datetime

    return datetime.now().astimezone().date().isoformat()


def get_checkin(db: Any, site_id: int, date: str | None = None) -> dict | None:
    ensure_tables(db)
    return db.query_one(
        "SELECT * FROM pt_checkins WHERE site_id=? AND date=?",
        (int(site_id), date or checkin_today()),
    )


def latest_checkin(db: Any, site_id: int) -> dict | None:
    ensure_tables(db)
    return db.query_one(
        "SELECT * FROM pt_checkins WHERE site_id=? ORDER BY date DESC, id DESC LIMIT 1",
        (int(site_id),),
    )


def record_checkin(
    db: Any,
    *,
    site_id: int,
    status: str,
    date: str | None = None,
    bonus: str = "",
    bonus_value: float | None = None,
    streak_days: int | None = None,
    message: str = "",
) -> int:
    """写入/更新当日签到结果（同 site+date 覆盖更新，不重复建行）。"""
    ensure_tables(db)
    day = date or checkin_today()
    now = now_iso()
    existing = get_checkin(db, site_id, day)
    values = (
        str(status or "")[:20], str(bonus or "")[:40],
        bonus_value, streak_days, str(message or "")[:300], now, now,
    )
    if existing:
        attempts = int(existing.get("attempts") or 0) + 1
        db.execute(
            "UPDATE pt_checkins SET status=?, bonus=?, bonus_value=?, streak_days=?, "
            "message=?, checked_at=?, updated=?, attempts=? WHERE id=?",
            (*values, attempts, int(existing["id"])),
        )
        return int(existing["id"])
    return int(db.insert("pt_checkins", {
        "site_id": int(site_id), "date": day, "status": values[0],
        "bonus": values[1], "bonus_value": values[2], "streak_days": values[3],
        "message": values[4], "checked_at": now, "attempts": 1,
        "created": now, "updated": now,
    }))


def checkin_status_map(db: Any, site_ids: list[int]) -> dict[int, dict]:
    """站点 id → {today: 今日记录|None, latest: 最近记录|None}（设置页展示）。"""
    ensure_tables(db)
    out: dict[int, dict] = {}
    for sid in site_ids:
        out[int(sid)] = {
            "today": get_checkin(db, int(sid)),
            "latest": latest_checkin(db, int(sid)),
        }
    return out
