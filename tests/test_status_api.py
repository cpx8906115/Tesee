"""全局状态接口聚合、TG 分事件开关、仪表盘时间线合并、品牌文案扫描。"""

from __future__ import annotations

import asyncio
import json
from datetime import datetime, timedelta, timezone
from pathlib import Path

import httpx
from starlette.testclient import TestClient

from app.main import create_app
from app.notify import tg_event_enabled
from app.redia.cache import DirectUrlCache
from app.redia.playback import PlaybackResolver
from app.redia.proxy import ProxyContext, make_proxy_app
from app.status import build_status, recent_timeline
from tests.redia_helpers import FakeDrive, FakeEmby, db, emby_server, settings  # noqa: F401


def _iso(hours_ago: float = 0) -> str:
    return (datetime.now(timezone.utc) - timedelta(hours=hours_ago)).isoformat(
        timespec="seconds")


# ---------------------------------------------------------------------------
# 状态接口聚合正确性（mock 各模块状态断言 level 与计数）
# ---------------------------------------------------------------------------

def test_build_status_aggregation(db, settings):
    # 归档：1 个启用预演任务 + 24h 内 1 条失败 -> warn
    db.create_task(name="归档任务", watch_dir="/tmp/w", target_root="/tmp/m",
                   enabled=1, dry_run=1)
    db.add_history(task_id=1, file_name="a.mkv", status="failed",
                   title="失败片", created=_iso(1))
    db.add_history(task_id=1, file_name="b.mkv", status="success",
                   title="成功片", created=_iso(2))
    # 同步：一条 running -> running
    sync_id = db.create_sync_task(name="同步", media_dir="/tmp/a", strm_dir="/tmp/b",
                                  enabled=1)
    db.create_sync_run(sync_id)
    # 秒传：最近运行失败 -> error；115 已过期 -> drives error
    rapid_id = db.create_rapid_task(name="秒传", source_dir="/tmp/s", enabled=1)
    run_id = db.create_rapid_run(rapid_id)
    db.update_rapid_run(run_id, status="failed", finished_at=_iso(0.5))
    settings.set_secret("p115_cookie", "UID=1; CID=2; SEID=3; KID=4")
    settings.set("p115_check_ok", "0")
    settings.set("p115_check_at", _iso(3))
    # 光鸭正常、123 未配置
    settings.set_secret("guangya_access_token", "at-1")
    settings.set("guangya_token_expires_at", str(int(datetime.now(timezone.utc).timestamp()) + 3600))
    # 追更：订阅 + 待转存 + 积分（解锁后余额较新）
    db.execute("INSERT INTO tesee_subs (title, enabled, state, created)"
               " VALUES ('追更剧', 1, 'following', ?)", (_iso(5),))
    db.execute("INSERT INTO tesee_transfers (ts, status, share_url)"
               " VALUES (?, 'pending', 'https://example.com/s/1')", (_iso(0.2),))
    db.execute("INSERT INTO tesee_checkin_log (site, day, ts, ok, points, total)"
               " VALUES ('hdhaven', '2026-12-08', ?, 1, 5, 300)", (_iso(4),))
    db.execute("INSERT INTO tesee_unlock_log (ts, title, status, points_after)"
               " VALUES (?, '追更剧', 'ok', 312)", (_iso(1),))
    # 播放：今日 1 直链 + 1 失败回退 -> warn，命中率 50%
    db.add_redia_play_record(server_id=1, item_id="1", item_name="电影甲",
                             result="redirect", drive="115", duration_ms=10)
    db.add_redia_play_record(server_id=1, item_id="2", item_name="电影乙",
                             result="failed", drive="guangya", duration_ms=20)

    payload = build_status(db, settings, watcher_enabled=True,
                           tesee_runtime=None, redia_runtime=None,
                           proxies_enabled=False)
    assert payload["archive"]["tasks_enabled"] == 1
    assert payload["archive"]["tasks_dry_run"] == 1
    assert payload["archive"]["recent_failed_24h"] == 1
    assert payload["archive"]["level"] == "warn"
    assert payload["sync"]["running"] == 1
    assert payload["sync"]["level"] == "running"
    assert payload["rapid"]["last_status"] == "failed"
    assert payload["rapid"]["level"] == "error"
    assert payload["rapid"]["account"]["state"] == "expired"
    assert payload["tesee"]["subs_total"] == 1
    assert payload["tesee"]["transfers_pending"] == 1
    assert payload["tesee"]["level"] == "warn"
    assert payload["tesee"]["points"]["value"] == 312
    assert payload["tesee"]["points"]["source"] == "unlock"
    assert payload["tesee"]["points"]["at"]
    assert payload["playback"]["today_total"] == 2
    assert payload["playback"]["today_failures"] == 1
    assert payload["playback"]["hit_rate"] == 0.5
    assert payload["playback"]["level"] == "warn"
    assert payload["drives"]["accounts"]["p115"]["level"] == "error"
    assert payload["drives"]["accounts"]["guangya"]["level"] == "ok"
    assert payload["drives"]["accounts"]["p123"]["level"] == "warn"
    assert payload["drives"]["level"] == "error"
    assert payload["pending"]["total"] == 1 + 1 + 1  # 归档失败+待转存+播放失败
    assert payload["level"] == "error"
    assert payload["timeline"], "时间线应有内容"


