"""A5 清理针对性测试：log_level 接线、导出排除、qB 重试上限、
sync_runs 启动标记、共享实现一致性。"""
from __future__ import annotations

import logging
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database, create_sync_run, create_sync_task, get_sync_run


@pytest.fixture()
def env(tmp_path):
    db = Database(tmp_path / "test.db")
    db.init()
    settings = SettingsStore(db, CredentialCipher(tmp_path))
    return db, settings


def test_apply_log_level_and_httpx_noise():
    from app.logredact import apply_log_level

    try:
        assert apply_log_level("warning") == "WARNING"
        assert logging.getLogger("mymedia").level == logging.WARNING
        assert logging.getLogger("httpx").level == logging.WARNING
        assert apply_log_level("DEBUG") == "DEBUG"
        assert logging.getLogger("httpx").level == logging.DEBUG
        assert apply_log_level("bogus") == "INFO"
        assert logging.getLogger("httpx").level == logging.WARNING
    finally:
        apply_log_level("INFO")


def test_export_excludes_runtime_and_machine_keys(env):
    from app.settings_center import _EXPORT_EXCLUDED, build_export

    _db, settings = env
    for key in ("media_server_id", "license_token", "staging_last_result",
                "tg_link_bot_recent", "image_stats_cache"):
        settings.set(key, "x")
    doc = build_export(settings)
    assert not (set(doc["settings"]) & _EXPORT_EXCLUDED)
    assert len(_EXPORT_EXCLUDED) == 23  # 原 4 + 新增 19


def test_mark_interrupted_sync_runs(env):
    from app.syncer import mark_interrupted_sync_runs

    db, _settings = env
    task_id = create_sync_task(db, name="t", media_dir="/m", strm_dir="/s")
    run_id = create_sync_run(db, task_id)
    assert mark_interrupted_sync_runs(db) == 1
    row = get_sync_run(db, run_id)
    assert row["status"] == "interrupted"
    assert row["finished_at"] and "中断" in row["error"]
    assert mark_interrupted_sync_runs(db) == 0


async def test_qb_archive_retry_cap_and_alert(env, tmp_path, monkeypatch):
    from app.mp import downloads, models
    from mp_helpers import FakeQB, make_torrent

    db, settings = env
    settings.set("qb_archive_enabled", "1")
    settings.set("qb_archive_retry_max", "2")
    alerts = []

    async def fake_notify(_settings, event, text):
        alerts.append((event, text))

    monkeypatch.setattr(downloads, "tg_notify", fake_notify)
    # 无归档任务 → failed；content_path 指向空目录
    empty = tmp_path / "empty"
    empty.mkdir()
    qb = FakeQB(torrents=[make_torrent(
        "h-cap", name="片", category="tesee", progress=1.0,
        content_path=str(empty))])

    s1 = await downloads.run_archive_monitor(db, settings, qb)
    log = models.get_download_archive_log(db, "h-cap")
    assert s1["failed"] == 1 and log["attempts"] == 1 and not alerts

    # 绕过 1 小时节流再跑：达上限告警一次
    db.execute("UPDATE mp_download_archive_log SET updated='2020-01-01T00:00:00+00:00'")
    s2 = await downloads.run_archive_monitor(db, settings, qb)
    log = models.get_download_archive_log(db, "h-cap")
    assert s2["failed"] == 1 and log["attempts"] == 2
    assert len(alerts) == 1 and "重试已达上限" in alerts[0][1]

    # 超限后停重试、不再告警
    db.execute("UPDATE mp_download_archive_log SET updated='2020-01-01T00:00:00+00:00'")
    s3 = await downloads.run_archive_monitor(db, settings, qb)
    assert s3["failed"] == 0 and s3["skipped_retry_cap"] == 1
    assert models.get_download_archive_log(db, "h-cap")["attempts"] == 2
    assert len(alerts) == 1


def test_attempts_column_migration(tmp_path):
    import sqlite3

    from app.mp import models

    path = tmp_path / "old.db"
    conn = sqlite3.connect(path)
    conn.execute(
        "CREATE TABLE mp_download_archive_log (id INTEGER PRIMARY KEY, "
        "hash TEXT UNIQUE, name TEXT, category TEXT, content_path TEXT, "
        "status TEXT, detail TEXT, created TEXT, updated TEXT)")
    conn.execute(
        "INSERT INTO mp_download_archive_log VALUES "
        "(1,'h','n','tesee','/x','failed','d','','')")
    conn.commit()
    conn.close()
    db = Database(path)
    log = models.get_download_archive_log(db, "h")
    assert log["attempts"] == 0


def test_shared_helpers_identity():
    from app import main, settings_center
    from app.passwords import hash_password, verify_password
    from app.pt.engine import PtCheckinEngine, PtSubsEngine
    from app.tesee.engine import subs, tracking, transfer

    assert main.hash_password is hash_password
    assert settings_center.verify_password is verify_password
    assert subs.res_rank is tracking.res_rank
    assert subs._parse_links is transfer._parse_links
    assert PtSubsEngine._site_client is PtCheckinEngine._site_client
