"""migrate_from_tesee.py 专项：构造旧库样本，验证搬运、凭据重加密与幂等。"""

from __future__ import annotations

import sqlite3
import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from app.config import SettingsStore  # noqa: E402
from app.crypto import CredentialCipher  # noqa: E402
from app.db import Database  # noqa: E402

OLD_SCHEMA = """
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '', updated TEXT NOT NULL DEFAULT '');
CREATE TABLE sub_rules (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, sort INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1, media_type TEXT NOT NULL DEFAULT '', include_words TEXT NOT NULL DEFAULT '',
    exclude_words TEXT NOT NULL DEFAULT '', resolution TEXT NOT NULL DEFAULT '', uploader TEXT NOT NULL DEFAULT '',
    sources TEXT NOT NULL DEFAULT '', min_size TEXT NOT NULL DEFAULT '', max_size TEXT NOT NULL DEFAULT '',
    max_points INTEGER NOT NULL DEFAULT 0, free_only INTEGER NOT NULL DEFAULT 0, pans TEXT NOT NULL DEFAULT 'guangya',
    min_eps INTEGER NOT NULL DEFAULT 0, auto_unlock INTEGER NOT NULL DEFAULT 1, auto_transfer INTEGER NOT NULL DEFAULT 1,
    wait_upgrade INTEGER NOT NULL DEFAULT 0, target_res TEXT NOT NULL DEFAULT '');
CREATE TABLE subs (id INTEGER PRIMARY KEY AUTOINCREMENT, media_type TEXT NOT NULL DEFAULT 'tv', tmdb_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL, year TEXT NOT NULL DEFAULT '', poster_path TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1,
    rule_id INTEGER, pan_pref TEXT NOT NULL DEFAULT 'guangya', wait_upgrade INTEGER NOT NULL DEFAULT 0,
    target_res TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'following', state_reason TEXT NOT NULL DEFAULT '',
    last_check TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '');
CREATE TABLE sub_seen (id INTEGER PRIMARY KEY AUTOINCREMENT, sub_id INTEGER NOT NULL, source TEXT NOT NULL DEFAULT '',
    slug TEXT NOT NULL DEFAULT '', episode_range TEXT NOT NULL DEFAULT '', res TEXT NOT NULL DEFAULT '',
    size_text TEXT NOT NULL DEFAULT '', link_hash TEXT NOT NULL DEFAULT '', ts TEXT NOT NULL DEFAULT '');
CREATE TABLE unlock_log (id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '',
    sub_id INTEGER, title TEXT NOT NULL DEFAULT '', slug TEXT NOT NULL DEFAULT '', pan_type TEXT NOT NULL DEFAULT '',
    points_before INTEGER, points_after INTEGER, link TEXT NOT NULL DEFAULT '', episode_range TEXT NOT NULL DEFAULT '',
    size_text TEXT NOT NULL DEFAULT '', res TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '');
CREATE TABLE transfers (id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL DEFAULT '', unlock_id INTEGER,
    pan TEXT NOT NULL DEFAULT '', share_url TEXT NOT NULL DEFAULT '', target_dir TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '');
CREATE TABLE checkin_log (id INTEGER PRIMARY KEY AUTOINCREMENT, site TEXT NOT NULL, day TEXT NOT NULL DEFAULT '',
    ts TEXT NOT NULL DEFAULT '', ok INTEGER NOT NULL DEFAULT 0, points INTEGER NOT NULL DEFAULT 0,
    message TEXT NOT NULL DEFAULT '', total INTEGER NOT NULL DEFAULT 0);
CREATE TABLE radar_state (channel TEXT PRIMARY KEY, last_id INTEGER NOT NULL DEFAULT 0, updated TEXT NOT NULL DEFAULT '');
CREATE TABLE tg_state (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
CREATE TABLE tasks (name TEXT PRIMARY KEY, last_run TEXT NOT NULL DEFAULT '', next_run TEXT NOT NULL DEFAULT '',
    ok INTEGER NOT NULL DEFAULT 1, message TEXT NOT NULL DEFAULT '');
CREATE TABLE app_logs (id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL DEFAULT '', level TEXT NOT NULL DEFAULT 'INFO',
    source TEXT NOT NULL DEFAULT '', message TEXT NOT NULL DEFAULT '');
"""


