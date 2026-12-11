"""播放测试共享 fixtures：临时 DB/设置、假网盘。

由旧播放子系统 tests/conftest.py 移植：构造方式适配 Tesee 的
Database/SettingsStore 与 app.playback 子包路径。
"""

from __future__ import annotations

import json

import pytest

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.playback.cache import DirectUrlCache
from app.playback.drives.base import DirectUrl, DriveEntry, DriveError, FileRef
from app.playback.strm import default_mappings


@pytest.fixture()
def db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def settings(db, tmp_path):
    store = SettingsStore(db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


class FakeDrive:
    """可编程假网盘：files 为 {cloud_path: url}，fail 时抛 DriveError。"""

    def __init__(self, name="115", files=None, fail=False):
        self.name = name
        self.files = files or {}
        self.fail = fail
        self.resolve_calls = 0
        self.url_calls = 0
        self.last_ua = ""

    async def check_login(self):
        return {"ok": True, "configured": True, "message": "ok"}

    async def list_root(self):
        return [DriveEntry(id="1", name="媒体", is_dir=True)]

    async def resolve(self, cloud_path):
        self.resolve_calls += 1
        if self.fail:
            raise DriveError("模拟直链失败", kind="invalid")
        if cloud_path not in self.files:
            raise DriveError("未找到", kind="not_found")
        return FileRef(drive=self.name, cloud_path=cloud_path,
                       file_id="fid-1", pickcode="pc-1", name=cloud_path.rsplit("/", 1)[-1])

    async def direct_url(self, ref, ua=""):
        self.url_calls += 1
        self.last_ua = ua
        if self.fail:
            raise DriveError("模拟直链失败", kind="invalid")
        return DirectUrl(url=self.files[ref.cloud_path], ttl_seconds=1800)


@pytest.fixture()
def mappings() -> str:
    """默认 STRM 映射（115open / 光鸭云盘）的 JSON 串。"""
    return json.dumps(default_mappings(), ensure_ascii=False)


@pytest.fixture()
def make_cache(db):
    def _make():
        return DirectUrlCache(db, default_expire=1800)
    return _make
