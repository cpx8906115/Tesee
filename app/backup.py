"""整站备份包 .tesee-backup：导出 / 恢复 / 定时自动备份。

包结构（zip）：
- ``manifest.json``：{format, version, created_at, encrypted, app_version}
- ``db.sqlite3``：SQLite 在线备份 API 快照（一致性快照，不停服）
- ``settings.json``：设置导出 JSON（脱敏口径与设置中心导出一致；
  敏感键明文不进包，实际设置值由 DB 快照承载）
- ``secret.key``：凭据解密密钥，**仅整包加密时进包**。DB 里的敏感值
  是 Fernet 密文，密钥不在包内时换机恢复后凭据全部解不开（需重填）；
  明文包绝不携带密钥。恢复时旧密钥先留底到 backups/（0600）

口令加密：PBKDF2-HMAC-SHA256（260k 次）派生 Fernet 密钥，整包
（zip 字节）加密；文件头为魔数 + 16 字节盐 + Fernet 令牌。
未设口令时为明文 zip（UI 标注风险）。

恢复：解密 → 校验 manifest 与 DB 完整性 → 当前 DB 先快照到
``data/backups/pre-restore-<ts>.db`` → 替换 DB 文件 → 提示重启。
替换前关闭应用的共享连接并清理 WAL 边车文件，替换后重新 init
（建表幂等），运行中的进程可继续工作，但仍建议重启以刷新
运行时缓存（会话密钥等可能随备份变化）。

定时自动备份：每日 03:30（本地时间）写入 ``data/backups/``，
保留最近 7 份 ``auto-*``；口令取设置 ``backup_password``
（设了加密、未设明文）。成功后写 ``last_backup_at`` 设置。
启动时距上次备份超过 26 小时（或从未备份）立即补跑一轮，
避免停机/重启恰好错过 03:30 后长期无备份；失败发 TG 告警
（开关 tg_notify_backup，按日去重，见 main._backup_scheduler_loop）。
"""

from __future__ import annotations

import base64
import hashlib
import io
import json
import logging
import os
import secrets
import sqlite3
import zipfile
from datetime import datetime, time, timedelta, timezone
from pathlib import Path
from typing import Any
from .settings_util import sget as _settings_get
from .settings_util import sget_secret as _settings_get_secret, sset as _sset_util

logger = logging.getLogger("mymedia.backup")

BACKUP_FORMAT = "tesee-backup"
BACKUP_VERSION = 1
BACKUP_SUFFIX = ".tesee-backup"
_ENC_MAGIC = b"TESEE-BACKUP-ENC1\n"
_PBKDF2_ITER = 260_000
AUTO_BACKUP_TIME = time(3, 30)
AUTO_BACKUP_KEEP = 7
#: 启动补跑阈值：距上次备份超过该时长即视为过期（每日一备 + 2h 宽限）。
AUTO_BACKUP_OVERDUE_SEC = 26 * 3600


class BackupError(Exception):
    """备份/恢复失败（消息可直接展示给用户，不含凭据）。"""


def _utc_now_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def _stamp() -> str:
    return datetime.now().strftime("%Y%m%d-%H%M%S")


# ---------------------------------------------------------------------------
# 加密
# ---------------------------------------------------------------------------

def _derive_fernet(password: str, salt: bytes) -> Any:
    from cryptography.fernet import Fernet

    dk = hashlib.pbkdf2_hmac(
        "sha256", password.encode("utf-8"), salt, _PBKDF2_ITER, dklen=32)
    return Fernet(base64.urlsafe_b64encode(dk))


def _encrypt_package(zip_bytes: bytes, password: str) -> bytes:
    salt = secrets.token_bytes(16)
    token = _derive_fernet(password, salt).encrypt(zip_bytes)
    return _ENC_MAGIC + salt + token


def _decrypt_package(data: bytes, password: str | None) -> bytes:
    if not data.startswith(_ENC_MAGIC):
        return data
    if not password:
        raise BackupError("该备份包已加密，请输入备份口令")
    body = data[len(_ENC_MAGIC):]
    if len(body) <= 16:
        raise BackupError("备份包已损坏（加密段不完整）")
    salt, token = body[:16], body[16:]
    try:
        return _derive_fernet(password, salt).decrypt(token)
    except Exception as exc:
        raise BackupError("口令不正确或备份包已损坏") from exc


# ---------------------------------------------------------------------------
# DB 快照
# ---------------------------------------------------------------------------