@pytest.fixture()
def old_env(tmp_path: Path):
    old_dir = tmp_path / "old"
    old_dir.mkdir()
    cipher = CredentialCipher(old_dir)
    conn = sqlite3.connect(old_dir / "myhaven.db")
    conn.executescript(OLD_SCHEMA)
    conn.execute(
        "INSERT INTO sub_rules (id, name, sort, media_type, target_res) VALUES (5, '剧集规则', 2, 'tv', '1080p')")
    conn.execute(
        "INSERT INTO subs (id, media_type, tmdb_id, title, rule_id, state) VALUES (7, 'tv', '279923', '醉梦', 5, 'following')")
    conn.execute(
        "INSERT INTO unlock_log (id, ts, source, sub_id, title, points_before, points_after, status) "
        "VALUES (3, '2026-12-07T01:42:00+00:00', 'hdhaven', 7, '醉梦', 312, 312, 'ok')")
    conn.execute(
        "INSERT INTO transfers (id, ts, unlock_id, pan, share_url, status) "
        "VALUES (9, '2026-12-07T01:43:00+00:00', 3, 'guangya', 'https://example.invalid/s/x', 'ok')")
    conn.execute("INSERT INTO radar_state (channel, last_id) VALUES ('testchannel', 42)")
    settings = {
        "tg_bot_token": cipher.encrypt_value("old-tg-token-value"),
        "tg_chat_id": "123456789",
        "tmdb_api_key": cipher.encrypt_value("old-tmdb-key"),
        "p115_cookie": cipher.encrypt_value("UID=1_a; CID=b; SEID=c; KID=d"),
        "guangya_refresh_token": cipher.encrypt_value("old-gy-refresh"),
        "auto_unlock": "0",
        "unlock_daily_max": "0",
        "unlock_max_per_run": "3",
        "web_password_hash": "should-not-migrate",
    }
    for key, value in settings.items():
        conn.execute("INSERT INTO settings (key, value) VALUES (?, ?)", (key, value))
    conn.commit()
    conn.close()
    return old_dir


def _run_migrate(old_dir: Path, new_dir: Path, *extra: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        [sys.executable, str(ROOT / "migrate_from_tesee.py"),
         "--old-db", str(old_dir / "myhaven.db"), "--old-data-dir", str(old_dir),
         "--new-db", str(new_dir / "mymedia.db"), "--new-data-dir", str(new_dir), *extra],
        capture_output=True, text=True, cwd=ROOT, check=True,
    )


def test_migration_moves_rows_and_reencrypts(old_env: Path, tmp_path: Path):
    new_dir = tmp_path / "new"
    new_dir.mkdir()
    # 新库已有 tmdb key（应保留新值）与旧 TG token（应被 Tesee 覆盖）
    db = Database(new_dir / "mymedia.db")
    store = SettingsStore(db, CredentialCipher(new_dir))
    store.set_secret("tmdb_api_key", "new-tmdb-key")
    store.set_secret("tg_bot_token", "new-tg-token")
    db.close()

    result = _run_migrate(old_env, new_dir)
    assert "old-tg-token-value" not in result.stdout
    assert "old-gy-refresh" not in result.stdout

    db = Database(new_dir / "mymedia.db")
    store = SettingsStore(db, CredentialCipher(new_dir))
    assert db.query_one("SELECT title FROM tesee_subs WHERE id=7")["title"] == "醉梦"
    assert db.query_one("SELECT name FROM tesee_sub_rules WHERE id=5")["name"] == "剧集规则"
    unlock = db.query_one("SELECT points_before, points_after FROM tesee_unlock_log WHERE id=3")
    assert unlock == {"points_before": 312, "points_after": 312}
    assert db.query_one("SELECT status FROM tesee_transfers WHERE id=9")["status"] == "ok"
    assert db.query_one("SELECT last_id FROM tesee_radar_state WHERE channel='testchannel'")["last_id"] == 42
    # TG 以 Tesee 为准；TMDB 保留新值；115 cookie 取旧值；登录不迁移
    assert store.get_secret("tg_bot_token") == "old-tg-token-value"
    assert store.get("tg_chat_id") == "123456789"
    assert store.get_secret("tmdb_api_key") == "new-tmdb-key"
    assert store.get_secret("p115_cookie") == "UID=1_a; CID=b; SEID=c; KID=d"
    assert store.get_secret("guangya_refresh_token") == "old-gy-refresh"
    assert store.get("web_password_hash") == ""
    # 门控生产状态原样迁移
    assert store.get("auto_unlock") == "0"
    assert store.get("unlock_daily_max") == "0"
    assert store.get("unlock_max_per_run") == "3"
    # 密文可被新 cipher 解开（raw 以 enc: 存储）
    raw = db.query_one("SELECT value FROM settings WHERE key='tg_bot_token'")["value"]
    assert raw.startswith("enc:")
    db.close()


def test_migration_is_idempotent(old_env: Path, tmp_path: Path):
    new_dir = tmp_path / "new"
    new_dir.mkdir()
    _run_migrate(old_env, new_dir)
    _run_migrate(old_env, new_dir)
    db = Database(new_dir / "mymedia.db")
    assert db.query_one("SELECT COUNT(*) AS c FROM tesee_subs")["c"] == 1
    assert db.query_one("SELECT COUNT(*) AS c FROM tesee_unlock_log")["c"] == 1
    assert db.query_one("SELECT COUNT(*) AS c FROM tesee_transfers")["c"] == 1
    db.close()


def test_migration_dry_run_writes_nothing(old_env: Path, tmp_path: Path):
    new_dir = tmp_path / "new"
    new_dir.mkdir()
    result = _run_migrate(old_env, new_dir, "--dry-run")
    assert "预演完成" in result.stdout
    db = Database(new_dir / "mymedia.db")
    assert db.query_one("SELECT COUNT(*) AS c FROM tesee_subs")["c"] == 0
    db.close()
