"""日志与数据清理测试：保留期边界、逐项清理、日志截断/轮转、每日维护。"""

from __future__ import annotations

import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest

from app.maintenance import (
    cleanup_inventory,
    log_files,
    maintenance_daily,
    retention_days,
    rotate_logs,
    run_cleanup,
)
from tests.test_mediaserver_helpers import ms_db, ms_settings  # noqa: F401

NOW = datetime(2026, 12, 10, 12, 0, tzinfo=timezone.utc).timestamp()


def _iso(days_ago: int) -> str:
    return (datetime.fromtimestamp(NOW, tz=timezone.utc)
            - timedelta(days=days_ago)).isoformat()


def _seed(db):
    # history：100 天前删、90 天前（恰截止日）留、10 天前留
    for days in (100, 90, 10):
        db.execute(
            "INSERT INTO history(task_id, file_name, status, created) "
            "VALUES (1, ?, 'success', ?)", (f"f{days}", _iso(days)))
    for days in (100, 10):
        db.execute(
            "INSERT INTO tesee_transfers(ts, pan, status) "
            "VALUES (?, 'p115', 'ok')", (_iso(days),))
    # staging：done 旧删、pending 旧不删、done 新留
    db.execute(
        "INSERT INTO staging_uploads(path, status, created_at) "
        "VALUES ('/s/old', 'done', ?)", (_iso(100),))
    db.execute(
        "INSERT INTO staging_uploads(path, status, created_at) "
        "VALUES ('/s/pend', 'pending', ?)", (_iso(100),))
    db.execute(
        "INSERT INTO staging_uploads(path, status, created_at) "
        "VALUES ('/s/new', 'done', ?)", (_iso(5),))
    # discover：过期删、未过期留
    db.execute(
        "INSERT INTO mp_discover_cache(cache_key, expires_at) "
        "VALUES ('old', ?)", (_iso(1),))
    db.execute(
        "INSERT INTO mp_discover_cache(cache_key, expires_at) "
        "VALUES ('new', ?)", (_iso(-1),))
    # redia 直链缓存：过期删
    db.redia_cache_set("k-old", "p115", "/a", "http://x", "ua", 60)
    db.execute("UPDATE redia_url_cache SET expires_at=? WHERE cache_key='k-old'",
               (NOW - 10,))
    db.redia_cache_set("k-new", "p115", "/b", "http://y", "ua", 3600)
    db.execute("UPDATE redia_url_cache SET expires_at=? WHERE cache_key='k-new'",
               (NOW + 3600,))


def test_inventory_preview_counts(ms_db, ms_settings, tmp_path):
    _seed(ms_db)
    (tmp_path / "app.log").write_bytes(b"x" * 100)
    items = {i["key"]: i for i in cleanup_inventory(
        ms_db, tmp_path, ms_settings, now=NOW)}
    assert items["history"]["count"] == 1  # 恰 90 天的保留
    assert items["transfers"]["count"] == 1
    assert items["staging"]["count"] == 1  # pending 不计
    assert items["discover_cache"]["count"] == 1
    assert items["redia_cache"]["count"] == 1
    assert items["log_files"]["bytes"] == 100


def test_run_cleanup_all(ms_db, ms_settings, tmp_path):
    _seed(ms_db)
    log = tmp_path / "app.log"
    log.write_bytes(b"x" * 100)
    results = run_cleanup(ms_db, tmp_path, ms_settings, now=NOW)
    assert results["history"]["deleted"] == 1
    assert results["transfers"]["deleted"] == 1
    assert results["staging"]["deleted"] == 1
    assert results["discover_cache"]["deleted"] == 1
    assert results["redia_cache"]["deleted"] == 1
    assert results["log_files"]["bytes"] == 100
    assert log.stat().st_size == 0
    left = ms_db.query_all("SELECT file_name FROM history ORDER BY id")
    assert [r["file_name"] for r in left] == ["f90", "f10"]
    staging = ms_db.query_all("SELECT path FROM staging_uploads ORDER BY id")
    assert [r["path"] for r in staging] == ["/s/pend", "/s/new"]


def test_run_cleanup_single_item(ms_db, ms_settings, tmp_path):
    _seed(ms_db)
    results = run_cleanup(
        ms_db, tmp_path, ms_settings, keys=["history"], now=NOW)
    assert set(results) == {"history"}
    assert ms_db.query_all("SELECT COUNT(*) c FROM tesee_transfers")[0]["c"] == 2


def test_retention_zero_disables_history_cleanup(ms_db, ms_settings, tmp_path):
    _seed(ms_db)
    ms_settings.set("log_retention_days", "0")
    assert retention_days(ms_settings) == 0
    items = {i["key"]: i for i in cleanup_inventory(
        ms_db, tmp_path, ms_settings, now=NOW)}
    assert items["history"]["count"] == 0
    results = run_cleanup(ms_db, tmp_path, ms_settings, now=NOW)
    assert "history" not in results
    assert ms_db.query_all("SELECT COUNT(*) c FROM history")[0]["c"] == 3
    # 过期缓存不受保留天数影响
    assert results["discover_cache"]["deleted"] == 1


def test_rotate_logs_keeps_tail(tmp_path):
    big = tmp_path / "big.log"
    big.write_bytes(b"a" * (11 * 1024 * 1024) + b"TAIL")
    small = tmp_path / "small.log"
    small.write_bytes(b"s" * 10)
    result = rotate_logs(tmp_path)
    assert result["rotated"] == 1
    assert big.stat().st_size == 1024 * 1024
    assert big.read_bytes().endswith(b"TAIL")
    assert small.stat().st_size == 10
    assert log_files(tmp_path) == [big, small]


def test_maintenance_daily(ms_db, ms_settings, tmp_path):
    _seed(ms_db)
    summary = maintenance_daily(ms_db, tmp_path, ms_settings, now=NOW)
    assert summary["cleanup"]["history"]["deleted"] == 1
    assert ms_settings.get("maintenance_last_run") == summary["ran_at"]
    assert "image_orphans" in summary
    # 日志文件不在每日清理的截断名单内（只轮转超限）
    log = tmp_path / "app.log"
    log.write_bytes(b"x" * 50)
    maintenance_daily(ms_db, tmp_path, ms_settings, now=NOW)
    assert log.stat().st_size == 50
