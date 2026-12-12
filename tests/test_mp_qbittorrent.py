"""MP 下载：qB 客户端 mock、tesee 分类写操作限定、完成自动归档。"""
from __future__ import annotations

import sys
from pathlib import Path

import httpx
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database, create_task
from app.mp import models
from app.mp.downloads import (
    ConfirmationRequired, NotTeseeTask, guarded_write, run_archive_monitor,
)
from app.mp.qbittorrent import QBError, QBittorrentClient
from app.tmdb import TMDBMatch
from mp_helpers import FakeQB, make_torrent


@pytest.fixture()
def env(tmp_path):
    db = Database(tmp_path / "test.db")
    settings = SettingsStore(db, CredentialCipher(tmp_path))
    return db, settings


def _qb_transport():
    calls = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append((request.method, request.url.path, request.content.decode(errors="ignore")))
        path = request.url.path
        if path.endswith("/auth/login"):
            return httpx.Response(200, text="Ok.")
        if path.endswith("/torrents/info"):
            return httpx.Response(200, json=[{
                "hash": "h1", "name": "片名", "progress": 0.5, "dlspeed": 100,
                "upspeed": 10, "state": "downloading", "category": "tesee",
                "save_path": "/dl", "content_path": "/dl/片名.mkv", "size": 1000, "eta": 60,
            }, {
                "hash": "h2", "name": "MP的任务", "progress": 1.0, "dlspeed": 0,
                "upspeed": 5, "state": "uploading", "category": "moviepilot",
                "save_path": "/dl", "content_path": "/dl/x", "size": 10, "eta": 0,
            }])
        # qB 5.x：pause/resume 已改名 stop/start，旧端点返回 404。
        if path.endswith("/torrents/add") or path.endswith("/torrents/stop") \
                or path.endswith("/torrents/start") \
                or path.endswith("/torrents/delete"):
            return httpx.Response(200, text="Ok.")
        return httpx.Response(404)

    return httpx.MockTransport(handler), calls


async def test_qb_login_list_add():
    transport, calls = _qb_transport()
    async with httpx.AsyncClient(transport=transport) as client:
        qb = QBittorrentClient("http://qb.local", "admin", "pw", client=client)
        torrents = await qb.list_torrents()
        assert len(torrents) == 2
        assert torrents[0]["progress_pct"] == 50.0 and torrents[0]["is_tesee"] is True
        assert torrents[1]["completed"] is True and torrents[1]["is_tesee"] is False
        await qb.add_magnet("magnet:?xt=urn:btih:abc", category="tesee", savepath="/dl")
        await qb.pause("h1")
        await qb.resume("h1")
    add_call = next(c for c in calls if c[1].endswith("/torrents/add"))
    assert "category=tesee" in add_call[2] and "magnet" in add_call[2]
    paths = [c[1] for c in calls]
    assert any(p.endswith("/torrents/stop") for p in paths)
    assert any(p.endswith("/torrents/start") for p in paths)
    assert not any(p.endswith(("/torrents/pause", "/torrents/resume")) for p in paths)


async def test_qb_pause_resume_fallback_to_4x_endpoints():
    """qB 4.x 无 stop/start（404）时回退 pause/resume。"""
    calls = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(request.url.path)
        path = request.url.path
        if path.endswith("/auth/login"):
            return httpx.Response(200, text="Ok.")
        if path.endswith(("/torrents/pause", "/torrents/resume")):
            return httpx.Response(200, text="Ok.")
        return httpx.Response(404)

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        qb = QBittorrentClient("http://qb.local", "admin", "pw", client=client)
        await qb.pause("h1")
        await qb.resume("h1")
    assert calls == [
        "/api/v2/auth/login", "/api/v2/torrents/stop", "/api/v2/torrents/pause",
        "/api/v2/torrents/start", "/api/v2/torrents/resume",
    ]


async def test_qb_login_failure():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, text="Fails.")

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        qb = QBittorrentClient("http://qb.local", "a", "b", client=client)
        with pytest.raises(QBError, match="登录失败"):
            await qb.list_torrents()


async def test_guarded_write_category_and_confirm():
    qb = FakeQB(torrents=[
        make_torrent("h-tesee", category="tesee"),
        make_torrent("h-mp", category="moviepilot"),
    ])
    with pytest.raises(NotTeseeTask):
        await guarded_write(qb, "h-mp", "pause", confirm=True)
    with pytest.raises(ConfirmationRequired):
        await guarded_write(qb, "h-tesee", "delete", confirm=False)
    assert qb.actions == []
    await guarded_write(qb, "h-tesee", "pause", confirm=True)
    assert qb.actions == [("pause", "h-tesee")]
    await guarded_write(qb, "h-tesee", "delete", confirm=True, delete_files=True)
    assert ("delete", "h-tesee", True) in qb.actions


