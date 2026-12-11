"""播放表改名迁移（2026-12-11）：旧表名库打开后自动改名、数据保留、幂等。"""

from __future__ import annotations

import sqlite3

from app.db import Database

_OLD_SCHEMA = """
CREATE TABLE redia_servers (
    id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, kind TEXT DEFAULT 'emby',
    backend_url TEXT, listen_port INTEGER, emby_api_key TEXT DEFAULT '',
    mappings_json TEXT DEFAULT '[]', direct_enabled INTEGER DEFAULT 1,
    fallback_proxy INTEGER DEFAULT 1, enabled INTEGER DEFAULT 1,
    created TEXT, updated TEXT);
CREATE TABLE redia_play_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT, server_id INTEGER, item_id TEXT,
    item_name TEXT, user_name TEXT, client TEXT, result TEXT, drive TEXT,
    cloud_path TEXT, duration_ms INTEGER, error TEXT, created TEXT);
CREATE TABLE redia_url_cache (
    cache_key TEXT PRIMARY KEY, drive TEXT, cloud_path TEXT, url TEXT,
    ua TEXT, created TEXT, expires_at REAL);
CREATE INDEX idx_redia_play_created ON redia_play_records(created);
CREATE INDEX idx_redia_servers_enabled ON redia_servers(enabled);
"""


def _make_old_db(path):
    conn = sqlite3.connect(path)
    conn.executescript(_OLD_SCHEMA)
    conn.execute(
        "INSERT INTO redia_servers (id, name, kind, enabled) VALUES (1, 'Emby', 'emby', 0)")
    conn.execute(
        "INSERT INTO redia_play_records (id, item_id, item_name, result, drive,"
        " cloud_path, created) VALUES (5, '42', '测试电影', 'redirect', '115',"
        " '媒体/x.mkv', '2026-12-11T00:00:00+00:00')")
    conn.execute(
        "INSERT INTO redia_url_cache (cache_key, drive, cloud_path, url, ua,"
        " created, expires_at) VALUES ('k1', '115', '媒体/x.mkv',"
        " 'https://example.invalid/x', 'UA', '2026-12-11T00:00:00+00:00', 9999999999)")
    conn.commit()
    conn.close()


def _tables(db):
    return {r["name"] for r in db.query_all(
        "SELECT name FROM sqlite_master WHERE type='table'")}


def _indexes(db):
    return {r["name"] for r in db.query_all(
        "SELECT name FROM sqlite_master WHERE type='index'")}


def test_old_db_tables_renamed_data_kept(tmp_path):
    path = tmp_path / "mymedia.db"
    _make_old_db(path)
    db = Database(path)
    tables = _tables(db)
    assert "play_records" in tables and "url_cache" in tables
    assert "redia_play_records" not in tables
    assert "redia_url_cache" not in tables
    assert "redia_servers" not in tables
    records = db.list_play_records()
    assert len(records) == 1
    assert records[0]["id"] == 5 and records[0]["item_name"] == "测试电影"
    # 旧库缺列（prefetch_hit/cache_hit）由加列迁移补齐
    assert records[0]["cache_hit"] == 0
    cached = db.url_cache_get("k1")
    assert cached is not None and cached["drive"] == "115"
    indexes = _indexes(db)
    assert "idx_play_records_created_result" in indexes
    assert "idx_url_cache_expires" in indexes
    assert not any(name.startswith("idx_redia_") for name in indexes)
    counts = db.play_counts("2026-12-11T00:00:00+00:00")
    assert counts["total"] == 1 and counts["redirect"] == 1


def test_rename_migration_idempotent(tmp_path):
    path = tmp_path / "mymedia.db"
    _make_old_db(path)
    Database(path).close()
    db = Database(path)
    assert len(db.list_play_records()) == 1
    assert db.url_cache_get("k1") is not None
    assert "redia_servers" not in _tables(db)


def test_fresh_db_has_only_new_tables(tmp_path):
    db = Database(tmp_path / "fresh.db")
    tables = _tables(db)
    assert "play_records" in tables and "url_cache" in tables
    assert not any(name.startswith("redia_") for name in tables)
