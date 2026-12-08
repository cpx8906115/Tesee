#!/usr/bin/env python3
"""把旧版 Tesee（myhaven.db）的数据迁移进当前 Tesee（mymedia.db 的 tesee_* 表）。

用法::

    python3 migrate_from_tesee.py \
        --old-db /data/myhaven.db --old-data-dir /data \
        --new-db /data/mymedia.db --new-data-dir /data

行为：

- 业务表逐行搬运并保留原 id（INSERT OR REPLACE，幂等可重跑）：
  sub_rules/subs/sub_seen/unlock_log/transfers/checkin_log/
  radar_state/tg_state/tasks/app_logs -> 对应 tesee_* 表。
- 设置：旧值经旧 cipher 解密、新 cipher 加密后写入新 settings。
  优先级：TG（tg_bot_token/tg_chat_id/tg_allowed_user_ids）以 Tesee 为准；
  tmdb_api_key 与 p115_cookie 新库已有非空值时保留新值，否则取旧值；
  web_username/web_password_hash/session_secret 不迁移（沿用当前 Tesee 登录）。
  其余键旧值非空时覆盖。
- 凭据值永不打印；输出只有每张表的行数与迁移的设置键名。
- --dry-run 只报告将迁移的行数与键名，不写新库。
"""

from __future__ import annotations

import argparse
import sqlite3
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from app.config import SettingsStore, is_sensitive_key  # noqa: E402
from app.crypto import CredentialCipher  # noqa: E402
from app.db import Database  # noqa: E402

TABLE_MAP: list[tuple[str, str]] = [
    ("sub_rules", "tesee_sub_rules"),
    ("subs", "tesee_subs"),
    ("sub_seen", "tesee_sub_seen"),
    ("unlock_log", "tesee_unlock_log"),
    ("transfers", "tesee_transfers"),
    ("checkin_log", "tesee_checkin_log"),
    ("radar_state", "tesee_radar_state"),
    ("tg_state", "tesee_tg_state"),
    ("tasks", "tesee_tasks"),
    ("app_logs", "tesee_app_logs"),
]

SKIP_SETTINGS = {"web_username", "web_password_hash", "session_secret", "web_session_secret"}
TESEE_WINS = {"tg_bot_token", "tg_chat_id", "tg_allowed_user_ids"}
KEEP_NEW_IF_SET = {"tmdb_api_key", "p115_cookie"}

_DEFAULT_RULES = (
    ("电影规则", 1, "movie", ""),
    ("剧集规则", 2, "tv", "1080p"),
)


def _old_rows(old: sqlite3.Connection, table: str) -> list[dict]:
    exists = old.execute(
        "SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (table,)
    ).fetchone()
    if not exists:
        return []
    old.row_factory = sqlite3.Row
    return [dict(r) for r in old.execute(f"SELECT * FROM {table}")]


def _new_columns(db: Database, table: str) -> list[str]:
    return [r["name"] for r in db.query_all(f"PRAGMA table_info({table})")]


def migrate_tables(old: sqlite3.Connection, db: Database, dry_run: bool) -> dict[str, int]:
    counts: dict[str, int] = {}
    for old_table, new_table in TABLE_MAP:
        rows = _old_rows(old, old_table)
        counts[new_table] = len(rows)
        if dry_run or not rows:
            continue
        columns = [c for c in _new_columns(db, new_table) if c in rows[0]]
        if not columns:
            continue
        sql = (
            f"INSERT OR REPLACE INTO {new_table} ({', '.join(columns)}) "
            f"VALUES ({', '.join('?' for _ in columns)})"
        )
        db.executemany(sql, [[row.get(c) for c in columns] for row in rows])
    if not dry_run:
        count = db.query_one("SELECT COUNT(*) AS c FROM tesee_sub_rules")
        if count and int(count["c"]) == 0:
            for name, sort, media_type, target_res in _DEFAULT_RULES:
                db.execute(
                    "INSERT INTO tesee_sub_rules "
                    "(name, sort, enabled, media_type, pans, auto_unlock, "
                    " auto_transfer, target_res) VALUES (?, ?, 1, ?, 'guangya', 1, 1, ?)",
                    (name, sort, media_type, target_res),
                )
    return counts


TG_EVENT_SWITCHES = (
    "tg_notify_archive",
    "tg_notify_unlock",
    "tg_notify_transfer",
    "tg_notify_checkin",
    "tg_notify_fail_302",
    "tg_notify_proxy_start",
)


def migrate_settings(old: sqlite3.Connection, old_cipher: CredentialCipher,
                     settings: SettingsStore, dry_run: bool) -> list[str]:
    migrated: list[str] = []
    master_value = ""
    for row in _old_rows(old, "settings"):
        key = str(row.get("key") or "")
        raw = str(row.get("value") or "")
        if not key or key in SKIP_SETTINGS:
            continue
        if old_cipher.is_encrypted(raw):
            try:
                value = old_cipher.decrypt_value(raw)
            except ValueError:
                print(f"警告：设置 {key} 解密失败，已跳过（不打印值）")
                continue
        else:
            value = raw
        if key in KEEP_NEW_IF_SET:
            current = settings.get_secret(key) if is_sensitive_key(key) else settings.get(key)
            if str(current or "").strip():
                continue
        if key not in TESEE_WINS and not str(value).strip():
            continue
        if key == "tg_notify_enabled":
            master_value = str(value).strip()
        migrated.append(key)
        if dry_run:
            continue
        if is_sensitive_key(key):
            settings.set_secret(key, value)
        else:
            settings.set(key, value)
    # TG 分事件开关：旧总开关 tg_notify_enabled 映射为各开关默认值
    # （新库已单独设置过的开关不覆盖）。
    if master_value:
        for switch in TG_EVENT_SWITCHES:
            raw = settings._raw(switch)
            if raw is not None and settings._decrypt(raw).strip():
                continue
            migrated.append(switch)
            if not dry_run:
                settings.set(switch, master_value)
    return migrated


def main() -> int:
    parser = argparse.ArgumentParser(description="旧版 Tesee 数据迁移到当前 Tesee")
    parser.add_argument("--old-db", required=True, help="旧 myhaven.db 路径")
    parser.add_argument("--old-data-dir", required=True, help="旧数据目录（含 secret.key）")
    parser.add_argument("--new-db", required=True, help="新 mymedia.db 路径")
    parser.add_argument("--new-data-dir", required=True, help="新数据目录（含 secret.key）")
    parser.add_argument("--dry-run", action="store_true", help="只报告不写入")
    args = parser.parse_args()

    old_path = Path(args.old_db)
    if not old_path.exists():
        print(f"旧库不存在：{old_path}")
        return 2
    old = sqlite3.connect(f"file:{old_path}?mode=ro", uri=True)
    old_cipher = CredentialCipher(args.old_data_dir)
    db = Database(args.new_db)
    settings = SettingsStore(db, CredentialCipher(args.new_data_dir))

    counts = migrate_tables(old, db, args.dry_run)
    migrated_keys = migrate_settings(old, old_cipher, settings, args.dry_run)
    old.close()

    mode = "预演" if args.dry_run else "迁移"
    print(f"{mode}完成。表行数：")
    for table, count in counts.items():
        print(f"  {table}: {count}")
    print(f"设置键（{len(migrated_keys)}）：{', '.join(sorted(migrated_keys))}")
    if not args.dry_run:
        print(
            "门控状态：auto_unlock=%s unlock_daily_max=%s unlock_max_per_run=%s"
            % (settings.get("auto_unlock"), settings.get("unlock_daily_max"),
               settings.get("unlock_max_per_run"))
        )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