def snapshot_db_bytes(db_path: str | Path) -> bytes:
    """用 SQLite backup API 生成一致性快照，返回字节（经临时文件落盘）。"""
    import tempfile

    with tempfile.TemporaryDirectory(prefix="tesee-backup-") as tmp:
        dest_path = Path(tmp) / "snapshot.db"
        snapshot_db_to(db_path, dest_path)
        return dest_path.read_bytes()


def snapshot_db_to(db_path: str | Path, dest_path: str | Path) -> Path:
    """用 SQLite backup API 把 DB 快照写到文件，返回目标路径。"""
    dest = Path(dest_path)
    dest.parent.mkdir(parents=True, exist_ok=True)
    source = sqlite3.connect(str(db_path), timeout=10.0)
    try:
        target = sqlite3.connect(str(dest))
        try:
            source.backup(target)
        finally:
            target.close()
    finally:
        source.close()
    return dest


def _validate_db_bytes(db_bytes: bytes) -> None:
    """校验快照是可用的 Tesee DB（完整性 + settings 表存在）。

    经临时文件打开校验：WAL 模式快照的 deserialize 在内存连接上
    会因缺 -wal 边车失败，落盘打开更稳妥。
    """
    if not db_bytes:
        raise BackupError("备份包缺少数据库快照")
    import tempfile

    with tempfile.TemporaryDirectory(prefix="tesee-backup-check-") as tmp:
        check_path = Path(tmp) / "check.db"
        check_path.write_bytes(db_bytes)
        conn = sqlite3.connect(str(check_path))
        try:
            row = conn.execute("PRAGMA integrity_check").fetchone()
            if not row or str(row[0]).lower() != "ok":
                raise BackupError("备份中的数据库完整性校验失败")
            found = conn.execute(
                "SELECT name FROM sqlite_master WHERE type='table' AND name='settings'"
            ).fetchone()
            if not found:
                raise BackupError("备份中的数据库缺少 settings 表，不是有效的 Tesee 备份")
        except BackupError:
            raise
        except Exception as exc:
            raise BackupError("备份中的数据库无法读取") from exc
        finally:
            conn.close()


# ---------------------------------------------------------------------------
# 导出 / 解析
# ---------------------------------------------------------------------------

def _validate_secret_key(key: bytes) -> bytes:
    """校验 Fernet 密钥形态（urlsafe b64 解码后 32 字节），返回规范化字节。"""
    candidate = key.strip()
    try:
        raw = base64.urlsafe_b64decode(candidate)
    except Exception as exc:
        raise BackupError("备份包 secret.key 损坏（非有效 Fernet 密钥）") from exc
    if len(raw) != 32:
        raise BackupError("备份包 secret.key 损坏（非有效 Fernet 密钥）")
    return candidate


def read_secret_key(data_dir: str | Path) -> bytes | None:
    """读取 data_dir/secret.key（不存在返回 None）。仅供备份打包内部使用。"""
    path = Path(data_dir) / "secret.key"
    try:
        if path.exists():
            return _validate_secret_key(path.read_bytes())
    except BackupError:
        logger.warning("secret.key 形态异常，备份将不包含密钥")
    except OSError:
        logger.warning("secret.key 读取失败，备份将不包含密钥")
    return None


def build_backup_package(db_path: str | Path, settings_export: dict[str, Any] | None,
                         password: str | None = None,
                         *, app_version: str = "",
                         secret_key: bytes | None = None) -> bytes:
    """构建备份包字节（password 非空时整包加密）。

    ``secret_key``（凭据解密密钥）只在整包加密时才进包：DB 快照里的
    敏感值是 Fernet 密文，没有密钥换机恢复后全部解不开；明文包绝不
    携带密钥（那等于把密文和钥匙放一起）。
    """
    db_bytes = snapshot_db_bytes(db_path)
    include_key = bool(password and secret_key)
    contents = ["manifest.json", "db.sqlite3", "settings.json"]
    if include_key:
        contents.append("secret.key")
    manifest = {
        "format": BACKUP_FORMAT,
        "version": BACKUP_VERSION,
        "created_at": _utc_now_iso(),
        "encrypted": bool(password),
        "app_version": app_version,
        "includes_secret_key": include_key,
        "contents": contents,
    }
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        zf.writestr("manifest.json", json.dumps(manifest, ensure_ascii=False, indent=2))
        zf.writestr("db.sqlite3", db_bytes)
        zf.writestr("settings.json", json.dumps(
            settings_export or {}, ensure_ascii=False, indent=2))
        if include_key:
            zf.writestr("secret.key", _validate_secret_key(secret_key))
    package = buffer.getvalue()
    if password:
        package = _encrypt_package(package, password)
    return package


