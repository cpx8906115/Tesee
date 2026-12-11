"""Tesee Web 应用：FastAPI 页面层（仪表盘 / 任务 / 历史 / 识别测试 / 设置）。

与核心层按契约对接：
- app.db.Database(path) 与 list_tasks/get_task/create_task/update_task/delete_task/
  add_history/list_history/get_history；tasks/history 字段见项目契约。
- app.config.SettingsStore(db, cipher) get/set/get_secret/set_secret 与 DEFAULT_SETTINGS。
- app.crypto.CredentialCipher(data_dir)。
- app.recognize.recognize(file_name, folder_hint, tmdb, ai, use_ai=True)（async）。
- app.parser.parse_filename / extract_tmdb_hint；app.tmdb.TMDBClient(api_key)；
  app.ai.AIClient(base_url, model, api_key)。
- app.watcher.process_task(task, db, settings) / run_once(db, settings)（async）。
- app.archiver.default_category_rules / build_target_relpath / category_for。
- app.db 同步 CRUD：list_sync_tasks/get_sync_task/create_sync_task/update_sync_task/
  delete_sync_task/list_sync_runs/get_sync_run；app.syncer.start_sync/scan_and_sync/
  scheduler_loop（STRM 同步任务，见 /sync 页面）。
- app.db 秒传 CRUD：create_rapid_task/list_rapid_tasks/get_rapid_task/update_rapid_task/
  delete_rapid_task/list_rapid_runs/list_rapid_history/rapid_counts 与
  create_clean_task/list_clean_tasks/get_clean_task/update_clean_task/delete_clean_task/
  list_clean_runs；app.rapid.run_rapid_task/run_clean_task/import_codes/export_codes/
  run_due/make_client；app.clients.p115.qr_token/qr_status/qr_login/P115Client
  （115 秒传，见 /p115、/rapid、/clean 页面）。

核心层模块尚未就绪时，本文件内的最小兜底实现（_Fallback* / _fallback_*）保证
Web 层可独立运行与测试；核心模块一旦可导入即自动切换为正式实现，兜底停用。
兜底仅存在于本文件，不写核心模块文件。
"""
from __future__ import annotations

import asyncio
import dataclasses
import importlib
import inspect
import json
import logging
import os
import re
import secrets
import sqlite3
import threading
import time
from contextlib import asynccontextmanager
from datetime import date, datetime
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from urllib.parse import quote, urlencode

from fastapi import APIRouter, FastAPI, Form, Request
from fastapi.responses import FileResponse, JSONResponse, PlainTextResponse, RedirectResponse
from fastapi.staticfiles import StaticFiles
from fastapi.templating import Jinja2Templates
from itsdangerous import URLSafeTimedSerializer
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.middleware.gzip import GZipMiddleware

logger = logging.getLogger("mymedia.web")
logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")

from .logredact import install_log_redaction  # noqa: E402

install_log_redaction()

BASE_DIR = Path(__file__).resolve().parent
TEMPLATES_DIR = BASE_DIR / "templates"
STATIC_DIR = BASE_DIR / "static"

SESSION_COOKIE = "mymedia_session"
COOKIE_MAX_AGE = 7 * 24 * 3600
SESSION_SALT = "mymedia-session"

SUCCESS_STATUSES = {"success", "ok", "done", "archived", "completed", "exists"}
UNMATCHED_STATUSES = {"unmatched", "no_match", "not_found", "nomatch"}
FAILED_STATUSES = {"failed", "error", "fail"}
DRY_STATUSES = {"dry_run", "dryrun", "preview", "dry"}

VIDEO_EXTS = {".mkv", ".mp4", ".avi", ".mov", ".ts", ".m2ts", ".wmv", ".flv", ".webm", ".rmvb", ".mpg", ".mpeg"}


# ---------------------------------------------------------------------------
# 通用辅助（不依赖核心层）
# ---------------------------------------------------------------------------

def _now_str() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def _truthy(v: Any) -> bool:
    if isinstance(v, bool):
        return v
    if v is None:
        return False
    if isinstance(v, (int, float)):
        return v != 0
    return str(v).strip().lower() in ("1", "true", "yes", "on", "ok")


def _to_int(v: Any, default: int | None = None) -> int | None:
    try:
        if v is None or (isinstance(v, str) and v.strip() == ""):
            return default
        return int(float(v))
    except Exception:
        return default


def _row(r: Any) -> dict[str, Any] | None:
    if r is None:
        return None
    if isinstance(r, dict):
        return dict(r)
    try:
        if dataclasses.is_dataclass(r) and not isinstance(r, type):
            return dataclasses.asdict(r)
    except Exception:
        pass
    dump = getattr(r, "model_dump", None)
    if callable(dump):
        try:
            return dict(dump())
        except Exception:
            pass
    keys = getattr(r, "keys", None)
    if callable(keys):
        try:
            return {k: r[k] for k in keys()}
        except Exception:
            pass
    if hasattr(r, "__dict__"):
        return {k: v for k, v in vars(r).items() if not k.startswith("_")}
    return {"value": r}


def _rows(rs: Any) -> list[dict[str, Any]]:
    if not rs:
        return []
    out: list[dict[str, Any]] = []
    for r in rs:
        d = _row(r)
        if d is not None:
            out.append(d)
    return out


def _obj_to_dict(obj: Any, fields: list[str] | None = None) -> dict[str, Any] | None:
    if obj is None:
        return None
    d = _row(obj)
    if d is not None and set(d.keys()) != {"value"}:
        return d
    if fields:
        out = {f: getattr(obj, f) for f in fields if hasattr(obj, f)}
        return out or None
    return d


# --- Settings 防御性读写 ---

def sget(settings: Any, key: str, default: str = "") -> str:
    try:
        v = settings.get(key, default)
    except TypeError:
        try:
            v = settings.get(key)
        except Exception:
            return default
    except Exception:
        return default
    return default if v is None else str(v)


def sget_secret(settings: Any, key: str) -> str:
    try:
        v = settings.get_secret(key)
    except Exception:
        try:
            v = settings.get(key, "")
        except Exception:
            v = ""
    return "" if v is None else str(v)


def sset(settings: Any, key: str, value: str) -> None:
    try:
        settings.set(key, value)
    except Exception:
        logger.exception("settings.set 失败 key=%s", key)


def sset_secret(settings: Any, key: str, value: str) -> None:
    try:
        settings.set_secret(key, value)
    except Exception:
        try:
            settings.set(key, value)
        except Exception:
            logger.exception("settings.set_secret 失败 key=%s", key)


def sget_int(settings: Any, key: str, default: int = 0) -> int:
    try:
        return int(settings.get_int(key, default))
    except Exception:
        pass
    try:
        return int(float(sget(settings, key, str(default))))
    except Exception:
        return default


def sget_bool(settings: Any, key: str, default: bool = False) -> bool:
    try:
        return bool(settings.get_bool(key, default))
    except Exception:
        raw = sget(settings, key, "").strip().lower()
        if raw in ("1", "true", "yes", "on"):
            return True
        if raw in ("0", "false", "no", "off"):
            return False
        return default


# --- DB 直查辅助（计数 / file_states 重置等 Web 层直操作） ---

def _db_query_all(db: Any, sql: str, params: tuple = ()) -> list[dict[str, Any]] | None:
    fn = getattr(db, "query_all", None)
    if callable(fn):
        for attempt in ((sql, tuple(params)), (sql, list(params)), (sql,)):
            try:
                return _rows(fn(*attempt))
            except TypeError:
                continue
            except Exception:
                return None
        return None
    conn = getattr(db, "_conn", None) or getattr(db, "conn", None) or getattr(db, "connection", None)
    if conn is not None:
        try:
            cur = conn.execute(sql, tuple(params))
            return _rows(cur.fetchall())
        except Exception:
            return None
    fn = getattr(db, "execute", None)
    if callable(fn):
        try:
            cur = fn(sql, tuple(params))
            if cur is not None and hasattr(cur, "fetchall"):
                return _rows(cur.fetchall())
        except Exception:
            return None
    return None


def _db_execute(db: Any, sql: str, params: tuple = ()) -> bool:
    fn = getattr(db, "execute", None)
    if callable(fn):
        for attempt in ((sql, tuple(params)), (sql, list(params)), (sql,)):
            try:
                fn(*attempt)
                return True
            except TypeError:
                continue
            except Exception:
                logger.exception("SQL 执行失败: %s", sql[:120])
                return False
        return False
    conn = getattr(db, "_conn", None) or getattr(db, "conn", None) or getattr(db, "connection", None)
    if conn is not None:
        try:
            conn.execute(sql, tuple(params))
            conn.commit()
            return True
        except Exception:
            logger.exception("SQL 执行失败: %s", sql[:120])
            return False
    return False


# ---------------------------------------------------------------------------
# 核心层兜底实现（正式模块可导入时不使用）
# ---------------------------------------------------------------------------

_FALLBACK_SCHEMA = """
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT, updated TEXT);
CREATE TABLE IF NOT EXISTS tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, watch_dir TEXT,
  target_root TEXT, strm_root TEXT, category_rules TEXT, enabled INTEGER DEFAULT 0,
  use_ai INTEGER DEFAULT 1, dry_run INTEGER DEFAULT 1, delete_empty_dir INTEGER DEFAULT 0,
  created TEXT, updated TEXT);
CREATE TABLE IF NOT EXISTS history (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  source_path TEXT, file_name TEXT, status TEXT, recognition_json TEXT, tmdb_id INTEGER,
  title TEXT, season INTEGER, episode INTEGER, target_path TEXT, strm_path TEXT,
  used_ai INTEGER DEFAULT 0, error TEXT, created TEXT);
CREATE TABLE IF NOT EXISTS file_states (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  source_path TEXT, processed INTEGER DEFAULT 0, size INTEGER, mtime REAL, updated TEXT,
  UNIQUE(task_id, source_path));
CREATE TABLE IF NOT EXISTS sync_tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT,
  media_dir TEXT, strm_dir TEXT, strm_exts TEXT, metadata_exts TEXT, exclude_words TEXT,
  enabled INTEGER DEFAULT 0, dry_run INTEGER DEFAULT 1, remove_orphans INTEGER DEFAULT 1,
  copy_metadata INTEGER DEFAULT 1, interval_minutes INTEGER DEFAULT 0,
  last_run_at TEXT, last_stats_json TEXT, created TEXT, updated TEXT);
CREATE TABLE IF NOT EXISTS sync_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  started_at TEXT, finished_at TEXT, status TEXT, stats_json TEXT, error TEXT);
"""


class _FallbackDatabase:
    def __init__(self, path: Any) -> None:
        self.path = str(path)
        Path(self.path).parent.mkdir(parents=True, exist_ok=True)
        self._conn = sqlite3.connect(self.path, check_same_thread=False)
        self._conn.row_factory = sqlite3.Row
        self._lock = threading.Lock()
        self.init()

    def init(self) -> None:
        with self._lock:
            self._conn.executescript(_FALLBACK_SCHEMA)
            self._conn.commit()

    def query_all(self, sql: str, params: Any = ()) -> list[dict[str, Any]]:
        with self._lock:
            cur = self._conn.execute(sql, tuple(params or ()))
            return [dict(r) for r in cur.fetchall()]

    def query_one(self, sql: str, params: Any = ()) -> dict[str, Any] | None:
        rows = self.query_all(sql, params)
        return rows[0] if rows else None

    def execute(self, sql: str, params: Any = ()) -> None:
        with self._lock:
            self._conn.execute(sql, tuple(params or ()))
            self._conn.commit()

    def insert(self, table: str, data: dict[str, Any]) -> int:
        names = list(data.keys())
        sql = f"INSERT INTO {table} ({', '.join(names)}) VALUES ({', '.join('?' for _ in names)})"
        with self._lock:
            cur = self._conn.execute(sql, tuple(data[n] for n in names))
            self._conn.commit()
            return int(cur.lastrowid or 0)


_TASK_COLUMNS = ["name", "watch_dir", "target_root", "strm_root", "category_rules",
                 "enabled", "use_ai", "dry_run", "delete_empty_dir", "created", "updated"]
_HISTORY_COLUMNS = ["task_id", "source_path", "file_name", "status", "recognition_json",
                    "tmdb_id", "title", "season", "episode", "target_path", "strm_path",
                    "used_ai", "error", "created"]


def _fallback_list_tasks(db: Any) -> list[dict[str, Any]]:
    return db.query_all("SELECT * FROM tasks ORDER BY id ASC")


def _fallback_get_task(db: Any, task_id: int) -> dict[str, Any] | None:
    return db.query_one("SELECT * FROM tasks WHERE id=?", (task_id,))


def _fallback_create_task(db: Any, data: dict[str, Any]) -> int:
    row = {k: v for k, v in data.items() if k in _TASK_COLUMNS}
    now = _now_str()
    row.setdefault("created", now)
    row.setdefault("updated", now)
    return db.insert("tasks", row)


def _fallback_update_task(db: Any, task_id: int, data: dict[str, Any]) -> None:
    row = {k: v for k, v in data.items() if k in _TASK_COLUMNS}
    if not row:
        return
    row["updated"] = _now_str()
    sets = ", ".join(f"{k}=?" for k in row)
    db.execute(f"UPDATE tasks SET {sets} WHERE id=?", tuple(row.values()) + (task_id,))


def _fallback_delete_task(db: Any, task_id: int) -> None:
    db.execute("DELETE FROM tasks WHERE id=?", (task_id,))


def _fallback_add_history(db: Any, data: dict[str, Any]) -> int:
    row = {k: v for k, v in data.items() if k in _HISTORY_COLUMNS}
    row.setdefault("created", _now_str())
    return db.insert("history", row)


def _fallback_list_history(db: Any, limit: int = 50, offset: int = 0) -> list[dict[str, Any]]:
    return db.query_all("SELECT * FROM history ORDER BY id DESC LIMIT ? OFFSET ?", (int(limit), int(offset)))


def _fallback_get_history(db: Any, history_id: int) -> dict[str, Any] | None:
    return db.query_one("SELECT * FROM history WHERE id=?", (history_id,))


_SYNC_TASK_COLUMNS = ["name", "media_dir", "strm_dir", "strm_exts", "metadata_exts",
                      "exclude_words", "enabled", "dry_run", "remove_orphans",
                      "copy_metadata", "interval_minutes", "last_run_at",
                      "last_stats_json", "created", "updated"]


def _fallback_list_sync_tasks(db: Any) -> list[dict[str, Any]]:
    return db.query_all("SELECT * FROM sync_tasks ORDER BY id ASC")


def _fallback_get_sync_task(db: Any, task_id: int) -> dict[str, Any] | None:
    return db.query_one("SELECT * FROM sync_tasks WHERE id=?", (task_id,))


def _fallback_create_sync_task(db: Any, data: dict[str, Any]) -> int:
    row = {k: v for k, v in data.items() if k in _SYNC_TASK_COLUMNS}
    now = _now_str()
    row.setdefault("created", now)
    row.setdefault("updated", now)
    return db.insert("sync_tasks", row)


def _fallback_update_sync_task(db: Any, task_id: int, data: dict[str, Any]) -> None:
    row = {k: v for k, v in data.items() if k in _SYNC_TASK_COLUMNS}
    if not row:
        return
    row["updated"] = _now_str()
    sets = ", ".join(f"{k}=?" for k in row)
    db.execute(f"UPDATE sync_tasks SET {sets} WHERE id=?", tuple(row.values()) + (task_id,))


def _fallback_delete_sync_task(db: Any, task_id: int) -> None:
    db.execute("DELETE FROM sync_runs WHERE task_id=?", (task_id,))
    db.execute("DELETE FROM sync_tasks WHERE id=?", (task_id,))


def _fallback_list_sync_runs(db: Any, task_id: int, limit: int = 20) -> list[dict[str, Any]]:
    return db.query_all(
        "SELECT * FROM sync_runs WHERE task_id=? ORDER BY id DESC LIMIT ?",
        (int(task_id), int(limit)),
    )


def _fallback_get_sync_run(db: Any, run_id: int) -> dict[str, Any] | None:
    return db.query_one("SELECT * FROM sync_runs WHERE id=?", (run_id,))


class _FallbackCipher:
    """Fernet 加密兜底；cryptography 缺失时退化为带密钥的异或混淆（仅应急）。"""

    def __init__(self, data_dir: Any) -> None:
        self.key_path = Path(data_dir) / "secret.key"
        self.key_path.parent.mkdir(parents=True, exist_ok=True)
        if self.key_path.exists():
            self._key = self.key_path.read_bytes().strip()
        else:
            try:
                from cryptography.fernet import Fernet

                self._key = Fernet.generate_key()
            except Exception:
                self._key = secrets.token_bytes(32)
            self.key_path.write_bytes(self._key)
            try:
                os.chmod(self.key_path, 0o600)
            except Exception:
                pass
        self._fernet = None
        try:
            from cryptography.fernet import Fernet

            self._fernet = Fernet(self._key)
        except Exception:
            self._fernet = None

    def encrypt(self, text: str) -> str:
        if self._fernet is not None:
            return self._fernet.encrypt(text.encode()).decode()
        import base64

        raw = text.encode()
        x = bytes(b ^ self._key[i % len(self._key)] for i, b in enumerate(raw))
        return "xor:" + base64.b64encode(x).decode()

    def decrypt(self, token: str) -> str:
        if token.startswith("xor:"):
            import base64

            raw = base64.b64decode(token[4:])
            return bytes(b ^ self._key[i % len(self._key)] for i, b in enumerate(raw)).decode()
        if self._fernet is not None:
            return self._fernet.decrypt(token.encode()).decode()
        return token

    encrypt_text = encrypt
    decrypt_text = decrypt


class _FallbackSettings:
    def __init__(self, db: Any, cipher: Any) -> None:
        self._db = db
        self._cipher = cipher

    def get(self, key: str, default: str = "") -> str:
        row = self._db.query_one("SELECT value FROM settings WHERE key=?", (key,))
        if not row or row.get("value") is None:
            return default
        return str(row["value"])

    def set(self, key: str, value: str) -> None:
        self._db.execute(
            "INSERT INTO settings (key, value, updated) VALUES (?, ?, ?) "
            "ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated=excluded.updated",
            (key, str(value), _now_str()),
        )

    def get_secret(self, key: str) -> str:
        raw = self.get(key, "")
        if raw.startswith("enc:"):
            try:
                return self._cipher.decrypt(raw[4:])
            except Exception:
                return ""
        return raw

    def set_secret(self, key: str, value: str) -> None:
        self.set(key, "enc:" + self._cipher.encrypt(value))

    def get_int(self, key: str, default: int = 0) -> int:
        try:
            return int(float(self.get(key, str(default))))
        except Exception:
            return default

    def get_bool(self, key: str, default: bool = False) -> bool:
        raw = self.get(key, "")
        if raw == "":
            return default
        return raw.strip().lower() in ("1", "true", "yes", "on")


_FALLBACK_DEFAULT_SETTINGS: dict[str, str] = {
    "tmdb_api_key": "", "ai_base_url": "https://api.openai.com/v1", "ai_model": "",
    "ai_api_key": "", "emby_url": "", "emby_api_key": "", "tg_bot_token": "",
    "tg_chat_id": "", "web_username": "admin", "web_password_hash": "",
    "poll_interval_sec": "300", "max_files_per_run": "50", "session_secret": "",
}


@dataclasses.dataclass
class _ParsedName:
    title: str = ""
    year: int | None = None
    season: int | None = None
    episode: int | None = None
    media_type_hint: str = "movie"
    resolution: str = ""
    source: str = ""
    release_group: str = ""
    raw: str = ""


_TMDB_HINT_RE = re.compile(r"\{tmdb[-= ]?(\d+)\}", re.IGNORECASE)
_SE_RE = re.compile(r"[Ss](\d{1,2})[Ee](\d{1,3})")
_EP_RE = re.compile(r"第\s*(\d{1,3})\s*[集话期]")
_YEAR_RE = re.compile(r"(19\d{2}|20\d{2})")
_RES_RE = re.compile(r"(2160p|1080p|720p|480p|4K|8K)", re.IGNORECASE)
_SRC_RE = re.compile(r"(WEB-DL|WEBRip|BluRay|BDRip|HDTV|HDRip|DVDRip|REMUX)", re.IGNORECASE)


def _fallback_extract_tmdb_hint(path: str, folder_hint: str = "") -> dict | None:
    for text in (path or "", folder_hint or ""):
        m = _TMDB_HINT_RE.search(text)
        if m:
            return {"tmdb_id": int(m.group(1)), "media_type": None, "season": None}
    return None


def _fallback_parse_filename(file_name: str, folder_hint: str = "") -> _ParsedName:
    raw = file_name or ""
    stem = Path(raw).stem if raw else ""
    work = _TMDB_HINT_RE.sub(" ", stem)
    parsed = _ParsedName(raw=raw)
    m = _SE_RE.search(work)
    if m:
        parsed.season, parsed.episode = int(m.group(1)), int(m.group(2))
        parsed.media_type_hint = "tv"
        work = work[: m.start()] + " " + work[m.end():]
    else:
        m2 = _EP_RE.search(work)
        if m2:
            parsed.episode = int(m2.group(1))
            parsed.media_type_hint = "tv"
            work = work[: m2.start()] + " " + work[m2.end():]
    ym = _YEAR_RE.search(work)
    if ym:
        parsed.year = int(ym.group(1))
    rm = _RES_RE.search(work)
    if rm:
        parsed.resolution = rm.group(1)
    sm = _SRC_RE.search(work)
    if sm:
        parsed.source = sm.group(1)
    gm = re.search(r"-([A-Za-z0-9]+)$", work.strip())
    if gm:
        parsed.release_group = gm.group(1)
        work = work[: gm.start()]
    cut = len(work)
    for pat in (_YEAR_RE, _RES_RE, _SRC_RE):
        mm = pat.search(work)
        if mm:
            cut = min(cut, mm.start())
    title = work[:cut]
    title = re.sub(r"[._\[\]()]+", " ", title)
    title = re.sub(r"\s+", " ", title).strip(" -")
    parsed.title = title or stem
    return parsed


class _FallbackTMDBClient:
    def __init__(self, api_key: str = "") -> None:
        self.api_key = api_key


class _FallbackAIClient:
    def __init__(self, base_url: str = "", model: str = "", api_key: str = "") -> None:
        self.base_url, self.model, self.api_key = base_url, model, api_key


async def _fallback_recognize(file_name: str, folder_hint: Any = None, tmdb: Any = None,
                              ai: Any = None, use_ai: bool = True) -> SimpleNamespace:
    parsed = _fallback_parse_filename(file_name, folder_hint if isinstance(folder_hint, str) else "")
    return SimpleNamespace(
        parsed=parsed, ai_result=None, match=None, confidence=0.0, used_ai=False,
        season=parsed.season, episode=parsed.episode,
        note="核心识别引擎未就绪（Web 层兜底实现，仅规则解析）",
    )


def _fallback_default_category_rules() -> dict[str, str]:
    return {"movie": "电影", "tv": "剧集", "anime": "国漫", "documentary": "纪录片"}


def _fallback_category_for(match: Any = None, rules: Any = None, **kw: Any) -> str:
    media_type = kw.get("media_type") or ""
    md = _obj_to_dict(match) or {}
    media_type = media_type or md.get("media_type") or "movie"
    if isinstance(rules, dict) and rules.get(media_type):
        return str(rules[media_type])
    return "剧集" if media_type == "tv" else "电影"


def _fallback_build_target_relpath(*args: Any, **kw: Any) -> str:
    title = str(kw.get("title") or "")
    year = kw.get("year")
    season, episode = kw.get("season"), kw.get("episode")
    media_type = str(kw.get("media_type") or "movie")
    category = str(kw.get("category") or ("剧集" if media_type == "tv" else "电影"))
    file_name = str(kw.get("file_name") or "")
    md = _obj_to_dict(kw.get("match")) or {}
    pd = _obj_to_dict(kw.get("parsed")) or {}
    title = title or str(md.get("title") or pd.get("title") or "未命名")
    year = year or md.get("year") or pd.get("year")
    folder = f"{title} ({year})" if year else title
    ext = Path(file_name).suffix if file_name else ""
    if media_type == "tv" and season is not None and episode is not None:
        return f"{category}/{folder}/Season {int(season):02d}/{title} - S{int(season):02d}E{int(episode):02d}{ext}"
    return f"{category}/{folder}/{file_name or title}"


async def _fallback_process_task(task: Any, db: Any, settings: Any) -> list[dict[str, Any]]:
    t = _row(task) or {}
    watch = Path(str(t.get("watch_dir") or ""))
    if not str(watch) or not watch.is_dir():
        return []
    max_files = sget_int(settings, "max_files_per_run", 50)
    if max_files <= 0:
        max_files = 50
    try:
        files = sorted(p for p in watch.rglob("*") if p.is_file() and p.suffix.lower() in VIDEO_EXTS)
    except Exception:
        return []
    results: list[dict[str, Any]] = []
    for p in files[:max_files]:
        src = str(p)
        rows = _db_query_all(db, "SELECT processed FROM file_states WHERE task_id=? AND source_path=?",
                             (t.get("id"), src))
        if rows and _truthy(rows[0].get("processed")):
            continue
        rec = await _fallback_recognize(p.name, p.parent.name, None, None,
                                        use_ai=_truthy(t.get("use_ai", 1)))
        parsed = rec.parsed
        if rec.match is not None:
            status = "success"
        elif _truthy(t.get("dry_run", 1)):
            status = "dry_run"
        else:
            status = "unmatched"
        rec_json = json.dumps({"parsed": dataclasses.asdict(parsed), "note": rec.note},
                              ensure_ascii=False, default=str)
        _db_execute(
            db,
            "INSERT INTO history (task_id, source_path, file_name, status, recognition_json, "
            "tmdb_id, title, season, episode, target_path, strm_path, used_ai, error, created) "
            "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
            (t.get("id"), src, p.name, status, rec_json, None, parsed.title,
             parsed.season, parsed.episode, "", "", 0, "", _now_str()),
        )
        if rows:
            _db_execute(db, "UPDATE file_states SET processed=1, updated=? WHERE task_id=? AND source_path=?",
                        (_now_str(), t.get("id"), src))
        else:
            _db_execute(db, "INSERT INTO file_states (task_id, source_path, processed, updated) VALUES (?, ?, 1, ?)",
                        (t.get("id"), src, _now_str()))
        results.append({"file_name": p.name, "status": status, "source_path": src})
    return results


async def _fallback_run_once(db: Any, settings: Any) -> dict[str, Any]:
    tasks = [t for t in _list_tasks(db) if _truthy(t.get("enabled"))]
    total = 0
    for t in tasks:
        total += len(await _fallback_process_task(t, db, settings))
    return {"tasks": len(tasks), "processed": total}


# ---------------------------------------------------------------------------
# 核心层导入（失败则启用兜底）
# ---------------------------------------------------------------------------

def _load_core(module_name: str, names: list[str]) -> dict[str, Any] | None:
    mod = None
    candidates: list[tuple[str, str | None]] = []
    if __package__:
        candidates.append((f".{module_name}", __package__))
    candidates.append((f"app.{module_name}", None))
    for cand, pkg in candidates:
        try:
            mod = importlib.import_module(cand, pkg) if pkg else importlib.import_module(cand)
            break
        except Exception:
            mod = None
    if mod is None:
        return None
    out: dict[str, Any] = {}
    for n in names:
        if not hasattr(mod, n):
            logger.warning("核心模块 app.%s 缺少 %s，使用兜底", module_name, n)
            return None
        out[n] = getattr(mod, n)
    return out


_core_db = _load_core("db", ["Database", "list_tasks", "get_task", "create_task", "update_task",
                             "delete_task", "add_history", "list_history", "get_history"])
if _core_db:
    Database = _core_db["Database"]
    list_tasks = _core_db["list_tasks"]
    get_task = _core_db["get_task"]
    create_task = _core_db["create_task"]
    update_task = _core_db["update_task"]
    delete_task = _core_db["delete_task"]
    add_history = _core_db["add_history"]
    list_history = _core_db["list_history"]
    get_history = _core_db["get_history"]
else:
    logger.warning("app.db 未就绪，使用 Web 层兜底实现")
    Database = _FallbackDatabase
    list_tasks = _fallback_list_tasks
    get_task = _fallback_get_task
    create_task = _fallback_create_task
    update_task = _fallback_update_task
    delete_task = _fallback_delete_task
    add_history = _fallback_add_history
    list_history = _fallback_list_history
    get_history = _fallback_get_history

_core_config = _load_core("config", ["SettingsStore", "DEFAULT_SETTINGS"])
if _core_config:
    SettingsStore = _core_config["SettingsStore"]
    DEFAULT_SETTINGS = _core_config["DEFAULT_SETTINGS"]
else:
    logger.warning("app.config 未就绪，使用 Web 层兜底实现")
    SettingsStore = _FallbackSettings
    DEFAULT_SETTINGS = _FALLBACK_DEFAULT_SETTINGS

_core_crypto = _load_core("crypto", ["CredentialCipher"])
if _core_crypto:
    CredentialCipher = _core_crypto["CredentialCipher"]
else:
    logger.warning("app.crypto 未就绪，使用 Web 层兜底实现")
    CredentialCipher = _FallbackCipher

_core_parser = _load_core("parser", ["parse_filename", "extract_tmdb_hint"])
if _core_parser:
    parse_filename = _core_parser["parse_filename"]
    extract_tmdb_hint = _core_parser["extract_tmdb_hint"]
else:
    logger.warning("app.parser 未就绪，使用 Web 层兜底实现")
    parse_filename = _fallback_parse_filename
    extract_tmdb_hint = _fallback_extract_tmdb_hint

_core_tmdb = _load_core("tmdb", ["TMDBClient"])
TMDBClient = _core_tmdb["TMDBClient"] if _core_tmdb else _FallbackTMDBClient
if not _core_tmdb:
    logger.warning("app.tmdb 未就绪，使用 Web 层兜底实现")

_core_ai = _load_core("ai", ["AIClient"])
AIClient = _core_ai["AIClient"] if _core_ai else _FallbackAIClient
if not _core_ai:
    logger.warning("app.ai 未就绪，使用 Web 层兜底实现")

_core_recognize = _load_core("recognize", ["recognize"])
recognize = _core_recognize["recognize"] if _core_recognize else _fallback_recognize
if not _core_recognize:
    logger.warning("app.recognize 未就绪，使用 Web 层兜底实现")

_core_archiver = _load_core("archiver", ["default_category_rules", "build_target_relpath", "category_for"])
if _core_archiver:
    default_category_rules = _core_archiver["default_category_rules"]
    build_target_relpath = _core_archiver["build_target_relpath"]
    category_for = _core_archiver["category_for"]
else:
    logger.warning("app.archiver 未就绪，使用 Web 层兜底实现")
    default_category_rules = _fallback_default_category_rules
    build_target_relpath = _fallback_build_target_relpath
    category_for = _fallback_category_for

_core_watcher = _load_core("watcher", ["process_task", "run_once"])
if _core_watcher:
    process_task = _core_watcher["process_task"]
    run_once = _core_watcher["run_once"]
else:
    logger.warning("app.watcher 未就绪，使用 Web 层兜底实现")
    process_task = _fallback_process_task
    run_once = _fallback_run_once

CORE_READY = {
    "db": bool(_core_db), "config": bool(_core_config), "crypto": bool(_core_crypto),
    "parser": bool(_core_parser), "tmdb": bool(_core_tmdb), "ai": bool(_core_ai),
    "recognize": bool(_core_recognize), "archiver": bool(_core_archiver),
    "watcher": bool(_core_watcher),
}

# --- STRM 同步模块（db 同步 CRUD + syncer 引擎） ---
_core_sync_db = _load_core("db", ["list_sync_tasks", "get_sync_task", "create_sync_task",
                                  "update_sync_task", "delete_sync_task",
                                  "list_sync_runs", "get_sync_run"])
if _core_sync_db:
    list_sync_tasks = _core_sync_db["list_sync_tasks"]
    get_sync_task = _core_sync_db["get_sync_task"]
    create_sync_task = _core_sync_db["create_sync_task"]
    update_sync_task = _core_sync_db["update_sync_task"]
    delete_sync_task = _core_sync_db["delete_sync_task"]
    list_sync_runs = _core_sync_db["list_sync_runs"]
    get_sync_run = _core_sync_db["get_sync_run"]
else:
    logger.warning("app.db 同步 CRUD 未就绪，使用 Web 层兜底实现")
    list_sync_tasks = _fallback_list_sync_tasks
    get_sync_task = _fallback_get_sync_task
    create_sync_task = _fallback_create_sync_task
    update_sync_task = _fallback_update_sync_task
    delete_sync_task = _fallback_delete_sync_task
    list_sync_runs = _fallback_list_sync_runs
    get_sync_run = _fallback_get_sync_run

_core_syncer = _load_core("syncer", ["scan_and_sync", "start_sync", "is_due",
                                     "scheduler_loop", "trigger_sync_for_path",
                                     "parse_exts", "VIDEO_EXT_TEMPLATE",
                                     "AUDIO_EXT_TEMPLATE", "METADATA_EXT_TEMPLATE"])
