"""日志与数据清理测试：保留期边界、逐项清理、日志截断/轮转、每日维护。"""

from __future__ import annotations

from datetime import datetime, timedelta, timezone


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
    # 直链缓存：过期删
    db.url_cache_set("k-old", "p115", "/a", "http://x", "ua", 60)
    db.execute("UPDATE url_cache SET expires_at=? WHERE cache_key='k-old'",
               (NOW - 10,))
    db.url_cache_set("k-new", "p115", "/b", "http://y", "ua", 3600)
    db.execute("UPDATE url_cache SET expires_at=? WHERE cache_key='k-new'",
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
    assert items["url_cache"]["count"] == 1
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
    assert results["url_cache"]["deleted"] == 1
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


def test_retention_tables_cleanup(ms_db, ms_settings, tmp_path):
    """sync_runs/settings_audit/settings_snapshots/tesee_tasks 90 天保留期。"""
    db = ms_db
    # sync_runs：旧删（含卡死 running）、新留
    db.execute("INSERT INTO sync_runs(task_id, started_at, status) "
               "VALUES (1, ?, 'running')", (_iso(100),))
    db.execute("INSERT INTO sync_runs(task_id, started_at, status) "
               "VALUES (1, ?, 'done')", (_iso(10),))
    # settings_audit：旧删、新留、心跳键存量（新）也删
    db.execute("INSERT INTO settings_audit(ts, key) VALUES (?, 'ai_model')",
               (_iso(100),))
    db.execute("INSERT INTO settings_audit(ts, key) VALUES (?, 'ai_model')",
               (_iso(10),))
    db.execute("INSERT INTO settings_audit(ts, key) "
               "VALUES (?, 'tg_link_bot_last_poll_at')", (_iso(1),))
    # settings_snapshots：旧删，但最新一份即使旧也保留（回滚入口）
    db.execute("INSERT INTO settings_snapshots(ts, source) VALUES (?, 'a')",
               (_iso(120),))
    db.execute("INSERT INTO settings_snapshots(ts, source) VALUES (?, 'b')",
               (_iso(110),))
    # tesee_tasks：last/next 均旧删；next 在未来留
    db.execute("INSERT INTO tesee_tasks(name, last_run, next_run) "
               "VALUES ('old_job', ?, ?)", (_iso(100), _iso(99)))
    db.execute("INSERT INTO tesee_tasks(name, last_run, next_run) "
               "VALUES ('live_job', ?, ?)", (_iso(100), _iso(-1)))

    items = {i["key"]: i for i in cleanup_inventory(
        db, tmp_path, ms_settings, now=NOW)}
    assert items["sync_runs"]["count"] == 1
    assert items["settings_audit"]["count"] == 2
    assert items["settings_snapshots"]["count"] == 1
    assert items["tesee_tasks"]["count"] == 1

    results = run_cleanup(db, tmp_path, ms_settings, now=NOW)
    assert results["sync_runs"]["deleted"] == 1
    assert results["settings_audit"]["deleted"] == 2
    assert results["settings_snapshots"]["deleted"] == 1
    assert results["tesee_tasks"]["deleted"] == 1
    assert [r["source"] for r in db.query_all(
        "SELECT source FROM settings_snapshots")] == ["b"]
    assert [r["name"] for r in db.query_all(
        "SELECT name FROM tesee_tasks")] == ["live_job"]
    assert db.query_all("SELECT COUNT(*) c FROM settings_audit")[0]["c"] == 1


def test_retention_zero_only_clears_heartbeat_audit(ms_db, ms_settings,
                                                   tmp_path):
    ms_settings.set("log_retention_days", "0")
    ms_db.execute("INSERT INTO settings_audit(ts, key) "
                  "VALUES (?, 'maintenance_last_run')", (_iso(1),))
    ms_db.execute("INSERT INTO settings_audit(ts, key) "
                  "VALUES (?, 'ai_model')", (_iso(100),))
    ms_db.execute("INSERT INTO sync_runs(task_id, started_at, status) "
                  "VALUES (1, ?, 'done')", (_iso(100),))
    results = run_cleanup(ms_db, tmp_path, ms_settings, now=NOW)
    assert results["settings_audit"]["deleted"] == 1
    assert "sync_runs" not in results
    left = {r["key"] for r in ms_db.query_all(
        "SELECT key FROM settings_audit")}
    assert "maintenance_last_run" not in left and "ai_model" in left