def test_api_status_endpoint(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app, raise_server_exceptions=False) as client:
        client.post("/setup", data={"username": "admin", "password": "test-password-123",
                                    "confirm": "test-password-123"}, follow_redirects=False)
        resp = client.get("/api/status")
        assert resp.status_code == 200
        payload = resp.json()
        for group in ("archive", "sync", "rapid", "tesee", "playback",
                      "drives", "pending", "timeline"):
            assert group in payload, group
        assert payload["level"] in ("ok", "running", "warn", "error")
        assert payload["playback"]["listeners"][0]["name"] == "Emby"
        assert payload["playback"]["listeners"][0]["listen_port"] == 8131
        assert set(payload["drives"]["accounts"]) == {"p115", "guangya", "p123"}


# ---------------------------------------------------------------------------
# TG 分事件开关
# ---------------------------------------------------------------------------

def test_tg_event_enabled_fallback_matrix(settings):
    # 全未设置 -> 默认开
    assert tg_event_enabled(settings, "archive") is True
    assert tg_event_enabled(settings, "fail_302") is True
    # 总开关关 -> 未单独设置的事件全关
    settings.set("tg_notify_enabled", "0")
    assert tg_event_enabled(settings, "archive") is False
    assert tg_event_enabled(settings, "unlock") is False
    # 分开关优先于总开关
    settings.set("tg_notify_unlock", "1")
    assert tg_event_enabled(settings, "unlock") is True
    assert tg_event_enabled(settings, "transfer") is False
    # 总开关开、分开关关 -> 关
    settings.set("tg_notify_enabled", "1")
    settings.set("tg_notify_transfer", "0")
    assert tg_event_enabled(settings, "transfer") is False
    assert tg_event_enabled(settings, "archive") is True
    # 完整键名亦可
    assert tg_event_enabled(settings, "tg_notify_proxy_start") is True


def test_unlock_and_transfer_notify_gates(db, settings):
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    calls: list[str] = []

    async def fake_notify(text, **kwargs):
        calls.append(text)

    subs = SubsEngine(db, settings, clients={}, notify=fake_notify)
    transfer = TransferEngine(db, settings, clients={}, notify=fake_notify)

    settings.set("tg_notify_unlock", "0")
    settings.set("tg_notify_transfer", "1")
    asyncio.run(subs._notify("解锁通知"))
    asyncio.run(transfer._notify("转存通知"))
    assert calls == ["转存通知"]

    settings.set("tg_notify_unlock", "1")
    settings.set("tg_notify_transfer", "0")
    asyncio.run(subs._notify("解锁通知2"))
    asyncio.run(transfer._notify("转存通知2"))
    assert calls == ["转存通知", "解锁通知2"]


