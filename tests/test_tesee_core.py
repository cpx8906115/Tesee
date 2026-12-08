"""核心层测试：errors / crypto / db / config / models / clients.common。"""

import asyncio
import os
import stat
import time

import pytest

from app.tesee.clients.common import (
    RateLimiter,
    ResourceCandidate,
    mask_secret,
    normalize_title,
    parse_size_to_bytes,
    redact_secrets,
    resolution_rank,
)
from app.config import MASK, SettingsStore, is_sensitive_key
from app.crypto import CredentialCipher
from app.db import Database
from app.tesee.errors import ClientError, classify_exception, classify_http_status, http_error
from app.tesee import models


@pytest.fixture()
def db(tmp_path):
    database = Database(tmp_path / "test.db")
    database.init()
    return database


@pytest.fixture()
def store(db, tmp_path):
    cipher = CredentialCipher(tmp_path / "data")
    return SettingsStore(db, cipher)


# ---------------------------------------------------------------- errors
def test_classify_http_status():
    assert classify_http_status(401) == ("auth", False)
    assert classify_http_status(403) == ("auth", False)
    assert classify_http_status(429) == ("throttle", True)
    assert classify_http_status(404) == ("invalid", False)
    assert classify_http_status(500) == ("network", True)
    assert classify_http_status(None) == ("network", True)
    assert classify_http_status(200, "请输入验证码") == ("manual", False)
    assert classify_http_status(200, "请求过于频繁") == ("throttle", True)
    assert classify_http_status(200, "登录已过期") == ("auth", False)


def test_client_error_defaults():
    err = ClientError("boom", kind="network")
    assert err.retryable is True
    err = ClientError("boom", kind="weird-kind")
    assert err.kind == "unknown"
    assert http_error(429).kind == "throttle"
    assert classify_exception(TimeoutError()).kind == "network"
    assert classify_exception(ClientError("x", kind="auth")).kind == "auth"


# ---------------------------------------------------------------- crypto
def test_cipher_roundtrip_and_permissions(tmp_path):
    cipher = CredentialCipher(tmp_path / "data")
    secret = "test-secret-000"
    encrypted = cipher.encrypt_value(secret)
    assert encrypted.startswith("enc:")
    assert secret not in encrypted
    assert cipher.decrypt_value(encrypted) == secret
    assert cipher.is_encrypted(encrypted)
    assert cipher.decrypt_value("") == ""
    assert cipher.decrypt_value(None) == ""
    assert cipher.decrypt_value("plain") == "plain"  # 明文存量原样返回
    assert cipher.encrypt_value("") == ""
    mode = stat.S_IMODE(os.stat(tmp_path / "data" / "secret.key").st_mode)
    assert mode == 0o600
    # 同一目录新建实例复用同一密钥
    cipher2 = CredentialCipher(tmp_path / "data")
    assert cipher2.decrypt_value(encrypted) == secret


def test_cipher_bad_token():
    cipher = CredentialCipher.__new__(CredentialCipher)
    from cryptography.fernet import Fernet

    cipher._fernet = Fernet(Fernet.generate_key())
    with pytest.raises(ValueError):
        cipher.decrypt_value("enc:not-a-real-token")
    assert cipher.try_decrypt_value("enc:not-a-real-token") == ""


# ---------------------------------------------------------------- db/models
def test_db_init_creates_tesee_tables_and_rule_defaults(db):
    # 融入后 Database 无 schema_version()，且 db.init() 不再种入默认规则
    # （规则由迁移搬运）；等价断言：tesee_* 表齐全、空库规则为空、
    # 新建规则的列默认值与原种子规则一致、init 幂等不重复。
    tables = {
        row["name"]
        for row in db.query_all("SELECT name FROM sqlite_master WHERE type='table'")
    }
    assert {
        "tesee_sub_rules", "tesee_subs", "tesee_sub_seen", "tesee_unlock_log",
        "tesee_transfers", "tesee_checkin_log", "tesee_radar_state",
        "tesee_tg_state", "tesee_tasks", "tesee_app_logs",
    } <= tables
    assert models.list_rules(db) == []
    models.create_rule(db, name="电影规则", media_type="movie")
    models.create_rule(db, name="剧集规则", media_type="tv", target_res="1080p")
    rules = models.list_rules(db)
    assert [r.name for r in rules] == ["电影规则", "剧集规则"]
    assert all(r.pans == "guangya" and r.auto_unlock and r.auto_transfer for r in rules)
    assert rules[1].target_res == "1080p"
    db.init()  # 幂等，不重复
    assert len(models.list_rules(db)) == 2


