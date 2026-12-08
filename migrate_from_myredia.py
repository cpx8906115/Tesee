#!/usr/bin/env python3
"""把旧版播放服务（myredia.db）的数据迁移进 Tesee（mymedia.db 的 redia_* 表）。

用法::

    python3 migrate_from_myredia.py \\
        --old-db /data/myredia.db --old-data-dir /data \\
        --new-db /data/mymedia.db --new-data-dir /data

行为：

- 业务表逐行搬运并保留原 id（INSERT OR REPLACE，幂等可重跑）：
  servers -> redia_servers、play_records -> redia_play_records、
  url_cache -> redia_url_cache。
- 设置（旧值经旧 cipher 解密、新 cipher 加密后写入新 settings）：
  - p115_cookie 与光鸭令牌组（guangya_access_token/refresh_token/
    token_expires_at/device_id/smid/phone）：旧值非空且新库为空时迁入
    （与秒传/追更共用同一会话，新库已有登录态不覆盖）；
  - ua_strategy/ua_fixed/url_cache_expire/drive_min_interval_sec/
    tg_notify_fail_302/tg_notify_proxy_start：旧值非空时覆盖；
  - tg_bot_token/tg_chat_id 以新库（Tesee）为准，不迁移；
  - web_username/web_password_hash/session_secret 不迁移（沿用 Tesee 登录）。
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
    ("servers", "redia_servers"),
    ("play_records", "redia_play_records"),
    ("url_cache", "redia_url_cache"),
]

SKIP_SETTINGS = {
    "web_username", "web_password_hash", "session_secret", "web_session_secret",
    "tg_bot_token", "tg_chat_id",
}

# 旧值非空且新库为空才迁入（登录态共用，新库已有不覆盖）
KEEP_NEW_IF_SET = {
    "p115_cookie",
    "guangya_access_token",
    "guangya_refresh_token",
    "guangya_token_expires_at",
    "guangya_device_id",
    "guangya_smid",
    "guangya_phone",
}

# 旧值非空时覆盖
OVERWRITE_IF_SET = {
    "ua_strategy",
    "ua_fixed",
    "url_cache_expire",
    "drive_min_interval_sec",
    "tg_notify_fail_302",
    "tg_notify_proxy_start",
}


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
    return counts


def _new_is_set(settings: SettingsStore, key: str) -> bool:
    """新库该键是否已有非空有效值（落库原值判断，不受默认值回落影响）。"""
    raw = settings._raw(key)
    if raw is None:
        return False
    return bool(settings._decrypt(raw).strip())


def migrate_settings(old: sqlite3.Connection, old_cipher: CredentialCipher,
                     settings: SettingsStore, dry_run: bool) -> list[str]:
    migrated: list[str] = []
    for row in _old_rows(old, "settings"):
        key = str(row.get("key") or "")
        raw = str(row.get("value") or "")
        if not key or key in SKIP_SETTINGS:
            continue
        if key not in KEEP_NEW_IF_SET and key not in OVERWRITE_IF_SET:
            continue
        if old_cipher.is_encrypted(raw):
            try:
                value = old_cipher.decrypt_value(raw)
            except ValueError:
                print(f"警告：设置 {key} 解密失败，已跳过（不打印值）")
                continue
        else:
            value = raw
        if not str(value).strip():
            continue
        if key in KEEP_NEW_IF_SET and _new_is_set(settings, key):
            continue
        migrated.append(key)
        if dry_run:
            continue
        if is_sensitive_key(key):
            settings.set_secret(key, value)
        else:
            settings.set(key, value)
        # 光鸭 access_token 同步镜像键（Tesee 客户端双写惯例）
        if key == "guangya_access_token":
            settings.set_secret("guangya_token", value)
    return migrated


def main() -> int:
    parser = argparse.ArgumentParser(description="旧版播放服务数据迁移到 Tesee")
    parser.add_argument("--old-db", required=True, help="旧 myredia.db 路径")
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
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