def test_fail_302_notify_gate(db, settings, emby_server, tmp_path):
    strm = tmp_path / "x.strm"
    strm.write_text("/media/guangya/media/x.mkv", encoding="utf-8")
    item = {"Name": "测试电影", "Path": str(strm),
            "MediaSources": [{"Id": "ms1", "Path": str(strm)}]}
    cache = DirectUrlCache(db, default_expire=1800)
    resolver = PlaybackResolver(
        settings, cache, drives={"guangya": FakeDrive(name="guangya", fail=True)},
        emby_client_factory=lambda server: FakeEmby(item))
    tg_calls: list[str] = []

    async def tg_notify(text):
        tg_calls.append(text)
        return True

    def backend(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=b"FULLBODY")

    ctx = ProxyContext(
        db=db, settings=settings, resolver=resolver,
        http_client_factory=lambda: httpx.AsyncClient(
            transport=httpx.MockTransport(backend), follow_redirects=False),
        tg_notify=tg_notify)

    settings.set("tg_notify_fail_302", "0")
    client = TestClient(make_proxy_app(emby_server, ctx), raise_server_exceptions=False)
    resp = client.get("/Videos/42/stream.mkv", follow_redirects=False)
    assert resp.status_code == 200  # 回退代理
    assert tg_calls == [], "fail_302 开关关闭时不应发 TG"

    settings.set("tg_notify_fail_302", "1")
    resp = client.get("/Videos/42/stream.mkv", follow_redirects=False)
    assert resp.status_code == 200
    assert tg_calls and "直链失败" in tg_calls[0]


# ---------------------------------------------------------------------------
# 时间线合并排序
# ---------------------------------------------------------------------------

def test_recent_timeline_merge_order(db):
    db.add_history(task_id=1, file_name="a.mkv", status="success",
                   title="归档片", created=_iso(3))
    db.execute("INSERT INTO tesee_unlock_log (ts, title, status)"
               " VALUES (?, '解锁剧', 'ok')", (_iso(1),))
    db.add_redia_play_record(server_id=1, item_id="9", item_name="播放片",
                             result="redirect", drive="115", duration_ms=5)
    # 播放记录 created 为当前时间（最晚）；再补一条更早的转存
    db.execute("INSERT INTO tesee_transfers (ts, status, detail)"
               " VALUES (?, 'ok', '转存片')", (_iso(2),))
    timeline = recent_timeline(db, limit=10)
    types = [item["type"] for item in timeline]
    assert types == ["play", "unlock", "transfer", "archive"]
    titles = [item["title"] for item in timeline]
    assert titles == ["播放片", "解锁剧", "转存片", "归档片"]
    for item in timeline:
        assert set(item) == {"ts", "type", "type_label", "title",
                             "result", "result_label", "detail"}
    assert timeline[0]["result_label"] == "302 直链"
    assert timeline[1]["type_label"] == "解锁"


# ---------------------------------------------------------------------------
# 品牌统一：模板与静态资源不得出现旧品牌字样
# ---------------------------------------------------------------------------

def test_brand_no_legacy_names_in_templates_and_static():
    root = Path(__file__).resolve().parents[1]
    offenders: list[str] = []
    for base in (root / "app" / "templates", root / "app" / "static"):
        for path in sorted(base.rglob("*")):
            if not path.is_file():
                continue
            try:
                text = path.read_text(encoding="utf-8", errors="strict")
            except (UnicodeDecodeError, ValueError):
                continue  # 二进制资源（图标等）跳过
            for legacy in ("MyMedia", "MyRedia"):
                if legacy in text:
                    offenders.append(f"{path.relative_to(root)}: {legacy}")
    assert offenders == [], f"用户可见文案仍含旧品牌：{offenders}"
    manifest = json.loads(
        (root / "app" / "static" / "manifest.webmanifest").read_text(encoding="utf-8"))
    assert manifest["name"] == "Tesee"
    assert manifest["short_name"] == "Tesee"
    login_html = (root / "app" / "templates" / "login.html").read_text(encoding="utf-8")
    assert "Tesee" in login_html