def test_sub_crud_and_seen(db):
    # 融入后无种子规则，先建一条剧集规则（原测试取种子规则 [1]）
    rule_id = models.create_rule(db, name="剧集规则", media_type="tv", target_res="1080p")
    sub_id = models.create_sub(db, title="测试剧", media_type="tv", tmdb_id="123", rule_id=rule_id)
    sub = models.get_sub(db, sub_id)
    assert sub.title == "测试剧" and sub.enabled and sub.state == "following"
    models.update_sub(db, sub_id, state="done", state_reason="已完结", enabled=False)
    sub = models.get_sub(db, sub_id)
    assert sub.state == "done" and not sub.enabled
    assert models.list_subs(db, enabled_only=True) == []

    seen_id = models.record_seen(
        db, sub_id, source="jying", slug="abc", episode_range="第1-5集", link="https://x/s/1"
    )
    assert models.has_seen(db, sub_id, link="https://x/s/1")
    assert models.has_seen(db, sub_id, source="jying", slug="abc")
    assert not models.has_seen(db, sub_id, source="jying", slug="other")
    # 重复记录返回已有 id
    assert models.record_seen(db, sub_id, link="https://x/s/1") == seen_id
    assert len(models.list_seen(db, sub_id)) == 1

    models.delete_sub(db, sub_id)
    assert models.get_sub(db, sub_id) is None
    assert models.list_seen(db, sub_id) == []  # 级联删除


def test_logs_transfers_checkin_state(db):
    sub_id = models.create_sub(db, title="电影A", media_type="movie")
    unlock_id = models.add_unlock_log(
        db, source="hdhaven", sub_id=sub_id, title="电影A", pan_type="guangya",
        points_before=100, points_after=95, status="ok",
    )
    transfer_id = models.add_transfer(
        db, unlock_id=unlock_id, pan="guangya", share_url="https://www.guangyapan.com/s/X",
        target_dir="来自：分享", status="pending",
    )
    models.update_transfer(db, transfer_id, status="ok", detail="已落地")
    transfers = models.list_transfers(db)
    assert transfers[0].status == "ok" and transfers[0].unlock_id == unlock_id

    models.add_checkin(db, site="hdhaven", ok=True, points=5, total=105)
    assert models.has_checkin(db, "hdhaven")
    assert models.latest_checkin_total(db, "hdhaven") == 105

    models.set_radar_last_id(db, "testchannel", 42)
    assert models.get_radar_last_id(db, "testchannel") == 42
    assert models.get_radar_last_id(db, "nope") == 0

    models.set_tg_state(db, "last_update_id", 7)
    assert models.get_tg_state(db, "last_update_id") == "7"

    models.set_task(db, "subs", last_run="2026-12-07T00:00:00+00:00", ok=True, message="done")
    models.set_task(db, "subs", ok=False)
    task = models.get_task(db, "subs")
    assert task.ok is False and task.message == "done"  # 未传字段保留

    models.add_log(db, "INFO", "test", "hello")
    models.add_log(db, "ERROR", "test", "bad")
    assert len(models.list_logs(db)) == 2
    assert len(models.list_logs(db, level="error")) == 1

    stats = models.dashboard_stats(db)
    assert stats["subs_total"] == 1
    assert stats["transfers_ok"] == 1
    assert stats["points"]["hdhaven"] == 105
    assert stats["recent_transfers"][0]["pan"] == "guangya"