if _core_syncer:
    scan_and_sync = _core_syncer["scan_and_sync"]
    start_sync = _core_syncer["start_sync"]
    sync_is_due = _core_syncer["is_due"]
    sync_scheduler_loop = _core_syncer["scheduler_loop"]
    trigger_sync_for_path = _core_syncer["trigger_sync_for_path"]
    sync_parse_exts = _core_syncer["parse_exts"]
    VIDEO_EXT_TEMPLATE = _core_syncer["VIDEO_EXT_TEMPLATE"]
    AUDIO_EXT_TEMPLATE = _core_syncer["AUDIO_EXT_TEMPLATE"]
    METADATA_EXT_TEMPLATE = _core_syncer["METADATA_EXT_TEMPLATE"]
else:
    logger.warning("app.syncer 未就绪，STRM 同步功能不可用")
    scan_and_sync = None
    start_sync = None
    sync_is_due = None
    sync_scheduler_loop = None
    trigger_sync_for_path = None
    sync_parse_exts = None
    VIDEO_EXT_TEMPLATE = "mkv;mp4;avi;ts;m2ts;mov;wmv;flv;webm;m4v;mpg;mpeg;rmvb"
    AUDIO_EXT_TEMPLATE = "mp3;flac;wav;aac;mka;ogg;wma;dsf;dff;m4b"
    METADATA_EXT_TEMPLATE = "nfo;jpg;jpeg;png;webp;ass;srt;ssa;sup;vtt"

SYNC_READY = bool(_core_syncer)
CORE_READY["syncer"] = SYNC_READY

# --- 115 秒传模块（db rapid/clean CRUD + p115 客户端 + rapid 引擎） ---
# db 层契约函数（子代理 B）未就绪时启用本文件兜底实现（建 rapid_*/clean_* 表，
# 与同步兜底同风格）；正式函数可导入后自动切换，兜底停用。

_RAPID_TASK_COLUMNS = ["name", "source_dir", "target_cid", "target_path",
                       "enabled", "dry_run", "delete_source", "upload_fallback",
                       "interval_minutes", "last_run_at", "created_at", "updated_at"]
_CLEAN_TASK_COLUMNS = ["name", "root_cid", "root_path", "clean_recycle",
                       "clean_empty_dirs", "enabled", "daily_time", "max_delete",
                       "last_run_date", "created_at", "updated_at"]

_RAPID_SCHEMA = """
CREATE TABLE IF NOT EXISTS rapid_tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT,
  source_dir TEXT, target_cid TEXT, target_path TEXT, enabled INTEGER DEFAULT 0,
  dry_run INTEGER DEFAULT 1, delete_source INTEGER DEFAULT 0,
  upload_fallback INTEGER DEFAULT 0, interval_minutes INTEGER DEFAULT 0,
  last_run_at TEXT, created_at TEXT, updated_at TEXT);
CREATE TABLE IF NOT EXISTS rapid_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  started_at TEXT, finished_at TEXT, status TEXT, total INTEGER DEFAULT 0,
  rapid_ok INTEGER DEFAULT 0, uploaded INTEGER DEFAULT 0, skipped INTEGER DEFAULT 0,
  need_upload INTEGER DEFAULT 0, failed INTEGER DEFAULT 0, message TEXT);
CREATE TABLE IF NOT EXISTS rapid_history (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  run_id INTEGER, file_name TEXT, rel_path TEXT, size INTEGER, sha1 TEXT, preid TEXT,
  status TEXT, target_path TEXT, pickcode TEXT, duration_ms INTEGER, error TEXT,
  created_at TEXT);
CREATE TABLE IF NOT EXISTS rapid_states (task_id INTEGER, rel_path TEXT, size INTEGER,
  mtime_ns INTEGER, sha1 TEXT, preid TEXT, status TEXT, updated_at TEXT,
  PRIMARY KEY (task_id, rel_path));
CREATE TABLE IF NOT EXISTS clean_tasks (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT,
  root_cid TEXT, root_path TEXT, clean_recycle INTEGER DEFAULT 1,
  clean_empty_dirs INTEGER DEFAULT 0, enabled INTEGER DEFAULT 0, daily_time TEXT,
  max_delete INTEGER DEFAULT 0, last_run_date TEXT, created_at TEXT, updated_at TEXT);
CREATE TABLE IF NOT EXISTS clean_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  started_at TEXT, finished_at TEXT, status TEXT, dry_run INTEGER DEFAULT 0,
  recycle_count INTEGER DEFAULT 0, recycle_cleaned INTEGER DEFAULT 0,
  empty_dirs_found INTEGER DEFAULT 0, empty_dirs_deleted INTEGER DEFAULT 0, message TEXT);
CREATE INDEX IF NOT EXISTS idx_rapid_runs_task ON rapid_runs(task_id);
CREATE INDEX IF NOT EXISTS idx_rapid_history_task ON rapid_history(task_id);
CREATE INDEX IF NOT EXISTS idx_clean_runs_task ON clean_runs(task_id);
"""


def _utc_now_iso() -> str:
    from datetime import timezone

    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def _ensure_rapid_tables(db: Any) -> None:
    fn = getattr(db, "executescript", None)
    if callable(fn):
        try:
            fn(_RAPID_SCHEMA)
            return
        except Exception:
            logger.exception("rapid 建表失败")
            return
    for stmt in _RAPID_SCHEMA.split(";"):
        stmt = stmt.strip()
        if stmt:
            _db_execute(db, stmt)


def _rapid_insert(db: Any, table: str, data: dict[str, Any]) -> int:
    names = list(data.keys())
    sql = f"INSERT INTO {table} ({', '.join(names)}) VALUES ({', '.join('?' for _ in names)})"
    fn = getattr(db, "execute", None)
    if callable(fn):
        for attempt in ((sql, tuple(data[n] for n in names)), (sql, [data[n] for n in names])):
            try:
                res = fn(*attempt)
                if isinstance(res, int) and res:
                    return res
                break
            except TypeError:
                continue
    rows = _db_query_all(db, "SELECT last_insert_rowid() AS id")
    return int(rows[0]["id"]) if rows else 0


def _fallback_list_rapid_tasks(db: Any) -> list[dict[str, Any]]:
    _ensure_rapid_tables(db)
    return _db_query_all(db, "SELECT * FROM rapid_tasks ORDER BY id ASC") or []


def _fallback_get_rapid_task(db: Any, task_id: int) -> dict[str, Any] | None:
    _ensure_rapid_tables(db)
    rows = _db_query_all(db, "SELECT * FROM rapid_tasks WHERE id=?", (int(task_id),))
    return rows[0] if rows else None


def _fallback_create_rapid_task(db: Any, data: dict[str, Any]) -> int:
    _ensure_rapid_tables(db)
    row = {k: v for k, v in data.items() if k in _RAPID_TASK_COLUMNS}
    now = _utc_now_iso()
    row.setdefault("created_at", now)
    row.setdefault("updated_at", now)
    return _rapid_insert(db, "rapid_tasks", row)


def _fallback_update_rapid_task(db: Any, task_id: int, data: dict[str, Any]) -> None:
    _ensure_rapid_tables(db)
    row = {k: v for k, v in data.items() if k in _RAPID_TASK_COLUMNS}
    if not row:
        return
    row["updated_at"] = _utc_now_iso()
    sets = ", ".join(f"{k}=?" for k in row)
    _db_execute(db, f"UPDATE rapid_tasks SET {sets} WHERE id=?",
                tuple(row.values()) + (int(task_id),))


def _fallback_delete_rapid_task(db: Any, task_id: int) -> None:
    _ensure_rapid_tables(db)
    _db_execute(db, "DELETE FROM rapid_history WHERE task_id=?", (int(task_id),))
    _db_execute(db, "DELETE FROM rapid_runs WHERE task_id=?", (int(task_id),))
    _db_execute(db, "DELETE FROM rapid_tasks WHERE id=?", (int(task_id),))


def _fallback_list_rapid_runs(db: Any, task_id: int, limit: int = 20) -> list[dict[str, Any]]:
    _ensure_rapid_tables(db)
    return _db_query_all(
        db, "SELECT * FROM rapid_runs WHERE task_id=? ORDER BY id DESC LIMIT ?",
        (int(task_id), int(limit))) or []


def _fallback_list_rapid_history(db: Any, task_id: int | None = None,
                                 limit: int = 200, offset: int = 0) -> list[dict[str, Any]]:
    _ensure_rapid_tables(db)
    if task_id is None:
        return _db_query_all(
            db, "SELECT * FROM rapid_history ORDER BY id DESC LIMIT ? OFFSET ?",
            (int(limit), int(offset))) or []
    return _db_query_all(
        db, "SELECT * FROM rapid_history WHERE task_id=? ORDER BY id DESC LIMIT ? OFFSET ?",
        (int(task_id), int(limit), int(offset))) or []


def _fallback_rapid_counts(db: Any) -> dict[str, int]:
    _ensure_rapid_tables(db)
    from datetime import timezone

    today = datetime.now(timezone.utc).date().isoformat()

    def _count(sql: str, params: tuple = ()) -> int:
        rows = _db_query_all(db, sql, params)
        return _to_int(rows[0].get("c"), 0) or 0 if rows else 0

    return {
        "total_success": _count(
            "SELECT COUNT(*) AS c FROM rapid_history WHERE status='rapid_ok'"),
        "today_success": _count(
            "SELECT COUNT(*) AS c FROM rapid_history WHERE status='rapid_ok' "
            "AND substr(created_at,1,10)=?", (today,)),
        "need_upload": _count(
            "SELECT COUNT(*) AS c FROM rapid_states WHERE status='need_upload'"),
    }


def _fallback_list_clean_tasks(db: Any) -> list[dict[str, Any]]:
    _ensure_rapid_tables(db)
    return _db_query_all(db, "SELECT * FROM clean_tasks ORDER BY id ASC") or []


def _fallback_get_clean_task(db: Any, task_id: int) -> dict[str, Any] | None:
    _ensure_rapid_tables(db)
    rows = _db_query_all(db, "SELECT * FROM clean_tasks WHERE id=?", (int(task_id),))
    return rows[0] if rows else None


def _fallback_create_clean_task(db: Any, data: dict[str, Any]) -> int:
    _ensure_rapid_tables(db)
    row = {k: v for k, v in data.items() if k in _CLEAN_TASK_COLUMNS}
    now = _utc_now_iso()
    row.setdefault("created_at", now)
    row.setdefault("updated_at", now)
    return _rapid_insert(db, "clean_tasks", row)


def _fallback_update_clean_task(db: Any, task_id: int, data: dict[str, Any]) -> None:
    _ensure_rapid_tables(db)
    row = {k: v for k, v in data.items() if k in _CLEAN_TASK_COLUMNS}
    if not row:
        return
    row["updated_at"] = _utc_now_iso()
    sets = ", ".join(f"{k}=?" for k in row)
    _db_execute(db, f"UPDATE clean_tasks SET {sets} WHERE id=?",
                tuple(row.values()) + (int(task_id),))


def _fallback_delete_clean_task(db: Any, task_id: int) -> None:
    _ensure_rapid_tables(db)
    _db_execute(db, "DELETE FROM clean_runs WHERE task_id=?", (int(task_id),))
    _db_execute(db, "DELETE FROM clean_tasks WHERE id=?", (int(task_id),))


def _fallback_list_clean_runs(db: Any, task_id: int, limit: int = 20) -> list[dict[str, Any]]:
    _ensure_rapid_tables(db)
    return _db_query_all(
        db, "SELECT * FROM clean_runs WHERE task_id=? ORDER BY id DESC LIMIT ?",
        (int(task_id), int(limit))) or []


def _load_module_attr(module_names: list[str], attr: str) -> Any:
    for name in module_names:
        try:
            mod = importlib.import_module(name)
        except Exception:
            continue
        if hasattr(mod, attr):
            return getattr(mod, attr)
    return None


def _load_db_fn(names: list[str], fallback: Any) -> Any:
    """逐函数加载 db 层实现：正式函数存在即用，缺失才用兜底（计数函数兼容 get_rapid_stats 名）。"""
    for name in names:
        fn = _load_module_attr(["app.db", "db"], name)
        if fn is not None:
            return fn
    logger.warning("app.db 缺少 %s，使用 Web 层兜底实现", "/".join(names))
    return fallback


create_rapid_task = _load_db_fn(["create_rapid_task"], _fallback_create_rapid_task)
list_rapid_tasks = _load_db_fn(["list_rapid_tasks"], _fallback_list_rapid_tasks)
get_rapid_task = _load_db_fn(["get_rapid_task"], _fallback_get_rapid_task)
update_rapid_task = _load_db_fn(["update_rapid_task"], _fallback_update_rapid_task)
delete_rapid_task = _load_db_fn(["delete_rapid_task"], _fallback_delete_rapid_task)
list_rapid_runs = _load_db_fn(["list_rapid_runs"], _fallback_list_rapid_runs)
list_rapid_history = _load_db_fn(["list_rapid_history"], _fallback_list_rapid_history)
rapid_counts = _load_db_fn(["rapid_counts", "get_rapid_stats"], _fallback_rapid_counts)
create_clean_task = _load_db_fn(["create_clean_task"], _fallback_create_clean_task)
list_clean_tasks = _load_db_fn(["list_clean_tasks"], _fallback_list_clean_tasks)
get_clean_task = _load_db_fn(["get_clean_task"], _fallback_get_clean_task)
update_clean_task = _load_db_fn(["update_clean_task"], _fallback_update_clean_task)
delete_clean_task = _load_db_fn(["delete_clean_task"], _fallback_delete_clean_task)
list_clean_runs = _load_db_fn(["list_clean_runs"], _fallback_list_clean_runs)


def _fallback_latest_runs_by_task(db: Any, table: str, task_ids: Any) -> dict[int, dict[str, Any]]:
    """兜底：逐任务取最新一条（核心层批量函数不可用时）。"""
    lister = {"sync_runs": _list_sync_runs, "rapid_runs": _list_rapid_runs,
              "clean_runs": _list_clean_runs}.get(table)
    out: dict[int, dict[str, Any]] = {}
    if lister is None:
        return out
    for tid in task_ids or []:
        runs = lister(db, int(tid), limit=1)
        if runs:
            out[int(tid)] = runs[0]
    return out


latest_runs_by_task = _load_db_fn(["latest_runs_by_task"], _fallback_latest_runs_by_task)


def _latest_runs_map(db: Any, table: str, tasks: list[dict[str, Any]]) -> dict[int, dict[str, Any]]:
    """一次查询取多个任务各自最新运行记录；失败时返回空表（enrich 按未运行兜底）。"""
    ids = [int(t["id"]) for t in tasks if t.get("id") is not None]
    if not ids:
        return {}
    try:
        res = _call(latest_runs_by_task, [((db, table, ids), {})])
    except Exception:
        logger.exception("latest_runs_by_task(%s) 调用失败", table)
        return {}
    if isinstance(res, dict):
        return {int(k): _row(v) for k, v in res.items() if _row(v)}
    return {}

RAPID_DB_READY = create_rapid_task is not _fallback_create_rapid_task
CORE_READY["rapid_db"] = RAPID_DB_READY


def _p115_stub(*args: Any, **kwargs: Any) -> Any:
    raise RuntimeError("115 客户端模块未就绪")


def _rapid_stub(*args: Any, **kwargs: Any) -> Any:
    raise RuntimeError("秒传模块未就绪")


class _P115ErrorStub(Exception):
    pass


p115_qr_token = _load_module_attr(["app.clients.p115", "clients.p115"], "qr_token") or _p115_stub
p115_qr_status = _load_module_attr(["app.clients.p115", "clients.p115"], "qr_status") or _p115_stub
p115_qr_login = _load_module_attr(["app.clients.p115", "clients.p115"], "qr_login") or _p115_stub
P115Client = _load_module_attr(["app.clients.p115", "clients.p115"], "P115Client")
P115Error = _load_module_attr(["app.clients.p115", "clients.p115"], "P115Error") or _P115ErrorStub
P115_READY = P115Client is not None and p115_qr_token is not _p115_stub
if not P115_READY:
    logger.warning("app.clients.p115 未就绪，115 扫码登录不可用")

rapid_run_task = _load_module_attr(["app.rapid", "rapid"], "run_rapid_task") or _rapid_stub
rapid_run_clean = _load_module_attr(["app.rapid", "rapid"], "run_clean_task") or _rapid_stub
rapid_import_codes = _load_module_attr(["app.rapid", "rapid"], "import_codes") or _rapid_stub
rapid_export_codes = _load_module_attr(["app.rapid", "rapid"], "export_codes") or _rapid_stub
rapid_run_due = _load_module_attr(["app.rapid", "rapid"], "run_due") or _rapid_stub
rapid_make_client = _load_module_attr(["app.rapid", "rapid"], "make_client") or _rapid_stub
RAPID_READY = rapid_run_task is not _rapid_stub
if not RAPID_READY:
    logger.warning("app.rapid 未就绪，秒传引擎不可用")
CORE_READY["p115"] = P115_READY
CORE_READY["rapid"] = RAPID_READY


def _alias(t: dict[str, Any], *keys: str, default: Any = "") -> Any:
    for k in keys:
        v = t.get(k)
        if v not in (None, ""):
            return v
    return default


def _normalize_rapid_task(t: dict[str, Any]) -> dict[str, Any]:
    t = dict(t)
    out: dict[str, Any] = {
        "id": _to_int(t.get("id"), 0) or 0,
        "name": str(t.get("name") or ""),
        "source_dir": str(_alias(t, "source_dir", "src_dir", "watch_dir", "local_dir")),
        "target_cid": str(_alias(t, "target_cid", "cid", "dest_cid", "target_id", default="0")),
        "target_path": str(_alias(t, "target_path", "dest_path", default="/")),
        "enabled": 1 if _truthy(t.get("enabled")) else 0,
        "dry_run": 1 if _truthy(t.get("dry_run", 1)) else 0,
        "delete_source": 1 if _truthy(_alias(t, "delete_source", "delete_after_success",
                                             "remove_source", default=0)) else 0,
        "upload_fallback": 1 if _truthy(_alias(t, "upload_fallback", "upload_on_miss",
                                               "normal_upload", default=0)) else 0,
        "interval_minutes": _to_int(_alias(t, "interval_minutes", "interval", default=0), 0) or 0,
        "last_run_at": str(t.get("last_run_at") or ""),
        "last_stats_json": str(t.get("last_stats_json") or ""),
        "created": str(_alias(t, "created_at", "created", default="")),
        "updated": str(_alias(t, "updated_at", "updated", default="")),
    }
    return out


def _normalize_clean_task(t: dict[str, Any]) -> dict[str, Any]:
    t = dict(t)
    return {
        "id": _to_int(t.get("id"), 0) or 0,
        "name": str(t.get("name") or ""),
        "root_cid": str(_alias(t, "root_cid", "cid", "root_id", default="0")),
        "root_path": str(_alias(t, "root_path", "path", default="/")),
        "clean_recycle": 1 if _truthy(_alias(t, "clean_recycle", "recycle",
                                             "clean_trash", default=0)) else 0,
        "clear_dirs": 1 if _truthy(_alias(t, "clean_empty_dirs", "clear_dirs", "empty_dirs",
                                          "clear_empty_dirs", "clear_dir", default=0)) else 0,
        "enabled": 1 if _truthy(t.get("enabled")) else 0,
        "daily_time": str(_alias(t, "daily_time", "run_time", "time")),
        "max_items": _to_int(_alias(t, "max_delete", "max_items", "limit", "max_count",
                                    default=0), 0) or 0,
        "last_run_at": str(_alias(t, "last_run_at", "last_run_date", default="")),
        "created": str(t.get("created") or ""),
        "updated": str(t.get("updated") or ""),
    }


def _list_rapid_tasks(db: Any) -> list[dict[str, Any]]:
    try:
        res = _call(list_rapid_tasks, [((db,), {}), ((), {"db": db}), ((), {})])
    except Exception:
        logger.exception("list_rapid_tasks 调用失败")
        return []
    return [_normalize_rapid_task(t) for t in _rows(res)]


def _get_rapid_task_pair(db: Any, task_id: int) -> tuple[Any, dict[str, Any] | None]:
    try:
        raw = _call(get_rapid_task, [((db, task_id), {}),
                                     ((), {"db": db, "task_id": task_id}), ((task_id,), {})])
    except Exception:
        logger.exception("get_rapid_task 调用失败")
        return None, None
    d = _row(raw)
    return raw, (_normalize_rapid_task(d) if d else None)


def _create_rapid_task(db: Any, data: dict[str, Any]) -> Any:
    return _call(create_rapid_task, [((db, data), {}), ((db,), dict(data)), ((data,), {}),
                                     ((), {**data, "db": db})])


def _update_rapid_task(db: Any, task_id: int, data: dict[str, Any]) -> Any:
    return _call(update_rapid_task, [((db, task_id, data), {}), ((db, task_id), dict(data)),
                                     ((task_id, data), {}),
                                     ((), {"db": db, "task_id": task_id, **data})])


def _delete_rapid_task(db: Any, task_id: int) -> Any:
    return _call(delete_rapid_task, [((db, task_id), {}),
                                     ((), {"db": db, "task_id": task_id}), ((task_id,), {})])


def _list_rapid_runs(db: Any, task_id: int, limit: int = 20) -> list[dict[str, Any]]:
    try:
        res = _call(list_rapid_runs, [((db, task_id), {"limit": limit}),
                                      ((db, task_id, limit), {}), ((db, task_id), {})])
    except Exception:
        logger.exception("list_rapid_runs 调用失败")
        return []
    return _rows(res)


def _list_rapid_history(db: Any, task_id: int | None = None,
                        limit: int = 200, offset: int = 0) -> list[dict[str, Any]]:
    try:
        params = inspect.signature(list_rapid_history).parameters
    except (TypeError, ValueError):
        params = {}
    try:
        if "offset" in params:
            res = _call(list_rapid_history,
                        [((db,), {"task_id": task_id, "limit": limit, "offset": offset}),
                         ((db, task_id, limit, offset), {})])
            return _rows(res)
        res = _call(list_rapid_history,
                    [((db,), {"task_id": task_id, "limit": limit + offset}),
                     ((db, task_id), {"limit": limit + offset}),
                     ((db, task_id, limit + offset), {})])
    except Exception:
        logger.exception("list_rapid_history 调用失败")
        return []
    rows = _rows(res)
    return rows[offset:offset + limit]


def _rapid_counts(db: Any) -> dict[str, int]:
    raw: Any = None
    try:
        raw = _call(rapid_counts, [((db,), {}), ((), {"db": db}), ((), {})])
    except Exception:
        logger.exception("rapid_counts 调用失败")
    d = _row(raw) or {}
    total = _to_int(_alias(d, "rapid_ok_total", "total_success", "success_total",
                           "rapid_ok", "ok_total", "total", default=0), 0) or 0
    today = _to_int(_alias(d, "today_rapid_ok", "today_success", "today_rapid",
                           "today_ok", "today", default=0), 0) or 0
    need = _to_int(_alias(d, "pending_upload", "need_upload_total", "need_upload",
                          "need_upload_count", "pending", default=0), 0) or 0
    return {"total": total, "today": today, "need_upload": need}


def _list_clean_tasks(db: Any) -> list[dict[str, Any]]:
    try:
        res = _call(list_clean_tasks, [((db,), {}), ((), {"db": db}), ((), {})])
    except Exception:
        logger.exception("list_clean_tasks 调用失败")
        return []
    return [_normalize_clean_task(t) for t in _rows(res)]


def _get_clean_task_pair(db: Any, task_id: int) -> tuple[Any, dict[str, Any] | None]:
    try:
        raw = _call(get_clean_task, [((db, task_id), {}),
                                     ((), {"db": db, "task_id": task_id}), ((task_id,), {})])
    except Exception:
        logger.exception("get_clean_task 调用失败")
        return None, None
    d = _row(raw)
    return raw, (_normalize_clean_task(d) if d else None)


def _create_clean_task(db: Any, data: dict[str, Any]) -> Any:
    return _call(create_clean_task, [((db, data), {}), ((db,), dict(data)), ((data,), {}),
                                     ((), {**data, "db": db})])


def _update_clean_task(db: Any, task_id: int, data: dict[str, Any]) -> Any:
    return _call(update_clean_task, [((db, task_id, data), {}), ((db, task_id), dict(data)),
                                     ((task_id, data), {}),
                                     ((), {"db": db, "task_id": task_id, **data})])


def _delete_clean_task(db: Any, task_id: int) -> Any:
    return _call(delete_clean_task, [((db, task_id), {}),
                                     ((), {"db": db, "task_id": task_id}), ((task_id,), {})])


def _list_clean_runs(db: Any, task_id: int, limit: int = 20) -> list[dict[str, Any]]:
    try:
        res = _call(list_clean_runs, [((db, task_id), {"limit": limit}),
                                      ((db, task_id, limit), {}), ((db, task_id), {})])
    except Exception:
        logger.exception("list_clean_runs 调用失败")
        return []
    return _rows(res)
RAPID_STATUS_LABELS = {
    "rapid_ok": "秒传成功",
    "uploaded": "普通上传成功",
    "skipped_exists": "已存在跳过",
    "need_upload": "需普通上传",
    "failed": "失败",
    "dry_hit": "预演·可秒传",
    "dry_miss": "预演·需上传",
    "dry_exists": "预演·已存在",
}

_RAPID_BADGES = {
    "rapid_ok": "ok", "uploaded": "ok", "skipped_exists": "muted",
    "need_upload": "warn", "failed": "err", "dry_hit": "ok",
    "dry_miss": "warn", "dry_exists": "muted",
}

_RAPID_STAT_LABELS = [
    ("scanned", "扫描"), ("scanned_files", "扫描"), ("total_files", "扫描"),
    ("total", "扫描"), ("rapid_ok", "秒传成功"), ("uploaded", "普通上传"),
    ("skipped_exists", "已存在跳过"), ("skipped", "跳过"),
    ("need_upload", "需普通上传"), ("failed", "失败"), ("errors", "错误"),
    ("dry_hit", "预演可秒传"), ("dry_miss", "预演需上传"), ("dry_exists", "预演已存在"),
    ("recycle_count", "回收站项数"), ("recycle_cleaned", "回收站清理"),
    ("empty_dirs_found", "空目录"), ("empty_dirs_deleted", "删除空目录"),
    ("deleted", "删除"),
]

_RUN_INT_FIELDS = ("total", "rapid_ok", "uploaded", "skipped", "need_upload", "failed",
                   "recycle_count", "recycle_cleaned", "empty_dirs_found",
                   "empty_dirs_deleted")


def _fmt_size(value: Any) -> str:
    try:
        n = float(value)
    except (TypeError, ValueError):
        return "—"
    if n < 0:
        return "—"
    units = ["B", "KB", "MB", "GB", "TB"]
    i = 0
    while n >= 1024 and i < len(units) - 1:
        n /= 1024
        i += 1
    if i == 0:
        return f"{int(n)} B"
    return f"{n:.1f} {units[i]}"


def _fmt_duration_sec(value: Any) -> str:
    try:
        seconds = float(value)
    except (TypeError, ValueError):
        return "—"
    if seconds < 0:
        return "—"
    if seconds < 60:
        return f"{seconds:.1f} 秒"
    return f"{int(seconds // 60)} 分 {int(seconds % 60)} 秒"


def _rapid_run_status_meta(status: Any) -> tuple[str, str]:
    s = str(status or "").lower()
    if s == "running":
        return "运行中", "warn"
    if s in ("done", "ok", "success", "completed"):
        return "完成", "ok"
    if s in ("failed", "error", "fail"):
        return "失败", "err"
    return (str(status) if status else "—"), "muted"


def _parse_generic_stats(raw: Any) -> dict[str, Any]:
    if isinstance(raw, dict):
        return dict(raw)
    if isinstance(raw, str) and raw:
        try:
            parsed = json.loads(raw)
            if isinstance(parsed, dict):
                return parsed
        except Exception:
            return {}
    return {}


def _generic_stats_summary(stats: dict[str, Any]) -> str:
    parts: list[str] = []
    seen: set[str] = set()
    for key, label in _RAPID_STAT_LABELS:
        if key in stats and label not in seen:
            seen.add(label)
            parts.append(f"{label} {_to_int(stats.get(key), 0) or 0}")
    return " · ".join(parts)


def _enrich_rapid_run(run: dict[str, Any]) -> dict[str, Any]:
    run = dict(run)
    label, badge = _rapid_run_status_meta(run.get("status"))
    stats = _parse_generic_stats(run.get("stats_json") or run.get("stats"))
    for key in _RUN_INT_FIELDS:
        if key in run and run.get(key) is not None and key not in stats:
            stats[key] = run.get(key)
    run["status_label"] = label
    run["badge"] = badge
    run["started_fmt"] = _fmt_ts(run.get("started_at"))
    run["finished_fmt"] = _fmt_ts(run.get("finished_at"))
    run["duration"] = _duration_str(run.get("started_at"), run.get("finished_at"))
    run["dry_run"] = (_truthy(stats.get("dry_run")) or _truthy(run.get("dry_run"))
                      or str(run.get("message") or "").startswith("预演"))
    run["stats"] = stats
    run["stats_summary"] = _generic_stats_summary(stats)
    run["error"] = str(run.get("error") or run.get("message") or "")
    return run


def _enrich_clean_run(run: dict[str, Any]) -> dict[str, Any]:
    return _enrich_rapid_run(run)


def _enrich_rapid_history(h: dict[str, Any]) -> dict[str, Any]:
    h = dict(h)
    status = str(h.get("status") or "").lower()
    h["status_label"] = RAPID_STATUS_LABELS.get(status, str(h.get("status") or "—"))
    h["badge"] = _RAPID_BADGES.get(status, "muted")
    h["file_name"] = str(_alias(h, "file_name", "name"))
    h["size_fmt"] = _fmt_size(h.get("size"))
    h["target_path"] = str(h.get("target_path") or "")
    h["error"] = str(h.get("error") or "")
    h["created_fmt"] = _fmt_ts(h.get("created") or h.get("created_at"))
    duration_ms = _to_int(h.get("duration_ms"))
    duration = _alias(h, "duration_sec", "elapsed_sec", "elapsed", "duration", default=None)
    if duration_ms is not None:
        h["duration"] = _fmt_duration_sec(duration_ms / 1000)
    elif duration in (None, ""):
        h["duration"] = _duration_str(h.get("started_at"), h.get("finished_at"))
    else:
        h["duration"] = _fmt_duration_sec(duration)
    return h


_rapid_running: set[int] = set()
_clean_running: set[int] = set()
_rapid_run_lock = threading.Lock()


def _apply_latest_rapid_run(task: dict[str, Any], latest_raw: dict[str, Any] | None,
                            running_set: set[int]) -> dict[str, Any]:
    task = dict(task)
    latest = _enrich_rapid_run(latest_raw) if latest_raw else None
    with _rapid_run_lock:
        in_thread = int(task["id"]) in running_set
    task["running"] = bool(in_thread or (latest and str(latest.get("status") or "").lower() == "running"))
    if latest:
        task["last_status_label"] = latest["status_label"]
        task["badge"] = latest["badge"]
        task["last_stats_summary"] = latest["stats_summary"]
        task["last_run_at_fmt"] = latest["started_fmt"]
    else:
        task["last_status_label"] = "未运行"
        task["badge"] = "muted"
        task["last_stats_summary"] = ""
        task["last_run_at_fmt"] = _fmt_ts(task.get("last_run_at"))
    return task