class _FakeCoreTMDB:
    def __init__(self, api_key=""):
        self.api_key = api_key

    async def search_movie(self, title, year=None):
        return [TMDBMatch(id=4242, title="测试电影", original_title="Test Movie",
                          year=2024, media_type="movie", popularity=10.0)]

    async def search_tv(self, title, year=None):
        return []

    async def get_movie(self, tmdb_id):
        return TMDBMatch(id=4242, title="测试电影", year=2024, media_type="movie")

    async def get_tv(self, tmdb_id):
        return None


async def test_archive_monitor_archives_completed(env, tmp_path):
    db, settings = env
    download_dir = tmp_path / "downloads"
    download_dir.mkdir()
    media_file = download_dir / "Test.Movie.2024.1080p.mkv"
    media_file.write_bytes(b"video-content")
    target_root = tmp_path / "media"
    strm_root = tmp_path / "strm"
    create_task(db, name="归档任务", watch_dir=str(download_dir),
                target_root=str(target_root), strm_root=str(strm_root),
                enabled=1, dry_run=0, use_ai=0)
    settings.set("qb_archive_enabled", "1")
    settings.set("qb_download_dir", str(download_dir))

    qb = FakeQB(torrents=[make_torrent(
        "h-done", name="Test.Movie.2024", category="tesee",
        progress=1.0, content_path=str(media_file))])
    summary = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB())
    assert summary["archived"] == 1, summary
    # 原件保留（qB 继续做种），目标文件与 STRM 已生成
    assert media_file.exists()
    targets = list(target_root.rglob("*.mkv"))
    assert len(targets) == 1 and "测试电影" in str(targets[0])
    assert list(strm_root.rglob("*.strm"))
    log = models.get_download_archive_log(db, "h-done")
    assert log["status"] == "archived"
    # 再次运行跳过已归档任务
    summary2 = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB())
    assert summary2["archived"] == 0


async def test_archive_monitor_dry_run_then_real(env, tmp_path):
    from app.db import update_task

    db, settings = env
    download_dir = tmp_path / "downloads"
    download_dir.mkdir()
    media_file = download_dir / "Test.Movie.2024.1080p.mkv"
    media_file.write_bytes(b"video-content")
    task_id = create_task(db, name="演练任务", watch_dir=str(download_dir),
                          target_root=str(tmp_path / "media"),
                          strm_root=str(tmp_path / "strm"),
                          enabled=1, dry_run=1, use_ai=0)
    settings.set("qb_archive_enabled", "1")
    qb = FakeQB(torrents=[make_torrent(
        "h-dry", name="Test.Movie.2024", category="tesee",
        progress=1.0, content_path=str(media_file))])
    summary = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB())
    assert models.get_download_archive_log(db, "h-dry")["status"] == "dry_run"
    assert not list((tmp_path / "media").rglob("*.mkv"))
    # 任务切实跑后下一轮自动归档
    update_task(db, task_id, dry_run=0)
    summary = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB())
    assert summary["archived"] == 1
    assert models.get_download_archive_log(db, "h-dry")["status"] == "archived"


class _FakeP115:
    """内存版 115：ensure_dir_path/list_dir/upload_file。"""

    def __init__(self, fail_upload=False):
        self.dirs = {}  # api path -> cid
        self.files = {}  # cid -> list[entry]
        self.uploads = []
        self.fail_upload = fail_upload

    async def ensure_dir_path(self, path):
        cid = self.dirs.setdefault(path, f"cid-{len(self.dirs)}")
        self.files.setdefault(cid, [])
        return cid

    async def list_dir(self, cid):
        return list(self.files.get(cid, []))

    async def upload_file(self, path, pid, filename=None):
        if self.fail_upload:
            raise RuntimeError("115 上传失败（模拟）")
        from types import SimpleNamespace

        name = filename or Path(path).name
        size = Path(path).stat().st_size
        self.uploads.append((path, pid, name))
        self.files.setdefault(pid, []).append(SimpleNamespace(
            id=f"f-{len(self.uploads)}", name=name, size=size,
            is_dir=False))
        return {"mode": "rapid", "pickcode": "pc", "sha1": "", "size": size}


def _cloud_env(env, tmp_path):
    db, settings = env
    download_dir = tmp_path / "downloads"
    download_dir.mkdir()
    media_file = download_dir / "Test.Movie.2024.1080p.mkv"
    media_file.write_bytes(b"video-content")
    prefix = tmp_path / "115open"
    create_task(db, name="115open", watch_dir=str(prefix / "sylink"),
                target_root=str(prefix / "媒体"),
                strm_root=str(tmp_path / "strm"),
                enabled=1, dry_run=0, use_ai=0)
    settings.set("qb_archive_enabled", "1")
    settings.set("media_p115_mount_prefix", str(prefix))
    qb = FakeQB(torrents=[make_torrent(
        "h-cloud", name="Test.Movie.2024", category="tesee",
        progress=1.0, content_path=str(media_file))])
    return db, settings, qb, media_file, prefix