def parse_backup_package(data: bytes, password: str | None = None) -> dict[str, Any]:
    """解密并校验备份包 → {manifest, db_bytes, settings}。失败抛 BackupError。"""
    if not data:
        raise BackupError("备份文件为空")
    zip_bytes = _decrypt_package(data, password)
    try:
        archive = zipfile.ZipFile(io.BytesIO(zip_bytes))
    except Exception as exc:
        raise BackupError("不是有效的 Tesee 备份包（zip 解析失败）") from exc
    names = set(archive.namelist())
    if "manifest.json" not in names or "db.sqlite3" not in names:
        raise BackupError("备份包缺少 manifest.json 或 db.sqlite3")
    try:
        manifest = json.loads(archive.read("manifest.json").decode("utf-8"))
    except Exception as exc:
        raise BackupError("备份包 manifest 损坏") from exc
    if not isinstance(manifest, dict) or manifest.get("format") != BACKUP_FORMAT:
        raise BackupError("不是 Tesee 备份包（format 不匹配）")
    if manifest.get("version") != BACKUP_VERSION:
        raise BackupError(f"备份版本不支持：{manifest.get('version')}")
    db_bytes = archive.read("db.sqlite3")
    _validate_db_bytes(db_bytes)
    settings_doc: dict[str, Any] = {}
    if "settings.json" in names:
        try:
            parsed = json.loads(archive.read("settings.json").decode("utf-8"))
            if isinstance(parsed, dict):
                settings_doc = parsed
        except Exception:
            settings_doc = {}
    secret_key: bytes | None = None
    if "secret.key" in names:
        secret_key = _validate_secret_key(archive.read("secret.key"))
    return {"manifest": manifest, "db_bytes": db_bytes, "settings": settings_doc,
            "secret_key": secret_key}


# ---------------------------------------------------------------------------
# 恢复
# ---------------------------------------------------------------------------

def restore_backup(data: bytes, password: str | None, db_path: str | Path,
                   backups_dir: str | Path, db: Any = None,
                   *, data_dir: str | Path | None = None) -> dict[str, Any]:
    """恢复备份：校验 → 当前 DB 快照留底 → 替换 DB 文件。

    ``db`` 为应用的 Database 对象时：替换前关闭其共享连接并清理
    WAL 边车，替换后重新 init。包内含 secret.key 且给了 ``data_dir``
    时一并恢复密钥（旧密钥先留底到 backups/，权限 0600）；运行中
    进程的 cipher 仍是旧密钥，恢复后必须重启才生效。返回
    {ok, pre_restore_path, manifest, secret_key_restored}。
    """
    parsed = parse_backup_package(data, password)
    target = Path(db_path)
    backups = Path(backups_dir)
    backups.mkdir(parents=True, exist_ok=True)
    pre_restore = backups / f"pre-restore-{_stamp()}.db"
    if target.exists():
        snapshot_db_to(target, pre_restore)
    secret_restored = False
    pre_restore_key = ""
    if parsed.get("secret_key") and data_dir is not None:
        key_path = Path(data_dir) / "secret.key"
        key_path.parent.mkdir(parents=True, exist_ok=True)
        if key_path.exists():
            pre_key = backups / f"pre-restore-secret-{_stamp()}.key"
            pre_key.write_bytes(key_path.read_bytes())
            os.chmod(pre_key, 0o600)
            pre_restore_key = str(pre_key)
        tmp_key = key_path.with_suffix(".restore-tmp")
        tmp_key.write_bytes(parsed["secret_key"])
        os.chmod(tmp_key, 0o600)
        os.replace(tmp_key, key_path)
        secret_restored = True
    tmp_path = target.with_suffix(".restore-tmp")
    tmp_path.write_bytes(parsed["db_bytes"])
    if db is not None:
        try:
            db.close()
        except Exception:
            logger.exception("恢复前关闭 DB 连接失败")
    for suffix in ("-wal", "-shm"):
        sidecar = Path(str(target) + suffix)
        try:
            sidecar.unlink(missing_ok=True)
        except Exception:
            pass
    os.replace(tmp_path, target)
    if db is not None:
        try:
            db.init()
        except Exception:
            logger.exception("恢复后 DB init 失败（重启后将自动建表）")
    logger.info("备份恢复完成，恢复前快照：%s", pre_restore.name)
    return {"ok": True, "pre_restore_path": str(pre_restore),
            "manifest": parsed["manifest"],
            "secret_key_restored": secret_restored,
            "pre_restore_secret_path": pre_restore_key}


