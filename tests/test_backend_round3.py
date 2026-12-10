"""后端优化第三轮：连接池/慢请求/容器stats/预热/搜索/限流/会话/安全头/备份。"""

from __future__ import annotations

import asyncio
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

import httpx
import pytest
from fastapi.testclient import TestClient

from app.backup import (
    BackupError,
    build_backup_package,
    next_auto_backup_run,
    parse_backup_package,
    prune_auto_backups,
    restore_backup,
    run_auto_backup,
)
from app.db import Database
from app.main import create_app
from app.perf import RequestMetrics, perf_summary, record_slow_request, slow_count_1h
from app.redia.cache import DirectUrlCache
from app.redia.playback import PlaybackResolver
from app.redia.proxy import ProxyContext, make_proxy_app
from app.system_status import build_system_status, fetch_container_stats, parse_docker_stats
from tests.redia_helpers import FakeDrive, db, emby_server, settings  # noqa: F401

PASSWORD = "testpass123"
NEW_PASSWORD = "newpass456"


def _make_app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False, startup_delay=0)


def _setup(client: TestClient) -> None:
    resp = client.post(
        "/setup",
        data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
        follow_redirects=False,
    )
    assert resp.status_code == 303


def _login(client: TestClient, password: str = PASSWORD, headers=None):
    return client.post(
        "/login",
        data={"username": "admin", "password": password, "next": "/"},
        headers=headers or {},
        follow_redirects=False,
    )


# ---------------------------------------------------------------------------
# 登录限流
# ---------------------------------------------------------------------------

def test_login_lockout_after_five_failures(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app) as client:
        _setup(client)
    fresh = TestClient(app)
    for attempt in range(4):
        resp = _login(fresh, password="wrong-password")
        assert resp.status_code == 401
        assert "还可尝试" in resp.text
    fifth = _login(fresh, password="wrong-password")
    assert fifth.status_code == 429
    assert "锁定" in fifth.text
    # 锁定期间正确密码也被拒
    locked = _login(fresh)
    assert locked.status_code == 429
    # 另一 IP 不受影响
    other = _login(fresh, headers={"X-Forwarded-For": "203.0.113.9"})
    assert other.status_code == 303
    # 锁定事件写入审计日志（不记密码）
    audit = app.state.db.list_settings_audit(20)
    lock_rows = [r for r in audit if r["key"] == "login_lockout"]
    assert lock_rows and "wrong-password" not in str(lock_rows)
    # 锁定到期后可登录（注入时钟推进 601 秒）
    fake_now = [time.time() + 601]
    app.state.login_throttle._clock = lambda: fake_now[0]
    app.state.login_throttle._cache.clear()
    assert _login(fresh).status_code == 303


def test_login_success_resets_failure_count(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app) as client:
        _setup(client)
    fresh = TestClient(app)
    for _ in range(3):
        assert _login(fresh, password="wrong-password").status_code == 401
    assert _login(fresh).status_code == 303
    fresh2 = TestClient(app)
    for _ in range(4):
        assert _login(fresh2, password="wrong-password").status_code == 401
    assert _login(fresh2).status_code == 303  # 成功清零后未达锁定阈值


# ---------------------------------------------------------------------------
# 会话管理
# ---------------------------------------------------------------------------