async def test_archive_monitor_cloud_first(env, tmp_path):
    """115 任务先上云：云端落盘+STRM，无本地归档副本，原件保留。"""
    db, settings, qb, media_file, prefix = _cloud_env(env, tmp_path)
    fake = _FakeP115()
    summary = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB(),
        p115_factory=lambda: fake)
    assert summary["archived"] == 1, summary
    assert len(fake.uploads) == 1
    assert fake.uploads[0][2] == "测试电影(2024).mkv"
    # 无本地归档副本，qB 原件保留做种
    assert not list((prefix / "媒体").rglob("*.mkv"))
    assert media_file.exists()
    strms = list((tmp_path / "strm").rglob("*.strm"))
    assert len(strms) == 1
    assert strms[0].read_text(encoding="utf-8").endswith(
        "媒体/电影/测试电影 (2024) {tmdb-4242}/测试电影(2024).mkv")
    assert models.get_download_archive_log(db, "h-cloud")["status"] == "archived"


async def test_archive_monitor_cloud_fail_fallback_retry(env, tmp_path):
    """上云失败回退本地归档记 failed；重试成功后删本地副本。"""
    db, settings, qb, media_file, prefix = _cloud_env(env, tmp_path)
    fake = _FakeP115(fail_upload=True)
    summary = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB(),
        p115_factory=lambda: fake)
    assert summary["failed"] == 1, summary
    log = models.get_download_archive_log(db, "h-cloud")
    assert log["status"] == "failed" and "上云失败" in log["detail"]
    # 本地副本保留、原件保留
    local_copies = list((prefix / "媒体").rglob("*.mkv"))
    assert len(local_copies) == 1 and media_file.exists()
    # 绕过 1 小时节流后重试，上云恢复
    db.execute(
        "UPDATE mp_download_archive_log SET updated='2000-01-01T00:00:00+00:00'")
    fake.fail_upload = False
    summary2 = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB(),
        p115_factory=lambda: fake)
    assert summary2["archived"] == 1, summary2
    assert len(fake.uploads) == 1
    assert not list((prefix / "媒体").rglob("*.mkv"))  # 本地副本已删
    assert media_file.exists()  # qB 原件仍保留
    assert models.get_download_archive_log(db, "h-cloud")["status"] == "archived"


async def test_archive_monitor_cloud_conflict(env, tmp_path):
    """云端已有同名不同大小：skipped_conflict，不覆盖不上云。"""
    db, settings, qb, media_file, prefix = _cloud_env(env, tmp_path)
    fake = _FakeP115()
    from types import SimpleNamespace

    cid = await fake.ensure_dir_path(
        "媒体/电影/测试电影 (2024) {tmdb-4242}")
    fake.files[cid].append(SimpleNamespace(
        id="old", name="测试电影(2024).mkv", size=999, is_dir=False))
    summary = await run_archive_monitor(
        db, settings, qb, tmdb_factory=lambda: _FakeCoreTMDB(),
        p115_factory=lambda: fake)
    assert fake.uploads == []
    assert models.get_download_archive_log(db, "h-cloud")["status"] == "failed"


async def test_archive_monitor_disabled(env):
    db, settings = env
    qb = FakeQB(torrents=[make_torrent("h1")])
    summary = await run_archive_monitor(db, settings, qb)
    assert summary["skipped"] is True


def test_state_group_mapping_covers_all_qb_states():
    from app.mp.qbittorrent import _STATE_LABELS, normalize_torrent, state_group

    expected = {
        "downloading": "downloading", "stalledDL": "downloading",
        "metaDL": "downloading", "forcedDL": "downloading",
        "uploading": "completed", "stalledUP": "completed",
        "queuedUP": "completed", "forcedUP": "completed",
        "pausedUP": "completed", "stoppedUP": "completed",
        "pausedDL": "paused", "stoppedDL": "paused",
        "queuedDL": "queued", "checkingDL": "queued",
        "checkingUP": "queued", "checkingResumeData": "queued",
        "moving": "queued",
        "error": "error", "missingFiles": "error", "unknown": "error",
    }
    for state, group in expected.items():
        assert state_group(state) == group, state
        assert normalize_torrent({"hash": "h", "state": state})["group"] == group
    # 标签表里的每个状态都有归类，未知/空状态落「出错」不漏
    for state in _STATE_LABELS:
        assert state_group(state) in {"downloading", "completed", "paused", "queued", "error"}
    assert state_group("") == "error"
    assert state_group("someFutureState") == "error"