# ---------------------------------------------------------------------------
# 自动备份
# ---------------------------------------------------------------------------

def next_auto_backup_run(now: datetime) -> datetime:
    """下一次自动备份时刻（每日 03:30 本地时间）。"""
    candidate = datetime.combine(now.date(), AUTO_BACKUP_TIME, tzinfo=now.tzinfo)
    if candidate <= now:
        candidate += timedelta(days=1)
    return candidate


def auto_backup_overdue(settings: Any, now: datetime | None = None) -> bool:
    """距上次备份（last_backup_at）是否已超过 26 小时。

    从未备份（键为空/非法）视为过期，启动补跑一轮；last_backup_at
    为 UTC ISO（run_auto_backup/手动导出写入），naive 值按 UTC 解。
    """
    raw = str(_settings_get(settings, "last_backup_at", "") or "").strip()
    if not raw:
        return True
    try:
        last = datetime.fromisoformat(raw.replace("Z", "+00:00"))
    except ValueError:
        return True
    if last.tzinfo is None:
        last = last.replace(tzinfo=timezone.utc)
    moment = now or datetime.now(timezone.utc)
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    return (moment - last).total_seconds() > AUTO_BACKUP_OVERDUE_SEC


def prune_auto_backups(backups_dir: str | Path, keep: int = AUTO_BACKUP_KEEP) -> int:
    """只保留最近 keep 份 auto-* 备份，返回删除数。"""
    backups = Path(backups_dir)
    if not backups.exists():
        return 0
    files = sorted(
        (p for p in backups.glob(f"auto-*{BACKUP_SUFFIX}") if p.is_file()),
        key=lambda p: p.name, reverse=True)
    removed = 0
    for stale in files[max(0, int(keep)):]:
        try:
            stale.unlink()
            removed += 1
        except Exception:
            logger.exception("过期自动备份删除失败：%s", stale.name)
    return removed


def _settings_set(settings: Any, key: str, value: str) -> None:
    _sset_util(settings, key, value, on_error="log", dict_mode="none")


def run_auto_backup(db_path: str | Path, data_dir: str | Path, settings: Any,
                    *, settings_export: dict[str, Any] | None = None,
                    app_version: str = "") -> dict[str, Any]:
    """执行一次自动备份：写 data/backups/auto-<ts>.tesee-backup 并轮转。

    口令取 backup_password 设置：设了加密、未设明文。成功后更新
    last_backup_at。失败抛 BackupError（调度方捕获记日志）。
    """
    backups_dir = Path(data_dir) / "backups"
    backups_dir.mkdir(parents=True, exist_ok=True)
    password = _settings_get_secret(settings, "backup_password").strip() or None
    package = build_backup_package(
        db_path, settings_export, password, app_version=app_version,
        secret_key=read_secret_key(data_dir))
    dest = backups_dir / f"auto-{_stamp()}{BACKUP_SUFFIX}"
    dest.write_bytes(package)
    prune_auto_backups(backups_dir)
    _settings_set(settings, "last_backup_at", _utc_now_iso())
    logger.info("自动备份完成：%s（%s）", dest.name, "加密" if password else "明文")
    return {"ok": True, "path": str(dest), "encrypted": bool(password),
            "includes_secret_key": bool(password and read_secret_key(data_dir)),
            "size": len(package)}


def list_backups(data_dir: str | Path) -> list[dict[str, Any]]:
    """data/backups 下的备份清单（新到旧），供设置页展示。"""
    backups_dir = Path(data_dir) / "backups"
    if not backups_dir.exists():
        return []
    out: list[dict[str, Any]] = []
    for path in sorted(backups_dir.glob(f"*{BACKUP_SUFFIX}"),
                       key=lambda p: p.name, reverse=True):
        try:
            stat = path.stat()
            head = path.read_bytes()[:len(_ENC_MAGIC)]
            out.append({
                "name": path.name,
                "size": stat.st_size,
                "modified_at": datetime.fromtimestamp(
                    stat.st_mtime, tz=timezone.utc).isoformat(timespec="seconds"),
                "encrypted": head == _ENC_MAGIC,
            })
        except Exception:
            continue
    return out