def test_session_kick_others_and_password_change(tmp_path):
    app = _make_app(tmp_path)
    client_a = TestClient(app)
    with client_a:
        _setup(client_a)
        client_b = TestClient(app)
        assert _login(client_b).status_code == 303
        assert client_b.get("/", follow_redirects=False).status_code == 200
        # 设置页显示会话列表与当前会话标记
        page = client_a.get("/settings")
        assert page.status_code == 200
        assert "登录会话" in page.text and "当前会话" in page.text
        assert "踢下线其他会话" in page.text
        # 踢下线其他会话后 B 失效，A 不受影响
        resp = client_a.post("/settings/security/sessions/kick-others",
                             follow_redirects=False)
        assert resp.status_code == 303
        assert client_b.get("/", follow_redirects=False).status_code == 303
        assert client_a.get("/", follow_redirects=False).status_code == 200
        # 改密码同样踢掉其他会话
        assert _login(client_b).status_code == 303
        resp = client_a.post(
            "/settings/security",
            data={"new_username": "admin", "current_password": PASSWORD,
                  "new_password": NEW_PASSWORD, "confirm_password": NEW_PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303
        assert client_b.get("/", follow_redirects=False).status_code == 303
        assert client_a.get("/", follow_redirects=False).status_code == 200
        # 登出删除当前会话行
        client_a.post("/logout", follow_redirects=False)
        assert app.state.session_store.list_sessions() == []


# ---------------------------------------------------------------------------
# 安全响应头
# ---------------------------------------------------------------------------

def test_security_headers_present_and_pages_render(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app) as client:
        _setup(client)
        for path in ("/", "/settings", "/api/perf-summary"):
            resp = client.get(path)
            assert resp.status_code == 200, path
            assert resp.headers["x-content-type-options"] == "nosniff"
            assert resp.headers["referrer-policy"] == "same-origin"
            assert resp.headers["x-frame-options"] == "SAMEORIGIN"
            csp = resp.headers["content-security-policy"]
            assert "default-src 'self'" in csp
            assert "img-src 'self' data: https:" in csp
            assert "script-src 'self'" in csp
            assert "object-src 'none'" in csp
        # 页面仍可渲染（内联脚本保留，CSP 以 unsafe-inline 兼容）
        login_page = TestClient(app).get("/login")
        assert login_page.status_code == 200
        assert "<script" in login_page.text
        assert login_page.headers["x-frame-options"] == "SAMEORIGIN"


# ---------------------------------------------------------------------------
# 慢请求观测
# ---------------------------------------------------------------------------

def test_slow_request_recorded_and_perf_summary(tmp_path):
    app = _make_app(tmp_path)
    app.state.perf_threshold_ms = 0.001  # 测试阈值：几乎全部请求视为慢请求
    with TestClient(app) as client:
        _setup(client)
        client.get("/login?next=/secret-path")
        rows = app.state.db.query_all(
            "SELECT * FROM slow_requests ORDER BY id DESC")
        assert rows, "慢请求应落表"
        paths = [r["path"] for r in rows]
        assert "/login" in paths
        assert all("secret-path" not in p and "next=" not in p for p in paths), \
            "不记录查询参数值"
        summary = client.get("/api/perf-summary").json()
        assert summary["requests_1h"] >= 2
        assert summary["slow_1h"] >= 1
        assert summary["avg_ms"] is not None
        assert summary["slow_top10"]
        top = summary["slow_top10"][0]
        assert {"method", "path", "count", "max_ms", "avg_ms"} <= set(top)
        # perf-summary 请求本身也会被记录（汇总在落表前计算），故只断言不小于
        assert slow_count_1h(app.state.db) >= summary["slow_1h"]


def test_perf_summary_unit(db):
    metrics = RequestMetrics()
    metrics.record(100.0)
    metrics.record(300.0)
    record_slow_request(db, "GET", "/slow", 2500.0, 200)
    summary = perf_summary(db, metrics)
    assert summary["requests_1h"] == 2
    assert summary["avg_ms"] == 200.0
    assert summary["slow_1h"] == 1
    assert summary["slow_top10"][0]["path"] == "/slow"


async def test_system_status_includes_slow_1h_and_last_backup(tmp_path):
    database = Database(tmp_path / "t.db")
    record_slow_request(database, "GET", "/x", 3000.0, 200)
    payload = await build_system_status(
        database, {"last_backup_at": "2026-12-08T03:30:00+00:00"},
        proc_root=tmp_path / "no-proc", hostvol1=tmp_path / "no-vol",
        docker_socket=tmp_path / "no.sock", metrics_url=None)
    assert payload["slow_1h"] == 1
    assert payload["perf"]["slow_1h"] == 1
    assert payload["last_backup_at"] == "2026-12-08T03:30:00+00:00"
    assert payload["app"]["last_backup_at"] == "2026-12-08T03:30:00+00:00"
    database.close()


# ---------------------------------------------------------------------------
# 容器 stats
# ---------------------------------------------------------------------------

def test_parse_docker_stats():
    payload = {
        "cpu_stats": {
            "cpu_usage": {"total_usage": 2000, "percpu_usage": [1, 1]},
            "system_cpu_usage": 11000, "online_cpus": 2,
        },
        "precpu_stats": {
            "cpu_usage": {"total_usage": 1000}, "system_cpu_usage": 10000,
        },
        "memory_stats": {"usage": 900, "limit": 1000, "stats": {"cache": 100}},
    }
    stats = parse_docker_stats(payload)
    assert stats["cpu_pct"] == 200.0  # (1000/1000)*2*100
    assert stats["mem_used_bytes"] == 800
    assert stats["mem_pct"] == 80.0
    assert parse_docker_stats({}) is None
    assert parse_docker_stats({"error": "x"}) is None


async def test_container_stats_merge_and_mem_alert(tmp_path):
    summaries = [{"Id": "c1", "Names": ["/embyserver"], "State": "running"}]
    inspect = {"Name": "/embyserver", "State": {"Status": "running"},
               "HostConfig": {"NanoCpus": 600_000_000}}
    stats_payload = {
        "cpu_stats": {"cpu_usage": {"total_usage": 1500},
                      "system_cpu_usage": 10500, "online_cpus": 6},
        "precpu_stats": {"cpu_usage": {"total_usage": 1000},
                         "system_cpu_usage": 10000},
        "memory_stats": {"usage": 960, "limit": 1000, "stats": {"cache": 10}},
    }

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/containers/json":
            return httpx.Response(200, json=summaries)
        if request.url.path.endswith("/stats"):
            assert request.url.params.get("stream") == "false"
            return httpx.Response(200, json=stats_payload)
        return httpx.Response(200, json=inspect)

    client = httpx.AsyncClient(
        transport=httpx.MockTransport(handler), base_url="http://docker")
    database = Database(tmp_path / "t.db")
    try:
        payload = await build_system_status(
            database, {}, proc_root=tmp_path / "no-proc",
            hostvol1=tmp_path / "no-vol", docker_client=client,
            metrics_url=None, cpu_count=6)
    finally:
        await client.aclose()
    item = payload["containers"]["items"][0]
    assert item["stats_available"] is True
    assert item["cpu_pct"] == 600.0
    assert item["mem_pct"] == 95.0
    assert item["mem_alert"] is True
    assert item["level"] == "warn"
    assert payload["containers"]["abnormal_count"] == 1
    database.close()


async def test_container_stats_degrades_without_socket(tmp_path):
    stats = await fetch_container_stats(
        ["c1"], socket_path=tmp_path / "missing.sock")
    assert stats == {}
    database = Database(tmp_path / "t.db")
    payload = await build_system_status(
        database, {}, proc_root=tmp_path / "no-proc",
        hostvol1=tmp_path / "no-vol", docker_socket=tmp_path / "missing.sock",
        metrics_url=None)
    assert payload["containers"]["available"] is False
    database.close()


# ---------------------------------------------------------------------------
# 连接池复用
# ---------------------------------------------------------------------------

async def test_proxy_shared_client_reuse(db, settings):
    cache = DirectUrlCache(db)
    resolver = PlaybackResolver(settings, cache, drives={})
    ctx = ProxyContext(db=db, settings=settings, resolver=resolver)
    first, owned_first = ctx.acquire_client()
    second, owned_second = ctx.acquire_client()
    assert first is second
    assert owned_first is False and owned_second is False


def test_p115_drive_session_reuse(settings):
    from app.redia.drives.p115_drive import P115Drive

    drive = P115Drive(settings, transport=httpx.MockTransport(
        lambda req: httpx.Response(200, json={"state": True})))
    assert drive._sync_client() is drive._sync_client()
    drive.close()
    assert drive._sync_client() is not None


# ---------------------------------------------------------------------------
# 播放预热
# ---------------------------------------------------------------------------

class _SeriesEmby:
    def __init__(self, items: dict[str, dict]):
        self.items = items

    async def get_item(self, item_id):
        return self.items[str(item_id)]

    async def resolve_user(self, token):
        return ""

    async def get_next_episode(self, item):
        ordered = sorted(
            self.items.values(),
            key=lambda e: (int(e.get("ParentIndexNumber") or 0),
                           int(e.get("IndexNumber") or 0)))
        current = (int(item.get("ParentIndexNumber") or 0),
                   int(item.get("IndexNumber") or 0))
        for ep in ordered:
            key = (int(ep.get("ParentIndexNumber") or 0),
                   int(ep.get("IndexNumber") or 0))
            if key > current:
                return ep
        return None


def _series_items(tmp_path: Path) -> dict[str, dict]:
    items = {}
    for ep in (1, 2):
        strm = tmp_path / f"ep{ep}.strm"
        strm.write_text(f"/CloudNAS/115open/媒体/剧/ep{ep}.mkv", encoding="utf-8")
        items[str(ep)] = {
            "Id": str(ep), "Name": f"第{ep}集", "SeriesName": "测试剧",
            "SeriesId": "s1", "ParentIndexNumber": 1, "IndexNumber": ep,
            "Type": "Episode", "Path": str(strm),
            "MediaSources": [{"Id": f"ms{ep}", "Path": str(strm)}],
        }
    return items


def test_prefetch_marks_next_episode_hit(db, settings, emby_server, tmp_path):
    items = _series_items(tmp_path)
    drive = FakeDrive(files={
        "媒体/剧/ep1.mkv": "https://cdn.example/ep1.mkv?t=9999999999",
        "媒体/剧/ep2.mkv": "https://cdn.example/ep2.mkv?t=9999999999",
    })
    cache = DirectUrlCache(db, default_expire=1800)
    resolver = PlaybackResolver(
        settings, cache, drives={"115": drive},
        emby_client_factory=lambda server: _SeriesEmby(items))
    ctx = ProxyContext(
        db=db, settings=settings, resolver=resolver,
        http_client_factory=lambda: httpx.AsyncClient(
            transport=httpx.MockTransport(
                lambda req: httpx.Response(200, content=b"X")),
            follow_redirects=False))
    with TestClient(make_proxy_app(emby_server, ctx),
                    raise_server_exceptions=False) as client:
        resp = client.get("/Videos/1/stream.mkv",
                          headers={"User-Agent": "PlayerUA/1.0"},
                          follow_redirects=False)
        assert resp.status_code == 302
        # 等待后台预热完成（下一集直链入缓存）
        deadline = time.time() + 5
        while time.time() < deadline:
            if cache.get("115", "媒体/剧/ep2.mkv", "PlayerUA/1.0"):
                break
            time.sleep(0.05)
        assert cache.get("115", "媒体/剧/ep2.mkv", "PlayerUA/1.0")
        assert drive.url_calls == 2  # ep1 播放取链 + ep2 预热取链
        resp2 = client.get("/Videos/2/stream.mkv",
                           headers={"User-Agent": "PlayerUA/1.0"},
                           follow_redirects=False)
        assert resp2.status_code == 302
        assert drive.url_calls == 2  # ep2 命中预热缓存，未再取链
    records = db.list_redia_play_records()
    ep2_record = [r for r in records if r["item_id"] == "2"][0]
    assert ep2_record["prefetch_hit"] == 1
    ep1_record = [r for r in records if r["item_id"] == "1"][0]
    assert ep1_record["prefetch_hit"] == 0


async def test_prefetch_disabled_by_setting(db, settings, emby_server, tmp_path):
    settings.set("prefetch_next_episode", "0")
    items = _series_items(tmp_path)
    drive = FakeDrive(files={"媒体/剧/ep2.mkv": "https://cdn.example/ep2.mkv"})
    cache = DirectUrlCache(db, default_expire=1800)
    resolver = PlaybackResolver(
        settings, cache, drives={"115": drive},
        emby_client_factory=lambda server: _SeriesEmby(items))
    assert await resolver.prefetch_next(emby_server, "1", "UA") is False
    assert drive.url_calls == 0


# ---------------------------------------------------------------------------
# 全局搜索
# ---------------------------------------------------------------------------

def test_global_search_groups(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app) as client:
        _setup(client)
        database = app.state.db
        database.create_task({"name": "沧元图归档"})
        for i in range(6):
            database.create_task({"name": f"沧元图任务{i}"})
        database.add_history({
            "title": "沧元图", "file_name": "CangYuanTu.EP01.mkv",
            "target_path": "/media/沧元图/E01.mkv", "status": "success"})
        database.execute(
            "INSERT INTO tesee_subs (title, year, state) VALUES (?, ?, ?)",
            ("沧元图", "2023", "following"))
        database.add_redia_play_record(
            server_id=1, item_id="9", item_name="沧元图 S01E01",
            result="redirect", duration_ms=5)
        data = client.get("/api/search", params={"q": "沧元图"}).json()
        groups = {g["group"]: g["items"] for g in data["groups"]}
        assert groups["subs"][0]["title"] == "沧元图"
        assert groups["subs"][0]["url"].startswith("/tesee/subs/")
        assert groups["archive_history"]
        assert len(groups["tasks"]) == 5  # 每组上限 5
        assert groups["play_records"][0]["url"] == "/playback/records"
        # 设置项按中文名与键名均可搜
        data = client.get("/api/search", params={"q": "备份口令"}).json()
        settings_group = {g["group"]: g["items"] for g in data["groups"]}["settings"]
        assert settings_group and settings_group[0]["url"] == "/settings#system"
        data = client.get("/api/search", params={"q": "prefetch"}).json()
        settings_group = {g["group"]: g["items"] for g in data["groups"]}["settings"]
        assert any("预热" in i["title"] for i in settings_group)
        # 空查询返回空
        assert client.get("/api/search", params={"q": ""}).json()["groups"] == []
        assert client.get("/api/search").json()["groups"] == []
    # 未登录不可用
    fresh = TestClient(app)
    assert fresh.get("/api/search", params={"q": "x"},
                     follow_redirects=False).status_code == 303


# ---------------------------------------------------------------------------
# 备份
# ---------------------------------------------------------------------------

def test_backup_roundtrip_unit(tmp_path):
    db_path = tmp_path / "mymedia.db"
    database = Database(db_path)
    task_id = database.create_task({"name": "备份前任务"})
    package = build_backup_package(db_path, {"format": "x"}, "pw123456")
    parsed = parse_backup_package(package, "pw123456")
    assert parsed["manifest"]["format"] == "tesee-backup"
    assert parsed["manifest"]["encrypted"] is True
    with pytest.raises(BackupError):
        parse_backup_package(package, "wrong-password")
    # 改数据后恢复
    database.delete_task(task_id)
    database.create_task({"name": "恢复后应消失"})
    result = restore_backup(package, "pw123456", db_path,
                            tmp_path / "backups", database)
    assert result["ok"] is True
    assert Path(result["pre_restore_path"]).exists()
    names = [t["name"] for t in database.list_tasks()]
    assert names == ["备份前任务"]
    database.close()


def test_backup_plain_package_and_tamper(tmp_path):
    db_path = tmp_path / "mymedia.db"
    database = Database(db_path)
    package = build_backup_package(db_path, {}, None)
    assert parse_backup_package(package)["manifest"]["encrypted"] is False
    with pytest.raises(BackupError):
        parse_backup_package(b"not a backup")
    database.close()


def test_backup_secret_key_only_in_encrypted_package(tmp_path):
    from cryptography.fernet import Fernet

    db_path = tmp_path / "mymedia.db"
    database = Database(db_path)
    key = Fernet.generate_key()
    # 加密包：密钥进包且可往返
    package = build_backup_package(db_path, {}, "pw123456", secret_key=key)
    parsed = parse_backup_package(package, "pw123456")
    assert parsed["manifest"]["includes_secret_key"] is True
    assert parsed["secret_key"] == key
    # 明文包：即使传入密钥也不进包（密文与钥匙不放一起）
    plain = build_backup_package(db_path, {}, None, secret_key=key)
    parsed_plain = parse_backup_package(plain)
    assert parsed_plain["manifest"]["includes_secret_key"] is False
    assert parsed_plain["secret_key"] is None
    assert key not in plain
    database.close()


def test_backup_restore_secret_key(tmp_path):
    import os
    import stat

    from cryptography.fernet import Fernet

    data_dir = tmp_path / "data"
    data_dir.mkdir()
    db_path = data_dir / "mymedia.db"
    database = Database(db_path)
    old_key = Fernet.generate_key()
    new_key = Fernet.generate_key()
    (data_dir / "secret.key").write_bytes(old_key)
    package = build_backup_package(db_path, {}, "pw123456", secret_key=new_key)
    result = restore_backup(package, "pw123456", db_path,
                            data_dir / "backups", database, data_dir=data_dir)
    assert result["secret_key_restored"] is True
    assert (data_dir / "secret.key").read_bytes() == new_key
    assert stat.S_IMODE(os.stat(data_dir / "secret.key").st_mode) == 0o600
    pre_key = Path(result["pre_restore_secret_path"])
    assert pre_key.exists() and pre_key.read_bytes() == old_key
    database.close()


def test_backup_endpoints_roundtrip(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app) as client:
        _setup(client)
        task_id = app.state.db.create_task({"name": "端点备份任务"})
        resp = client.post("/settings/system/backup/export",
                           data={"password": "pw123456"})
        assert resp.status_code == 200
        assert resp.headers["content-disposition"].endswith('.tesee-backup"')
        package = resp.content
        app.state.db.delete_task(task_id)
        # 口令错误：恢复被拒，数据不变
        bad = client.post(
            "/settings/system/backup/restore",
            files={"file": ("b.tesee-backup", package, "application/octet-stream")},
            data={"password": "wrong-password"}, follow_redirects=False)
        assert bad.status_code == 303 and "err=" in bad.headers["location"]
        assert app.state.db.list_tasks() == []
        # 正确口令：数据恢复，恢复前快照留底，提示重启
        ok = client.post(
            "/settings/system/backup/restore",
            files={"file": ("b.tesee-backup", package, "application/octet-stream")},
            data={"password": "pw123456"}, follow_redirects=False)
        assert ok.status_code == 303 and "msg=" in ok.headers["location"]
        assert [t["name"] for t in app.state.db.list_tasks()] == ["端点备份任务"]
        pre = list((tmp_path / "data" / "backups").glob("pre-restore-*.db"))
        assert pre
        # 立即备份到服务器 + last_backup_at 更新
        run = client.post("/settings/system/backup/run", follow_redirects=False)
        assert run.status_code == 303 and "msg=" in run.headers["location"]
        assert app.state.settings.get("last_backup_at", "")
        assert list((tmp_path / "data" / "backups").glob("auto-*.tesee-backup"))


def test_auto_backup_rotation_and_schedule(tmp_path):
    backups = tmp_path / "backups"
    backups.mkdir()
    for i in range(9):
        (backups / f"auto-2026120{i}-033000.tesee-backup").write_bytes(b"x")
    removed = prune_auto_backups(backups, keep=7)
    assert removed == 2
    assert len(list(backups.glob("auto-*.tesee-backup"))) == 7
    # 下一次运行：当天 03:30 前 → 当天；后 → 次日
    tz = timezone(timedelta(hours=8))
    before = datetime(2026, 12, 8, 2, 0, tzinfo=tz)
    assert next_auto_backup_run(before) == datetime(2026, 12, 8, 3, 30, tzinfo=tz)
    after = datetime(2026, 12, 8, 4, 0, tzinfo=tz)
    assert next_auto_backup_run(after) == datetime(2026, 12, 9, 3, 30, tzinfo=tz)


def test_run_auto_backup_encrypted_with_password(tmp_path, db, settings):
    settings.set_secret("backup_password", "pw123456")
    result = run_auto_backup(db.path, tmp_path, settings,
                             settings_export={"format": "tesee-settings-export"})
    assert result["encrypted"] is True
    package = Path(result["path"]).read_bytes()
    assert parse_backup_package(package, "pw123456")["manifest"]["encrypted"]
    assert settings.get("last_backup_at", "")