def _enrich_rapid_tasks(db: Any, tasks: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """批量版：一次查询取全部任务最新运行记录（替代逐任务 N+1）。"""
    latest_map = _latest_runs_map(db, "rapid_runs", tasks)
    return [_apply_latest_rapid_run(t, latest_map.get(int(t["id"])), _rapid_running)
            for t in tasks]




def _enrich_clean_tasks(db: Any, tasks: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """批量版：一次查询取全部清理任务最新运行记录。"""
    latest_map = _latest_runs_map(db, "clean_runs", tasks)
    return [_apply_latest_rapid_run(t, latest_map.get(int(t["id"])), _clean_running)
            for t in tasks]


def _start_rapid_run(db: Any, settings: Any, task_id: int) -> bool:
    """后台线程执行一轮秒传；同任务运行中返回 False 不重入。"""
    with _rapid_run_lock:
        if task_id in _rapid_running:
            return False
        _rapid_running.add(task_id)

    def _worker() -> None:
        try:
            rapid_run_task(db, settings, task_id)
        except Exception:
            logger.exception("run_rapid_task 失败 task=%s", task_id)
        finally:
            with _rapid_run_lock:
                _rapid_running.discard(task_id)

    threading.Thread(target=_worker, name=f"rapid-task-{task_id}", daemon=True).start()
    return True


def _start_clean_run(db: Any, settings: Any, task_id: int, dry_run: bool) -> bool:
    """后台线程执行一轮清理（dry_run=True 为预演）；同任务运行中返回 False。"""
    with _rapid_run_lock:
        if task_id in _clean_running:
            return False
        _clean_running.add(task_id)

    def _worker() -> None:
        try:
            rapid_run_clean(db, settings, task_id, dry_run=dry_run)
        except Exception:
            logger.exception("run_clean_task 失败 task=%s", task_id)
        finally:
            with _rapid_run_lock:
                _clean_running.discard(task_id)

    threading.Thread(target=_worker, name=f"clean-task-{task_id}", daemon=True).start()
    return True


def _normalize_import_result(result: Any) -> dict[str, Any]:
    d = _row(result) or {}
    raw_results = d.get("results") if isinstance(d.get("results"), list) else []
    raw_errors = d.get("errors") if isinstance(d.get("errors"), list) else []
    items: list[dict[str, Any]] = []
    ok_count = 0
    need_count = 0
    for item in raw_results:
        row = _row(item) or {"value": item}
        status = str(_alias(row, "status", "result", default="")).lower()
        ok = _truthy(row.get("ok")) or status in ("rapid_ok", "uploaded", "ok", "success", "done")
        if ok:
            ok_count += 1
        elif status == "need_upload":
            need_count += 1
        items.append({
            "code": str(_alias(row, "code", "rapid_code", "sha1", "line", default=""))[:120],
            "file_name": str(_alias(row, "file_name", "name", default="")),
            "status_label": RAPID_STATUS_LABELS.get(status, "成功" if ok else (status or "失败")),
            "badge": _RAPID_BADGES.get(status, "ok" if ok else "err"),
            "error": str(row.get("error") or ""),
        })
    errors = [str(e.get("error") or e) if isinstance(e, dict) else str(e) for e in raw_errors]
    fail_count = len(items) - ok_count - need_count + len(errors)
    summary = f"导入完成：秒传成功 {ok_count} 条"
    if need_count:
        summary += f"，需普通上传 {need_count} 条"
    summary += f"，失败 {fail_count} 条"
    return {
        "ts": _now_str(),
        "summary": summary,
        "ok_count": ok_count,
        "need_count": need_count,
        "fail_count": fail_count,
        "rows": items,
        "errors": errors,
    }


def _start_codes_import(app: FastAPI, text: str, target_cid: str, target_path: str) -> None:
    """后台线程导入秒传码，结果存 app.state.rapid_import_result 供页面展示。"""
    db, settings = app.state.db, app.state.settings

    def _worker() -> None:
        try:
            result = rapid_import_codes(db, settings, text, target_cid, target_path)
            app.state.rapid_import_result = _normalize_import_result(result)
        except Exception as exc:
            logger.exception("import_codes 失败")
            app.state.rapid_import_result = {
                "ts": _now_str(),
                "summary": f"导入失败：{str(exc)[:200]}",
                "ok_count": 0, "need_count": 0, "fail_count": 0, "rows": [], "errors": [str(exc)[:500]],
            }

    threading.Thread(target=_worker, name="rapid-import", daemon=True).start()


def _rapid_scheduler_loop(app: FastAPI, stop_event: threading.Event) -> None:
    """秒传调度线程：每 60 秒调 rapid.run_due；异常只打日志不崩线程。"""
    while not stop_event.is_set():
        manager = getattr(app.state, "license_manager", None)
        if manager is not None and not manager.feature_allowed("rapid"):
            stop_event.wait(60)
            continue
        try:
            rapid_run_due(app.state.db, app.state.settings)
        except Exception:
            logger.exception("rapid run_due 失败")
        stop_event.wait(60)


# --- 115 账号 / 扫码登录 ---

_qr_sessions: dict[str, dict[str, Any]] = {}
_qr_lock = threading.Lock()
_QR_TTL_SEC = 300
_QR_TRANSIENT_FAILURE_LIMIT = 5
_QR_TRANSIENT_KEYWORDS = (
    "timeout", "timed out", "connect", "ssl", "handshake", "_ssl",
    "eof", "reset", "broken pipe", "network", "dns", "name resolution",
    "temporarily unavailable", "网络连接不稳定",
)


def _qr_is_transient(exc: BaseException) -> bool:
    """判断二维码链路异常是否为可继续轮询的瞬时失败。"""
    if bool(getattr(exc, "transient", False)):
        return True
    http_status = getattr(exc, "http_status", None)
    if http_status == 429 or (isinstance(http_status, int) and http_status >= 500):
        return True
    if isinstance(exc, (TimeoutError, ConnectionError, OSError)):
        return True
    name = type(exc).__name__.lower()
    message = str(exc).lower()
    return any(key in name or key in message for key in _QR_TRANSIENT_KEYWORDS)


def _qr_friendly_error(exc: BaseException, fallback: str) -> str:
    """把二维码链路异常转成可直接展示的文案（不回显原始异常）。"""
    if _qr_is_transient(exc):
        return "115 网络连接不稳定，请稍后重试"
    if isinstance(exc, P115Error):
        message = str(exc).strip()
        if message and len(message) <= 100 and "_ssl" not in message.lower():
            return message
    return fallback


def _qr_transient_response(token: str, stage: str = "status") -> JSONResponse:
    """瞬时失败时继续轮询；连续失败达阈值才报错并提示刷新二维码。"""
    with _qr_lock:
        session = _qr_sessions.get(token)
        if session is None:
            return JSONResponse({"status": "expired", "msg": "二维码已过期，请重新扫码"})
        failures = int(session.get("failures") or 0) + 1
        session["failures"] = failures
        last_status = str(session.get("last_status") or "waiting")
        if failures >= _QR_TRANSIENT_FAILURE_LIMIT:
            _qr_sessions.pop(token, None)
    if failures >= _QR_TRANSIENT_FAILURE_LIMIT:
        return JSONResponse({
            "status": "error",
            "msg": "网络连接不稳定，请刷新二维码后重试",
            "transient": False,
            "terminal": True,
            "failures": failures,
        })
    status = "scanned" if last_status == "scanned" else "waiting"
    if stage == "login":
        msg = "已确认，网络抖动，正在重试登录…"
    elif status == "scanned":
        msg = "已扫码，网络抖动，继续等待确认…"
    else:
        msg = "网络抖动，继续等待扫码…"
    return JSONResponse({
        "status": status,
        "msg": msg,
        "transient": True,
        "failures": failures,
    })


def _qr_svg(content: str) -> str:
    """用 segno 生成二维码 SVG 字符串（内容为 115 扫码链接）。"""
    try:
        import io

        import segno

        buf = io.BytesIO()
        segno.make(content, error="m").save(buf, kind="svg", scale=6, border=2)
        svg = buf.getvalue().decode("utf-8")
        if svg.startswith("<?xml"):
            svg = svg.split("?>", 1)[-1].lstrip()
        return svg
    except Exception:
        logger.exception("segno 生成二维码失败")
        from xml.sax.saxutils import escape as _xml_escape

        return (
            '<svg xmlns="http://www.w3.org/2000/svg" width="220" height="220">'
            '<rect width="220" height="220" fill="#fff"/>'
            f'<text x="10" y="110" font-size="11" fill="#111">{_xml_escape(content[:80])}</text>'
            "</svg>"
        )


def _p115_cookie(settings: Any) -> str:
    return sget_secret(settings, "p115_cookie").strip()


def _p115_client(settings: Any) -> Any:
    """构造 115 客户端：优先 rapid.make_client(settings)，否则 P115Client(cookie)。"""
    cookie = _p115_cookie(settings)
    if not cookie:
        raise RuntimeError("115 未登录")
    try:
        client = rapid_make_client(settings)
        if client is not None:
            return client
    except Exception:
        pass
    if P115Client is None:
        raise RuntimeError("115 客户端模块未就绪")
    return P115Client(cookie)


def _p115_login_state(settings: Any, check: bool = False) -> dict[str, Any]:
    """115 登录状态：check=True 时实时调 check_login 并回写 settings 检测结果。"""
    cookie = _p115_cookie(settings)
    userid = sget(settings, "p115_userid", "")
    login_at = sget(settings, "p115_login_at", "")
    if not cookie:
        return {"state": "logged_out", "label": "未登录", "badge": "muted",
                "userid": userid, "login_at": login_at, "msg": ""}
    if not check:
        expired = sget(settings, "p115_check_ok", "") == "0"
        return {"state": "expired" if expired else "logged_in",
                "label": "已过期" if expired else "已登录",
                "badge": "err" if expired else "ok",
                "userid": userid, "login_at": login_at, "msg": ""}
    try:
        result = _row(_p115_client(settings).check_login()) or {}
    except Exception as exc:
        # 检测本身失败（网络抖动等）≠ 登录过期：保留上次检测结果，
        # 不回写 check_ok，避免把有效登录误报为已过期。
        prev = _p115_login_state(settings, check=False)
        prev["msg"] = f"状态检测失败（网络抖动），已保留上次结果：{str(exc)[:120]}"
        return prev
    if _truthy(result.get("ok")):
        new_userid = str(_alias(result, "userid", "user_id", "uid", default="") or userid)
        if new_userid:
            sset(settings, "p115_userid", new_userid)
            userid = new_userid
        sset(settings, "p115_check_ok", "1")
        sset(settings, "p115_check_at", _utc_now_iso())
        return {"state": "logged_in", "label": "已登录", "badge": "ok",
                "userid": userid, "login_at": login_at,
                "msg": str(result.get("msg") or "")}
    sset(settings, "p115_check_ok", "0")
    sset(settings, "p115_check_at", _utc_now_iso())
    return {"state": "expired", "label": "已过期", "badge": "err",
            "userid": userid, "login_at": login_at,
            "msg": str(result.get("msg") or "登录已失效，请重新扫码")}


def _p115_dashboard_state(settings: Any) -> dict[str, Any]:
    """仪表盘用 115 状态：只读 settings，不发网络请求。"""
    return _p115_login_state(settings, check=False)


def _default(key: str, fallback: str = "") -> str:
    try:
        if isinstance(DEFAULT_SETTINGS, dict):
            v = DEFAULT_SETTINGS.get(key, fallback)
        else:
            v = getattr(DEFAULT_SETTINGS, key, fallback)
    except Exception:
        v = fallback
    return fallback if v is None else str(v)


# ---------------------------------------------------------------------------
# 核心层调用适配（签名防御）
# ---------------------------------------------------------------------------

def _call(fn: Any, attempts: list[tuple[tuple, dict]]) -> Any:
    last: Exception | None = None
    for args, kwargs in attempts:
        try:
            return fn(*args, **kwargs)
        except TypeError as exc:
            last = exc
            continue
    if last is not None:
        raise last
    raise RuntimeError("核心函数调用失败")


def _normalize_task(t: dict[str, Any]) -> dict[str, Any]:
    t = dict(t)
    for k in ("name", "watch_dir", "target_root", "strm_root", "category_rules", "created", "updated"):
        t[k] = "" if t.get(k) is None else str(t.get(k))
    t["id"] = _to_int(t.get("id"), 0) or 0
    t["enabled"] = 1 if _truthy(t.get("enabled")) else 0
    t["use_ai"] = 1 if _truthy(t.get("use_ai", 1)) else 0
    t["dry_run"] = 1 if _truthy(t.get("dry_run", 1)) else 0
    t["delete_empty_dir"] = 1 if _truthy(t.get("delete_empty_dir")) else 0
    interval = _to_int(t.get("interval_minutes"), None)
    t["interval_minutes"] = 5 if interval is None else max(0, interval)
    t["last_trigger_at"] = str(t.get("last_trigger_at") or "")
    t["last_trigger_source"] = str(t.get("last_trigger_source") or "")
    return t


def _list_tasks(db: Any) -> list[dict[str, Any]]:
    try:
        res = _call(list_tasks, [((db,), {}), ((), {"db": db}), ((), {})])
    except Exception:
        logger.exception("list_tasks 调用失败")
        return []
    return [_normalize_task(t) for t in _rows(res)]


def _get_task_pair(db: Any, task_id: int) -> tuple[Any, dict[str, Any] | None]:
    try:
        raw = _call(get_task, [((db, task_id), {}), ((), {"db": db, "task_id": task_id}), ((task_id,), {})])
    except Exception:
        logger.exception("get_task 调用失败")
        return None, None
    d = _row(raw)
    return raw, (_normalize_task(d) if d else None)


def _create_task(db: Any, data: dict[str, Any]) -> Any:
    return _call(create_task, [((db, data), {}), ((db,), dict(data)), ((data,), {}),
                                ((), {**data, "db": db})])


def _update_task(db: Any, task_id: int, data: dict[str, Any]) -> Any:
    return _call(update_task, [((db, task_id, data), {}), ((db, task_id), dict(data)),
                                ((task_id, data), {}), ((), {"db": db, "task_id": task_id, **data})])


def _delete_task(db: Any, task_id: int) -> Any:
    return _call(delete_task, [((db, task_id), {}), ((), {"db": db, "task_id": task_id}), ((task_id,), {})])


def _list_history(db: Any, limit: int = 50, offset: int = 0) -> list[dict[str, Any]]:
    # 核心签名 list_history(db, limit=100, task_id=None) 无 offset：
    # 按签名区分，避免把 offset 误传为 task_id。无 offset 时多取后切片。
    try:
        params = inspect.signature(list_history).parameters
    except (TypeError, ValueError):
        params = {}
    try:
        if "offset" in params:
            # 必须用关键字传参：核心签名 (db, limit, task_id, offset)，
            # 位置传 (db, limit, offset) 会把 offset 误作 task_id 过滤掉全部行。
            res = _call(list_history, [((db,), {"limit": limit, "offset": offset}),
                                       ((db, limit), {"offset": offset})])
            return _rows(res)
        res = _call(list_history, [((db,), {"limit": limit + offset}),
                                   ((db, limit + offset), {}), ((db,), {})])
    except Exception:
        logger.exception("list_history 调用失败")
        return []
    rows = _rows(res)
    return rows[offset:offset + limit]


def _get_history(db: Any, history_id: int) -> dict[str, Any] | None:
    try:
        raw = _call(get_history, [((db, history_id), {}),
                                  ((), {"db": db, "history_id": history_id}), ((history_id,), {})])
    except Exception:
        logger.exception("get_history 调用失败")
        return None
    return _row(raw)


def _history_total(db: Any) -> int | None:
    rows = _db_query_all(db, "SELECT COUNT(*) AS c FROM history")
    if rows:
        return _to_int(rows[0].get("c"), None)
    return None


# --- STRM 同步任务调用适配 ---

def _normalize_sync_task(t: dict[str, Any]) -> dict[str, Any]:
    t = dict(t)
    for k in ("name", "media_dir", "strm_dir", "strm_exts", "metadata_exts",
              "exclude_words", "last_run_at", "last_stats_json", "created", "updated"):
        t[k] = "" if t.get(k) is None else str(t.get(k))
    t["id"] = _to_int(t.get("id"), 0) or 0
    t["enabled"] = 1 if _truthy(t.get("enabled")) else 0
    t["dry_run"] = 1 if _truthy(t.get("dry_run", 1)) else 0
    t["remove_orphans"] = 1 if _truthy(t.get("remove_orphans", 1)) else 0
    t["copy_metadata"] = 1 if _truthy(t.get("copy_metadata", 1)) else 0
    t["interval_minutes"] = _to_int(t.get("interval_minutes"), 0) or 0
    return t


def _list_sync_tasks(db: Any) -> list[dict[str, Any]]:
    try:
        res = _call(list_sync_tasks, [((db,), {}), ((), {"db": db}), ((), {})])
    except Exception:
        logger.exception("list_sync_tasks 调用失败")
        return []
    return [_normalize_sync_task(t) for t in _rows(res)]


def _get_sync_task_pair(db: Any, task_id: int) -> tuple[Any, dict[str, Any] | None]:
    try:
        raw = _call(get_sync_task, [((db, task_id), {}),
                                    ((), {"db": db, "task_id": task_id}), ((task_id,), {})])
    except Exception:
        logger.exception("get_sync_task 调用失败")
        return None, None
    d = _row(raw)
    return raw, (_normalize_sync_task(d) if d else None)


def _create_sync_task(db: Any, data: dict[str, Any]) -> Any:
    return _call(create_sync_task, [((db, data), {}), ((db,), dict(data)), ((data,), {}),
                                    ((), {**data, "db": db})])


def _update_sync_task(db: Any, task_id: int, data: dict[str, Any]) -> Any:
    return _call(update_sync_task, [((db, task_id, data), {}), ((db, task_id), dict(data)),
                                    ((task_id, data), {}),
                                    ((), {"db": db, "task_id": task_id, **data})])


def _delete_sync_task(db: Any, task_id: int) -> Any:
    return _call(delete_sync_task, [((db, task_id), {}),
                                    ((), {"db": db, "task_id": task_id}), ((task_id,), {})])


def _list_sync_runs(db: Any, task_id: int, limit: int = 20) -> list[dict[str, Any]]:
    try:
        res = _call(list_sync_runs, [((db, task_id), {"limit": limit}),
                                     ((db, task_id, limit), {}), ((db, task_id), {})])
    except Exception:
        logger.exception("list_sync_runs 调用失败")
        return []
    return _rows(res)


def _get_sync_run(db: Any, run_id: int) -> dict[str, Any] | None:
    try:
        raw = _call(get_sync_run, [((db, run_id), {}),
                                   ((), {"db": db, "run_id": run_id}), ((run_id,), {})])
    except Exception:
        logger.exception("get_sync_run 调用失败")
        return None
    return _row(raw)


def _parse_stats(raw: Any) -> dict[str, Any]:
    stats: dict[str, Any] = {}
    if isinstance(raw, dict):
        stats = dict(raw)
    elif isinstance(raw, str) and raw:
        try:
            parsed = json.loads(raw)
            if isinstance(parsed, dict):
                stats = parsed
        except Exception:
            stats = {}
    for k in ("scanned_files", "strm_created", "strm_updated", "strm_skipped",
              "strm_reused", "orphans_removed", "metadata_copied", "errors"):
        stats[k] = _to_int(stats.get(k), 0) or 0
    items = stats.get("error_items")
    stats["error_items"] = items if isinstance(items, list) else []
    stats["dry_run"] = _truthy(stats.get("dry_run"))
    return stats


def _sync_stats_summary(stats: dict[str, Any]) -> str:
    return (
        f"扫描 {stats['scanned_files']} · 沿用现有 {stats['strm_reused']} · "
        f"新建 {stats['strm_created']} · 更新 {stats['strm_updated']} · "
        f"跳过 {stats['strm_skipped']} · 孤儿 {stats['orphans_removed']} · "
        f"元数据 {stats['metadata_copied']} · 错误 {stats['errors']}"
    )


def _sync_status_meta(status: Any) -> tuple[str, str]:
    s = str(status or "").lower()
    if s == "running":
        return "同步中", "warn"
    if s == "done":
        return "完成", "ok"
    if s == "failed":
        return "失败", "err"
    return "—", "muted"


def _duration_str(started: Any, finished: Any) -> str:
    start_dt = _parse_ts(started)
    if start_dt is None:
        return "—"
    finish_dt = _parse_ts(finished)
    if finish_dt is None:
        return "进行中"
    seconds = (finish_dt - start_dt).total_seconds()
    if seconds < 0:
        return "—"
    if seconds < 60:
        return f"{seconds:.1f} 秒"
    return f"{int(seconds // 60)} 分 {int(seconds % 60)} 秒"


def _enrich_sync_run(run: dict[str, Any]) -> dict[str, Any]:
    run = dict(run)
    label, badge = _sync_status_meta(run.get("status"))
    stats = _parse_stats(run.get("stats_json"))
    run["status_label"] = label
    run["badge"] = badge
    run["started_fmt"] = _fmt_ts(run.get("started_at"))
    run["finished_fmt"] = _fmt_ts(run.get("finished_at"))
    run["duration"] = _duration_str(run.get("started_at"), run.get("finished_at"))
    run["dry_run"] = bool(stats.get("dry_run"))
    run["stats"] = stats
    run["stats_summary"] = _sync_stats_summary(stats)
    run["error"] = str(run.get("error") or "")
    return run


def _apply_latest_sync_run(task: dict[str, Any],
                           latest_raw: dict[str, Any] | None) -> dict[str, Any]:
    task = dict(task)
    latest = _enrich_sync_run(latest_raw) if latest_raw else None
    task["running"] = bool(latest and str(latest.get("status") or "").lower() == "running")
    task["last_run_id"] = latest.get("id") if latest else None
    if latest:
        task["last_status_label"] = latest["status_label"]
        task["badge"] = latest["badge"]
        task["last_stats_summary"] = latest["stats_summary"]
        task["last_run_at_fmt"] = latest["started_fmt"]
    else:
        task["last_status_label"] = "未运行"
        task["badge"] = "muted"
        task["last_stats_summary"] = ""
        task["last_run_at_fmt"] = _fmt_ts(task.get("last_run_at"))
    return task




def _enrich_sync_tasks(db: Any, tasks: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """批量版：一次查询取全部同步任务最新运行记录（替代逐任务 N+1）。"""
    latest_map = _latest_runs_map(db, "sync_runs", tasks)
    return [_apply_latest_sync_run(t, latest_map.get(int(t["id"]))) for t in tasks]


async def _maybe_await(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


async def _process_task(task_raw: Any, db: Any, settings: Any) -> list[dict[str, Any]]:
    res = await _maybe_await(process_task(task_raw, db, settings))
    return _rows(res) if isinstance(res, (list, tuple)) else []


async def _run_once(db: Any, settings: Any) -> Any:
    return await _maybe_await(run_once(db, settings))


def _summarize_results(results: list[dict[str, Any]]) -> str:
    total = len(results)
    ok = sum(1 for r in results if str(r.get("status") or "").lower() in SUCCESS_STATUSES)
    un = sum(1 for r in results if str(r.get("status") or "").lower() in UNMATCHED_STATUSES)
    dry = sum(1 for r in results if str(r.get("status") or "").lower() in DRY_STATUSES)
    conflict = sum(1 for r in results if str(r.get("status") or "").lower() == "skipped_conflict")
    fail = sum(1 for r in results if str(r.get("status") or "").lower() in FAILED_STATUSES)
    parts = [f"处理 {total} 个文件"]
    if ok:
        parts.append(f"成功 {ok}")
    if un:
        parts.append(f"未匹配 {un}")
    if dry:
        parts.append(f"演练 {dry}")
    if conflict:
        parts.append(f"冲突跳过 {conflict}")
    if fail:
        parts.append(f"失败 {fail}")
    return "扫描完成：" + "，".join(parts)


def _summarize_run(result: Any) -> str:
    if isinstance(result, dict):
        labels = {"tasks": "任务", "processed": "处理", "files": "处理", "success": "成功",
                  "unmatched": "未匹配", "failed": "失败", "dry_run": "演练",
                  "skipped_conflict": "冲突跳过"}
        parts = [f"{labels[k]} {result[k]}" for k in labels if k in result]
        return " · ".join(parts) if parts else "完成"
    if isinstance(result, (list, tuple)):
        return f"处理 {len(result)} 个文件"
    return "完成"


def _poll_interval(settings: Any) -> int:
    default = _to_int(_default("poll_interval_sec", "300"), 300) or 300
    v = sget_int(settings, "poll_interval_sec", default)
    return max(10, min(v, 86400))


# --- 历史行富化 ---

def _status_meta(status: Any) -> tuple[str, str, bool]:
    s = str(status or "").lower()
    if s in SUCCESS_STATUSES:
        return "成功", "ok", False
    if s in UNMATCHED_STATUSES:
        return "未匹配", "warn", True
    if s in FAILED_STATUSES:
        return "失败", "err", True
    if s in DRY_STATUSES:
        return "演练", "muted", True
    if s == "skipped_conflict":
        return "冲突跳过", "warn", True
    return (str(status) if status else "—"), "muted", True


def _parse_ts(value: Any) -> datetime | None:
    """解析时间值：核心层为 UTC ISO 字符串，转本地时间；无时区按本地处理。"""
    if value is None or value == "":
        return None
    if isinstance(value, (int, float)) and value > 1_000_000_000:
        return datetime.fromtimestamp(value)
    text = str(value).strip()
    try:
        dt = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None
    if dt.tzinfo is not None:
        dt = dt.astimezone().replace(tzinfo=None)
    return dt


def _created_date_str(value: Any) -> str:
    dt = _parse_ts(value)
    if dt is not None:
        return dt.strftime("%Y-%m-%d")
    return str(value)[:10] if value else ""


def _fmt_ts(value: Any) -> str:
    if value is None or value == "":
        return "—"
    dt = _parse_ts(value)
    if dt is not None:
        return dt.strftime("%Y-%m-%d %H:%M:%S")
    return str(value)[:19].replace("T", " ")


def _enrich_history(h: dict[str, Any]) -> dict[str, Any]:
    h = dict(h)
    label, badge, can_retry = _status_meta(h.get("status"))
    h["status_label"] = label
    h["badge"] = badge
    h["can_retry"] = can_retry
    h["used_ai_bool"] = _truthy(h.get("used_ai"))
    h["created_fmt"] = _fmt_ts(h.get("created"))
    season, episode = _to_int(h.get("season")), _to_int(h.get("episode"))
    if season is not None and episode is not None:
        h["season_episode"] = f"S{season:02d}E{episode:02d}"
    elif episode is not None:
        h["season_episode"] = f"E{episode:02d}"
    else:
        h["season_episode"] = "—"
    h["title"] = str(h.get("title") or "")
    h["file_name"] = str(h.get("file_name") or "")
    h["target_path"] = str(h.get("target_path") or "")
    h["error"] = str(h.get("error") or "")
    h["can_rename"] = (
        str(h.get("status") or "").lower() == "success" and bool(h["target_path"])
    )
    return h


def _history_recognition(hist: dict[str, Any]) -> dict[str, Any]:
    raw = hist.get("recognition_json")
    if isinstance(raw, dict):
        return dict(raw)
    if isinstance(raw, str) and raw.strip():
        try:
            parsed = json.loads(raw)
            return dict(parsed) if isinstance(parsed, dict) else {}
        except Exception:
            return {}
    return {}


def _history_match_dict(hist: dict[str, Any]) -> dict[str, Any]:
    match = _history_recognition(hist).get("match")
    return dict(match) if isinstance(match, dict) else {}


def _rename_defaults(hist: dict[str, Any]) -> dict[str, Any]:
    match = _history_match_dict(hist)
    season = _to_int(hist.get("season"), None)
    episode = _to_int(hist.get("episode"), None)
    media_type = str(match.get("media_type") or ("tv" if episode is not None else "movie")).lower()
    if media_type not in ("tv", "movie"):
        media_type = "tv" if episode is not None else "movie"
    return {
        "title": str(match.get("title") or hist.get("title") or ""),
        "year": _to_int(match.get("year"), None),
        "tmdb_id": _to_int(match.get("id") or hist.get("tmdb_id"), None),
        "media_type": media_type,
        "season": season,
        "episode": episode,
    }


def _rename_form_values(
    hist: dict[str, Any],
    title: str = "",
    year: str = "",
    tmdb_id: str = "",
    media_type: str = "",
    season: str = "",
    episode: str = "",
) -> dict[str, Any]:
    defaults = _rename_defaults(hist)
    form = {
        "title": str(title or defaults["title"] or "").strip(),
        "year": _to_int(year, defaults["year"]),
        "tmdb_id": _to_int(tmdb_id, defaults["tmdb_id"]),
        "media_type": str(media_type or defaults["media_type"] or "movie").lower(),
        "season": _to_int(season, defaults["season"]),
        "episode": _to_int(episode, defaults["episode"]),
    }
    if form["media_type"] not in ("tv", "movie"):
        form["media_type"] = defaults["media_type"]
    if form["media_type"] == "movie":
        form["season"] = None
        form["episode"] = None
    return form


async def _build_rename_match(
    settings: Any, hist: dict[str, Any], form: dict[str, Any]
) -> tuple[Any, int | None, int | None, str]:
    """由重命名表单构建 TMDBMatch；TMDB ID/类型变化时补查详情取分类字段。"""
    from .tmdb import TMDBMatch

    old = _history_match_dict(hist)
    title = str(form.get("title") or "").strip()
    tmdb_id = _to_int(form.get("tmdb_id"), None)
    media_type = str(form.get("media_type") or "movie").lower()
    year = _to_int(form.get("year"), None)
    season = _to_int(form.get("season"), None)
    episode = _to_int(form.get("episode"), None)
    if not title:
        return None, season, episode, "标题不能为空"
    if tmdb_id is None or tmdb_id <= 0:
        return None, season, episode, "TMDB ID 必须是正整数"
    if media_type not in ("tv", "movie"):
        return None, season, episode, "媒体类型只能是电视剧或电影"
    if media_type == "tv" and (season is None or episode is None or season < 0 or episode <= 0):
        return None, season, episode, "电视剧重命名需要填写季与集"
    if media_type == "movie":
        season = None
        episode = None

    same_identity = (
        _to_int(old.get("id"), None) == tmdb_id
        and str(old.get("media_type") or "").lower() == media_type
    )
    genre_ids = [int(g) for g in (old.get("genre_ids") or [])] if same_identity else []
    origin_country = [str(c) for c in (old.get("origin_country") or [])] if same_identity else []
    original_title = str(old.get("original_title") or "") if same_identity else ""
    popularity = float(old.get("popularity") or 0.0) if same_identity else 0.0

    api_key = sget_secret(settings, "tmdb_api_key") or sget(settings, "tmdb_api_key", "")
    if api_key and (not same_identity or not genre_ids):
        try:
            client = TMDBClient(api_key)
            fetched = await (client.get_tv(tmdb_id) if media_type == "tv" else client.get_movie(tmdb_id))
        except Exception:
            fetched = None
        if fetched is not None:
            genre_ids = list(getattr(fetched, "genre_ids", []) or genre_ids)
            origin_country = list(getattr(fetched, "origin_country", []) or origin_country)
            original_title = str(getattr(fetched, "original_title", "") or original_title)
            popularity = float(getattr(fetched, "popularity", 0.0) or popularity)

    match = TMDBMatch(
        id=int(tmdb_id),
        title=title,
        original_title=original_title,
        year=year,
        media_type=media_type,
        genre_ids=genre_ids,
        origin_country=origin_country,
        popularity=popularity,
    )
    return match, season, episode, ""


def _rename_plan(task: dict[str, Any], hist: dict[str, Any], match: Any,
                 season: int | None, episode: int | None) -> dict[str, Any]:
    from .archiver import plan_rename_archived_file

    return plan_rename_archived_file(task, hist, match, season, episode)


def _rename_plan_view(plan: dict[str, Any] | None) -> dict[str, Any]:
    plan = dict(plan or {})
    status = str(plan.get("status") or "")
    labels = {
        "ready": ("可执行", "ok"),
        "success": ("已完成", "ok"),
        "unchanged": ("无需重命名", "muted"),
        "skipped_conflict": ("目标冲突", "warn"),
        "failed": ("不可执行", "err"),
    }
    label, badge = labels.get(status, (status or "—", "muted"))
    plan["status_label"] = label
    plan["badge"] = badge
    plan["can_execute"] = status == "ready"
    plan["warnings"] = [str(w) for w in (plan.get("warnings") or [])]
    return plan


def _updated_recognition_json(
    hist: dict[str, Any], match: Any, season: int | None, episode: int | None
) -> str:
    payload = _history_recognition(hist)
    payload["match"] = dataclasses.asdict(match) if dataclasses.is_dataclass(match) else _row(match)
    payload["season"] = season
    payload["episode"] = episode
    note = str(payload.get("note") or "").strip()
    payload["note"] = f"{note}；手动重命名" if note else "手动重命名"
    payload["renamed_at"] = _now_str()
    return json.dumps(payload, ensure_ascii=False, default=str)


def _update_history_after_rename(
    db: Any,
    hist: dict[str, Any],
    match: Any,
    season: int | None,
    episode: int | None,
    result: dict[str, Any],
) -> bool:
    rc = _execute_rc(
        db,
        "UPDATE history SET title=?, tmdb_id=?, season=?, episode=?, target_path=?, "
        "strm_path=?, recognition_json=?, error='' WHERE id=? AND status='success'",
        (
            str(getattr(match, "title", "") or hist.get("title") or ""),
            int(getattr(match, "id", 0) or 0),
            season,
            episode,
            str(result.get("target_path") or ""),
            str(result.get("strm_path") or ""),
            _updated_recognition_json(hist, match, season, episode),
            int(hist.get("id") or 0),
        ),
    )
    return rc is not None and rc != 0


def _today_success_count(db: Any) -> int:
    """今日归档成功数：单次 COUNT 聚合（替代拉 1000 条历史内存计数）。

    created 为 UTC ISO 时按本地日期归属（与 _created_date_str 一致），
    无时区的旧值按字面日期。
    """
    today = date.today().isoformat()
    statuses = sorted(SUCCESS_STATUSES)
    placeholders = ", ".join("?" for _ in statuses)
    try:
        row = db.query_one(
            "SELECT COUNT(*) AS n FROM history "
            "WHERE (CASE WHEN created LIKE '%+__:__' OR created LIKE '%Z' "
            "THEN date(created, 'localtime') ELSE substr(created, 1, 10) END) = ? "
            f"AND lower(status) IN ({placeholders})",
            [today, *statuses],
        )
        return int((row or {}).get("n") or 0)
    except Exception:
        logger.exception("今日归档成功数查询失败，回退内存计数")
        rows = _list_history(db, limit=1000, offset=0)
        return sum(1 for r in rows
                   if _created_date_str(r.get("created")) == today
                   and str(r.get("status") or "").lower() in SUCCESS_STATUSES)


# --- 分类规则 / 目标路径预览 ---

def _safe_default_rules() -> Any:
    try:
        return default_category_rules()
    except Exception:
        logger.exception("default_category_rules 调用失败")
        return _fallback_default_category_rules()


def _rules_to_json(rules: Any) -> str:
    if isinstance(rules, str):
        return rules
    try:
        return json.dumps(rules, ensure_ascii=False, indent=2)
    except Exception:
        return "{}"


def _parse_rules(raw: Any) -> Any:
    if raw is None or raw == "":
        return _safe_default_rules()
    if isinstance(raw, str):
        try:
            return json.loads(raw)
        except Exception:
            return _safe_default_rules()
    return raw


def _call_by_pool(fn: Any, pool: dict[str, Any]) -> Any:
    if fn is None or not callable(fn):
        return None
    try:
        sig = inspect.signature(fn)
    except (TypeError, ValueError):
        sig = None
    if sig is not None:
        kwargs: dict[str, Any] = {}
        ok = True
        for name, param in sig.parameters.items():
            if param.kind == inspect.Parameter.VAR_POSITIONAL:
                continue
            if param.kind == inspect.Parameter.VAR_KEYWORD:
                for k in ("title", "year", "season", "episode", "media_type", "category",
                          "file_name", "ext", "match", "parsed", "rules", "recognition"):
                    if k in pool:
                        kwargs[k] = pool[k]
                continue
            if name in pool:
                kwargs[name] = pool[name]
            elif param.default is inspect.Parameter.empty:
                ok = False
                break
        if ok:
            try:
                return fn(**kwargs)
            except Exception:
                pass
    attempts = [
        (pool.get("match"), pool.get("parsed"), pool.get("rules")),
        (pool.get("recognition"), pool.get("rules")),
        (pool.get("match"), pool.get("rules")),
        (pool.get("title"), pool.get("year"), pool.get("season"), pool.get("episode"),
         pool.get("media_type"), pool.get("rules")),
    ]
    for args in attempts:
        try:
            return fn(*args)
        except TypeError:
            continue
        except Exception:
            return None
    return None


def _as_text(v: Any) -> str:
    if v is None:
        return ""
    if isinstance(v, dict):
        return str(v.get("name") or v.get("category") or "")
    return str(v)


def _heuristic_category(match_d: dict[str, Any], parsed_d: dict[str, Any], rules: Any) -> str:
    media_type = str(match_d.get("media_type") or parsed_d.get("media_type_hint") or "movie")
    if isinstance(rules, dict) and rules.get(media_type):
        return str(rules[media_type])
    return "剧集" if media_type == "tv" else "电影"


def _web_relpath(category: str, title: str, year: Any, season: Any, episode: Any,
                 media_type: str, file_name: str) -> str:
    folder = f"{title} ({year})" if year else title
    ext = Path(file_name).suffix if file_name else ""
    s, e = _to_int(season), _to_int(episode)
    if media_type == "tv" and s is not None and e is not None:
        return f"{category}/{folder}/Season {s:02d}/{title} - S{s:02d}E{e:02d}{ext}"
    return f"{category}/{folder}/{file_name or title}"


def _preview_target(rec_obj: Any, parsed_obj: Any, match_obj: Any, rules: Any,
                    file_name: str, season: Any, episode: Any) -> tuple[str, str]:
    pd = _obj_to_dict(parsed_obj) or {}
    md = _obj_to_dict(match_obj) or {}
    title = str(md.get("title") or pd.get("title") or "")
    year = md.get("year") or pd.get("year")
    media_type = str(md.get("media_type") or pd.get("media_type_hint") or "movie")
    pool: dict[str, Any] = {
        "recognition": rec_obj, "rec": rec_obj, "result": rec_obj,
        "match": match_obj, "parsed": parsed_obj,
        "rules": rules, "category_rules": rules,
        "season": season, "episode": episode,
        "title": title, "year": year, "media_type": media_type,
        "file_name": file_name, "filename": file_name,
        "ext": Path(file_name).suffix if file_name else "",
        "extension": Path(file_name).suffix if file_name else "",
    }
    category = _as_text(_call_by_pool(category_for, pool))
    if not category:
        category = _heuristic_category(md, pd, rules)
    pool["category"] = category
    pool["subdir"] = category
    rel = _as_text(_call_by_pool(build_target_relpath, pool))
    if not rel:
        rel = _web_relpath(category, title or "未命名", year, season, episode, media_type, file_name)
    return category, rel


# ---------------------------------------------------------------------------
# 认证：argon2 密码 + itsdangerous 签名会话 cookie
# ---------------------------------------------------------------------------

try:
    from argon2 import PasswordHasher as _Argon2Hasher
    from argon2.exceptions import VerificationError as _Argon2VerificationError

    # 性能取舍：容器 CPU 限额仅 0.03–0.05 核，argon2 默认参数
    # （m=64MiB, t=3, p=4）单次验证要数秒且会长时间占满配额；
    # 改用 OWASP 认可的 argon2id 最低推荐档（m=19MiB, t=2, p=1），
    # 仍满足 OWASP Password Storage Cheat Sheet 下限。
    # 旧哈希按其存储参数验证（argon2 verify 天然兼容），登录成功后
    # 经 check_needs_rehash 渐进迁移到新档。
    _ph = _Argon2Hasher(memory_cost=19456, time_cost=2, parallelism=1)
except Exception:  # pragma: no cover - argon2 未安装时走 pbkdf2 兜底
    _ph = None
    _Argon2VerificationError = Exception  # type: ignore[assignment]

_PBKDF2_ITER = 260_000


def hash_password(password: str) -> str:
    if _ph is not None:
        return _ph.hash(password)
    import hashlib

    salt = secrets.token_hex(16)
    dk = hashlib.pbkdf2_hmac("sha256", password.encode(), bytes.fromhex(salt), _PBKDF2_ITER)
    return f"pbkdf2${_PBKDF2_ITER}${salt}${dk.hex()}"


def verify_password(password: str, stored: str | None) -> bool:
    if not stored:
        return False
    try:
        if stored.startswith("$argon2"):
            if _ph is None:
                return False
            try:
                return bool(_ph.verify(stored, password))
            except _Argon2VerificationError:
                return False
            except Exception:
                return False
        if stored.startswith("pbkdf2$"):
            import hashlib
            import hmac

            _, iters, salt, hexhash = stored.split("$", 3)
            dk = hashlib.pbkdf2_hmac("sha256", password.encode(), bytes.fromhex(salt), int(iters))
            return hmac.compare_digest(dk.hex(), hexhash)
        return False
    except Exception:
        return False


def password_needs_rehash(stored: str | None) -> bool:
    """存储哈希参数高于当前档（或为 pbkdf2 兜底格式）时建议迁移。"""
    if not stored or _ph is None:
        return False
    if stored.startswith("pbkdf2$"):
        return True
    if stored.startswith("$argon2"):
        try:
            return bool(_ph.check_needs_rehash(stored))
        except Exception:
            return False
    return False


def _verify_and_maybe_rehash(password: str,
                             stored: str | None) -> tuple[bool, str | None]:
    """验证密码；通过且哈希参数过高时顺带生成新档哈希（同步重活）。

    调用方须经 asyncio.to_thread 执行，避免阻塞事件循环。
    返回 (是否通过, 新哈希或 None)。
    """
    if not verify_password(password, stored):
        return False, None
    if password_needs_rehash(stored):
        try:
            return True, hash_password(password)
        except Exception:
            return True, None
    return True, None


def _serializer(secret: str) -> URLSafeTimedSerializer:
    return URLSafeTimedSerializer(secret, salt=SESSION_SALT)


def make_session_cookie(secret: str, username: str, session_id: str = "") -> str:
    """签名会话 cookie：载荷含用户名与服务端会话 id（sid）。"""
    from .security import make_session_cookie as _make

    return _make(secret, username, session_id)


def _session_payload(request: Request) -> dict[str, str] | None:
    from .security import parse_session_payload

    return parse_session_payload(
        request.app.state.session_secret, request.cookies.get(SESSION_COOKIE))


def _current_session_id(request: Request) -> str:
    payload = _session_payload(request)
    return payload.get("sid", "") if payload else ""


_PUBLIC_PATHS = {
    "/healthz", "/login", "/setup", "/favicon.ico", "/sw.js",
}


class AuthMiddleware(BaseHTTPMiddleware):
    async def dispatch(self, request: Request, call_next):
        path = request.url.path
        if path in _PUBLIC_PATHS or path.startswith("/static/"):
            return await call_next(request)
        settings = request.app.state.settings
        if not sget(settings, "web_password_hash", ""):
            return RedirectResponse("/setup", status_code=303)
        payload = _session_payload(request)
        expected = sget(settings, "web_username", "admin") or "admin"
        if payload is None or payload.get("u") != expected:
            return RedirectResponse(f"/login?next={quote(path)}", status_code=303)
        # 服务端会话校验：sid 必须在 sessions 表中有效（30 秒缓存）。
        # 无 sid 的旧 cookie 视为未登录——升级后重新登录一次即可，
        # 保证改密码/踢下线能真正失效全部旧会话。
        session_store = getattr(request.app.state, "session_store", None)
        if session_store is not None:
            sid = payload.get("sid", "")
            if not sid or session_store.validate(sid) != expected:
                return RedirectResponse(f"/login?next={quote(path)}", status_code=303)
        return await call_next(request)


class CacheHeadersMiddleware:
    """统一缓存头（纯 ASGI，不缓冲响应体）：

    - HTML 页面（text/html）：``Cache-Control: no-cache``，浏览器每次
      重验，避免部署后拿到旧页面外壳（静态资源靠 ?v= 版本号长缓存）。
    - API JSON（/api/ 下的 application/json）：``private, no-cache``，
      与状态接口的 ETag 配合走条件请求。
    - 已有 Cache-Control 的响应不覆盖：静态资源 immutable、状态接口
      的 ETag 头、代理 no-store 均保持原样。
    """

    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope.get("type") != "http":
            await self.app(scope, receive, send)
            return
        path = str(scope.get("path") or "")

        async def send_with_cache_headers(message):
            if message.get("type") == "http.response.start":
                headers = message.setdefault("headers", [])
                names = {k.lower() for k, _v in headers}
                if b"cache-control" not in names:
                    content_type = ""
                    for key, value in headers:
                        if key.lower() == b"content-type":
                            content_type = value.decode("latin-1").lower()
                            break
                    cache_value = None
                    if content_type.startswith("text/html"):
                        cache_value = b"no-cache"
                    elif path.startswith("/api/") and "application/json" in content_type:
                        cache_value = b"private, no-cache"
                    if cache_value is not None:
                        headers.append((b"cache-control", cache_value))
            await send(message)

        await self.app(scope, receive, send_with_cache_headers)


# ---------------------------------------------------------------------------
# 后台轮询
# ---------------------------------------------------------------------------

async def _backup_scheduler_loop(app: FastAPI) -> None:
    """每日 03:30 自动备份到 data/backups/（保留 7 份；口令取 backup_password）。"""
    from .backup import next_auto_backup_run, run_auto_backup

    while True:
        now = datetime.now().astimezone()
        target = next_auto_backup_run(now)
        wait = max(1.0, (target - now).total_seconds())
        await asyncio.sleep(min(wait, 3600.0))
        if datetime.now().astimezone() < target:
            continue
        try:
            from .settings_center import build_export

            export_doc = build_export(app.state.settings)
            result = await asyncio.to_thread(
                run_auto_backup,
                app.state.db.path, app.state.data_dir, app.state.settings,
                settings_export=export_doc)
            logger.info("自动备份完成：%s", result.get("path"))
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("自动备份失败")


async def _maintenance_loop(app: FastAPI) -> None:
    """每日维护：日志轮转（>10MB）+ 保留期清理 + 图片统计刷新。

    启动后先等 5 分钟跑一轮，之后每 24 小时一轮；单轮失败只记
    日志不退出。结果落 settings maintenance_last_run/summary。
    """
    from .maintenance import maintenance_daily

    await asyncio.sleep(300)
    while True:
        try:
            summary = await asyncio.to_thread(
                maintenance_daily, app.state.db, app.state.data_dir,
                app.state.settings)
            app.state.maintenance_last = summary
            logger.info("每日维护完成：%s", summary.get("ran_at"))
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("每日维护失败")
        await asyncio.sleep(24 * 3600)


async def _staging_loop(app: FastAPI) -> None:
    """下载暂存上云驱动：按 staging_interval_sec 周期扫描暂存目录。

    每轮重读设置（开关/间隔保存后下一轮生效）；授权 archive
    功能不可用时暂停（与归档轮询同一门控）。单轮失败只记
    日志不退出循环。
    """
    from .staging_uploader import run_staging_once, staging_interval_sec

    while True:
        settings = app.state.settings
        manager = getattr(app.state, "license_manager", None)
        if manager is not None and not manager.feature_allowed("archive"):
            await asyncio.sleep(staging_interval_sec(settings))
            continue
        try:
            summary = await run_staging_once(app.state.db, settings)
            app.state.staging_last = {
                "ts": _now_str(), "summary": summary, "ok": True}
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.exception("暂存上云轮询失败")
            app.state.staging_last = {
                "ts": _now_str(), "summary": {"error": str(exc)[:200]},
                "ok": False}
        await asyncio.sleep(staging_interval_sec(settings))


async def _discover_loop(app: FastAPI) -> None:
    """发现榜单后台刷新：启动先查一轮，之后每 10 分钟检查过期榜单。

    与页面触发共用 app.state.discover_refresh_task 去重（任一刷新
    在跑时跳过本轮）；单轮失败只记日志不退出循环。
    """
    from .mp.discover import (
        DISCOVER_REFRESH_CHECK_SEC, DoubanClient, TMDBDiscoverClient,
        refresh_discover_if_due,
    )

    while True:
        try:
            existing = getattr(app.state, "discover_refresh_task", None)
            tmdb_ready = getattr(app.state, "mp_tmdb", None) is not None or \
                bool(sget_secret(app.state.settings, "tmdb_api_key"))
            if tmdb_ready and (existing is None or existing.done()):
                app.state.discover_loop_refreshing = True
                try:
                    tmdb = getattr(app.state, "mp_tmdb", None) or \
                        TMDBDiscoverClient.from_settings(app.state.settings)
                    douban = getattr(app.state, "mp_douban", None) or DoubanClient()
                    triggered = await refresh_discover_if_due(
                        app.state.db, app.state.settings, tmdb=tmdb, douban=douban)
                finally:
                    app.state.discover_loop_refreshing = False
                app.state.discover_last = {
                    "ts": _now_str(), "triggered": triggered, "ok": True}
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.exception("发现榜单定时刷新失败")
            app.state.discover_last = {
                "ts": _now_str(), "triggered": False,
                "error": str(exc)[:200], "ok": False}
        await asyncio.sleep(DISCOVER_REFRESH_CHECK_SEC)


async def _watcher_loop(app: FastAPI) -> None:
    """归档轮询驱动：按每任务 interval_minutes 检查到期任务（协调器执行）。

    tick 间隔取 min(poll_interval_sec, 30) 秒，保证 1 分钟级任务间隔
    也能及时触发；实际运行经 ArchiveTriggerCoordinator 与
    手动触发共用互斥与 pending 补跑。
    """
    while True:
        manager = getattr(app.state, "license_manager", None)
        if manager is not None and not manager.feature_allowed("archive"):
            app.state.last_poll = {
                "ts": _now_str(),
                "summary": f"授权{manager.status()['state_label']}，归档轮询已暂停",
                "ok": False,
            }
            await asyncio.sleep(_poll_interval(app.state.settings))
            continue
        try:
            coordinator = getattr(app.state, "archive_trigger", None)
            if coordinator is not None:
                triggered = await coordinator.poll_tick()
                summary = (
                    f"轮询触发 {len(triggered)} 个归档任务"
                    if triggered else "轮询检查完成：无到期变化")
            else:
                result = await _run_once(app.state.db, app.state.settings)
                summary = _summarize_run(result)
            app.state.last_poll = {"ts": _now_str(), "summary": summary, "ok": True}
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.exception("归档轮询失败")
            app.state.last_poll = {"ts": _now_str(), "summary": f"失败：{str(exc)[:200]}", "ok": False}
        await asyncio.sleep(min(_poll_interval(app.state.settings), 30))


# ---------------------------------------------------------------------------
# 路由
# ---------------------------------------------------------------------------

router = APIRouter()


def _settings(request: Request) -> Any:
    return request.app.state.settings


def _db(request: Request) -> Any:
    return request.app.state.db


def _username(request: Request) -> str:
    return sget(_settings(request), "web_username", "admin") or "admin"


def _has_password(request: Request) -> bool:
    return bool(sget(_settings(request), "web_password_hash", ""))


def _redirect(path: str, msg: str | None = None, err: str | None = None) -> RedirectResponse:
    qs: dict[str, str] = {}
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = path + (("?" + urlencode(qs)) if qs else "")
    return RedirectResponse(url, status_code=303)


def _render(request: Request, name: str, status_code: int = 200, **ctx: Any):
    templates = request.app.state.templates
    from .status import ui_status_context

    base: dict[str, Any] = {
        "username": _username(request),
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "ui_status": ui_status_context(request),
    }
    base.update(ctx)
    return templates.TemplateResponse(request, name, base, status_code=status_code)


def _set_session(request: Request, response: RedirectResponse, username: str) -> RedirectResponse:
    """新建服务端会话并下发带 sid 的签名 cookie。"""
    from .security import client_ip, ua_summary

    session_id = ""
    session_store = getattr(request.app.state, "session_store", None)
    if session_store is not None:
        session_id = session_store.create(
            username, ip=client_ip(request), ua=ua_summary(request))
    response.set_cookie(
        SESSION_COOKIE,
        make_session_cookie(request.app.state.session_secret, username, session_id),
        max_age=COOKIE_MAX_AGE, httponly=True, samesite="lax", path="/",
    )
    return response


@router.get("/healthz")
async def healthz() -> JSONResponse:
    return JSONResponse({"ok": True})


@router.get("/api/perf-summary")
async def api_perf_summary(request: Request) -> JSONResponse:
    """近 1 小时性能汇总：请求数/平均耗时/慢请求数/慢请求 Top10（需登录）。"""
    from .perf import perf_summary

    return JSONResponse(perf_summary(
        _db(request), getattr(request.app.state, "perf_metrics", None)))


@router.get("/api/search")
async def api_search(request: Request, q: str = "") -> JSONResponse:
    """全局搜索：订阅/归档历史/任务/设置/播放记录分组结果（需登录）。"""
    from .search import search_all

    return JSONResponse(search_all(_db(request), q))


@router.get("/api/prefs/theme")
async def api_prefs_theme_get(request: Request) -> JSONResponse:
    """读取服务端保存的主题偏好（需登录；跨设备同步）。"""
    theme = sget(_settings(request), "ui_theme", "")
    return JSONResponse({"theme": theme if theme in ("light", "dark") else ""})


@router.post("/api/prefs/theme")
async def api_prefs_theme_set(request: Request) -> JSONResponse:
    """保存主题偏好到服务端并写 cookie（需登录）。"""
    try:
        payload = await request.json()
    except Exception:
        payload = {}
    theme = str((payload or {}).get("theme") or "")
    if theme not in ("light", "dark"):
        return JSONResponse({"ok": False, "error": "invalid theme"}, status_code=400)
    sset(_settings(request), "ui_theme", theme)
    resp = JSONResponse({"ok": True, "theme": theme})
    resp.set_cookie("tesee-theme", theme, max_age=365 * 24 * 3600, path="/", samesite="lax")
    return resp


@router.get("/favicon.ico")
async def favicon() -> FileResponse:
    return FileResponse(STATIC_DIR / "icon-180.png")


@router.get("/sw.js")
async def service_worker() -> FileResponse:
    """PWA service worker 必须从根路径下发才能控制全站页面作用域；
    显式 no-cache 让浏览器及时发现新版本（静态长缓存不适用于 SW）。"""
    return FileResponse(
        STATIC_DIR / "sw.js", media_type="application/javascript",
        headers={"Cache-Control": "no-cache", "Service-Worker-Allowed": "/"})


# --- 媒体服务端网页端（/media 页面；JSON API 与 stream 由 app.mediaserver.web 提供） ---

_MS_TICKS_PER_SEC = 10_000_000
_MS_PER_PAGE = 60


def _ms_adapter() -> Any:
    """媒体服务端数据适配层（app.settings_center 的 ms_* 契约适配）。"""
    from . import settings_center

    return settings_center


def _ms_id(raw: Any) -> Any:
    text = str(raw).strip()
    return int(text) if text.lstrip("-").isdigit() else text


def _ms_first(row: dict[str, Any], *keys: str, default: Any = None) -> Any:
    for key in keys:
        value = row.get(key)
        if value is not None and value != "":
            return value
    return default


def _ms_seconds(row: dict[str, Any], tick_keys: tuple[str, ...],
                sec_keys: tuple[str, ...]) -> float:
    for key in tick_keys:
        value = _to_int(row.get(key), None)
        if value:
            return value / _MS_TICKS_PER_SEC
    for key in sec_keys:
        try:
            value = float(row.get(key) or 0)
        except (TypeError, ValueError):
            value = 0.0
        if value:
            return value
    return 0.0


def _ms_genres(row: dict[str, Any]) -> list[str]:
    raw = _ms_first(row, "genres", "genres_json", "Genres", "genre", default="")
    if isinstance(raw, (list, tuple)):
        return [str(g).strip() for g in raw if str(g).strip()]
    text = str(raw or "").strip()
    if not text:
        return []
    if text.startswith("["):
        try:
            parsed = json.loads(text)
            if isinstance(parsed, list):
                return [str(g).strip() for g in parsed if str(g).strip()]
        except Exception:
            pass
    return [g.strip() for g in re.split(r"[,/|、;；]", text) if g.strip()]


def _ms_item_view(row: dict[str, Any]) -> dict[str, Any]:
    item_id = _ms_first(row, "id", "item_id", "Id", default="")
    type_raw = str(_ms_first(row, "type", "item_type", "Type", "kind",
                             default="movie") or "movie").lower()
    type_map = {
        "movie": "movie", "video": "movie", "film": "movie",
        "series": "series", "tvshow": "series", "tv": "series", "show": "series",
        "season": "season", "episode": "episode", "person": "person",
    }
    item_type = type_map.get(type_raw, type_raw or "movie")
    progress = _ms_seconds(
        row,
        ("ps_position_ticks", "playback_position_ticks",
         "PlaybackPositionTicks", "position_ticks"),
        ("position_seconds", "progress_seconds", "resume_seconds",
         "playback_position_seconds"))
    runtime = _ms_seconds(
        row,
        ("runtime_ticks", "RunTimeTicks", "run_time_ticks", "duration_ticks"),
        ("runtime_seconds", "duration_seconds"))
    if not runtime:
        minutes = _to_int(_ms_first(row, "runtime_minutes", "runtime"), None)
        runtime = float(minutes * 60) if minutes else 0.0
    pct = int(progress * 100 / runtime) if runtime > 0 and progress > 0 else 0
    pct = max(0, min(100, pct))
    played = bool(_ms_first(row, "ps_played", "played", "is_played",
                            "Played", default=False)) \
        or (_to_int(_ms_first(row, "ps_play_count", "play_count"), 0) or 0) > 0 \
        or pct >= 95
    rating_raw = _ms_first(row, "community_rating", "CommunityRating",
                           "rating", "vote_average")
    try:
        rating = float(rating_raw) if rating_raw not in (None, "") else None
    except (TypeError, ValueError):
        rating = None
    return {
        "id": item_id,
        "title": str(_ms_first(row, "name", "title", "Name", default="未命名") or "未命名"),
        "type": item_type,
        "is_series": item_type == "series",
        "is_season": item_type == "season",
        "is_episode": item_type == "episode",
        "is_playable": item_type in ("movie", "episode"),
        "year": _to_int(_ms_first(row, "year", "production_year",
                                  "ProductionYear", "premiere_year"), None),
        "overview": str(_ms_first(row, "overview", "Overview", "description",
                                  "synopsis", default="") or ""),
        "genres": _ms_genres(row),
        "rating": rating,
        "rating_display": f"{rating:.1f}" if rating is not None else "",
        "library_id": _ms_first(row, "library_id", "lib_id"),
        "parent_id": _ms_first(row, "parent_id", "ParentId"),
        "series_id": _ms_first(row, "series_id", "SeriesId"),
        "series_name": str(_ms_first(row, "series_name", "SeriesName",
                                     default="") or ""),
        "season_number": _to_int(_ms_first(
            row, "season_number", "season_no", "parent_index_number",
            "ParentIndexNumber", "season"), None),
        "episode_number": _to_int(_ms_first(
            row, "episode_number", "episode_no", "index_number",
            "IndexNumber", "episode"), None),
        "progress_seconds": progress,
        "runtime_seconds": runtime,
        "progress_pct": pct,
        "played": played,
        "recent_label": str(_ms_first(row, "recent_label", default="") or ""),
        "poster_url": f"/media/api/items/{item_id}/image/Primary",
        "backdrop_url": f"/media/api/items/{item_id}/image/Backdrop",
        "raw": row,
    }


def _ms_is_top_level(view: dict[str, Any]) -> bool:
    if view["type"] in ("movie", "series"):
        return True
    return view["type"] not in ("season", "episode") and not view["parent_id"]


def _ms_library_view(db: Any, lib: dict[str, Any],
                     runtime: Any = None) -> dict[str, Any]:
    adapter = _ms_adapter()
    lib_id = lib.get("id")
    count = lib.get("item_count")
    if count is None:
        count = adapter.ms_library_item_count(db, lib_id)
    lib_type = str(lib.get("lib_type") or lib.get("type")
                   or lib.get("collection_type") or "mixed")
    # 库封面（蒙太奇）：有封面 tag 时给封面 URL，无海报保留占位样式
    cover_url = ""
    tag_getter = getattr(runtime, "library_cover_tag", None)
    if callable(tag_getter) and lib_id is not None:
        try:
            if tag_getter(_ms_id(lib_id)):
                cover_url = f"/media/api/libraries/{lib_id}/image"
        except Exception:
            cover_url = ""
    return {
        "id": lib_id,
        "name": str(lib.get("name") or "未命名媒体库"),
        "path": str(lib.get("path") or ""),
        "lib_type": lib_type,
        "lib_type_label": adapter.MS_LIB_TYPE_LABELS.get(lib_type, lib_type),
        "item_count": count,
        "cover_url": cover_url,
    }


def _ms_resume_items(db: Any) -> list[dict[str, Any]]:
    adapter = _ms_adapter()
    candidates: list[Any] = []
    try:
        users = adapter.ms_list_users(db)
        if users:
            candidates.append(users[0].get("id"))
    except Exception:
        pass
    candidates.append(None)
    seen: set[str] = set()
    for user_id in candidates:
        key = str(user_id)
        if key in seen:
            continue
        seen.add(key)
        try:
            # 多版本分组续播（同集双源只出一条）；旧替身无此方法时回退
            grouped_resume = getattr(db, "ms_resume", None)
            if callable(grouped_resume) and user_id is not None:
                rows = grouped_resume(
                    _ms_id(user_id), limit=24, grouped=True)
            else:
                rows = adapter.ms_resume(db, user_id=user_id, limit=24)
        except Exception:
            rows = []
        if rows:
            return [_ms_item_view(r) for r in rows]
    return []


def _ms_children(db: Any, item: dict[str, Any]) -> list[dict[str, Any]]:
    """条目的直接子级（剧集->季/集，季->集）；核心查询无结果时按库内全量过滤。"""
    adapter = _ms_adapter()
    item_id = item["id"]
    rows = adapter.ms_children(db, _ms_id(item_id))
    if not rows and item.get("library_id") is not None:
        all_rows, _t = adapter.ms_query_items(
            db, library_id=item["library_id"], limit=10000)
        rows = [
            r for r in all_rows
            if str(_ms_first(r, "parent_id", "ParentId", default="")) == str(item_id)
            or str(_ms_first(r, "series_id", "SeriesId", default="")) == str(item_id)
        ]
    return [_ms_item_view(r) for r in rows]


def _ms_seasons(db: Any, item: dict[str, Any]) -> list[dict[str, Any]]:
    """剧集/季详情的季集结构：[{number, label, episodes:[view...]}]。

    季的集数一次批量查回（ms_children_batch），避免逐季 N+1 查询。
    """
    children = _ms_children(db, item)
    adapter = _ms_adapter()
    seasons: list[dict[str, Any]] = []
    season_items = [c for c in children if c["is_season"]]
    episodes = [c for c in children if c["is_episode"]]
    if season_items:
        batch = getattr(db, "ms_children_batch", None)
        episodes_by_season: dict[Any, list[dict[str, Any]]] = {}
        if callable(batch):
            try:
                # 带默认媒体用户播放状态（与 ms_children 口径一致）
                user_id = None
                default_user = getattr(adapter, "_ms_default_user_id", None)
                if callable(default_user):
                    user_id = default_user(db)
                raw_map = batch(
                    [_ms_id(s["id"]) for s in season_items],
                    user_id=_ms_id(user_id) if user_id is not None else None)
                # 多版本：同季号重复季行合并后按组去重（双源同集一条）
                group_rows = getattr(db, "ms_group_item_rows", None)
                season_no_by_id = {
                    str(s["id"]): s["season_number"] for s in season_items}
                raw_by_season_no: dict[Any, list[dict[str, Any]]] = {}
                for sid, raw_rows in (raw_map or {}).items():
                    raw_by_season_no.setdefault(
                        season_no_by_id.get(str(sid)), []).extend(
                        dict(r) for r in raw_rows or [])
                grouped_by_season_no: dict[Any, list[dict[str, Any]]] = {}
                for season_no, raw_rows in raw_by_season_no.items():
                    if callable(group_rows):
                        primaries, _vm = group_rows(
                            raw_rows,
                            user_id=_ms_id(user_id)
                            if user_id is not None else None)
                        grouped_by_season_no[season_no] = primaries
                    else:
                        grouped_by_season_no[season_no] = raw_rows
                episodes_by_season = {
                    str(s["id"]): [
                        _ms_item_view(r)
                        for r in grouped_by_season_no.get(
                            s["season_number"], [])]
                    for s in season_items}
            except Exception:
                episodes_by_season = {}
        seen_season_numbers: set[Any] = set()
        for season in sorted(season_items,
                             key=lambda s: (s["season_number"] or 0, str(s["id"]))):
            if season["season_number"] in seen_season_numbers:
                continue
            seen_season_numbers.add(season["season_number"])
            eps = episodes_by_season.get(str(season["id"]))
            if eps is None:
                eps = _ms_children(db, season)
            eps = [e for e in eps if e["is_episode"]] or eps
            seasons.append({
                "number": season["season_number"],
                "label": season["title"] or (
                    f"第 {season['season_number']} 季"
                    if season["season_number"] is not None else "季"),
                "episodes": sorted(
                    eps, key=lambda e: (e["episode_number"] or 0, str(e["id"]))),
            })
    if episodes:
        by_season: dict[Any, list[dict[str, Any]]] = {}
        seen_episode_keys: set[tuple[Any, Any]] = set()
        for ep in episodes:
            # 双源同集只留一条（视图层按季/集号去重）
            ep_key = (ep["season_number"], ep["episode_number"])
            if ep["episode_number"] is not None:
                if ep_key in seen_episode_keys:
                    continue
                seen_episode_keys.add(ep_key)
            by_season.setdefault(ep["season_number"], []).append(ep)
        for number in sorted(by_season, key=lambda n: (n is None, n or 0)):
            seasons.append({
                "number": number,
                "label": f"第 {number} 季" if number is not None else "剧集",
                "episodes": sorted(
                    by_season[number],
                    key=lambda e: (e["episode_number"] or 0, str(e["id"]))),
            })
    return seasons


def _ms_subtitle_views(db: Any, item_id: Any) -> list[dict[str, Any]]:
    adapter = _ms_adapter()
    # 多版本：合并组内全部外挂字幕（按路径去重，序号重排）
    rows: list[dict[str, Any]] | None = None
    merged = False
    group_getter = getattr(db, "ms_version_group", None)
    batch_getter = getattr(db, "ms_list_subtitles_batch", None)
    if callable(group_getter) and callable(batch_getter):
        try:
            group = group_getter(_ms_id(item_id)) or []
            if len(group) > 1:
                batch = batch_getter([int(m["id"]) for m in group])
                rows = []
                seen_paths: set[str] = set()
                for member in group:
                    for sub in batch.get(int(member["id"]), []):
                        path = str(sub.get("path") or "")
                        if path and path in seen_paths:
                            continue
                        if path:
                            seen_paths.add(path)
                        rows.append(sub)
                merged = True
        except Exception:
            rows = None
    if rows is None:
        rows = adapter.ms_list_subtitles(db, _ms_id(item_id))
    views: list[dict[str, Any]] = []
    for pos, row in enumerate(rows):
        index_no = _to_int(_ms_first(row, "index_no", "index", "Index",
                                     "stream_index"), pos)
        if merged:
            index_no = pos  # 合并字幕序号重排，避免跨版本撞号
        language = str(_ms_first(row, "language", "lang", "Language",
                                 default="") or "")
        views.append({
            "index_no": index_no if index_no is not None else pos,
            "language": language or "und",
            "label": str(_ms_first(row, "title", "label", "name",
                                   default="") or language or f"字幕 {pos + 1}"),
            "codec": str(_ms_first(row, "codec", "format", default="") or ""),
            "path": str(_ms_first(row, "path", "file_path", default="") or ""),
            "url": f"/media/subtitles/{item_id}/{index_no if index_no is not None else pos}",
        })
    return views


@router.get("/media")
async def media_home(request: Request):
    await _await_warm(request)
    adapter = _ms_adapter()
    db = _db(request)
    libraries: list[dict[str, Any]] = []
    resume: list[dict[str, Any]] = []
    recent: list[dict[str, Any]] = []
    ms_error = ""

    def _load() -> tuple[list, list, list]:
        libs = [_ms_library_view(
            db, lib,
            runtime=getattr(request.app.state, "mediaserver", None))
            for lib in adapter.ms_list_libraries(db)]
        resume_items = _ms_resume_items(db)
        # 最近添加按剧集/电影聚合（一部剧一张卡，带「更新至 E#」）
        aggregated = getattr(db, "ms_recent_aggregated", None)
        if callable(aggregated):
            recent_rows, recent_total, _vm = aggregated(start=0, limit=24)
            recent_items = [_ms_item_view(r) for r in recent_rows]
        else:
            recent_items = [
                _ms_item_view(r) for r in adapter.ms_recent(db, limit=24)]
            recent_total = len(recent_items)
        recent_items = [v for v in recent_items if not v["is_season"]]
        return libs, resume_items, recent_items, int(recent_total)

    recent_total = 0
    try:
        # 同步 DB 组装移线程池，避免冷缓存聚合查询阻塞事件循环
        libraries, resume, recent, recent_total = await asyncio.to_thread(_load)
    except Exception as exc:
        logger.exception("媒体库首页数据读取失败")
        ms_error = f"媒体服务端数据读取失败：{exc}"
    return _render(request, "media_home.html", libraries=libraries,
                   resume=resume, recent=recent, recent_total=recent_total,
                   recent_loaded=len(recent), ms_error=ms_error,
                   ms_ready=getattr(request.app.state, "mediaserver", None) is not None)


@router.get("/media/libraries/{library_id}")
async def media_library(request: Request, library_id: str):
    await _await_warm(request)
    adapter = _ms_adapter()
    db = _db(request)
    lib = adapter.ms_get_library(db, _ms_id(library_id))
    if lib is None:
        return _redirect("/media", err="媒体库不存在")
    query = str(request.query_params.get("q") or "").strip()
    page = max(1, _to_int(request.query_params.get("page"), 1) or 1)

    def _fetch(page_no: int) -> tuple[list[dict[str, Any]], int]:
        # 多版本分组查询（双源同片只出一张卡，计数按组）；
        # 旧替身无此方法时回退适配层行级查询
        grouped_query = getattr(db, "ms_query_items_grouped", None)
        if callable(grouped_query):
            rows, total, _vm = grouped_query(
                library_id=_ms_id(library_id), recursive=bool(query),
                types=["movie", "series"], search=query or None,
                sort="SortName", start=(page_no - 1) * _MS_PER_PAGE,
                limit=_MS_PER_PAGE)
        else:
            rows, total = adapter.ms_query_items(
                db, library_id=_ms_id(library_id), search=query,
                limit=_MS_PER_PAGE, offset=(page_no - 1) * _MS_PER_PAGE,
                types=["movie", "series"])
        views = [_ms_item_view(r) for r in rows]
        views = [v for v in views if _ms_is_top_level(v)]
        return views, int(total if total is not None else len(views))

    page_items, total = _fetch(page)
    total_pages = max(1, (total + _MS_PER_PAGE - 1) // _MS_PER_PAGE)
    if page > total_pages:
        page = total_pages
        page_items, total = _fetch(page)
    page_numbers = [n for n in range(max(1, page - 2), min(total_pages, page + 2) + 1)]
    return _render(
        request, "media_library.html",
        library=_ms_library_view(db, lib), items=page_items, q=query,
        page=page, total_pages=total_pages, total=total,
        has_prev=page > 1, has_next=page < total_pages,
        page_numbers=page_numbers,
        per_page=_MS_PER_PAGE,
        loaded_count=min(page * _MS_PER_PAGE, total),
        pager_base=f"/media/libraries/{library_id}",
        pager_query=f"q={quote(query)}" if query else "")


def _ms_enrich_episode(db: Any, item: dict[str, Any]) -> dict[str, Any]:
    """单集补齐季号/剧名（沿 parent 链上溯：episode -> season -> series）。"""
    if not item["is_episode"]:
        return item
    adapter = _ms_adapter()
    parent_id = item.get("parent_id")
    hops = 0
    while parent_id is not None and hops < 3:
        parent_row = adapter.ms_get_item(db, _ms_id(parent_id))
        if parent_row is None:
            break
        parent = _ms_item_view(parent_row)
        if parent["is_season"] and item["season_number"] is None:
            item["season_number"] = parent["season_number"]
        if parent["is_series"]:
            if not item["series_name"]:
                item["series_name"] = parent["title"]
            break
        parent_id = parent.get("parent_id")
        hops += 1
    return item


def _ms_primary_row(db: Any, row: dict[str, Any]) -> dict[str, Any]:
    """多版本：行所属组主条目行（传副版本 id 时详情/播放落主条目）。"""
    resolver = getattr(db, "ms_version_primary_id", None)
    getter = getattr(db, "ms_get_item", None)
    if not callable(resolver) or not callable(getter):
        return row
    try:
        primary_id = resolver(_ms_id(row.get("id")))
        if primary_id and int(primary_id) != int(row.get("id") or 0):
            primary = getter(int(primary_id))
            if primary is not None:
                return dict(primary)
    except Exception:
        pass
    return row


@router.get("/media/items/{item_id}")
async def media_item(request: Request, item_id: str):
    adapter = _ms_adapter()
    db = _db(request)
    row = adapter.ms_get_item(db, _ms_id(item_id))
    if row is None:
        return _redirect("/media", err="条目不存在")
    row = _ms_primary_row(db, dict(row))
    item = _ms_enrich_episode(db, _ms_item_view(row))
    seasons: list[dict[str, Any]] = []
    if item["is_series"] or item["is_season"]:
        seasons = _ms_seasons(db, item)
    subtitles = _ms_subtitle_views(db, item["id"]) if item["is_playable"] else []
    library = None
    if item.get("library_id") is not None:
        lib = adapter.ms_get_library(db, item["library_id"])
        if lib is not None:
            library = _ms_library_view(db, lib)
    people = _ms_people_views(db, item["id"])
    return _render(request, "media_item.html", item=item, seasons=seasons,
                   subtitles=subtitles, library=library, people=people)


_KIND_LABELS = {
    "Actor": "演员", "Director": "导演", "Writer": "编剧",
    "Creator": "主创", "Producer": "制片",
}


def _ms_people_views(db: Any, item_id: Any) -> list[dict[str, Any]]:
    """条目演职员视图（单集继承剧集）；旧库/测试替身无方法时返回空。"""
    getter = getattr(db, "ms_get_item_people_effective", None)
    if not callable(getter):
        return []
    try:
        rows = getter(_ms_id(item_id))
    except Exception:
        return []
    views: list[dict[str, Any]] = []
    for row in rows or []:
        person_id = row.get("person_id")
        if person_id is None:
            continue
        kind = str(row.get("kind") or "Actor")
        views.append({
            "id": person_id,
            "name": str(row.get("name") or ""),
            "role": str(row.get("role") or ""),
            "kind": kind,
            "kind_label": _KIND_LABELS.get(kind, kind),
            "poster_url": (
                f"/media/api/items/{person_id}/image/Primary"
                if row.get("poster_path") else ""),
        })
    return views


@router.get("/media/persons/{person_id}")
async def media_person(request: Request, person_id: str):
    adapter = _ms_adapter()
    db = _db(request)
    row = adapter.ms_get_item(db, _ms_id(person_id))
    if row is None or str(row.get("type") or "") != "person":
        return _redirect("/media", err="人物不存在")
    person = _ms_item_view(row)
    items: list[dict[str, Any]] = []
    lister = getattr(db, "ms_person_items", None)
    if callable(lister):
        try:
            raw_items = lister(_ms_id(person_id)) or []
        except Exception:
            raw_items = []
        # 多版本：双源同片/同集只出一张卡
        group_rows = getattr(db, "ms_group_item_rows", None)
        if callable(group_rows) and raw_items:
            try:
                enriched, _t = db.ms_query_items(
                    ids=[int(r["id"]) for r in raw_items],
                    limit=len(raw_items))
                by_id = {int(r["id"]): r for r in enriched}
                raw_items = [by_id.get(int(r["id"]), r) for r in raw_items]
                raw_items, _vm = group_rows(raw_items)
            except Exception:
                pass
        items = [_ms_item_view(r) for r in raw_items]
    return _render(request, "media_person.html", person=person,
                   items=items)


@router.get("/media/play/{item_id}")
async def media_play(request: Request, item_id: str):
    adapter = _ms_adapter()
    db = _db(request)
    row = adapter.ms_get_item(db, _ms_id(item_id))
    if row is None:
        return _redirect("/media", err="条目不存在")
    row = _ms_primary_row(db, dict(row))
    item = _ms_enrich_episode(db, _ms_item_view(row))
    if not item["is_playable"]:
        return _redirect(f"/media/items/{item['id']}", err="该条目不可直接播放")
    subtitles = _ms_subtitle_views(db, item["id"])
    next_episode = None
    if item["is_episode"]:
        parent_id = item.get("parent_id") or item.get("series_id")
        if parent_id is not None:
            siblings = _ms_children(db, {"id": parent_id,
                                         "library_id": item.get("library_id")})
            siblings = sorted(
                [s for s in siblings if s["is_episode"]],
                key=lambda e: (e["season_number"] or 0,
                               e["episode_number"] or 0, str(e["id"])))
            # 双源同集只留一条；当前集按集号定位（副版本 id 也对得上）
            deduped: list[dict[str, Any]] = []
            seen_episode_numbers: set[Any] = set()
            for sib in siblings:
                ep_no = sib["episode_number"]
                if ep_no is not None:
                    if ep_no in seen_episode_numbers:
                        continue
                    seen_episode_numbers.add(ep_no)
                deduped.append(sib)
            siblings = deduped
            for pos, sib in enumerate(siblings):
                if str(sib["id"]) == str(item["id"]) and pos + 1 < len(siblings):
                    next_episode = siblings[pos + 1]
                    break
            if next_episode is None:
                # 跨季：当前季最后一集 -> 下一季第一集
                parent_row = adapter.ms_get_item(db, _ms_id(parent_id))
                if parent_row is not None:
                    parent_view = _ms_item_view(parent_row)
                    if parent_view["is_season"] and parent_view.get("parent_id") is not None:
                        series_children = _ms_children(
                            db, {"id": parent_view["parent_id"],
                                 "library_id": item.get("library_id")})
                        seasons = sorted(
                            [s for s in series_children if s["is_season"]],
                            key=lambda s: (s["season_number"] or 0, str(s["id"])))
                        for pos, season in enumerate(seasons):
                            if str(season["id"]) == str(parent_view["id"]) \
                                    and pos + 1 < len(seasons):
                                eps = sorted(
                                    [e for e in _ms_children(db, seasons[pos + 1])
                                     if e["is_episode"]],
                                    key=lambda e: (e["episode_number"] or 0,
                                                   str(e["id"])))
                                next_episode = eps[0] if eps else None
                                break
    return _render(request, "media_play.html", item=item, subtitles=subtitles,
                   next_episode=next_episode)


def _srt_to_vtt(text: str) -> str:
    body = text.replace("\r\n", "\n").replace("\r", "\n").strip()
    body = re.sub(r"(\d{1,2}:\d{2}:\d{2}),(\d{3})", r"\1.\2", body)
    return "WEBVTT\n\n" + body + "\n"


def _ass_to_vtt(text: str) -> str:
    def _ts(raw: str) -> str:
        raw = raw.strip()
        m = re.match(r"(\d+):(\d{2}):(\d{2})[.:](\d{1,3})", raw)
        if not m:
            return "00:00:00.000"
        h, mi, s, ms = m.groups()
        return f"{int(h):02d}:{mi}:{s}.{ms.ljust(3, '0')[:3]}"

    cues: list[str] = []
    for line in text.replace("\r\n", "\n").split("\n"):
        if not line.startswith("Dialogue:"):
            continue
        parts = line[len("Dialogue:"):].split(",", 9)
        if len(parts) < 10:
            continue
        start, end, content = parts[1], parts[2], parts[9]
        content = re.sub(r"\{[^}]*\}", "", content).replace("\\N", "\n").strip()
        if content:
            cues.append(f"{_ts(start)} --> {_ts(end)}\n{content}")
    return "WEBVTT\n\n" + "\n\n".join(cues) + "\n"


@router.get("/media/subtitles/{item_id}/{index}")
async def media_subtitle(request: Request, item_id: str, index: int):
    """网页字幕转发：8120 同源下发 WebVTT，避免播放页跨 8140 端口取字幕。

    数据源 db.ms_list_subtitles(item_id) -> [{index_no,path,language,codec}]；
    srt/ass 在此转 WebVTT（<track> 仅接受 WebVTT），vtt 原样下发。
    """
    db = _db(request)
    subtitles = _ms_subtitle_views(db, item_id)
    chosen = next((s for s in subtitles if s["index_no"] == index), None)
    if chosen is None and 0 <= index < len(subtitles):
        chosen = subtitles[index]
    if chosen is None or not chosen["path"]:
        return PlainTextResponse("字幕不存在", status_code=404)
    path = Path(chosen["path"])
    if not path.is_file():
        return PlainTextResponse("字幕文件不存在", status_code=404)
    raw = path.read_bytes()
    text = ""
    for encoding in ("utf-8-sig", "utf-8", "gb18030"):
        try:
            text = raw.decode(encoding)
            break
        except UnicodeDecodeError:
            continue
    if not text:
        text = raw.decode("utf-8", errors="replace")
    codec = (chosen["codec"] or path.suffix.lstrip(".")).lower()
    if codec in ("vtt", "webvtt") or text.lstrip().startswith("WEBVTT"):
        vtt = text if text.lstrip().startswith("WEBVTT") else "WEBVTT\n\n" + text
    elif codec in ("ass", "ssa"):
        vtt = _ass_to_vtt(text)
    else:
        vtt = _srt_to_vtt(text)
    return PlainTextResponse(vtt, media_type="text/vtt; charset=utf-8")


# --- 首次设置 / 登录 / 退出 ---

@router.get("/setup")
async def setup_page(request: Request):
    if _has_password(request):
        return _redirect("/login")
    return _render(request, "setup.html")


@router.post("/setup")
async def setup_submit(request: Request, username: str = Form("admin"),
                       password: str = Form(""), confirm: str = Form("")):
    if _has_password(request):
        return _redirect("/login", err="已完成首次设置，请直接登录")
    username = (username or "admin").strip() or "admin"
    if len(password) < 8:
        return _render(request, "setup.html", status_code=400, error="密码至少 8 位")
    if password != confirm:
        return _render(request, "setup.html", status_code=400, error="两次输入的密码不一致")
    settings = _settings(request)
    sset(settings, "web_username", username)
    # argon2 哈希为 CPU 重活，放线程池不阻塞事件循环
    hashed = await asyncio.to_thread(hash_password, password)
    sset(settings, "web_password_hash", hashed)
    logger.info("首次设置完成，管理员账号 %s 已创建", username)
    return _set_session(request, _redirect("/", msg="设置完成，欢迎使用 Tesee"), username)


@router.get("/login")
async def login_page(request: Request):
    if not _has_password(request):
        return _redirect("/setup")
    return _render(request, "login.html", next=request.query_params.get("next", "/"))


@router.post("/login")
async def login_submit(request: Request, username: str = Form(""), password: str = Form(""),
                       next: str = Form("/")):
    if not _has_password(request):
        return _redirect("/setup")
    from .security import client_ip

    ip = client_ip(request)
    throttle = getattr(request.app.state, "login_throttle", None)
    if throttle is not None:
        locked, retry_after = throttle.check(ip)
        if locked:
            minutes = max(1, (retry_after + 59) // 60)
            return _render(
                request, "login.html", status_code=429,
                error=f"登录尝试过多，该 IP 已锁定，请 {minutes} 分钟后再试",
                next=next)
    stored = sget(_settings(request), "web_password_hash", "")
    # argon2 验证为 CPU 重活：放线程池执行，登录期间 /healthz 等
    # 请求不被阻塞；旧参数哈希验证通过后顺带 rehash 到新档。
    verified, new_hash = await asyncio.to_thread(
        _verify_and_maybe_rehash, password, stored)
    if (username or "").strip() != _username(request) or not verified:
        error = "用户名或密码错误"
        if throttle is not None:
            result = throttle.record_failure(ip)
            if result.get("locked"):
                minutes = max(1, (int(result.get("retry_after") or 0) + 59) // 60)
                return _render(
                    request, "login.html", status_code=429,
                    error=f"登录失败次数过多，该 IP 已锁定，请 {minutes} 分钟后再试",
                    next=next)
            error = f"用户名或密码错误（还可尝试 {int(result.get('remaining') or 0)} 次）"
        return _render(request, "login.html", status_code=401, error=error, next=next)
    if throttle is not None:
        throttle.record_success(ip)
    if new_hash:
        sset(_settings(request), "web_password_hash", new_hash)
    target = next if next.startswith("/") and not next.startswith("//") else "/"
    return _set_session(request, _redirect(target, msg="登录成功"), _username(request))


@router.post("/logout")
async def logout(request: Request):
    session_store = getattr(request.app.state, "session_store", None)
    if session_store is not None:
        session_store.delete(_current_session_id(request))
    resp = _redirect("/login", msg="已退出登录")
    resp.delete_cookie(SESSION_COOKIE, path="/")
    return resp


# --- 仪表盘 ---

def _dashboard_sync_data(db: Any, settings: Any) -> dict[str, Any]:
    """仪表盘同步组装（多次 SQLite 查询），经 to_thread 执行。

    同步任务最新运行记录与今日归档成功数均为单次批量查询
    （latest_runs_by_task / COUNT 聚合），无逐任务 N+1。
    """
    tasks = _list_tasks(db)
    sync_tasks = _enrich_sync_tasks(db, _list_sync_tasks(db))
    recent = [_enrich_history(h) for h in _list_history(db, limit=10, offset=0)]
    rapid_counts_data = _rapid_counts(db)
    p115_state = _p115_dashboard_state(settings)
    play_stats: dict[str, Any] = {
        "total": 0, "redirect": 0, "proxy": 0, "failed": 0, "error": 0,
        "failures": 0, "hit_rate": None, "hit_rate_display": "—",
    }
    timeline: list[dict[str, Any]] = []
    try:
        from .playback.runtime import today_play_stats
        from .status import recent_timeline

        play_stats = today_play_stats(db)
        timeline = recent_timeline(db, limit=10)
    except Exception:
        logger.exception("播放仪表盘统计失败（不影响页面）")
    poster_wall: list[dict[str, Any]] = []
    try:
        # 海报墙按条目代际缓存：仅条目写操作（入库/删除）才失效，
        # 避免每次打开仪表盘都跑全表排序查询（曾约 300ms）。
        generation = db.ms_items_generation() \
            if hasattr(db, "ms_items_generation") else None
        cached_wall = getattr(db, "_poster_wall_cache", None)
        if generation is not None and isinstance(cached_wall, tuple) \
                and cached_wall[0] == generation:
            poster_wall = cached_wall[1]
            rows = []
        else:
            rows = db.query_all(
                "SELECT id, type, name, year, community_rating, "
                "library_id, tmdb_id, parent_id, path, poster_path, "
                "added_at, genres_json, overview, runtime_ticks "
                "FROM ms_items WHERE type IN ('movie','series') "
                "AND poster_path IS NOT NULL AND poster_path <> '' "
                "ORDER BY added_at DESC, id DESC LIMIT 72")
        if rows:
            # 多版本去重：双源同片只出一张卡（取 72 去重后截 36）
            from .mediaserver.versions import group_key as _version_key

            seen_keys: set = set()
            deduped: list[dict[str, Any]] = []
            for r in rows:
                row = dict(r)
                key = _version_key(row)
                if key is not None:
                    if key in seen_keys:
                        continue
                    seen_keys.add(key)
                deduped.append(row)
                if len(deduped) >= 36:
                    break
            poster_wall = [_ms_item_view(r) for r in deduped]
            if generation is not None:
                db._poster_wall_cache = (generation, poster_wall)
    except Exception:
        logger.exception("仪表盘海报墙查询失败（不影响页面）")
    return {
        "tasks": tasks,
        "sync_tasks": sync_tasks,
        "recent": recent,
        "rapid_counts_data": rapid_counts_data,
        "p115_state": p115_state,
        "play_stats": play_stats,
        "timeline": timeline,
        "poster_wall": poster_wall,
        "today_success": _today_success_count(db),
    }


async def _dashboard_tesee_stats(request: Request) -> dict[str, Any]:
    stats: dict[str, Any] = {
        "subs_total": 0, "subs_enabled": 0, "subs_following": 0, "subs_done": 0,
        "unlocks_today": 0, "unlocks_total": 0, "transfers_today": 0,
        "transfers_pending": 0, "transfers_total": 0, "checkins_today": 0,
        "points": None, "points_display": "—",
    }
    try:
        tesee_web = _load_tesee_web()
        if tesee_web is not None:
            stats = await tesee_web.tesee_dashboard_stats(request)
    except Exception:
        logger.exception("追更仪表盘统计失败（不影响页面）")
    return stats


async def _dashboard_system_status(request: Request) -> dict[str, Any]:
    try:
        from .system_status import system_status_from_request

        return await system_status_from_request(request)
    except Exception:
        logger.exception("系统情况聚合失败（不影响页面）")
        return {}


@router.get("/")
async def dashboard(request: Request):
    await _await_warm(request)
    db = _db(request)
    settings = _settings(request)
    # 三路数据并行：本地同步组装（线程池）/ 追更统计 / 系统状态，
    # 不再串行等待（追更积分查询与 docker 状态都可能耗时数秒）
    sync_task = asyncio.create_task(asyncio.to_thread(_dashboard_sync_data, db, settings))
    tesee_task = asyncio.create_task(_dashboard_tesee_stats(request))
    system_task = asyncio.create_task(_dashboard_system_status(request))
    sync_data = await sync_task
    tasks = sync_data["tasks"]
    sync_tasks = sync_data["sync_tasks"]
    recent = sync_data["recent"]
    rapid_counts_data = sync_data["rapid_counts_data"]
    p115_state = sync_data["p115_state"]
    play_stats = sync_data["play_stats"]
    timeline = sync_data["timeline"]
    tesee_stats = await tesee_task
    warm_event = getattr(request.app.state, "warm_done_event", None)
    system_pending = not getattr(
        request.app.state, "_warm_system_done", True)
    if (warm_event is not None and not warm_event.is_set()) \
            or system_pending:
        # 预热未完成窗口：系统状态冷建（docker stats 数秒）不拖住
        # 首屏，竞速超时先渲染占位，30 秒轮询补齐真实值。
        try:
            system_status = await asyncio.wait_for(
                asyncio.shield(system_task), timeout=WARM_SYSTEM_RACE_SEC)
        except TimeoutError:
            system_status = {}
    else:
        system_status = await system_task
    return _render(
        request, "dashboard.html",
        tasks_total=len(tasks),
        tasks_enabled=sum(1 for t in tasks if t["enabled"]),
        sync_total=len(sync_tasks),
        sync_enabled=sum(1 for t in sync_tasks if t["enabled"]),
        sync_running=sum(1 for t in sync_tasks if t.get("running")),
        sync_ready=SYNC_READY,
        rapid_total=rapid_counts_data["total"],
        rapid_today=rapid_counts_data["today"],
        rapid_need_upload=rapid_counts_data["need_upload"],
        rapid_ready=RAPID_READY,
        p115_status_label=p115_state["label"],
        p115_badge=p115_state["badge"],
        p115_userid=p115_state["userid"],
        p115_login_at=p115_state["login_at"],
        today_success=sync_data["today_success"],
        recent=recent,
        watcher_enabled=bool(getattr(request.app.state, "watcher_enabled", False)),
        poll_interval=_poll_interval(settings),
        last_poll=getattr(request.app.state, "last_poll", {"ts": "", "summary": "尚未运行", "ok": True}),
        last_scan=getattr(request.app.state, "last_scan", None),
        tmdb_configured=bool(sget_secret(settings, "tmdb_api_key")),
        core_ready=CORE_READY,
        tesee_stats=tesee_stats,
        play_stats=play_stats,
        timeline=timeline,
        poster_wall=sync_data.get("poster_wall") or [],
        system_status=system_status,
    )


# --- 任务 ---

def _task_form_defaults() -> dict[str, Any]:
    return {
        "name": "", "watch_dir": "", "target_root": "", "strm_root": "",
        "category_rules": _rules_to_json(_safe_default_rules()),
        "enabled": False, "use_ai": True, "dry_run": True, "delete_empty_dir": False,
        "interval_minutes": 5,
    }


def _task_form_from_task(task: dict[str, Any]) -> dict[str, Any]:
    interval = task.get("interval_minutes")
    return {
        "name": task.get("name", ""), "watch_dir": task.get("watch_dir", ""),
        "target_root": task.get("target_root", ""), "strm_root": task.get("strm_root", ""),
        "category_rules": task.get("category_rules") or _rules_to_json(_safe_default_rules()),
        "enabled": bool(task.get("enabled")), "use_ai": bool(task.get("use_ai")),
        "dry_run": bool(task.get("dry_run")), "delete_empty_dir": bool(task.get("delete_empty_dir")),
        "interval_minutes": 5 if interval is None else int(interval),
    }


def _parse_task_form(name: str, watch_dir: str, target_root: str, strm_root: str,
                     category_rules: str, enabled: Any, use_ai: Any, dry_run: Any,
                     delete_empty_dir: Any, flags_present: Any,
                     existing: dict[str, Any] | None,
                     interval_minutes: Any = None) -> tuple[dict[str, Any] | None, str]:
    name = (name or "").strip()
    watch_dir = (watch_dir or "").strip()
    target_root = (target_root or "").strip()
    strm_root = (strm_root or "").strip()
    if not name:
        return None, "任务名称不能为空"
    if not watch_dir:
        return None, "监控目录不能为空"
    if not target_root:
        return None, "目标根目录不能为空"
    rules_text = (category_rules or "").strip()
    if not rules_text:
        rules_text = _rules_to_json(_safe_default_rules())
    else:
        try:
            json.loads(rules_text)
        except Exception:
            return None, "分类规则不是合法 JSON，请修正后重试"
    if flags_present:
        enabled_v = 1 if _truthy(enabled) else 0
        use_ai_v = 1 if _truthy(use_ai) else 0
        dry_run_v = 1 if _truthy(dry_run) else 0
        delete_v = 1 if _truthy(delete_empty_dir) else 0
    elif existing is not None:
        enabled_v = int(existing.get("enabled", 0))
        use_ai_v = int(existing.get("use_ai", 1))
        dry_run_v = int(existing.get("dry_run", 1))
        delete_v = int(existing.get("delete_empty_dir", 0))
    else:
        enabled_v, use_ai_v, dry_run_v, delete_v = 0, 1, 1, 0
    if interval_minutes is None or str(interval_minutes).strip() == "":
        interval_v = int(existing.get("interval_minutes") or 5) \
            if existing is not None else 5
    else:
        interval_v = _to_int(str(interval_minutes).strip(), None)
        if interval_v is None or not (0 <= interval_v <= 1440):
            return None, "轮询间隔须为 0–1440 的整数分钟（0=关闭轮询）"
    return {
        "name": name, "watch_dir": watch_dir, "target_root": target_root,
        "strm_root": strm_root, "category_rules": rules_text,
        "enabled": enabled_v, "use_ai": use_ai_v, "dry_run": dry_run_v,
        "delete_empty_dir": delete_v, "interval_minutes": interval_v,
    }, ""


@router.get("/tasks")
async def tasks_page(request: Request):
    return _render(request, "tasks.html", tasks=_list_tasks(_db(request)))


@router.get("/tasks/new")
async def tasks_new_page(request: Request):
    return _render(request, "task_form.html", form=_task_form_defaults(),
                   is_new=True, action="/tasks", page_title="新建任务")


@router.post("/tasks")
async def tasks_create(request: Request, name: str = Form(""), watch_dir: str = Form(""),
                       target_root: str = Form(""), strm_root: str = Form(""),
                       category_rules: str = Form(""), enabled: str | None = Form(None),
                       use_ai: str | None = Form(None), dry_run: str | None = Form(None),
                       delete_empty_dir: str | None = Form(None),
                       flags_present: str | None = Form(None),
                       interval_minutes: str | None = Form(None)):
    data, err = _parse_task_form(name, watch_dir, target_root, strm_root, category_rules,
                                 enabled, use_ai, dry_run, delete_empty_dir, flags_present, None,
                                 interval_minutes=interval_minutes)
    if data is None:
        return _redirect("/tasks/new", err=err)
    try:
        _create_task(_db(request), data)
    except Exception:
        logger.exception("create_task 失败")
        return _redirect("/tasks/new", err="任务创建失败，请查看日志")
    return _redirect("/tasks", msg=f"任务「{data['name']}」已创建（默认停用、演练模式，确认无误后在编辑页启用）")


@router.get("/tasks/{task_id:int}/edit")
async def tasks_edit_page(request: Request, task_id: int):
    _, task = _get_task_pair(_db(request), task_id)
    if task is None:
        return _redirect("/tasks", err="任务不存在")
    return _render(request, "task_form.html", form=_task_form_from_task(task),
                   is_new=False, action=f"/tasks/{task_id}", page_title=f"编辑任务 · {task['name']}")


@router.post("/tasks/{task_id:int}")
async def tasks_update(request: Request, task_id: int, name: str = Form(""),
                       watch_dir: str = Form(""), target_root: str = Form(""),
                       strm_root: str = Form(""), category_rules: str = Form(""),
                       enabled: str | None = Form(None), use_ai: str | None = Form(None),
                       dry_run: str | None = Form(None),
                       delete_empty_dir: str | None = Form(None),
                       flags_present: str | None = Form(None),
                       interval_minutes: str | None = Form(None)):
    db = _db(request)
    _, existing = _get_task_pair(db, task_id)
    if existing is None:
        return _redirect("/tasks", err="任务不存在")
    data, err = _parse_task_form(name, watch_dir, target_root, strm_root, category_rules,
                                 enabled, use_ai, dry_run, delete_empty_dir, flags_present, existing,
                                 interval_minutes=interval_minutes)
    if data is None:
        return _redirect(f"/tasks/{task_id}/edit", err=err)
    try:
        _update_task(db, task_id, data)
    except Exception:
        logger.exception("update_task 失败")
        return _redirect(f"/tasks/{task_id}/edit", err="任务更新失败，请查看日志")
    return _redirect("/tasks", msg=f"任务「{data['name']}」已更新")


@router.post("/tasks/{task_id:int}/delete")
async def tasks_delete(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_task_pair(db, task_id)
    try:
        _delete_task(db, task_id)
    except Exception:
        logger.exception("delete_task 失败")
        return _redirect("/tasks", err="任务删除失败，请查看日志")
    return _redirect("/tasks", msg=f"任务「{task['name'] if task else task_id}」已删除")


async def _trigger_archive_task(
    request: Request, task_id: int, raw: Any, task: dict[str, Any]
) -> list[dict[str, Any]]:
    """手动触发归档任务并等待结果（经协调器，与轮询互斥）。"""
    coordinator = getattr(request.app.state, "archive_trigger", None)
    if coordinator is None:
        return await _process_task(
            raw if raw is not None else task, _db(request),
            _settings(request))
    outcome = await coordinator.trigger(task_id, source="manual", wait=True)
    return list(outcome.get("results") or [])


@router.post("/tasks/{task_id:int}/scan")
async def tasks_scan(request: Request, task_id: int):
    db = _db(request)
    raw, task = _get_task_pair(db, task_id)
    if task is None:
        return _redirect("/tasks", err="任务不存在")
    try:
        results = await _trigger_archive_task(request, task_id, raw, task)
    except Exception as exc:
        logger.exception("process_task 失败")
        return _redirect("/tasks", err=f"扫描失败：{str(exc)[:200]}")
    if results:
        summary = _summarize_results(results)
    else:
        summary = "扫描完成：未发现可处理文件（新文件需再次扫描确认稳定后才会处理）"
    request.app.state.last_scan = {"ts": _now_str(), "task": task["name"], "summary": summary}
    return _redirect("/tasks", msg=f"「{task['name']}」{summary}")


# --- STRM 同步任务 ---

def _sync_form_defaults() -> dict[str, Any]:
    return {
        "name": "", "media_dir": "", "strm_dir": "",
        "strm_exts": VIDEO_EXT_TEMPLATE, "metadata_exts": METADATA_EXT_TEMPLATE,
        "exclude_words": "", "enabled": False, "dry_run": True,
        "remove_orphans": True, "copy_metadata": True, "interval_minutes": 0,
    }


def _sync_form_from_task(task: dict[str, Any]) -> dict[str, Any]:
    return {
        "name": task.get("name", ""), "media_dir": task.get("media_dir", ""),
        "strm_dir": task.get("strm_dir", ""),
        "strm_exts": task.get("strm_exts") or VIDEO_EXT_TEMPLATE,
        "metadata_exts": task.get("metadata_exts") or METADATA_EXT_TEMPLATE,
        "exclude_words": task.get("exclude_words", ""),
        "enabled": bool(task.get("enabled")), "dry_run": bool(task.get("dry_run")),
        "remove_orphans": bool(task.get("remove_orphans")),
        "copy_metadata": bool(task.get("copy_metadata")),
        "interval_minutes": int(task.get("interval_minutes") or 0),
    }


def _parse_sync_form(name: str, media_dir: str, strm_dir: str, strm_exts: str,
                     metadata_exts: str, exclude_words: str, interval_minutes: str,
                     enabled: Any, dry_run: Any, remove_orphans: Any,
                     copy_metadata: Any, flags_present: Any,
                     existing: dict[str, Any] | None) -> tuple[dict[str, Any] | None, str]:
    name = (name or "").strip()
    media_dir = (media_dir or "").strip()
    strm_dir = (strm_dir or "").strip()
    if not name:
        return None, "任务名称不能为空"
    if not media_dir:
        return None, "媒体目录不能为空"
    if not strm_dir:
        return None, "STRM 目录不能为空"
    strm_exts = (strm_exts or "").strip()
    if sync_parse_exts is not None:
        if not sync_parse_exts(strm_exts):
            return None, "STRM 扩展名不能为空（分号分隔，如 mkv;mp4）"
    elif not strm_exts:
        return None, "STRM 扩展名不能为空（分号分隔，如 mkv;mp4）"
    interval_v = _to_int(interval_minutes, 0)
    if interval_v is None or interval_v < 0 or interval_v > 10080:
        return None, "定时间隔须为 0–10080 分钟之间的整数（0=不定时）"
    if flags_present:
        enabled_v = 1 if _truthy(enabled) else 0
        dry_run_v = 1 if _truthy(dry_run) else 0
        orphans_v = 1 if _truthy(remove_orphans) else 0
        metadata_v = 1 if _truthy(copy_metadata) else 0
    elif existing is not None:
        enabled_v = int(existing.get("enabled", 0))
        dry_run_v = int(existing.get("dry_run", 1))
        orphans_v = int(existing.get("remove_orphans", 1))
        metadata_v = int(existing.get("copy_metadata", 1))
    else:
        enabled_v, dry_run_v, orphans_v, metadata_v = 0, 1, 1, 1
    return {
        "name": name, "media_dir": media_dir, "strm_dir": strm_dir,
        "strm_exts": strm_exts, "metadata_exts": (metadata_exts or "").strip(),
        "exclude_words": (exclude_words or "").strip(),
        "enabled": enabled_v, "dry_run": dry_run_v, "remove_orphans": orphans_v,
        "copy_metadata": metadata_v, "interval_minutes": interval_v,
    }, ""


@router.get("/sync")
async def sync_tasks_page(request: Request):
    db = _db(request)
    tasks = _enrich_sync_tasks(db, _list_sync_tasks(db))
    return _render(request, "sync_tasks.html", tasks=tasks, sync_ready=SYNC_READY)


@router.get("/sync/new")
async def sync_tasks_new_page(request: Request):
    return _render(request, "sync_task_form.html", form=_sync_form_defaults(),
                   is_new=True, action="/sync", page_title="新建同步任务",
                   video_template=VIDEO_EXT_TEMPLATE, audio_template=AUDIO_EXT_TEMPLATE,
                   metadata_template=METADATA_EXT_TEMPLATE)


@router.post("/sync")
async def sync_tasks_create(request: Request, name: str = Form(""),
                            media_dir: str = Form(""), strm_dir: str = Form(""),
                            strm_exts: str = Form(""), metadata_exts: str = Form(""),
                            exclude_words: str = Form(""),
                            interval_minutes: str = Form("0"),
                            enabled: str | None = Form(None),
                            dry_run: str | None = Form(None),
                            remove_orphans: str | None = Form(None),
                            copy_metadata: str | None = Form(None),
                            flags_present: str | None = Form(None)):
    data, err = _parse_sync_form(name, media_dir, strm_dir, strm_exts, metadata_exts,
                                 exclude_words, interval_minutes, enabled, dry_run,
                                 remove_orphans, copy_metadata, flags_present, None)
    if data is None:
        return _redirect("/sync/new", err=err)
    try:
        _create_sync_task(_db(request), data)
    except Exception:
        logger.exception("create_sync_task 失败")
        return _redirect("/sync/new", err="同步任务创建失败，请查看日志")
    return _redirect("/sync", msg=f"同步任务「{data['name']}」已创建（默认停用、演练模式，确认无误后在编辑页启用）")


@router.get("/sync/{task_id:int}/edit")
async def sync_tasks_edit_page(request: Request, task_id: int):
    _, task = _get_sync_task_pair(_db(request), task_id)
    if task is None:
        return _redirect("/sync", err="同步任务不存在")
    return _render(request, "sync_task_form.html", form=_sync_form_from_task(task),
                   is_new=False, action=f"/sync/{task_id}",
                   page_title=f"编辑同步任务 · {task['name']}",
                   video_template=VIDEO_EXT_TEMPLATE, audio_template=AUDIO_EXT_TEMPLATE,
                   metadata_template=METADATA_EXT_TEMPLATE)


@router.post("/sync/{task_id:int}")
async def sync_tasks_update(request: Request, task_id: int, name: str = Form(""),
                            media_dir: str = Form(""), strm_dir: str = Form(""),
                            strm_exts: str = Form(""), metadata_exts: str = Form(""),
                            exclude_words: str = Form(""),
                            interval_minutes: str = Form("0"),
                            enabled: str | None = Form(None),
                            dry_run: str | None = Form(None),
                            remove_orphans: str | None = Form(None),
                            copy_metadata: str | None = Form(None),
                            flags_present: str | None = Form(None)):
    db = _db(request)
    _, existing = _get_sync_task_pair(db, task_id)
    if existing is None:
        return _redirect("/sync", err="同步任务不存在")
    data, err = _parse_sync_form(name, media_dir, strm_dir, strm_exts, metadata_exts,
                                 exclude_words, interval_minutes, enabled, dry_run,
                                 remove_orphans, copy_metadata, flags_present, existing)
    if data is None:
        return _redirect(f"/sync/{task_id}/edit", err=err)
    try:
        _update_sync_task(db, task_id, data)
    except Exception:
        logger.exception("update_sync_task 失败")
        return _redirect(f"/sync/{task_id}/edit", err="同步任务更新失败，请查看日志")
    return _redirect("/sync", msg=f"同步任务「{data['name']}」已更新")


@router.post("/sync/{task_id:int}/delete")
async def sync_tasks_delete(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_sync_task_pair(db, task_id)
    try:
        _delete_sync_task(db, task_id)
    except Exception:
        logger.exception("delete_sync_task 失败")
        return _redirect("/sync", err="同步任务删除失败，请查看日志")
    return _redirect("/sync", msg=f"同步任务「{task['name'] if task else task_id}」已删除")


@router.post("/sync/{task_id:int}/run")
async def sync_tasks_run(request: Request, task_id: int):
    db = _db(request)
    raw, task = _get_sync_task_pair(db, task_id)
    if task is None:
        return _redirect("/sync", err="同步任务不存在")
    if not SYNC_READY or start_sync is None:
        return _redirect("/sync", err="同步模块未就绪，无法运行同步")
    try:
        result = start_sync(raw if isinstance(raw, dict) else task, db)
    except Exception as exc:
        logger.exception("start_sync 失败")
        return _redirect("/sync", err=f"同步启动失败：{str(exc)[:200]}")
    if result.get("already_running"):
        return _redirect("/sync", msg=f"「{task['name']}」正在同步中，请稍后在运行记录查看结果")
    mode = "演练" if result.get("dry_run") else "实跑"
    return _redirect("/sync", msg=f"「{task['name']}」同步已启动（{mode}），稍后在运行记录查看结果")


@router.get("/sync/{task_id:int}/runs")
async def sync_runs_page(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_sync_task_pair(db, task_id)
    if task is None:
        return _redirect("/sync", err="同步任务不存在")
    runs = [_enrich_sync_run(r) for r in _list_sync_runs(db, task_id, limit=50)]
    return _render(request, "sync_runs.html", task=task, runs=runs)


@router.get("/sync/{task_id:int}/runs/{run_id:int}")
async def sync_run_detail_page(request: Request, task_id: int, run_id: int):
    db = _db(request)
    _, task = _get_sync_task_pair(db, task_id)
    if task is None:
        return _redirect("/sync", err="同步任务不存在")
    run_raw = _get_sync_run(db, run_id)
    if run_raw is None or _to_int(run_raw.get("task_id")) != task_id:
        return _redirect(f"/sync/{task_id}/runs", err="运行记录不存在")
    run = _enrich_sync_run(run_raw)
    stats = run["stats"]
    return _render(
        request, "sync_run.html", task=task, run=run, stats=stats,
        error_items=stats["error_items"][:50], errors_total=stats["errors"],
    )


# --- 115 账号 ---

@router.get("/p115")
async def p115_page(request: Request):
    settings = _settings(request)
    # 115 同步客户端走线程池，避免阻塞事件循环
    state = await asyncio.to_thread(
        _p115_login_state, settings, bool(_p115_cookie(settings)))
    return _render(request, "p115.html", state=state, p115_ready=P115_READY)


@router.post("/p115/qr/start")
async def p115_qr_start(request: Request):
    try:
        tok = _row(await asyncio.to_thread(p115_qr_token)) or {}
    except Exception as exc:
        logger.exception("qr_token 失败")
        if _qr_is_transient(exc):
            return JSONResponse(
                {"error": "115 网络连接不稳定，请稍后重试", "transient": True},
                status_code=503,
            )
        return JSONResponse(
            {"error": _qr_friendly_error(exc, "获取扫码链接失败，请稍后重试")},
            status_code=502,
        )
    qrcode_url = str(_alias(tok, "qrcode", "qrcode_url", "url", default=""))
    if not qrcode_url or tok.get("uid") in (None, ""):
        return JSONResponse({"error": "115 未返回扫码信息，请稍后重试"}, status_code=502)
    token = secrets.token_urlsafe(24)
    with _qr_lock:
        now = time.time()
        for key in [k for k, v in _qr_sessions.items() if v["expires"] <= now]:
            _qr_sessions.pop(key, None)
        _qr_sessions[token] = {
            "uid": tok.get("uid"), "sign": tok.get("sign"), "time": tok.get("time"),
            "expires": now + _QR_TTL_SEC, "failures": 0, "last_status": "waiting",
        }
    return JSONResponse({"token": token, "qrcode_url": qrcode_url, "svg": _qr_svg(qrcode_url)})


@router.get("/p115/qr/status")
async def p115_qr_status_page(request: Request):
    token = request.query_params.get("token", "")
    with _qr_lock:
        session = _qr_sessions.get(token)
        if session is not None and session["expires"] <= time.time():
            _qr_sessions.pop(token, None)
            session = None
    if session is None:
        return JSONResponse({"status": "expired", "msg": "二维码已过期，请重新扫码"})
    try:
        res = _row(await asyncio.to_thread(
            p115_qr_status, session["uid"], session["time"], session["sign"])) or {}
    except Exception as exc:
        logger.exception("qr_status 失败")
        if _qr_is_transient(exc):
            return _qr_transient_response(token, stage="status")
        with _qr_lock:
            _qr_sessions.pop(token, None)
        return JSONResponse({
            "status": "error",
            "msg": _qr_friendly_error(exc, "检测登录状态失败，请刷新二维码后重试"),
            "transient": False,
            "terminal": True,
        })
    with _qr_lock:
        current = _qr_sessions.get(token)
        if current is not None:
            current["failures"] = 0
    status = _to_int(res.get("status"), 0) or 0
    msg = str(res.get("msg") or "")
    if status == 2:
        try:
            cookie = str(await asyncio.to_thread(p115_qr_login, session["uid"]) or "")
        except Exception as exc:
            logger.exception("qr_login 失败")
            if _qr_is_transient(exc):
                return _qr_transient_response(token, stage="login")
            with _qr_lock:
                _qr_sessions.pop(token, None)
            return JSONResponse({
                "status": "error",
                "msg": _qr_friendly_error(exc, "换取登录态失败，请重新扫码"),
                "transient": False,
                "terminal": True,
            })
        if not cookie:
            with _qr_lock:
                _qr_sessions.pop(token, None)
            return JSONResponse({
                "status": "error",
                "msg": "115 未返回登录态，请重新扫码",
                "transient": False,
                "terminal": True,
            })
        settings = _settings(request)
        sset_secret(settings, "p115_cookie", cookie)
        sset(settings, "p115_login_at", _now_str())
        sset(settings, "p115_check_ok", "1")
        try:
            check = _row(await asyncio.to_thread(
                lambda: _p115_client(settings).check_login())) or {}
            userid = str(_alias(check, "userid", "user_id", "uid", default=""))
            if userid:
                sset(settings, "p115_userid", userid)
        except Exception:
            logger.exception("扫码后 check_login 失败（cookie 已保存）")
        with _qr_lock:
            _qr_sessions.pop(token, None)
        return JSONResponse({"status": "done", "msg": "登录成功"})
    if status < 0:
        with _qr_lock:
            _qr_sessions.pop(token, None)
        return JSONResponse({"status": "expired", "msg": msg or "二维码已失效，请重新扫码"})
    if status == 1:
        with _qr_lock:
            current = _qr_sessions.get(token)
            if current is not None:
                current["last_status"] = "scanned"
        return JSONResponse({"status": "scanned", "msg": msg or "已扫码，请在 115 客户端确认"})
    with _qr_lock:
        current = _qr_sessions.get(token)
        if current is not None:
            current["last_status"] = "waiting"
    return JSONResponse({"status": "waiting", "msg": msg or "等待扫码"})


@router.post("/p115/logout")
async def p115_logout(request: Request):
    settings = _settings(request)
    delete_fn = getattr(settings, "delete", None)
    if callable(delete_fn):
        try:
            delete_fn("p115_cookie")
        except Exception:
            sset_secret(settings, "p115_cookie", "")
    else:
        sset_secret(settings, "p115_cookie", "")
    sset(settings, "p115_userid", "")
    sset(settings, "p115_login_at", "")
    sset(settings, "p115_check_ok", "")
    return _redirect("/p115", msg="已退出 115 登录")


@router.get("/p115/dirs")
async def p115_dirs(request: Request):
    settings = _settings(request)
    if not _p115_cookie(settings):
        return JSONResponse({"error": "115 未登录，请先到账号页扫码登录"}, status_code=400)
    cid = request.query_params.get("cid", "0") or "0"

    def _list_dir_sync() -> Any:
        client = _p115_client(settings)
        try:
            return client.list_dir(cid, 0, 1000)
        except TypeError:
            return client.list_dir(cid)

    try:
        data = await asyncio.to_thread(_list_dir_sync)
    except Exception as exc:
        logger.exception("list_dir 失败 cid=%s", cid)
        return JSONResponse({"error": f"读取 115 目录失败：{str(exc)[:200]}"}, status_code=502)
    d = _row(data) or {}
    items = d.get("items") if isinstance(d.get("items"), list) else (
        data if isinstance(data, list) else [])
    dirs: list[dict[str, str]] = []
    for item in items:
        row = _row(item) or {}
        if _truthy(row.get("is_dir")):
            dirs.append({
                "fid": str(_alias(row, "fid", "cid", "id", default="")),
                "name": str(row.get("name") or ""),
            })
    return JSONResponse({"cid": str(cid), "dirs": dirs})


# --- 115 秒传任务 ---

def _rapid_form_defaults() -> dict[str, Any]:
    return {
        "id": "", "name": "", "source_dir": "", "target_cid": "0", "target_path": "/",
        "enabled": False, "dry_run": True, "delete_source": False,
        "upload_fallback": False, "interval_minutes": 0,
    }


def _rapid_form_from_task(task: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": task.get("id", ""), "name": task.get("name", ""),
        "source_dir": task.get("source_dir", ""),
        "target_cid": task.get("target_cid", "0"), "target_path": task.get("target_path", "/"),
        "enabled": bool(task.get("enabled")), "dry_run": bool(task.get("dry_run")),
        "delete_source": bool(task.get("delete_source")),
        "upload_fallback": bool(task.get("upload_fallback")),
        "interval_minutes": int(task.get("interval_minutes") or 0),
    }


def _parse_rapid_form(name: str, source_dir: str, target_cid: str, target_path: str,
                      interval_minutes: str, enabled: Any, dry_run: Any,
                      delete_source: Any, upload_fallback: Any, flags_present: Any,
                      existing: dict[str, Any] | None) -> tuple[dict[str, Any] | None, str]:
    name = (name or "").strip()
    source_dir = (source_dir or "").strip()
    if not name:
        return None, "任务名称不能为空"
    if not source_dir:
        return None, "源目录不能为空"
    target_cid = (target_cid or "0").strip() or "0"
    target_path = (target_path or "/").strip() or "/"
    interval_v = _to_int(interval_minutes, 0)
    if interval_v is None or interval_v < 0 or interval_v > 10080:
        return None, "定时间隔须为 0–10080 分钟之间的整数（0=不定时）"
    if flags_present:
        enabled_v = 1 if _truthy(enabled) else 0
        dry_run_v = 1 if _truthy(dry_run) else 0
        delete_v = 1 if _truthy(delete_source) else 0
        upload_v = 1 if _truthy(upload_fallback) else 0
    elif existing is not None:
        enabled_v = int(existing.get("enabled", 0))
        dry_run_v = int(existing.get("dry_run", 1))
        delete_v = int(existing.get("delete_source", 0))
        upload_v = int(existing.get("upload_fallback", 0))
    else:
        enabled_v, dry_run_v, delete_v, upload_v = 0, 1, 0, 0
    return {
        "name": name, "source_dir": source_dir, "target_cid": target_cid,
        "target_path": target_path, "enabled": enabled_v, "dry_run": dry_run_v,
        "delete_source": delete_v, "upload_fallback": upload_v,
        "interval_minutes": interval_v,
    }, ""


@router.get("/rapid")
async def rapid_tasks_page(request: Request):
    db = _db(request)
    tasks = _enrich_rapid_tasks(db, _list_rapid_tasks(db))
    return _render(request, "rapid.html", tasks=tasks, rapid_ready=RAPID_READY,
                   p115_state=_p115_dashboard_state(_settings(request)))


@router.get("/rapid/new")
async def rapid_tasks_new_page(request: Request):
    return _render(request, "rapid_edit.html", form=_rapid_form_defaults(),
                   is_new=True, page_title="新建秒传任务")


@router.get("/rapid/{task_id:int}/edit")
async def rapid_tasks_edit_page(request: Request, task_id: int):
    _, task = _get_rapid_task_pair(_db(request), task_id)
    if task is None:
        return _redirect("/rapid", err="秒传任务不存在")
    return _render(request, "rapid_edit.html", form=_rapid_form_from_task(task),
                   is_new=False, page_title=f"编辑秒传任务 · {task['name']}")


@router.post("/rapid/save")
async def rapid_tasks_save(request: Request, id: str = Form(""), name: str = Form(""),
                           source_dir: str = Form(""), target_cid: str = Form("0"),
                           target_path: str = Form("/"),
                           interval_minutes: str = Form("0"),
                           enabled: str | None = Form(None),
                           dry_run: str | None = Form(None),
                           delete_source: str | None = Form(None),
                           upload_fallback: str | None = Form(None),
                           flags_present: str | None = Form(None)):
    db = _db(request)
    task_id = _to_int(id)
    existing = None
    if task_id:
        _, existing = _get_rapid_task_pair(db, task_id)
        if existing is None:
            return _redirect("/rapid", err="秒传任务不存在")
    data, err = _parse_rapid_form(name, source_dir, target_cid, target_path,
                                  interval_minutes, enabled, dry_run, delete_source,
                                  upload_fallback, flags_present, existing)
    if data is None:
        back = f"/rapid/{task_id}/edit" if task_id else "/rapid/new"
        return _redirect(back, err=err)
    try:
        if task_id:
            _update_rapid_task(db, task_id, data)
            return _redirect("/rapid", msg=f"秒传任务「{data['name']}」已更新")
        _create_rapid_task(db, data)
    except Exception:
        logger.exception("秒传任务保存失败")
        back = f"/rapid/{task_id}/edit" if task_id else "/rapid/new"
        return _redirect(back, err="秒传任务保存失败，请查看日志")
    return _redirect("/rapid", msg=f"秒传任务「{data['name']}」已创建（默认停用、预演模式，确认无误后在编辑页启用）")


@router.post("/rapid/{task_id:int}/run")
async def rapid_tasks_run(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_rapid_task_pair(db, task_id)
    if task is None:
        return _redirect("/rapid", err="秒传任务不存在")
    if not RAPID_READY:
        return _redirect("/rapid", err="秒传模块未就绪，无法运行")
    if not _start_rapid_run(db, _settings(request), task_id):
        return _redirect("/rapid", msg=f"「{task['name']}」正在运行中，请稍后在历史页查看结果")
    mode = "预演" if task.get("dry_run") else "实跑"
    return _redirect("/rapid", msg=f"「{task['name']}」秒传已启动（{mode}），稍后在历史页查看结果")


@router.post("/rapid/{task_id:int}/delete")
async def rapid_tasks_delete(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_rapid_task_pair(db, task_id)
    try:
        _delete_rapid_task(db, task_id)
    except Exception:
        logger.exception("delete_rapid_task 失败")
        return _redirect("/rapid", err="秒传任务删除失败，请查看日志")
    return _redirect("/rapid", msg=f"秒传任务「{task['name'] if task else task_id}」已删除")


@router.get("/rapid/{task_id:int}/history")
async def rapid_history_page(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_rapid_task_pair(db, task_id)
    if task is None:
        return _redirect("/rapid", err="秒传任务不存在")
    runs = [_enrich_rapid_run(r) for r in _list_rapid_runs(db, task_id, limit=20)]
    history = [_enrich_rapid_history(h)
               for h in _list_rapid_history(db, task_id=task_id, limit=200, offset=0)]
    return _render(request, "rapid_history.html", task=task, runs=runs, history=history)


# --- 秒传码 ---

@router.get("/rapid/codes")
async def rapid_codes_page(request: Request):
    db = _db(request)
    return _render(
        request, "codes.html", tasks=_list_rapid_tasks(db), rapid_ready=RAPID_READY,
        p115_state=_p115_dashboard_state(_settings(request)),
        last_import=getattr(request.app.state, "rapid_import_result", None),
        export_text="", export_task_id=request.query_params.get("task_id", ""),
    )


@router.get("/rapid/codes/export")
async def rapid_codes_export(request: Request):
    db = _db(request)
    task_id = _to_int(request.query_params.get("task_id"))
    if not RAPID_READY:
        return _redirect("/rapid/codes", err="秒传模块未就绪，无法导出")
    try:
        text = _call(rapid_export_codes,
                     [((db,), {"task_id": task_id, "limit": 500}),
                      ((db, task_id), {"limit": 500}),
                      ((db, task_id, 500), {})])
    except Exception as exc:
        logger.exception("export_codes 失败")
        return _redirect("/rapid/codes", err=f"导出失败：{str(exc)[:200]}")
    text = "" if text is None else str(text)
    if request.query_params.get("view") == "1":
        return _render(
            request, "codes.html", tasks=_list_rapid_tasks(db), rapid_ready=RAPID_READY,
            p115_state=_p115_dashboard_state(_settings(request)),
            last_import=getattr(request.app.state, "rapid_import_result", None),
            export_text=text, export_task_id=str(task_id or ""),
        )
    filename = f"rapid-codes-{task_id or 'all'}.txt"
    return PlainTextResponse(
        text, media_type="text/plain; charset=utf-8",
        headers={"Content-Disposition": f'attachment; filename="{filename}"'},
    )


@router.post("/rapid/codes/import")
async def rapid_codes_import(request: Request, codes_text: str = Form(""),
                             target_cid: str = Form("0"), target_path: str = Form("/")):
    if not (codes_text or "").strip():
        return _redirect("/rapid/codes", err="请先粘贴秒传码")
    if not RAPID_READY:
        return _redirect("/rapid/codes", err="秒传模块未就绪，无法导入")
    if not _p115_cookie(_settings(request)):
        return _redirect("/rapid/codes", err="115 未登录，请先到账号页扫码登录")
    _start_codes_import(request.app, codes_text.strip(),
                        (target_cid or "0").strip() or "0",
                        (target_path or "/").strip() or "/")
    return _redirect("/rapid/codes", msg="秒传码导入已启动，稍后刷新本页查看结果")


# --- 115 清理任务 ---

def _clean_form_defaults() -> dict[str, Any]:
    return {
        "id": "", "name": "", "root_cid": "0", "root_path": "/",
        "clean_recycle": True, "clear_dirs": False, "enabled": False,
        "daily_time": "03:00", "max_items": 0,
    }


def _clean_form_from_task(task: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": task.get("id", ""), "name": task.get("name", ""),
        "root_cid": task.get("root_cid", "0"), "root_path": task.get("root_path", "/"),
        "clean_recycle": bool(task.get("clean_recycle")),
        "clear_dirs": bool(task.get("clear_dirs")),
        "enabled": bool(task.get("enabled")),
        "daily_time": task.get("daily_time", ""),
        "max_items": int(task.get("max_items") or 0),
    }


def _parse_clean_form(name: str, root_cid: str, root_path: str, daily_time: str,
                      max_items: str, clean_recycle: Any, clear_dirs: Any,
                      enabled: Any, flags_present: Any,
                      existing: dict[str, Any] | None) -> tuple[dict[str, Any] | None, str]:
    name = (name or "").strip()
    if not name:
        return None, "任务名称不能为空"
    root_cid = (root_cid or "0").strip() or "0"
    root_path = (root_path or "/").strip() or "/"
    daily_time = (daily_time or "").strip()
    if daily_time and not re.fullmatch(r"([01]\d|2[0-3]):[0-5]\d", daily_time):
        return None, "每日时间须为 HH:MM 格式（如 03:00），留空表示不定时"
    max_v = _to_int(max_items, 0)
    if max_v is None or max_v < 0 or max_v > 100000:
        return None, "单次上限须为 0–100000 之间的整数（0=不限）"
    if flags_present:
        recycle_v = 1 if _truthy(clean_recycle) else 0
        clear_v = 1 if _truthy(clear_dirs) else 0
        enabled_v = 1 if _truthy(enabled) else 0
    elif existing is not None:
        recycle_v = int(existing.get("clean_recycle", 1))
        clear_v = int(existing.get("clear_dirs", 0))
        enabled_v = int(existing.get("enabled", 0))
    else:
        recycle_v, clear_v, enabled_v = 1, 0, 0
    return {
        "name": name, "root_cid": root_cid, "root_path": root_path,
        "clean_recycle": recycle_v, "clear_dirs": clear_v,
        "clean_empty_dirs": clear_v, "enabled": enabled_v,
        "daily_time": daily_time, "max_items": max_v, "max_delete": max_v,
    }, ""


@router.get("/clean")
async def clean_tasks_page(request: Request):
    db = _db(request)
    tasks = _enrich_clean_tasks(db, _list_clean_tasks(db))
    return _render(request, "clean.html", tasks=tasks, rapid_ready=RAPID_READY,
                   p115_state=_p115_dashboard_state(_settings(request)))


@router.get("/clean/new")
async def clean_tasks_new_page(request: Request):
    return _render(request, "clean_edit.html", form=_clean_form_defaults(),
                   is_new=True, page_title="新建清理任务")


@router.get("/clean/{task_id:int}/edit")
async def clean_tasks_edit_page(request: Request, task_id: int):
    _, task = _get_clean_task_pair(_db(request), task_id)
    if task is None:
        return _redirect("/clean", err="清理任务不存在")
    return _render(request, "clean_edit.html", form=_clean_form_from_task(task),
                   is_new=False, page_title=f"编辑清理任务 · {task['name']}")


@router.post("/clean/save")
async def clean_tasks_save(request: Request, id: str = Form(""), name: str = Form(""),
                           root_cid: str = Form("0"), root_path: str = Form("/"),
                           daily_time: str = Form(""), max_items: str = Form("0"),
                           clean_recycle: str | None = Form(None),
                           clear_dirs: str | None = Form(None),
                           enabled: str | None = Form(None),
                           flags_present: str | None = Form(None)):
    db = _db(request)
    task_id = _to_int(id)
    existing = None
    if task_id:
        _, existing = _get_clean_task_pair(db, task_id)
        if existing is None:
            return _redirect("/clean", err="清理任务不存在")
    data, err = _parse_clean_form(name, root_cid, root_path, daily_time, max_items,
                                  clean_recycle, clear_dirs, enabled, flags_present, existing)
    if data is None:
        back = f"/clean/{task_id}/edit" if task_id else "/clean/new"
        return _redirect(back, err=err)
    try:
        if task_id:
            _update_clean_task(db, task_id, data)
            return _redirect("/clean", msg=f"清理任务「{data['name']}」已更新")
        _create_clean_task(db, data)
    except Exception:
        logger.exception("清理任务保存失败")
        back = f"/clean/{task_id}/edit" if task_id else "/clean/new"
        return _redirect(back, err="清理任务保存失败，请查看日志")
    return _redirect("/clean", msg=f"清理任务「{data['name']}」已创建（默认停用，先预演确认范围再启用执行）")


@router.post("/clean/{task_id:int}/run")
async def clean_tasks_run(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_clean_task_pair(db, task_id)
    if task is None:
        return _redirect("/clean", err="清理任务不存在")
    dry_raw = request.query_params.get("dry")
    if dry_raw is None:
        form = await request.form()
        dry_raw = form.get("dry", "1")
    dry_run = _truthy(dry_raw)
    if not RAPID_READY:
        return _redirect("/clean", err="秒传模块未就绪，无法运行清理")
    if not dry_run and not task.get("enabled"):
        return _redirect("/clean", err=f"「{task['name']}」未启用，拒绝执行清理（预演不受限，请先启用任务再执行）")
    if not _start_clean_run(db, _settings(request), task_id, dry_run):
        return _redirect("/clean", msg=f"「{task['name']}」正在运行中，请稍后在历史页查看结果")
    mode = "预演" if dry_run else "执行"
    return _redirect("/clean", msg=f"「{task['name']}」清理{mode}已启动，稍后在历史页查看结果")


@router.post("/clean/{task_id:int}/delete")
async def clean_tasks_delete(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_clean_task_pair(db, task_id)
    try:
        _delete_clean_task(db, task_id)
    except Exception:
        logger.exception("delete_clean_task 失败")
        return _redirect("/clean", err="清理任务删除失败，请查看日志")
    return _redirect("/clean", msg=f"清理任务「{task['name'] if task else task_id}」已删除")


@router.get("/clean/{task_id:int}/history")
async def clean_history_page(request: Request, task_id: int):
    db = _db(request)
    _, task = _get_clean_task_pair(db, task_id)
    if task is None:
        return _redirect("/clean", err="清理任务不存在")
    runs = [_enrich_clean_run(r) for r in _list_clean_runs(db, task_id, limit=50)]
    return _render(request, "clean_history.html", task=task, runs=runs)


# --- 历史 ---

@router.get("/history")
async def history_page(request: Request, page: int = 1):
    db = _db(request)
    per_page = 50
    page = max(1, int(page or 1))
    # 分页查询走 DB 层 LIMIT/OFFSET + COUNT（旧 DB 对象无新方法时回退旧路径）
    count_fn = getattr(db, "count_history", None)
    total = count_fn() if callable(count_fn) else _history_total(db)
    if total is not None:
        total_pages = max(1, (int(total) + per_page - 1) // per_page)
        page = min(page, total_pages)
    offset = (page - 1) * per_page
    list_fn = getattr(db, "list_history", None)
    if callable(list_fn):
        try:
            raw_rows = list_fn(limit=per_page, offset=offset)
        except TypeError:
            raw_rows = _list_history(db, limit=per_page, offset=offset)
    else:
        raw_rows = _list_history(db, limit=per_page, offset=offset)
    rows = [_enrich_history(h) for h in raw_rows]
    if total is None:
        total_pages = page + 1 if len(rows) == per_page else page
    page_numbers = list(range(max(1, page - 2), min(total_pages, page + 2) + 1))
    return _render(request, "history.html", rows=rows, page=page,
                   total_pages=total_pages, total=total, per_page=per_page,
                   page_numbers=page_numbers,
                   has_prev=page > 1, has_next=page < total_pages)


def _execute_rc(db: Any, sql: str, params: tuple = ()) -> int | None:
    """执行写 SQL 并返回受影响行数；行数未知返回 -1，执行失败返回 None。"""
    fn = getattr(db, "execute", None)
    if not callable(fn):
        return None
    for attempt in ((sql, tuple(params)), (sql, list(params))):
        try:
            result = fn(*attempt)
            return int(result) if isinstance(result, int) else -1
        except TypeError:
            continue
        except Exception:
            return None
    return None


def _reset_file_state(db: Any, source_path: str, task_id: int | None) -> None:
    """把 file_states 中该文件的 processed 置 0，使其可被重新处理。

    核心表结构为 file_states(path PK, size, mtime, stable_count, processed)；
    无状态行时按当前文件信息补一行 stable_count=1，保证本次重试即成为候选。
    """
    attempts = [
        ("UPDATE file_states SET processed=0 WHERE path=?", (source_path,)),
        ("UPDATE file_states SET processed=0 WHERE source_path=? AND task_id=?",
         (source_path, task_id)),
        ("UPDATE file_states SET processed=0 WHERE source_path=?", (source_path,)),
    ]
    for sql, params in attempts:
        rc = _execute_rc(db, sql, params)
        if rc is not None and rc != 0:
            return
    p = Path(source_path)
    if p.is_file():
        try:
            stat = p.stat()
            _execute_rc(
                db,
                "INSERT INTO file_states (path, size, mtime, stable_count, processed) "
                "VALUES (?, ?, ?, 1, 0) ON CONFLICT(path) DO UPDATE SET processed=0",
                (source_path, int(stat.st_size), float(stat.st_mtime)),
            )
        except Exception:
            pass


@router.post("/history/{history_id:int}/retry")
async def history_retry(request: Request, history_id: int):
    db = _db(request)
    hist = _get_history(db, history_id)
    if hist is None:
        return _redirect("/history", err="历史记录不存在")
    task_id = _to_int(hist.get("task_id"))
    source_path = str(hist.get("source_path") or "")
    if task_id is None:
        return _redirect("/history", err="该记录没有关联任务，无法重试")
    raw, task = _get_task_pair(db, task_id)
    if task is None:
        return _redirect("/history", err="关联任务已不存在，无法重试")
    if source_path:
        _reset_file_state(db, source_path, task_id)
    try:
        results = await _trigger_archive_task(request, task_id, raw, task)
    except Exception as exc:
        logger.exception("重试 process_task 失败")
        return _redirect("/history", err=f"重试失败：{str(exc)[:200]}")
    return _redirect("/history", msg=f"已重试「{hist.get('file_name') or history_id}」：{_summarize_results(results)}")


@router.post("/history/{history_id:int}/delete")
async def history_delete(request: Request, history_id: int):
    db = _db(request)
    hist = _get_history(db, history_id)
    if hist is None:
        return _redirect("/history", err="历史记录不存在")
    delete_fn = getattr(db, "delete_history", None)
    if callable(delete_fn):
        ok = bool(delete_fn(history_id))
    else:
        ok = _execute_rc(db, "DELETE FROM history WHERE id=?", (history_id,)) not in (None, 0)
    if not ok:
        return _redirect("/history", err="删除失败")
    return _redirect("/history", msg=f"已删除记录「{hist.get('file_name') or history_id}」（只删记录，不动已归档文件）")


@router.post("/history/clear")
async def history_clear(request: Request):
    db = _db(request)
    clear_fn = getattr(db, "clear_history", None)
    if callable(clear_fn):
        count = int(clear_fn() or 0)
    else:
        count = _history_total(db) or 0
        if _execute_rc(db, "DELETE FROM history") is None:
            return _redirect("/history", err="清空失败")
    return _redirect("/history", msg=f"已清空 {count} 条归档历史（只删记录，不动已归档文件）")


def _rename_context(
    hist: dict[str, Any],
    task: dict[str, Any],
    form: dict[str, Any],
    plan: dict[str, Any] | None = None,
    rename_error: str = "",
    rename_notice: str = "",
) -> dict[str, Any]:
    enriched = _enrich_history(hist)
    return {
        "hist": enriched,
        "task": task,
        "form": form,
        "plan": _rename_plan_view(plan),
        "rename_error": rename_error,
        "rename_notice": rename_notice,
    }


def _load_rename_pair(db: Any, history_id: int) -> tuple[dict[str, Any] | None, dict[str, Any] | None, str]:
    hist = _get_history(db, history_id)
    if hist is None:
        return None, None, "历史记录不存在"
    if str(hist.get("status") or "").lower() != "success":
        return hist, None, "只有成功归档的记录可以重命名"
    task_id = _to_int(hist.get("task_id"), None)
    if task_id is None:
        return hist, None, "该记录没有关联任务，无法重命名"
    _raw, task = _get_task_pair(db, task_id)
    if task is None:
        return hist, None, "关联任务已不存在，无法重命名"
    return hist, task, ""


@router.get("/history/{history_id:int}/rename")
async def history_rename_page(request: Request, history_id: int):
    db = _db(request)
    hist, task, err = _load_rename_pair(db, history_id)
    if hist is None or task is None:
        return _redirect("/history", err=err or "无法重命名")
    form = _rename_form_values(hist)
    match, season, episode, build_err = await _build_rename_match(_settings(request), hist, form)
    plan = None
    if build_err:
        rename_error = build_err
    else:
        plan = _rename_plan(task, hist, match, season, episode)
        rename_error = str(plan.get("error") or "") if plan.get("status") == "failed" else ""
    return _render(
        request,
        "history_rename.html",
        **_rename_context(hist, task, form, plan, rename_error=rename_error),
    )


@router.post("/history/{history_id:int}/rename")
async def history_rename_submit(
    request: Request,
    history_id: int,
    title: str = Form(""),
    year: str = Form(""),
    tmdb_id: str = Form(""),
    media_type: str = Form(""),
    season: str = Form(""),
    episode: str = Form(""),
    action: str = Form("preview"),
):
    db = _db(request)
    settings = _settings(request)
    hist, task, err = _load_rename_pair(db, history_id)
    if hist is None or task is None:
        return _redirect("/history", err=err or "无法重命名")

    form = _rename_form_values(
        hist, title=title, year=year, tmdb_id=tmdb_id,
        media_type=media_type, season=season, episode=episode,
    )
    match, season_no, episode_no, build_err = await _build_rename_match(settings, hist, form)
    if build_err:
        return _render(
            request,
            "history_rename.html",
            **_rename_context(hist, task, form, None, rename_error=build_err),
        )

    plan = _rename_plan(task, hist, match, season_no, episode_no)
    if action != "execute":
        return _render(
            request,
            "history_rename.html",
            **_rename_context(
                hist, task, form, plan,
                rename_notice="预览已更新，确认新路径无误后执行重命名。",
            ),
        )

    if plan.get("status") != "ready":
        return _render(
            request,
            "history_rename.html",
            **_rename_context(
                hist, task, form, plan,
                rename_error=str(plan.get("error") or "当前计划不可执行"),
            ),
        )

    from .archiver import rename_archived_file

    result = await asyncio.to_thread(
        rename_archived_file, task, hist, match, season_no, episode_no
    )
    if result.get("status") != "success":
        return _render(
            request,
            "history_rename.html",
            **_rename_context(
                hist, task, form, result,
                rename_error=str(result.get("error") or "重命名失败"),
            ),
        )

    if not _update_history_after_rename(db, hist, match, season_no, episode_no, result):
        # 文件已移动但 DB 回写失败：尽量回滚文件，避免历史与磁盘不一致。
        old_match, old_season, old_episode, _old_err = await _build_rename_match(
            settings, hist, _rename_form_values(hist)
        )
        rolled_back = False
        if old_match is not None:
            rollback_hist = dict(hist)
            rollback_hist["target_path"] = result.get("target_path") or ""
            rollback_hist["strm_path"] = result.get("strm_path") or ""
            rollback = await asyncio.to_thread(
                rename_archived_file, task, rollback_hist, old_match, old_season, old_episode
            )
            rolled_back = rollback.get("status") in ("success", "unchanged")
        detail = "已回滚文件移动" if rolled_back else f"文件已在新路径：{result.get('target_path')}"
        return _render(
            request,
            "history_rename.html",
            **_rename_context(
                hist, task, form, result,
                rename_error=f"重命名后历史回写失败，{detail}",
            ),
        )

    try:
        from .notify import emby_refresh

        await emby_refresh(
            sget(settings, "emby_url", ""),
            sget_secret(settings, "emby_api_key") or sget(settings, "emby_api_key", ""),
        )
    except Exception:
        logger.exception("重命名后刷新 Emby 失败")
    try:
        from .syncer import trigger_sync_for_path

        trigger_sync_for_path(db, str(result.get("target_path") or ""))
    except Exception:
        logger.exception("重命名后触发 STRM 同步失败")

    return _redirect(
        "/history",
        msg=f"已重命名「{match.title}」：{Path(str(result.get('target_path') or '')).name}",
    )


# --- 识别测试 ---

def _safe_parse(file_name: str, folder_hint: str) -> Any:
    try:
        try:
            return parse_filename(file_name)
        except TypeError:
            return parse_filename(file_name, folder_hint)
    except Exception:
        logger.exception("parse_filename 失败")
        return None


def _safe_hint_obj(file_name: str, folder_hint: str) -> dict | None:
    """提取 TMDB 标记 dict（核心 extract_tmdb_hint(path) 返回 dict|None）。

    recognize 的 folder_hint 参数即此 dict；无标记返回 None。
    """
    combined = f"{folder_hint}/{file_name}" if folder_hint else file_name
    try:
        try:
            res = extract_tmdb_hint(combined)
        except TypeError:
            res = extract_tmdb_hint(file_name, folder_hint)
    except Exception:
        return None
    if res is None:
        return None
    if isinstance(res, dict):
        return res if res.get("tmdb_id") else None
    if isinstance(res, (int, float)):
        return {"tmdb_id": int(res), "media_type": None, "season": None}
    v = getattr(res, "tmdb_id", None) or getattr(res, "id", None)
    tid = _to_int(v) if v is not None else _to_int(str(res))
    return {"tmdb_id": tid, "media_type": None, "season": None} if tid else None


def _make_tmdb(api_key: str) -> Any:
    try:
        return TMDBClient(api_key)
    except TypeError:
        return TMDBClient(api_key=api_key)


def _make_ai(base_url: str, model: str, api_key: str) -> Any:
    try:
        return AIClient(base_url, model, api_key)
    except TypeError:
        return AIClient(base_url=base_url, model=model, api_key=api_key)


def _confidence_pct(value: Any) -> str:
    try:
        v = float(value)
    except Exception:
        return "—"
    pct = v * 100 if v <= 1 else v
    pct = max(0.0, min(pct, 100.0))
    return f"{pct:.0f}%" if abs(pct - round(pct)) < 0.05 else f"{pct:.1f}%"


@router.get("/recognize")
async def recognize_page(request: Request):
    settings = _settings(request)
    return _render(
        request, "recognize.html", submitted=False, file_name="", folder_hint="",
        use_ai=True, tmdb_configured=bool(sget_secret(settings, "tmdb_api_key")),
        ai_configured=bool(sget_secret(settings, "ai_api_key")),
    )


@router.post("/recognize")
async def recognize_submit(request: Request, file_name: str = Form(""),
                           folder_hint: str = Form(""), use_ai: str | None = Form(None)):
    settings = _settings(request)
    db = _db(request)
    file_name = (file_name or "").strip()
    folder_hint = (folder_hint or "").strip()
    use_ai_flag = _truthy(use_ai)
    tmdb_key = sget_secret(settings, "tmdb_api_key")
    ai_key = sget_secret(settings, "ai_api_key")
    ctx: dict[str, Any] = {
        "submitted": True, "file_name": file_name, "folder_hint": folder_hint,
        "use_ai": use_ai_flag, "tmdb_configured": bool(tmdb_key), "ai_configured": bool(ai_key),
        "parsed": None, "tmdb_hint": None, "ai_result": None, "ai_state": "no_result",
        "match": None, "confidence_pct": "—", "used_ai": False, "note": "",
        "rec_error": "", "category": "", "preview": "", "preview_task": "",
    }
    if not file_name:
        ctx["rec_error"] = "请输入文件名"
        return _render(request, "recognize.html", status_code=400, **ctx)

    parsed_obj = _safe_parse(file_name, folder_hint)
    hint_obj = _safe_hint_obj(file_name, folder_hint)
    ctx["tmdb_hint"] = hint_obj.get("tmdb_id") if hint_obj else None

    tmdb_client = None
    ai_client = None
    client_error = ""
    if tmdb_key:
        try:
            tmdb_client = _make_tmdb(tmdb_key)
        except Exception as exc:
            client_error = f"TMDB 客户端构造失败：{str(exc)[:200]}"
    if ai_key and use_ai_flag:
        try:
            ai_client = _make_ai(sget(settings, "ai_base_url", "") or _default("ai_base_url"),
                                 sget(settings, "ai_model", "") or _default("ai_model"), ai_key)
        except Exception as exc:
            client_error = f"AI 客户端构造失败：{str(exc)[:200]}"

    rec_obj = None
    if client_error:
        ctx["rec_error"] = client_error
    elif tmdb_client is not None or ai_client is not None:
        try:
            rec_obj = await _maybe_await(
                recognize(file_name, hint_obj, tmdb_client, ai_client, use_ai=use_ai_flag))
        except Exception as exc:
            logger.exception("recognize 失败")
            ctx["rec_error"] = f"识别失败：{str(exc)[:300]}"

    rec_d = _obj_to_dict(rec_obj, ["parsed", "ai_result", "match", "confidence",
                                   "used_ai", "season", "episode", "note"]) or {}
    effective_parsed = rec_d.get("parsed") if rec_d.get("parsed") is not None else parsed_obj
    ctx["parsed"] = _obj_to_dict(effective_parsed, ["title", "year", "season", "episode",
                                                    "media_type_hint", "resolution", "source",
                                                    "release_group", "raw"])
    ai_result = rec_d.get("ai_result")
    ctx["ai_result"] = _obj_to_dict(ai_result, ["title", "year", "season", "episode",
                                                "media_type", "media_type_hint", "confidence", "note"])
    if not use_ai_flag:
        ctx["ai_state"] = "disabled"
    elif not ai_key:
        ctx["ai_state"] = "not_configured"
    elif ctx["ai_result"]:
        ctx["ai_state"] = "ok"
    else:
        ctx["ai_state"] = "no_result"

    match_obj = rec_d.get("match")
    ctx["match"] = _obj_to_dict(match_obj, ["id", "title", "original_title", "year",
                                            "media_type", "genre_ids", "origin_country", "popularity"])
    ctx["confidence_pct"] = _confidence_pct(rec_d.get("confidence"))
    ctx["used_ai"] = _truthy(rec_d.get("used_ai"))
    ctx["note"] = str(rec_d.get("note") or "")

    season = rec_d.get("season")
    episode = rec_d.get("episode")
    if season is None and ctx["parsed"]:
        season = ctx["parsed"].get("season")
    if episode is None and ctx["parsed"]:
        episode = ctx["parsed"].get("episode")

    tasks = _list_tasks(db)
    if tasks:
        rules = _parse_rules(tasks[0].get("category_rules"))
        ctx["preview_task"] = tasks[0].get("name", "")
    else:
        rules = _safe_default_rules()
    if ctx["parsed"] or ctx["match"]:
        category, preview = _preview_target(rec_obj, effective_parsed, match_obj, rules,
                                            file_name, season, episode)
        ctx["category"] = category
        ctx["preview"] = preview
    return _render(request, "recognize.html", **ctx)


# --- 设置 ---

async def _change_password(request: Request, current_password: str, new_password: str,
                           confirm_password: str) -> tuple[bool, str]:
    settings = _settings(request)
    stored = sget(settings, "web_password_hash", "")
    # argon2 验证/哈希放线程池，不阻塞事件循环
    if not await asyncio.to_thread(verify_password, current_password or "", stored):
        return False, "当前密码不正确"
    if len(new_password or "") < 8:
        return False, "新密码至少 8 位"
    if new_password != confirm_password:
        return False, "两次输入的新密码不一致"
    hashed = await asyncio.to_thread(hash_password, new_password)
    sset(settings, "web_password_hash", hashed)
    # 改密码后删除其他会话（当前会话保留）
    session_store = getattr(request.app.state, "session_store", None)
    if session_store is not None:
        session_store.delete_others(_current_session_id(request))
    return True, "密码已修改"


# 设置中心（GET/POST /settings 及各分组保存）已迁至 app.settings_center.router，
# 在 create_app 中挂载；旧 POST /settings 与 POST /settings/password 兼容端点
# 同样由 settings_center 提供。_change_password 保留供本模块内部复用参考。


# ---------------------------------------------------------------------------
# 应用工厂
# ---------------------------------------------------------------------------

def _build_database(db_path: Path) -> Any:
    db: Any = None
    for attempt in ((db_path,), (str(db_path),)):
        try:
            db = Database(*attempt)
            break
        except Exception:
            db = None
    if db is None:
        logger.warning("Database 构造失败，回退到兜底 Database")
        db = _FallbackDatabase(db_path)
    init_fn = getattr(db, "init", None)
    if callable(init_fn):
        try:
            init_fn()
        except TypeError:
            pass
        except Exception:
            logger.exception("Database.init 失败")
    return db


def _build_cipher(data_path: Path) -> Any:
    for attempt in ((data_path,), (str(data_path),)):
        try:
            return CredentialCipher(*attempt)
        except Exception:
            continue
    logger.warning("CredentialCipher 构造失败，回退到兜底 Cipher")
    return _FallbackCipher(data_path)


def _build_settings(db: Any, cipher: Any) -> Any:
    try:
        return SettingsStore(db, cipher)
    except Exception:
        logger.exception("SettingsStore 构造失败，回退到兜底 SettingsStore")
        fallback_db = db if isinstance(db, _FallbackDatabase) else _FallbackDatabase(
            Path(getattr(db, "path", "data/mymedia.db")))
        return _FallbackSettings(fallback_db, cipher)


_TESEE_WEB_MODULE: Any = None
_TESEE_WEB_LOADED = False


def _load_tesee_web() -> Any:
    """加载 app.tesee.web（追更 Web 层）；失败返回 None 且只尝试一次。"""
    global _TESEE_WEB_MODULE, _TESEE_WEB_LOADED
    if _TESEE_WEB_LOADED:
        return _TESEE_WEB_MODULE
    _TESEE_WEB_LOADED = True
    candidates: list[tuple[str, str | None]] = []
    if __package__:
        candidates.append((".tesee.web", __package__))
    candidates.append(("app.tesee.web", None))
    for cand, pkg in candidates:
        try:
            _TESEE_WEB_MODULE = importlib.import_module(cand, pkg) if pkg else importlib.import_module(cand)
            return _TESEE_WEB_MODULE
        except Exception:
            continue
    logger.exception("app.tesee.web 加载失败，追更页面不可用")
    _TESEE_WEB_MODULE = None
    return None


def _build_tesee_runtime(db: Any, settings: Any, license_manager: Any = None) -> Any:
    """构建 Tesee 运行时（app.state.tesee）；失败返回 None，不阻断主应用。"""
    candidates: list[tuple[str, str | None]] = []
    if __package__:
        candidates.append((".tesee.runtime", __package__))
    candidates.append(("app.tesee.runtime", None))
    for cand, pkg in candidates:
        try:
            mod = importlib.import_module(cand, pkg) if pkg else importlib.import_module(cand)
            return mod.build_runtime(db, settings, license_manager=license_manager)
        except Exception:
            continue
    logger.exception("Tesee 运行时构建失败，追更功能不可用")
    return None


def _build_playback_runtime(db: Any, settings: Any, tesee_runtime: Any = None,
                         license_manager: Any = None) -> Any:
    """构建播放运行时（app.state.playback）；失败返回 None，不阻断主应用。

    光鸭客户端优先复用 Tesee 运行时的同一实例（同一令牌、同一刷新锁）。
    """
    guangya_client = None
    if tesee_runtime is not None:
        clients = getattr(tesee_runtime, "clients", {}) or {}
        guangya_client = clients.get("guangya")
    candidates: list[tuple[str, str | None]] = []
    if __package__:
        candidates.append((".playback.runtime", __package__))
    candidates.append(("app.playback.runtime", None))
    for cand, pkg in candidates:
        try:
            mod = importlib.import_module(cand, pkg) if pkg else importlib.import_module(cand)
            return mod.build_runtime(db, settings, guangya_client=guangya_client,
                                     license_manager=license_manager)
        except Exception:
            continue
    logger.exception("播放运行时构建失败，播放功能不可用")
    return None


def _build_mediaserver_runtime(db: Any, settings: Any, data_dir: Any,
                               license_manager: Any = None,
                               playback_runtime: Any = None) -> Any:
    """构建媒体服务端运行时（app.state.mediaserver）；失败返回 None，不阻断主应用。

    契约：app.mediaserver.runtime.build_runtime(db, settings, data_dir,
    license_manager=None, playback_runtime=None)；runtime 有 async start()/stop()、
    port 属性、scan_library_async(library_id)、scan_status()。
    """
    candidates: list[tuple[str, str | None]] = []
    if __package__:
        candidates.append((".mediaserver.runtime", __package__))
    candidates.append(("app.mediaserver.runtime", None))
    for cand, pkg in candidates:
        try:
            mod = importlib.import_module(cand, pkg) if pkg else importlib.import_module(cand)
        except Exception:
            continue
        try:
            return mod.build_runtime(
                db, settings, data_dir,
                license_manager=license_manager, playback_runtime=playback_runtime)
        except TypeError:
            try:
                return mod.build_runtime(db, settings, data_dir)
            except Exception:
                logger.exception("媒体服务端运行时构建失败，媒体服务端不可用")
                return None
        except Exception:
            logger.exception("媒体服务端运行时构建失败，媒体服务端不可用")
            return None
    logger.exception("媒体服务端运行时构建失败，媒体服务端不可用")
    return None


def _build_mp_runtime(db: Any, settings: Any, license_manager: Any = None) -> Any:
    """构建 MP 运行时（app.state.mp）；失败返回 None，不阻断主应用。"""
    candidates: list[tuple[str, str | None]] = []
    if __package__:
        candidates.append((".mp.runtime", __package__))
    candidates.append(("app.mp.runtime", None))
    for cand, pkg in candidates:
        try:
            mod = importlib.import_module(cand, pkg) if pkg else importlib.import_module(cand)
            return mod.build_runtime(db, settings, license_manager=license_manager)
        except Exception:
            continue
    logger.exception("MP 运行时构建失败，MP 后台调度不可用")
    return None


class _CachedStaticFiles(StaticFiles):
    """静态资源长缓存：模板引用均带 ?v= 版本号，内容变更即换 URL，
    故可安全下发 immutable 一年缓存，登录页同样受益。"""

    async def get_response(self, path: str, scope: Any):  # type: ignore[override]
        response = await super().get_response(path, scope)
        if response.status_code in (200, 206, 304):
            response.headers["Cache-Control"] = (
                "public, max-age=31536000, immutable")
        return response


# 后台调度延迟启动秒数（Web 监听先就绪，调度随后跟上）；
# 可经环境变量 TESEE_STARTUP_DELAY_SEC 或 create_app 参数调整，测试可设 0。
STARTUP_DELAY_SEC = 30.0


def _startup_delay(explicit: float | None) -> float:
    if explicit is not None:
        return max(0.0, float(explicit))
    raw = os.environ.get("TESEE_STARTUP_DELAY_SEC", "").strip()
    if raw:
        try:
            return max(0.0, float(raw))
        except ValueError:
            pass
    return STARTUP_DELAY_SEC


# ---------------------------------------------------------------------------
# 启动预热与跨重启快照（第四轮 B：重启首击再压）
#
# 旧预热的问题：系统状态（docker stats 冷建约 1.7s）串行排在媒体
# 预热之前，首击与预热竞跑且在 DB 共享连接锁上排队；预热的分组
# 参数（无 types/无 user）与 /media 库页、网页 API 的实际缓存键
# 不一致；状态聚合、模板编译、续播、库计数均未预热。
#
# 新策略：
# 1) 首屏关键项最先预热（状态聚合、海报墙、最近添加聚合、各库
#    分组首屏、续播、库计数/封面 tag、模板编译），与系统状态
#    并行（其耗时主要是 docker IO 等待）；
# 2) 关键预热在监听就绪前完成（lifespan 内有界等待，预算默认
#    3s），未完成时首击再有界等待 ≤300ms，仪表盘对系统状态另
#    有 250ms 竞速兜底（页面先渲染，轮询补齐）；搜索索引预建
#    移出关键路径（关键预热后后台构建，只读连接+分片让步+
#    单飞，首击/首搜均不被构建拖住）；预热长取数（分组/聚合
#    冷建、指纹）走独立只读连接，不占共享连接锁，300ms 有界
#    等待后的渲染查询不被预热长事务堵住；
# 3) 预热结果落盘为轻量 gzip JSON 快照（data/warm_snapshot.json.gz，
#    原子替换，不占 DB 写锁）：DB 分组/聚合缓存条目、海报墙、
#    网页列表响应、系统状态 stale。重启时先算数据指纹（条目/
#    播放状态/库/用户/流的聚合校验值）——指纹一致按新鲜种子
#    回填；不一致时分组/聚合按 SWR 旧值回填（首击先行、后台
#    重建），海报墙与列表响应改为现场重算。快照在预热完成后
#    保存、运行期代际变化时节流重存、关机时补存。
# ---------------------------------------------------------------------------

WARM_SNAPSHOT_VERSION = 1
WARM_SNAPSHOT_NAME = "warm_snapshot.json.gz"
#: 首击对未完成预热的有界等待秒数。
WARM_FIRST_HIT_WAIT_SEC = 0.3
#: 仪表盘首击对系统状态冷建的竞速上限秒数（预热未完成时）。
WARM_SYSTEM_RACE_SEC = 0.25
#: 快照最大可信年龄：超龄只作 SWR 旧值种子，不作新鲜种子。
WARM_SNAPSHOT_FRESH_MAX_AGE_SEC = 7 * 24 * 3600
#: 系统状态 stale 种子的最大年龄（超龄宁可冷建）。
WARM_SYSTEM_SEED_MAX_AGE_SEC = 3600
#: 快照节流重存检查间隔秒（代际变化才真正重写）。
WARM_SNAPSHOT_REFRESH_SEC = 60.0


def _warm_prelisten_budget() -> float:
    raw = os.environ.get("TESEE_WARM_PRELISTEN_BUDGET_SEC", "").strip()
    if raw:
        try:
            return max(0.0, float(raw))
        except ValueError:
            pass
    return 3.0


def _warm_snapshot_path(data_dir: Any) -> Path:
    return Path(data_dir) / WARM_SNAPSHOT_NAME


def _encode_cache_key(value: Any) -> Any:
    """缓存键的无损 JSON 编码（tuple/str/int/bool/float/None/list）。"""
    if isinstance(value, tuple):
        return ["tuple", [_encode_cache_key(v) for v in value]]
    if isinstance(value, list):
        return ["list", [_encode_cache_key(v) for v in value]]
    if isinstance(value, bool):
        return ["bool", value]
    if isinstance(value, int):
        return ["int", value]
    if isinstance(value, float):
        return ["float", value]
    if isinstance(value, str):
        return ["str", value]
    if value is None:
        return ["none"]
    return ["str", str(value)]


def _decode_cache_key(encoded: Any) -> Any:
    tag = encoded[0]
    if tag == "tuple":
        return tuple(_decode_cache_key(v) for v in encoded[1])
    if tag == "list":
        return [_decode_cache_key(v) for v in encoded[1]]
    if tag == "none":
        return None
    return encoded[1]


def _jsonify(value: Any) -> Any:
    """缓存值的 JSON 化（tuple 转 list；消费者均按序列解包，兼容）。"""
    if isinstance(value, dict):
        return {str(k): _jsonify(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_jsonify(v) for v in value]
    if isinstance(value, (str, int, float, bool)) or value is None:
        return value
    return str(value)


def _warm_fingerprint(db: Any) -> dict[str, Any] | None:
    """跨重启数据指纹：聚合校验值，任一相关写入都会改变它。

    条目（含 updated_at/名称与海报长度和，覆盖原地更新）、播放
    状态、媒体库清单、默认用户、媒体流计数。任一查询失败返回
    None（快照禁用，预热现场重算）。

    聚合查询走只读连接（全表 SUM/COUNT 不占共享连接锁，运行期
    节流重存时不堵播放进度等写操作）。
    """
    query_one = getattr(db, "query_one_ro", db.query_one)
    query_all = getattr(db, "query_all_ro", db.query_all)
    try:
        items = query_one(
            "SELECT COUNT(*) AS c, MAX(id) AS mx, MAX(added_at) AS ma,"
            " MAX(updated_at) AS mu, SUM(COALESCE(tmdb_id,0)) AS st,"
            " SUM(LENGTH(name)) AS ln,"
            " SUM(LENGTH(COALESCE(poster_path,''))) AS lp FROM ms_items")
        if items is None:
            return None
        fingerprint: dict[str, Any] = {
            "items": [items.get(k) for k in
                      ("c", "mx", "ma", "mu", "st", "ln", "lp")],
        }
        try:
            ps = query_one(
                "SELECT COUNT(*) AS c, MAX(last_played_at) AS ml,"
                " SUM(COALESCE(position_ticks,0)) AS sp,"
                " SUM(COALESCE(play_count,0)) AS sc,"
                " SUM(COALESCE(played,0)) AS sd,"
                " SUM(COALESCE(favorite,0)) AS sf FROM ms_playstate")
            fingerprint["playstate"] = [
                (ps or {}).get(k) for k in
                ("c", "ml", "sp", "sc", "sd", "sf")]
        except Exception:
            fingerprint["playstate"] = None
        libs = query_all(
            "SELECT id, name, path, lib_type FROM ms_libraries ORDER BY id")
        fingerprint["libraries"] = [
            [row.get("id"), row.get("name"), row.get("path"),
             row.get("lib_type")] for row in (libs or [])]
        users = query_one(
            "SELECT COUNT(*) AS c, MIN(id) AS first_id FROM ms_users")
        fingerprint["users"] = [(users or {}).get("c"),
                                (users or {}).get("first_id")]
        try:
            streams = query_one(
                "SELECT COUNT(*) AS c, MAX(id) AS mx FROM ms_media_streams")
            fingerprint["streams"] = [(streams or {}).get("c"),
                                      (streams or {}).get("mx")]
        except Exception:
            fingerprint["streams"] = None
        return _jsonify(fingerprint)
    except Exception:
        logger.debug("预热指纹计算失败（快照禁用）", exc_info=True)
        return None


def _is_swr_cache_key(key: Any) -> bool:
    """DB 缓存键是否为 SWR 重计算条目（分组结构/最近聚合序）。"""
    if not isinstance(key, tuple) or len(key) != 2 or key[0] != "items":
        return False
    inner = key[1]
    return inner == "recent_aggregated" or (
        isinstance(inner, tuple) and bool(inner) and inner[0] == "grouped")


def _export_db_cache(db: Any) -> list[dict[str, Any]]:
    """导出 DB 进程内缓存条目（键编码 + 值 JSON 化，超大条目跳过）。"""
    cache = getattr(db, "_ms_count_cache", None)
    if not isinstance(cache, dict):
        return []
    entries: list[dict[str, Any]] = []
    for key, entry in list(cache.items()):
        try:
            _ts, _gen, value = entry
            encoded_value = _jsonify(value)
            if len(json.dumps(encoded_value, ensure_ascii=False)) > 6_000_000:
                continue
            entries.append({"key": _encode_cache_key(key),
                            "value": encoded_value})
        except Exception:
            continue
    return entries


def _seed_db_cache(db: Any, entries: Any, *, fresh: bool) -> int:
    """回填 DB 缓存：新鲜种子按当前代际命中；非新鲜仅 SWR 条目
    以旧代际回填（首击返回旧值并后台重建，与既有 SWR 语义一致）。"""
    cache = getattr(db, "_ms_count_cache", None)
    if not isinstance(cache, dict):
        cache = {}
        try:
            db._ms_count_cache = cache
        except Exception:
            return 0
    generation_fn = getattr(db, "ms_items_generation", None)
    generation = int(generation_fn()) if callable(generation_fn) else 0
    now = time.monotonic()
    seeded = 0
    for entry in entries or []:
        try:
            key = _decode_cache_key(entry["key"])
            if fresh:
                cache[key] = (now, generation, entry["value"])
            elif _is_swr_cache_key(key):
                # 年龄置 31 秒：越过 30 秒新鲜窗、未满 300 秒
                # SWR 上限，首击走旧值先行 + 后台重建。
                cache[key] = (now - 31.0, generation - 1, entry["value"])
            else:
                continue
            seeded += 1
        except Exception:
            continue
    return seeded


def _export_poster_wall(db: Any) -> list[Any] | None:
    cached = getattr(db, "_poster_wall_cache", None)
    if isinstance(cached, tuple) and len(cached) == 2 \
            and isinstance(cached[1], list):
        try:
            wall = _jsonify(cached[1])
            json.dumps(wall, ensure_ascii=False)
            return wall
        except Exception:
            return None
    return None


def _system_cache_key(state: Any) -> tuple:
    from . import system_status as ss

    return (
        getattr(state, "db", None),
        str(getattr(state, "system_status_proc_root", ss.DEFAULT_PROC_ROOT)),
        str(getattr(state, "system_status_hostvol1", ss.DEFAULT_HOSTVOL1)),
        str(getattr(state, "system_status_docker_socket",
                    ss.DEFAULT_DOCKER_SOCKET)),
        getattr(state, "system_status_docker_client", None),
    )


def _seed_system_stale(state: Any, payload: Any) -> bool:
    """把落盘的系统状态种入 stale 缓存：首击立即返回旧值并
    触发后台刷新，不再同步等 docker stats 冷建。"""
    if not isinstance(payload, dict) or not payload:
        return False
    try:
        import copy as _copy

        from . import system_status as ss

        with ss._store_lock:
            ss._system_stale_store[_system_cache_key(state)] = \
                _copy.deepcopy(payload)
        return True
    except Exception:
        logger.debug("系统状态 stale 种子回填失败", exc_info=True)
        return False


def _read_system_payload(state: Any) -> dict[str, Any] | None:
    try:
        import copy as _copy

        from . import system_status as ss

        key = _system_cache_key(state)
        payload = ss._cache_get(ss._system_store, key)
        if payload is not None:
            return _jsonify(payload)
        with ss._store_lock:
            stale = ss._system_stale_store.get(key)
        return _jsonify(_copy.deepcopy(stale)) if stale else None
    except Exception:
        return None


def _load_warm_snapshot(data_dir: Any) -> dict[str, Any] | None:
    path = _warm_snapshot_path(data_dir)
    try:
        if not path.is_file():
            return None
        import gzip as _gzip

        data = json.loads(_gzip.decompress(path.read_bytes()))
    except Exception:
        logger.debug("预热快照读取失败（现场重算）", exc_info=True)
        return None
    if not isinstance(data, dict) \
            or data.get("version") != WARM_SNAPSHOT_VERSION:
        return None
    return data


def _save_warm_snapshot(app: FastAPI) -> bool:
    """把当前已预热的缓存导出落盘（gzip JSON，原子替换）。

    只读内存缓存 + 一次指纹聚合查询，不触发重算、不占 DB 写锁。
    """
    state = app.state
    db = getattr(state, "db", None)
    if db is None:
        return False
    fingerprint = _warm_fingerprint(db)
    if fingerprint is None:
        return False
    try:
        from .mediaserver import web as media_web

        web_entries = [
            {"key": _encode_cache_key(key), "value": _jsonify(payload)}
            for key, payload in media_web.export_list_cache()]
    except Exception:
        web_entries = []
    generation_fn = getattr(db, "ms_items_generation", None)
    generation = int(generation_fn()) if callable(generation_fn) else 0
    payload = {
        "version": WARM_SNAPSHOT_VERSION,
        "saved_at": time.time(),
        "fingerprint": fingerprint,
        "generation": generation,
        "db_cache": _export_db_cache(db),
        "poster_wall": _export_poster_wall(db),
        "web_list": web_entries,
        "system_status": _read_system_payload(state),
    }
    try:
        import gzip as _gzip

        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        blob = _gzip.compress(raw, compresslevel=6)
        path = _warm_snapshot_path(state.data_dir)
        tmp = path.with_suffix(".tmp")
        tmp.write_bytes(blob)
        os.replace(tmp, path)
    except Exception:
        logger.exception("预热快照落盘失败（不影响服务）")
        return False
    state._warm_snapshot_saved = (generation, fingerprint)
    logger.info("预热快照已落盘：%d 条 DB 缓存，%.0fKB",
                len(payload["db_cache"]), len(blob) / 1024)
    return True


def _save_warm_snapshot_if_changed(app: FastAPI) -> bool:
    """代际变化才重存快照（运行期节流与关机补存共用）。"""
    db = getattr(app.state, "db", None)
    generation_fn = getattr(db, "ms_items_generation", None)
    generation = int(generation_fn()) if callable(generation_fn) else 0
    saved = getattr(app.state, "_warm_snapshot_saved", None)
    if saved is not None and saved[0] == generation:
        return False
    return _save_warm_snapshot(app)


def _seed_from_snapshot(app: FastAPI) -> dict[str, Any]:
    """启动时回填快照种子，返回种子报告（供预热日志与后续决策）。"""
    state = app.state
    db = state.db
    report: dict[str, Any] = {
        "snapshot": "miss", "db_seeded": 0, "poster_seeded": False,
        "web_seeded": 0, "system_seeded": False, "fingerprint_ms": 0.0,
        "load_ms": 0.0,
    }
    started = time.monotonic()
    snapshot = _load_warm_snapshot(state.data_dir)
    report["load_ms"] = round((time.monotonic() - started) * 1000, 1)
    if snapshot is None:
        return report
    started = time.monotonic()
    fingerprint = _warm_fingerprint(db)
    report["fingerprint_ms"] = round(
        (time.monotonic() - started) * 1000, 1)
    saved_at = float(snapshot.get("saved_at") or 0)
    age = max(0.0, time.time() - saved_at) if saved_at else float("inf")
    fresh = bool(fingerprint) \
        and snapshot.get("fingerprint") == fingerprint \
        and age <= WARM_SNAPSHOT_FRESH_MAX_AGE_SEC
    report["snapshot"] = "hit" if fresh else "stale"
    report["db_seeded"] = _seed_db_cache(
        db, snapshot.get("db_cache"), fresh=fresh)
    if fresh:
        wall = snapshot.get("poster_wall")
        if isinstance(wall, list):
            generation_fn = getattr(db, "ms_items_generation", None)
            generation = int(generation_fn()) \
                if callable(generation_fn) else 0
            try:
                db._poster_wall_cache = (generation, wall)
                report["poster_seeded"] = True
            except Exception:
                pass
        try:
            from .mediaserver import web as media_web

            entries = [
                (_decode_cache_key(entry["key"]), entry["value"])
                for entry in (snapshot.get("web_list") or [])]
            generation_fn = getattr(db, "ms_items_generation", None)
            generation = int(generation_fn()) \
                if callable(generation_fn) else 0
            report["web_seeded"] = media_web.import_list_cache(
                entries, generation)
        except Exception:
            logger.debug("网页列表快照回填失败", exc_info=True)
        # 指纹一致且种子已回填：视为已保存状态（记本进程代际，
        # 节流重存据此判断；无写入的纯重启不重复落盘）
        generation_fn = getattr(db, "ms_items_generation", None)
        state._warm_snapshot_saved = (
            int(generation_fn()) if callable(generation_fn) else 0,
            fingerprint)
    if age <= WARM_SYSTEM_SEED_MAX_AGE_SEC:
        report["system_seeded"] = _seed_system_stale(
            state, snapshot.get("system_status"))
    state._warm_system_seeded = bool(report["system_seeded"])
    return report


def _warm_status_sync(app: FastAPI) -> dict[str, float]:
    """状态聚合预热（同步，调用方放线程池；与媒体预热并行）。"""
    started = time.monotonic()
    try:
        from .status import warm_status_cache

        # 关键预热只建当前（后台未启动）变体；另一变体次要预热补齐
        warm_status_cache(app.state, variants=(False,))
    except Exception:
        logger.exception("状态预热失败（不影响服务）")
    return {"status_ms": round((time.monotonic() - started) * 1000, 1)}


def _warm_media_sync(app: FastAPI,
                     seed_report: dict[str, Any] | None = None,
                     warm_status: bool = True) -> dict[str, Any]:
    """首屏关键预热（同步，调用方放线程池；顺序即优先级）。

    快照种子（可由调用方预先完成）-> 状态聚合 -> 最近添加聚合
    -> 各库计数/封面 tag/分组首屏（库页实际缓存键）-> 续播
    -> 仪表盘组装（海报墙）。返回各步耗时毫秒；单步失败只记
    日志继续下一步。

    搜索索引预建不在此列：20 万级构建在低 CPU 容器约数秒，
    曾把关键预热拖过监听预算、首击与构建竞跑 DB 锁/CPU 而
    慢至数秒。索引改为关键预热完成后的后台任务（见
    _warm_search_index_sync），构建走独立只读连接并分片让步，
    首搜撞上构建中时经单飞等同一份结果。
    """
    state = app.state
    db = state.db
    settings = state.settings
    timings: dict[str, Any] = {}

    def _step(name: str, fn: Any) -> Any:
        started = time.monotonic()
        try:
            return fn()
        except Exception:
            logger.exception("预热步骤失败：%s（继续其余预热）", name)
            return None
        finally:
            timings[name] = round((time.monotonic() - started) * 1000, 1)

    if seed_report is None:
        seed_report = _step("seed", lambda: _seed_from_snapshot(app)) or {}
    timings.update({f"seed_{k}": v for k, v in seed_report.items()
                    if isinstance(v, (int, float))})
    timings["snapshot"] = seed_report.get("snapshot", "miss")

    if warm_status:
        timings.update(_warm_status_sync(app))

    libraries: list[dict[str, Any]] = []
    if hasattr(db, "ms_recent_aggregated"):
        _step("recent_ms", lambda: db.ms_recent_aggregated(
            start=0, limit=24))

    def _warm_libraries() -> None:
        nonlocal libraries
        runtime = getattr(state, "mediaserver", None)
        if hasattr(db, "ms_list_libraries"):
            libraries = list(db.ms_list_libraries() or [])
        for lib in libraries:
            lib_id = lib.get("id") if isinstance(lib, dict) else None
            if lib_id is None:
                continue
            # 库视图：顶层计数缓存 + 封面 tag（过期封面在此排程）
            _ms_library_view(db, lib, runtime=runtime)
            # 库页首屏分组（与 /media/libraries/{id} 实际参数一致）
            if hasattr(db, "ms_query_items_grouped"):
                db.ms_query_items_grouped(
                    library_id=int(lib_id), recursive=False,
                    types=["movie", "series"], search=None,
                    sort="SortName", start=0, limit=_MS_PER_PAGE)

    _step("libraries_ms", _warm_libraries)
    _step("resume_ms", lambda: _ms_resume_items(db))
    _step("dashboard_ms", lambda: _dashboard_sync_data(db, settings))
    return timings


def _warm_search_index_sync(app: FastAPI) -> dict[str, float]:
    """搜索索引后台预建（同步，调用方放线程池；关键预热之后）。

    构建走 DB 独立只读连接并分片让步，不占共享连接锁、不抢
    首击 CPU 配额；首搜若撞上构建中，经 _ms_count_cached
    单飞等同一份构建结果（不重复全量构建）。失败只记日志：
    首搜现场构建兜底。
    """
    db = app.state.db
    started = time.monotonic()
    try:
        if hasattr(db, "_ms_search_index"):
            db._ms_search_index()
    except Exception:
        logger.exception("搜索索引后台预建失败（首搜现场构建）")
    return {"search_index_ms": round(
        (time.monotonic() - started) * 1000, 1)}


def _warm_templates(templates: Any) -> dict[str, float]:
    """预编译首屏模板（Jinja 首次渲染的编译成本前移至预热）。"""
    timings: dict[str, float] = {}
    started = time.monotonic()
    for name in ("base.html", "dashboard.html", "media_home.html",
                 "media_library.html", "login.html"):
        try:
            templates.get_template(name)
        except Exception:
            logger.debug("模板预编译失败：%s", name, exc_info=True)
    timings["templates_ms"] = round((time.monotonic() - started) * 1000, 1)
    return timings


async def _await_warm(request: Request) -> None:
    """首击有界等待：关键预热未完成时至多等 300ms。"""
    event = getattr(request.app.state, "warm_done_event", None)
    if event is None or event.is_set():
        return
    try:
        await asyncio.wait_for(event.wait(), timeout=WARM_FIRST_HIT_WAIT_SEC)
    except TimeoutError:
        pass


def create_app(data_dir: str | Path = "./data", start_watcher: bool = True,
               start_proxies: bool | None = None,
               startup_delay: float | None = None) -> FastAPI:
    # start_proxies=None 时跟随 start_watcher（测试关 watcher 即不绑媒体服务端端口）
    if start_proxies is None:
        start_proxies = start_watcher
    data_path = Path(data_dir)
    data_path.mkdir(parents=True, exist_ok=True)
    db = _build_database(data_path / "mymedia.db")
    cipher = _build_cipher(data_path)
    settings = _build_settings(db, cipher)

    session_secret = sget_secret(settings, "session_secret") or sget(settings, "session_secret", "")
    if not session_secret:
        session_secret = secrets.token_urlsafe(32)
        sset_secret(settings, "session_secret", session_secret)

    from .license import build_license_manager

    license_manager = build_license_manager(settings, data_path)
    tesee_runtime = _build_tesee_runtime(db, settings, license_manager)
    playback_runtime = _build_playback_runtime(db, settings, tesee_runtime, license_manager)
    mp_runtime = _build_mp_runtime(db, settings, license_manager)
    mediaserver_runtime = _build_mediaserver_runtime(
        db, settings, data_path, license_manager, playback_runtime)

    delay = _startup_delay(startup_delay)

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        install_log_redaction()  # 幂等：补上 uvicorn 启动后新建的 handler
        task: asyncio.Task | None = None
        sync_stop = threading.Event()
        rapid_stop = threading.Event()
        app.state.sync_stop_event = sync_stop
        app.state.rapid_stop_event = rapid_stop
        app.state.startup_delay = delay
        app.state.background_started = False

        def _start_background() -> None:
            nonlocal task
            if start_watcher:
                task = asyncio.create_task(_watcher_loop(app))
                logger.info("后台轮询已启动，间隔 %s 秒", _poll_interval(settings))
                if SYNC_READY and sync_scheduler_loop is not None:
                    threading.Thread(
                        target=sync_scheduler_loop, args=(db, sync_stop),
                        kwargs={"license_manager": license_manager},
                        name="sync-scheduler", daemon=True,
                    ).start()
                    logger.info("STRM 同步调度线程已启动")
                threading.Thread(
                    target=_rapid_scheduler_loop, args=(app, rapid_stop),
                    name="rapid-scheduler", daemon=True,
                ).start()
                logger.info("115 秒传调度线程已启动（每 60 秒检查到期任务）")
            # 追更调度：runtime.start() 内部读 tesee_scheduler_enabled 开关
            if tesee_runtime is not None:
                try:
                    tesee_runtime.start()
                    logger.info("Tesee 追更调度已启动")
                except Exception:
                    logger.exception("Tesee 追更调度启动失败")
            # MP 调度（下载完成监控 / 字幕每日补全）：开关在 MP 设置页
            if mp_runtime is not None and start_watcher:
                try:
                    mp_runtime.start()
                    logger.info("MP 调度已启动")
                except Exception:
                    logger.exception("MP 调度启动失败")
            # 下载暂存上云（CD2 替代三期）：监视暂存目录秒传 115
            app.state.staging_task = asyncio.create_task(_staging_loop(app))
            # 发现榜单定时刷新（每 10 分钟检查过期榜单）
            app.state.discover_task = asyncio.create_task(_discover_loop(app))
            # 每日 03:30 自动备份（data/backups/，保留 7 份）
            app.state.backup_task = asyncio.create_task(_backup_scheduler_loop(app))
            # 每日维护：日志轮转 + 保留期清理 + 图片统计刷新
            app.state.maintenance_task = asyncio.create_task(_maintenance_loop(app))
            app.state.background_started = True

        async def _delayed_background() -> None:
            # Web 监听先就绪，后台调度延迟启动，避免启动期 CPU 争抢
            # 拖慢首个页面响应（低 CPU 容器下尤为明显）。
            if delay > 0:
                logger.info("后台调度将在 %s 秒后启动（Web 先就绪）", delay)
                await asyncio.sleep(delay)
            _start_background()

        delayed_task = asyncio.create_task(_delayed_background())

        # 启动预热（第四轮 B）：关键项（快照种子/状态/海报墙/最近
        # 聚合/各库分组首屏/模板）与系统状态并行，监听就绪前
        # 有界等待关键项完成；次要项（网页列表响应、快照落盘与
        # 节流重存）在后台续跑。warm_done_event 置位即关键项就绪，
        # 首击未就绪时有界等待（见 _await_warm）。
        app.state.warm_done_event = asyncio.Event()
        app.state.warm_timings = {}
        app.state._warm_system_seeded = False
        app.state._warm_system_done = False
        app.state._warm_system_task = None

        async def _warm_system_track() -> None:
            # 系统状态轨道：快照已种入 stale 时跳过冷建（首个请求
            # 走 SWR 立即返回并后台刷新）；未种入才现场构建。
            try:
                if getattr(app.state, "_warm_system_seeded", False):
                    return
                from .system_status import warm_system_status_cache

                await warm_system_status_cache(app.state)
            except Exception:
                logger.exception("系统状态缓存预热失败（不影响服务）")
            finally:
                app.state._warm_system_done = True

        async def _warm_caches() -> None:
            started = time.monotonic()
            # 先回填快照种子（系统轨道据此决定是否跳过冷建），
            # 再让媒体/模板/系统三轨并行。
            try:
                seed_report = await asyncio.to_thread(
                    _seed_from_snapshot, app)
            except Exception:
                logger.exception("预热快照种子回填失败（现场重算）")
                seed_report = {"snapshot": "miss"}
            system_task = asyncio.create_task(_warm_system_track())
            app.state._warm_system_task = system_task
            try:
                media_timings, status_timings, template_timings = \
                    await asyncio.gather(
                        asyncio.to_thread(
                            _warm_media_sync, app, seed_report,
                            warm_status=False),
                        asyncio.to_thread(_warm_status_sync, app),
                        asyncio.to_thread(
                            _warm_templates, app.state.templates))
                app.state.warm_timings = {
                    **(media_timings or {}), **(status_timings or {}),
                    **(template_timings or {})}
            except Exception:
                logger.exception("关键预热失败（首击走正常路径）")
            finally:
                app.state.warm_done_event.set()
            critical_ms = round((time.monotonic() - started) * 1000, 1)
            app.state.warm_timings["critical_ms"] = critical_ms
            logger.info(
                "启动关键预热完成 %.0fms：%s", critical_ms,
                app.state.warm_timings)
            # 搜索索引后台预建：关键预热完成后立即启动（与次要
            # 预热的延后窗口并行）。构建走只读连接+分片让步，
            # 不堵首击；首搜撞上时单飞等同一份结果。
            async def _warm_search_index_track() -> None:
                try:
                    timings = await asyncio.to_thread(
                        _warm_search_index_sync, app)
                    app.state.warm_timings.update(timings)
                    logger.info("搜索索引后台预建完成：%s", timings)
                except Exception:
                    logger.exception(
                        "搜索索引后台预建失败（首搜现场构建）")

            app.state._warm_search_index_task = asyncio.create_task(
                _warm_search_index_track())
            # 次要预热：网页列表响应预建（顺带算齐 API 分组变体）、
            # 海报墙复核（种子来自快照时强制重算
            # 一次，纠正关机前未及落盘的原地更新）、快照落盘。
            # 延后数秒启动：次要分组重算会占 DB 共享连接锁，
            # 先让首击窗口独占（关机补存兜底快照落盘）。
            await asyncio.sleep(3.0)
            try:
                def _warm_secondary() -> None:
                    runtime = getattr(app.state, "mediaserver", None)
                    user_id = None
                    if runtime is not None:
                        try:
                            user = runtime.default_media_user()
                            user_id = int(user["id"]) if user else None
                        except Exception:
                            user_id = None
                    from .mediaserver import web as media_web

                    app.state.warm_timings.update(
                        media_web.warm_list_cache(db, user_id))
                    if app.state.warm_timings.get("snapshot") == "hit":
                        if hasattr(db, "_poster_wall_cache"):
                            del db._poster_wall_cache
                        _dashboard_sync_data(db, settings)

                await asyncio.to_thread(_warm_secondary)
            except Exception:
                logger.exception("次要预热失败（不影响服务）")
            try:
                await system_task
            except Exception:
                pass
            try:
                await asyncio.to_thread(_save_warm_snapshot, app)
            except Exception:
                logger.exception("预热快照落盘失败（不影响服务）")

        app.state.warm_task = asyncio.create_task(_warm_caches())

        async def _warm_snapshot_refresh_loop() -> None:
            # 运行期节流重存：条目代际变化后把已刷新的缓存再落盘，
            # 使下一次重启大概率命中新鲜种子。
            while True:
                await asyncio.sleep(WARM_SNAPSHOT_REFRESH_SEC)
                try:
                    await asyncio.to_thread(
                        _save_warm_snapshot_if_changed, app)
                except Exception:
                    logger.exception("预热快照节流重存失败")

        app.state.warm_snapshot_task = asyncio.create_task(
            _warm_snapshot_refresh_loop())
        # 授权复验：启动 60 秒后首验，之后每 24 小时（±30 分钟抖动）
        from .license import license_reverify_loop

        app.state.license_task = asyncio.create_task(
            license_reverify_loop(license_manager, settings))
        # 媒体服务端监听（默认 8140）立即启动（不延迟）；
        # 开关关闭时不绑定端口（保存后重启生效，与设置页提示一致）。
        if mediaserver_runtime is not None and start_proxies \
                and sget_bool(settings, "media_server_enabled", True):
            try:
                await mediaserver_runtime.start()
                logger.info("媒体服务端监听已启动（端口 %s）",
                            getattr(mediaserver_runtime, "port", None))
            except Exception:
                logger.exception("媒体服务端启动失败")
        # 关键预热在监听就绪前完成（有界）：快照命中时约数百
        # 毫秒；未命中时预算内现场算齐，首击不再与预热竞跑。
        # 超预算则先放行监听，首击再有界等待（_await_warm）。
        budget = _warm_prelisten_budget()
        if budget > 0:
            deadline = time.monotonic() + budget
            if not app.state.warm_done_event.is_set():
                try:
                    await asyncio.wait_for(
                        app.state.warm_done_event.wait(), timeout=budget)
                except TimeoutError:
                    logger.info(
                        "关键预热未在监听预算 %.1fs 内完成，先放行监听"
                        "（首击有界等待）", budget)
            # 预算内再等系统状态轨道（与媒体并行，通常已完成；
            # 未完成也不超预算放行，仪表盘首击另有竞速兜底）
            system_task = getattr(app.state, "_warm_system_task", None)
            remaining = deadline - time.monotonic()
            if system_task is not None and not system_task.done() \
                    and remaining > 0:
                try:
                    await asyncio.wait_for(
                        asyncio.shield(system_task), timeout=remaining)
                except TimeoutError:
                    pass
        yield
        # 关机补存预热快照：代际有变化才重写，使下次重启命中
        # 新鲜种子（有界 2 秒，失败不阻塞关机）。
        warm_snapshot_task = getattr(app.state, "warm_snapshot_task", None)
        if warm_snapshot_task is not None and not warm_snapshot_task.done():
            warm_snapshot_task.cancel()
            try:
                await warm_snapshot_task
            except asyncio.CancelledError:
                pass
        warm_task = getattr(app.state, "warm_task", None)
        if warm_task is not None and not warm_task.done():
            warm_task.cancel()
            try:
                await warm_task
            except asyncio.CancelledError:
                pass
        index_task = getattr(app.state, "_warm_search_index_task", None)
        if index_task is not None and not index_task.done():
            index_task.cancel()
            try:
                await index_task
            except asyncio.CancelledError:
                pass
        try:
            await asyncio.wait_for(
                asyncio.to_thread(_save_warm_snapshot_if_changed, app),
                timeout=2.0)
        except Exception:
            logger.debug("关机补存预热快照未完成（下次启动现场重算）",
                         exc_info=True)
        if not delayed_task.done():
            delayed_task.cancel()
            try:
                await delayed_task
            except asyncio.CancelledError:
                pass
        discover_task = getattr(app.state, "discover_refresh_task", None)
        if discover_task is not None and not discover_task.done():
            discover_task.cancel()
            try:
                await discover_task
            except asyncio.CancelledError:
                pass
        backup_task = getattr(app.state, "backup_task", None)
        if backup_task is not None and not backup_task.done():
            backup_task.cancel()
            try:
                await backup_task
            except asyncio.CancelledError:
                pass
        license_task = getattr(app.state, "license_task", None)
        if license_task is not None and not license_task.done():
            license_task.cancel()
            try:
                await license_task
            except asyncio.CancelledError:
                pass
        try:
            from .http_pool import aclose_shared_clients

            await aclose_shared_clients()
        except Exception:
            logger.exception("共享 HTTP 客户端关闭失败")
        if mediaserver_runtime is not None:
            try:
                await mediaserver_runtime.stop()
            except Exception:
                logger.exception("媒体服务端停止失败")
        if playback_runtime is not None:
            try:
                await playback_runtime.stop()
            except Exception:
                logger.exception("播放运行时停止失败")
        if app.state.background_started:
            if tesee_runtime is not None:
                try:
                    tesee_runtime.stop()
                except Exception:
                    logger.exception("Tesee 追更调度停止失败")
            if mp_runtime is not None:
                try:
                    mp_runtime.stop()
                except Exception:
                    logger.exception("MP 调度停止失败")
        sync_stop.set()
        rapid_stop.set()
        if task is not None:
            task.cancel()
            try:
                await task
            except asyncio.CancelledError:
                pass
        coordinator = getattr(app.state, "archive_trigger", None)
        if coordinator is not None:
            try:
                await coordinator.stop()
            except Exception:
                logger.exception("归档触发协调器停止失败")

    app = FastAPI(title="Tesee", lifespan=lifespan)
    templates = Jinja2Templates(directory=str(TEMPLATES_DIR))
    templates.env.filters["ts"] = _fmt_ts

    app.state.db = db
    app.state.settings = settings
    app.state.cipher = cipher
    app.state.data_dir = data_path
    app.state.session_secret = session_secret
    app.state.templates = templates
    app.state.watcher_enabled = start_watcher
    app.state.last_poll = {"ts": "", "summary": "尚未运行", "ok": True}
    app.state.last_scan = None
    app.state.rapid_import_result = None
    app.state.tesee = tesee_runtime
    app.state.playback = playback_runtime
    app.state.mp = mp_runtime
    app.state.mediaserver = mediaserver_runtime
    # 归档触发协调器：定时轮询 / 手动运行统一入口
    from .archive_trigger import ArchiveTriggerCoordinator

    app.state.archive_trigger = ArchiveTriggerCoordinator(
        db, settings,
        runner=lambda task: _process_task(task, db, settings),
        license_manager=license_manager,
        media_runtime_getter=lambda: getattr(app.state, "mediaserver", None))
    # TG 收链接转存机器人：挂到既有 BotRunner 长轮询上（单轮询器）
    from .tg_link_bot import TgLinkBotService

    app.state.tg_link_bot = TgLinkBotService(
        db, settings,
        transfer_engine=getattr(tesee_runtime, "transfer_engine", None),
        archive_trigger=app.state.archive_trigger,
        hdhaven_direct=getattr(tesee_runtime, "hdhaven_direct", None),
        re0_direct=getattr(tesee_runtime, "re0_direct", None))
    _bot_runner = getattr(tesee_runtime, "bot_runner", None)
    if _bot_runner is not None:
        _bot_runner.services["link_bot"] = app.state.tg_link_bot
    app.state.ms_import_state = {}
    app.state.ms_import_report = None
    app.state.license_manager = license_manager
    app.state.license_task = None
    from .license import license_banner

    templates.env.globals["license_banner"] = license_banner
    from . import __version__ as _app_version

    templates.env.globals["app_version"] = _app_version
    app.state.proxies_enabled = bool(start_proxies)
    app.state.started_monotonic = time.monotonic()
    app.state.started_at = datetime.now().astimezone()
    app.state.discover_refresh_task = None
    app.state.background_started = False
    app.state.startup_delay = _startup_delay(startup_delay)
    # 启动预热状态（lifespan 内置位事件；未进 lifespan 时首击不等）
    app.state.warm_done_event = None
    app.state.warm_timings = {}
    app.state.warm_task = None
    app.state.warm_snapshot_task = None
    app.state._warm_system_seeded = False
    app.state._warm_system_done = True
    app.state._warm_system_task = None
    app.state._warm_snapshot_saved = None

    # 性能观测 / 登录限流 / 服务端会话（表幂等创建，兼容兜底 DB）
    from .perf import RequestMetrics, ensure_perf_tables
    from .security import LoginThrottle, SessionStore, ensure_security_tables

    ensure_perf_tables(db)
    ensure_security_tables(db)
    app.state.perf_metrics = RequestMetrics()
    app.state.login_throttle = LoginThrottle(db)
    app.state.session_store = SessionStore(db)
    app.state.backup_task = None

    app.add_middleware(AuthMiddleware)
    # 授权门控（在 Auth 之后执行：先登录校验，再授权校验）
    from .license import LicenseMiddleware

    app.add_middleware(LicenseMiddleware)

    # 友好错误页：/api/ 仍回 JSON，页面路径回 error.html（不回显堆栈）。
    from starlette.exceptions import HTTPException as StarletteHTTPException

    def _wants_json(request: Request) -> bool:
        return request.url.path.startswith("/api/") or \
            "application/json" in request.headers.get("accept", "")

    def _error_page(request: Request, status_code: int):
        try:
            return templates.TemplateResponse(
                request, "error.html",
                {"status_code": status_code, "error_message": ""},
                status_code=status_code)
        except Exception:
            return PlainTextResponse(
                "服务器内部错误" if status_code >= 500 else "请求未能完成",
                status_code=status_code)

    async def _http_exception_handler(request: Request, exc: StarletteHTTPException):
        if _wants_json(request):
            return JSONResponse({"detail": exc.detail}, status_code=exc.status_code,
                                headers=getattr(exc, "headers", None))
        resp = _error_page(request, exc.status_code)
        if getattr(exc, "headers", None):
            resp.headers.update(exc.headers)
        return resp

    async def _unhandled_exception_handler(request: Request, exc: Exception):
        logger.exception("未处理异常 %s %s", request.method, request.url.path)
        if _wants_json(request):
            return JSONResponse({"detail": "服务器内部错误"}, status_code=500)
        return _error_page(request, 500)

    app.add_exception_handler(StarletteHTTPException, _http_exception_handler)
    app.add_exception_handler(Exception, _unhandled_exception_handler)
    # 统一缓存头（HTML no-cache / API JSON private,no-cache；已有头不覆盖）。
    app.add_middleware(CacheHeadersMiddleware)
    # 慢请求观测（纯 ASGI 计时；超 2 秒落 slow_requests，全部请求进内存计数器）。
    from .perf import PerfMiddleware

    app.add_middleware(PerfMiddleware)
    # 安全响应头（nosniff/Referrer-Policy/X-Frame-Options/CSP）：
    # 位于 Auth 外层，登录重定向与错误页同样带头。
    from .security import SecurityHeadersMiddleware

    app.add_middleware(SecurityHeadersMiddleware)
    # gzip 压缩（HTML/JSON/静态资源；登录页同样受益）。
    # 最后添加即最外层，压缩全部响应；小于 500 字节不压缩。
    app.add_middleware(GZipMiddleware, minimum_size=500)
    app.include_router(router)
    # 授权：激活页 /license 与 /api/license/status
    from .license import router as _license_router

    app.include_router(_license_router)
    # 设置中心：/settings 分组页与各分组保存（旧 /settings 路由已迁出主 router）
    try:
        from .settings_center import router as _settings_center_router

        app.include_router(_settings_center_router)
    except Exception:
        logger.exception("设置中心路由加载失败")
    tesee_web = _load_tesee_web()
    if tesee_web is not None:
        app.include_router(tesee_web.router)
        app.include_router(tesee_web.oauth_router)
    # 播放（/playback）+ 账号中心（/accounts）+ 全局状态（/api/status）
    try:
        from .accounts import router as _accounts_router
        from .playback.web import router as _playback_router
        from .status import router as _status_router
        from .system_status import router as _system_status_router

        app.include_router(_playback_router)
        app.include_router(_accounts_router)
        app.include_router(_status_router)
        app.include_router(_system_status_router)
    except Exception:
        logger.exception("播放/账号/状态路由加载失败")
    # 媒体服务端 Web API（/media/api/*、/media/stream/*；页面路由在主 router）
    try:
        from .mediaserver.panel import router as _ms_panel_router
        from .mediaserver.web import router as _mediaserver_router

        app.include_router(_mediaserver_router)
        app.include_router(_ms_panel_router)
    except Exception:
        logger.exception("媒体服务端 Web 路由加载失败")
    # MP（发现/字幕/下载/缺集/助手，/mp/*）
    try:
        from .mp import models as _mp_models
        from .mp.web import router as _mp_router

        _mp_models.ensure_tables(db)
        app.include_router(_mp_router)
        from .pt.web import router as _pt_router

        app.include_router(_pt_router)
    except Exception:
        logger.exception("MP 路由加载失败")
    STATIC_DIR.mkdir(parents=True, exist_ok=True)
    app.mount("/static", _CachedStaticFiles(directory=str(STATIC_DIR)), name="static")
    return app


app = create_app(os.environ.get("MYMEDIA_DATA_DIR", "./data"))
