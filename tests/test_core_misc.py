"""db / crypto / config / notify 的补充测试（全 mock，不联网）。"""

import asyncio
import os
import stat

import httpx
import pytest

from app.config import DEFAULT_SETTINGS, SettingsStore
from app.crypto import CredentialCipher
from app.db import (
    Database,
    add_history,
    create_task,
    delete_task,
    get_history,
    get_task,
    list_history,
    list_tasks,
    update_task,
)
from app.notify import emby_refresh, tg_send


def _run(coro):
    return asyncio.run(coro)


# -- db -------------------------------------------------------------------
def test_db_task_crud(tmp_path):
    db = Database(tmp_path / "t.db")
    task_id = create_task(
        db, name="a", watch_dir="/w", target_root="/m", strm_root="/s",
        category_rules=[{"media_type": "tv", "subdir": "电视剧"}],
        enabled=True, dry_run=True,
    )
    assert task_id > 0
    task = get_task(db, task_id)
    assert task["name"] == "a"
    assert task["enabled"] == 1
    assert '"subdir": "电视剧"' in task["category_rules"]
    assert update_task(db, task_id, dry_run=False) is True
    assert get_task(db, task_id)["dry_run"] == 0
    assert len(list_tasks(db)) == 1
    assert delete_task(db, task_id) is True
    assert get_task(db, task_id) is None


def test_db_history_crud(tmp_path):
    db = Database(tmp_path / "t.db")
    hid = add_history(
        db, task_id=1, source_path="/w/a.mkv", file_name="a.mkv",
        status="success", recognition_json={"confidence": 0.9},
        tmdb_id=123456, title="示例动画", season=1, episode=107,
        target_path="/m/a.mkv", strm_path="/s/a.strm", used_ai=1,
    )
    row = get_history(db, hid)
    assert row["status"] == "success"
    assert row["used_ai"] == 1
    assert "0.9" in row["recognition_json"]
    assert len(list_history(db, limit=5)) == 1


def test_db_memory_and_methods():
    db = Database(":memory:")
    db.execute("INSERT INTO settings (key, value, updated) VALUES (?, ?, ?)", ("k", "v", "t"))
    assert db.query_one("SELECT value FROM settings WHERE key=?", ("k",))["value"] == "v"
    assert db.query_all("SELECT * FROM settings")[0]["key"] == "k"
    tid = db.create_task(name="x")
    assert db.get_task(tid)["name"] == "x"
    db.close()


# -- crypto ---------------------------------------------------------------
def test_cipher_roundtrip_and_key_perms(tmp_path):
    cipher = CredentialCipher(tmp_path / "data")
    encrypted = cipher.encrypt_value("fake-secret-value")
    assert encrypted.startswith("enc:")
    assert "fake-secret-value" not in encrypted
    assert cipher.decrypt_value(encrypted) == "fake-secret-value"
    assert CredentialCipher.is_encrypted(encrypted) is True
    assert CredentialCipher.is_encrypted("plain") is False
    assert cipher.encrypt_value("") == ""
    assert cipher.decrypt_value("plain") == "plain"
    mode = stat.S_IMODE(os.stat(tmp_path / "data" / "secret.key").st_mode)
    assert mode == 0o600
    # 复用同一密钥文件可解密
    cipher2 = CredentialCipher(tmp_path / "data")
    assert cipher2.decrypt_value(encrypted) == "fake-secret-value"


def test_cipher_bad_token_raises():
    cipher = CredentialCipher.__new__(CredentialCipher)
    from cryptography.fernet import Fernet

    cipher._fernet = Fernet(Fernet.generate_key())
    with pytest.raises(ValueError):
        cipher.decrypt_value("enc:not-a-real-token")
    assert cipher.try_decrypt_value("enc:not-a-real-token") == ""


# -- config ---------------------------------------------------------------
def test_settings_defaults_and_plain(tmp_path):
    db = Database(tmp_path / "t.db")
    settings = SettingsStore(db)
    assert settings.get("ai_model") == ""
    assert settings.get("ai_base_url") == "https://api.openai.com/v1"
    assert settings.get("emby_url") == "http://127.0.0.1:8096"
    assert settings.get("nonexistent", "fallback") == "fallback"
    settings.set("ai_model", "other-model")
    assert settings.get("ai_model") == "other-model"
    assert settings.get_int("poll_interval_sec", 60) == 60
    assert DEFAULT_SETTINGS["max_files_per_run"] == "20"


def test_settings_secret_encrypted_at_rest(tmp_path):
    db = Database(tmp_path / "t.db")
    cipher = CredentialCipher(tmp_path / "data")
    settings = SettingsStore(db, cipher)
    settings.set_secret("tmdb_api_key", "fake-tmdb-key")
    raw = db.query_one("SELECT value FROM settings WHERE key=?", ("tmdb_api_key",))["value"]
    assert raw.startswith("enc:")
    assert "fake-tmdb-key" not in raw
    assert settings.get_secret("tmdb_api_key") == "fake-tmdb-key"
    assert settings.get("tmdb_api_key") == "fake-tmdb-key"
    public = settings.all_public()
    assert public["tmdb_api_key"] == "********"
    assert settings.is_set("tmdb_api_key") is True


def test_settings_session_secret_generated_and_stable(tmp_path):
    db = Database(tmp_path / "t.db")
    cipher = CredentialCipher(tmp_path / "data")
    settings = SettingsStore(db, cipher)
    secret = settings.get("session_secret")
    assert secret
    settings2 = SettingsStore(db, cipher)
    assert settings2.get("session_secret") == secret


# -- notify ---------------------------------------------------------------
def test_emby_refresh_ok_and_fail():
    def ok_handler(request: httpx.Request) -> httpx.Response:
        assert str(request.url) == "http://emby.invalid/emby/Library/Refresh"
        assert request.headers.get("x-emby-token") == "fake-token"
        return httpx.Response(204)

    def fail_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(500)

    async def main():
        client = httpx.AsyncClient(transport=httpx.MockTransport(ok_handler))
        assert await emby_refresh("http://emby.invalid", "fake-token", client=client) is True
        await client.aclose()
        client = httpx.AsyncClient(transport=httpx.MockTransport(fail_handler))
        assert await emby_refresh("http://emby.invalid", "fake-token", client=client) is False
        await client.aclose()

    _run(main())
    assert _run(emby_refresh("", "")) is False


def test_tg_send_ok_and_fail():
    def ok_handler(request: httpx.Request) -> httpx.Response:
        assert "sendMessage" in str(request.url)
        return httpx.Response(200, json={"ok": True, "result": {}})

    def fail_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"ok": False, "description": "bad"})

    async def main():
        client = httpx.AsyncClient(transport=httpx.MockTransport(ok_handler))
        assert await tg_send("fake-token", "12345", "hello", client=client) is True
        await client.aclose()
        client = httpx.AsyncClient(transport=httpx.MockTransport(fail_handler))
        assert await tg_send("fake-token", "12345", "hello", client=client) is False
        await client.aclose()

    _run(main())
    assert _run(tg_send("", "", "hello")) is False
