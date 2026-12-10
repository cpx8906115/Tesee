"""播放（redia）测试共享 fixtures：临时 DB/设置、假网盘、假 Emby。

由 MyRedia tests/conftest.py 移植：构造方式适配 Tesee 的
Database/SettingsStore 与 app.redia 子包路径。
"""

from __future__ import annotations

import pytest

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.redia.cache import DirectUrlCache
from app.redia.drives.base import DirectUrl, DriveEntry, DriveError, FileRef
from app.redia.playback import PlaybackResolver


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


class FakeEmby:
    def __init__(self, item):
        self.item = item

    async def get_item(self, item_id):
        return self.item

    async def resolve_user(self, token):
        return "tester" if token else ""


@pytest.fixture()
def make_resolver(settings, db):
    def _make(item, drives):
        cache = DirectUrlCache(db, default_expire=1800)
        return PlaybackResolver(settings, cache, drives=drives,
                                emby_client_factory=lambda server: FakeEmby(item))
    return _make


@pytest.fixture()
def emby_server():
    return {
        "id": 1,
        "name": "Emby",
        "kind": "emby",
        "backend_url": "http://127.0.0.1:8096",
        "listen_port": 8131,
        "emby_api_key": "test-key",
        "mappings_json": '[{"from": "/CloudNAS/115open/", "to": "", "drive": "115"},'
                         ' {"from": "/CloudNAS/光鸭云盘/", "to": "", "drive": "guangya"}]',
        "direct_enabled": 1,
        "fallback_proxy": 1,
        "enabled": 1,
    }