def test_rule_crud(db):
    rule_id = models.create_rule(db, name="自定义", media_type="movie", max_points=10, free_only=True)
    rule = models.get_rule(db, rule_id)
    assert rule.max_points == 10 and rule.free_only
    models.update_rule(db, rule_id, pans="115,guangya", bogus_column="x")
    assert models.get_rule(db, rule_id).pans == "115,guangya"
    models.delete_rule(db, rule_id)
    assert models.get_rule(db, rule_id) is None


# ---------------------------------------------------------------- config
def test_settings_defaults_and_types(store):
    assert store.get_int("subs_poll_interval_sec") == 1800
    assert store.get_int("radar_poll_interval_sec") == 1200
    assert store.get("guangya_target_dir") == "来自：分享"
    assert store.get("web_username") == ""
    store.set("subs_poll_interval_sec", 900)
    assert store.get_int("subs_poll_interval_sec") == 900
    store.set("emby_enabled", True)
    assert store.get_bool("emby_enabled") is True
    store.set_json("radar_channels", ["a", "b"])
    assert store.get_json("radar_channels") == ["a", "b"]
    assert store.get_json("missing", default=[]) == []


def test_settings_sensitive_masking(store, db):
    assert is_sensitive_key("tg_bot_token")
    assert is_sensitive_key("tmdb_api_key")
    assert not is_sensitive_key("web_username")
    store.set_secret("tg_bot_token", "123:abc")
    assert store.get_secret("tg_bot_token") == "123:abc"
    raw = db.query_one("SELECT value FROM settings WHERE key='tg_bot_token'")["value"]
    assert raw.startswith("enc:") and "123:abc" not in raw
    public = store.all_public()
    assert public["tg_bot_token"] == MASK
    assert public["web_username"] == ""
    assert public["hdhaven_password"] == ""  # 未设置的敏感项为空而非掩码
    assert store.is_set("tg_bot_token")


# ---------------------------------------------------------------- common
def test_parse_size_to_bytes():
    assert parse_size_to_bytes("1KB") == 1024
    assert parse_size_to_bytes("1.5GB") == int(1.5 * 1024**3)
    assert parse_size_to_bytes("500 MB") == 500 * 1024**2
    assert parse_size_to_bytes("2GiB") == 2 * 1024**3
    assert parse_size_to_bytes("约 3.2G") == int(3.2 * 1024**3)
    assert parse_size_to_bytes(2048) == 2048
    assert parse_size_to_bytes("") == 0
    assert parse_size_to_bytes("未知") == 0


def test_resolution_rank():
    assert resolution_rank("2160p") == 2160
    assert resolution_rank("4K") == 2160
    assert resolution_rank("1080P") == 1080
    assert resolution_rank("720p") == 720
    assert resolution_rank("蓝光") == 1080
    assert resolution_rank("") == 0
    assert resolution_rank("1080p") > resolution_rank("720p")


def test_normalize_title():
    assert normalize_title("The  Matrix: Reloaded!") == "thematrixreloaded"
    assert normalize_title("【示例动画】 第 二 季") == "示例动画第二季"
    assert normalize_title(None) == ""


def test_redact_and_mask():
    assert "abc123" not in redact_secrets("token=abc123 done")
    assert mask_secret("x") == MASK
    assert mask_secret("") == ""


def test_candidate_defaults():
    cand = ResourceCandidate(source="jying", slug="s1", title="t")
    assert cand.points == 0 and cand.is_free
    assert cand.dedupe_key() == ("jying", "s1")
    cand2 = ResourceCandidate(source="jying", slug="s2", title="t", points=5, needs_unlock=True)
    assert not cand2.is_free


def test_rate_limiter():
    async def run():
        limiter = RateLimiter(0.05)
        start = time.monotonic()
        await limiter.acquire()
        await limiter.acquire()
        await limiter.acquire()
        return time.monotonic() - start

    elapsed = asyncio.run(run())
    assert elapsed >= 0.09  # 后两次各等约 0.05
