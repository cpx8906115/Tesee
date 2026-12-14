"""MP Web 冒烟：发现→订阅、字幕清单→补全落盘、下载列表→添加、缺集→订阅、助手确认门。"""
from __future__ import annotations

import asyncio
import re
import sys
import time
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app
from app.mp import models
from app.mp.subs_service import create_subscription
from app.tesee import models as tesee_models
from mp_helpers import (
    FakeDouban, FakeEmby, FakeQB, FakeSubtitleProvider, FakeTMDBDiscover,
    discover_item, make_torrent, subtitle_candidate,
)

PASSWORD = "testpass123"


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post("/setup", data={
            "username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def _wait_discover(client, query: str):
    # CI 机器较慢，后台刷新可能超过 3 秒：轮询预算放宽到约 20 秒
    for _ in range(400):
        resp = client.get(f"/mp/discover/status?{query}")
        assert resp.status_code == 200
        if resp.json().get("ready"):
            return client.get(f"/mp/discover?{query}")
        time.sleep(0.05)
    raise AssertionError("发现榜单后台刷新未完成")


def test_discover_to_subscribe(app, client):
    create_subscription(app.state.db, title="已订片", media_type="movie", tmdb_id="200")
    app.state.mp_tmdb = FakeTMDBDiscover(board_items=[
        discover_item("在库片", "100"), discover_item("已订片", "200"),
        discover_item("新片", "300")])
    app.state.mp_emby = FakeEmby(items=[
        {"Id": "e1", "Type": "Movie", "Name": "在库片", "ProviderIds": {"Tmdb": "100"}}])
    first = client.get("/mp/discover?media_type=movie&board=trending_week")
    assert first.status_code == 200
    page = _wait_discover(client, "media_type=movie&board=trending_week")
    assert page.status_code == 200
    assert "已入库" in page.text and "已订阅" in page.text and "新片" in page.text

    resp = client.post("/mp/discover/subscribe", data={
        "title": "新片", "media_type": "movie", "tmdb_id": "300",
        "year": "2024", "poster_path": "/p.jpg", "source": "tmdb"},
        follow_redirects=False)
    assert resp.status_code == 303, resp.text
    location = resp.headers["location"]
    assert location.startswith("/tesee/subs/")
    sub_id = int(re.search(r"/tesee/subs/(\d+)", location).group(1))
    sub = tesee_models.get_sub(app.state.db, sub_id)
    assert sub is not None and sub.title == "新片" and sub.tmdb_id == "300"
    detail = client.get(f"/tesee/subs/{sub_id}")
    assert detail.status_code == 200 and "新片" in detail.text


def test_discover_douban_degrades_to_tmdb(app, client):
    app.state.mp_douban = FakeDouban(fail=True)
    app.state.mp_tmdb = FakeTMDBDiscover(board_items=[discover_item("TMDB片", "100")])
    app.state.mp_emby = FakeEmby()
    first = client.get("/mp/discover?source=douban&media_type=movie")
    assert first.status_code == 200
    page = _wait_discover(client, "source=douban&media_type=movie")
    assert page.status_code == 200
    assert "降级" in page.text and "TMDB片" in page.text


class SlowTMDB(FakeTMDBDiscover):
    async def board(self, media_type, board):
        await asyncio.sleep(20)
        return await super().board(media_type, board)


class SlowDouban(FakeDouban):
    async def hot(self, media_type, limit=20):
        await asyncio.sleep(20)
        return await super().hot(media_type, limit=limit)


def test_discover_slow_sources_page_still_opens(app, client):
    app.state.mp_tmdb = SlowTMDB(board_items=[discover_item("慢片", "100")])
    app.state.mp_douban = SlowDouban(items=[discover_item("慢豆瓣片", "", source="douban")])
    app.state.mp_emby = FakeEmby()
    started = time.perf_counter()
    page = client.get("/mp/discover?media_type=movie&board=trending_week")
    elapsed = time.perf_counter() - started
    assert page.status_code == 200
    assert elapsed < 2
    assert "暂时不可用" in page.text or "正在后台加载" in page.text
    assert "刷新榜单" in page.text


def test_discover_page_has_no_shared_tab_bar(app, client):
    # 发现页单独一个页面：不挂 发现/字幕补全/下载/助手/设置 共享标签栏
    app.state.mp_tmdb = FakeTMDBDiscover(board_items=[discover_item("缓存片", "100")])
    app.state.mp_emby = FakeEmby()
    page = client.get("/mp/discover?media_type=movie&board=trending_week")
    assert page.status_code == 200
    # 标签栏是 btn 样式链接（侧栏同名入口保留，不在此断言范围）
    for href in ('btn-sm" href="/mp/subtitles"', 'btn-sm" href="/mp/downloads"',
                 'btn-sm" href="/mp/assistant"', 'btn-sm" href="/settings#media"'):
        assert href not in page.text
    # 导航整合后字幕补全页同样去掉共享标签栏（靠侧栏切换）
    subs = client.get("/mp/subtitles")
    assert subs.status_code == 200
    assert 'btn-sm" href="/mp/discover"' not in subs.text
    assert 'btn-sm" href="/mp/downloads"' not in subs.text


def test_discover_cache_hit_skips_board_request(app, client):
    from datetime import datetime, timedelta, timezone

    now = datetime.now(timezone.utc)
    models.save_discover_cache(
        app.state.db,
        source="tmdb",
        media_type="movie",
        board="trending_week",
        items=[discover_item("缓存片", "100").to_dict()],
        status="ok",
        fetched_at=now.isoformat(timespec="seconds"),
        attempted_at=now.isoformat(timespec="seconds"),
        expires_at=(now + timedelta(minutes=30)).isoformat(timespec="seconds"),
    )
    tmdb = FakeTMDBDiscover(board_items=[discover_item("不应请求", "999")])
    app.state.mp_tmdb = tmdb
    app.state.mp_emby = FakeEmby()
    page = client.get("/mp/discover?media_type=movie&board=trending_week")
    assert page.status_code == 200
    assert "缓存片" in page.text
    assert tmdb.board_calls == []


def test_discover_poster_grid_and_friendly_meta(app, client):
    from datetime import datetime, timedelta, timezone

    create_subscription(app.state.db, title="已订片", media_type="movie", tmdb_id="200")
    unreleased = discover_item("未上映片", "300")
    unreleased.vote_average = 0
    unreleased.overview = "这是一段足够长的简介，" * 12
    now = datetime.now(timezone.utc)
    models.save_discover_cache(
        app.state.db,
        source="tmdb",
        media_type="movie",
        board="trending_week",
        items=[
            discover_item("在库片", "100").to_dict(),
            discover_item("已订片", "200").to_dict(),
            unreleased.to_dict(),
        ],
        status="ok",
        fetched_at=now.isoformat(timespec="seconds"),
        attempted_at=now.isoformat(timespec="seconds"),
        expires_at=(now + timedelta(minutes=30)).isoformat(timespec="seconds"),
    )
    app.state.mp_tmdb = FakeTMDBDiscover()
    app.state.mp_emby = FakeEmby(items=[
        {"Id": "e1", "Type": "Movie", "Name": "在库片", "ProviderIds": {"Tmdb": "100"}}])

    page = client.get("/mp/discover?media_type=movie&board=trending_week")
    assert page.status_code == 200
    assert 'data-discover-grid' in page.text
    assert page.text.count('<article class="discover-card" data-discover-card>') == 3
    assert 'class="table"' not in page.text and 'data-label="海报"' not in page.text
    assert 'class="poster discover-poster"' in page.text
    # 首行（前 5 张）海报 eager + fetchpriority=high；本用例 3 张全在首行
    assert 'fetchpriority="high"' in page.text and 'width="342"' in page.text
    assert 'decoding="async"' in page.text
    assert 'srcset="https://image.tmdb.org/t/p/w342/p.jpg 342w' in page.text
    assert "badge-ok discover-status\">已入库" in page.text
    assert "badge-info discover-status\">已订阅" in page.text
    assert "badge-muted discover-status\">未入库" in page.text
    assert "暂无评分" in page.text and ">0.0<" not in page.text
    assert now.isoformat(timespec="seconds") not in page.text
    assert re.search(r"更新于 \d{2}:\d{2}", page.text)
    assert "data-discover-overview-toggle" in page.text
    assert "展开简介" in page.text and "一键订阅" in page.text

    css = (Path(__file__).resolve().parents[1] / "app/static/app.css").read_text(
        encoding="utf-8")
    assert "grid-template-columns: repeat(7, minmax(0, 1fr))" in css
    assert "grid-template-columns: repeat(5, minmax(0, 1fr))" in css
    assert "grid-template-columns: repeat(3, minmax(0, 1fr))" in css
    assert ".discover-filters" in css and "overflow-x: auto" in css
    assert ".discover-card .discover-poster" in css and "aspect-ratio: 2 / 3" in css
    assert "-webkit-line-clamp: 3" in css and "-webkit-line-clamp: 2" in css
    root_theme, light_theme = css.split('html[data-theme="light"] {', 1)
    for token in ("--info:", "--info-bg:", "--info-border:"):
        assert token in root_theme and token in light_theme
    # 第四轮徽标补同色边框：规则以 background/color 开头并带 border-color
    assert ".badge-info { background: var(--info-bg); color: var(--info); border-color: var(--info-border); }" in css


def test_discover_missing_tmdb_key_shows_notice(app, client):
    app.state.mp_tmdb = None
    app.state.mp_emby = FakeEmby()
    page = client.get("/mp/discover?media_type=movie&board=trending_week")
    assert page.status_code == 200
    assert "TMDB API Key 尚未配置" in page.text


def test_subtitles_scan_and_fill(app, client, tmp_path):
    media = tmp_path / "Show.S01E02.mkv"
    media.write_bytes(b"video")
    app.state.mp_emby = FakeEmby(items=[{
        "Id": "ep1", "Type": "Episode", "Name": "第2集", "SeriesName": "示例剧",
        "ParentIndexNumber": 1, "IndexNumber": 2, "Path": str(media),
        "ProviderIds": {"Tmdb": "555"},
        "MediaSources": [{"Path": str(media), "MediaStreams": []}],
    }])
    app.state.mp_subtitle_provider = FakeSubtitleProvider(
        candidates=[subtitle_candidate("7")])

    resp = client.post("/mp/subtitles/scan", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    page = client.get("/mp/subtitles")
    assert "示例剧" in page.text and "S01E02" in page.text

    resp = client.post("/mp/subtitles/fill", data={"item_id": "ep1"},
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    saved = tmp_path / "Show.S01E02.chi.srt"
    assert saved.exists()
    page = client.get("/mp/subtitles")
    assert "ok" in page.text  # 补全记录
    assert models.list_subtitle_missing(app.state.db) == []


def test_downloads_add_and_guarded_actions(app, client):
    qb = FakeQB(torrents=[
        make_torrent("h-tesee", name="Tesee任务", category="tesee", progress=0.5),
        make_torrent("h-mp", name="MP任务", category="moviepilot", progress=0.5),
    ])
    app.state.mp_qb = qb
    page = client.get("/mp/downloads")
    assert page.status_code == 200
    assert "Tesee任务" in page.text and "只读（非 Tesee 任务）" in page.text

    resp = client.post("/mp/downloads/add", data={
        "magnet": "magnet:?xt=urn:btih:abc"}, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    assert qb.added and qb.added[0]["category"] == "tesee"

    # 非 tesee 分类写操作被拒
    resp = client.post("/mp/downloads/h-mp/pause", data={"confirm": "1"},
                       follow_redirects=False)
    assert resp.status_code == 303 and "err=" in resp.headers["location"]
    assert qb.actions == []

    # tesee 分类未确认 -> 确认页
    resp = client.post("/mp/downloads/h-tesee/pause", follow_redirects=False)
    assert resp.status_code == 200 and "确认暂停" in resp.text
    assert qb.actions == []

    # 确认后执行
    resp = client.post("/mp/downloads/h-tesee/pause", data={"confirm": "1"},
                       follow_redirects=False)
    assert resp.status_code == 303
    assert qb.actions == [("pause", "h-tesee")]


def test_library_scan_to_subscribe(app, client):
    app.state.mp_emby = FakeEmby(
        items=[{"Id": "s1", "Type": "Series", "Name": "缺集剧",
                "ProductionYear": 2024, "ProviderIds": {"Tmdb": "800"}}],
        episodes={"s1": [
            {"ParentIndexNumber": 1, "IndexNumber": 1},
            {"ParentIndexNumber": 1, "IndexNumber": 2},
            {"ParentIndexNumber": 1, "IndexNumber": 4},
        ]},
    )
    app.state.mp_tmdb = FakeTMDBDiscover(counts={"800": {1: 5}})

    resp = client.post("/mp/library-scan/run", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    page = client.get("/mp/library-scan")
    assert "缺集剧" in page.text and "缺 3、5" in page.text

    csv_resp = client.get("/mp/library-scan/export.csv")
    assert csv_resp.status_code == 200
    assert "缺集剧,800,1,5,3,3;5,否" in csv_resp.text

    resp = client.post("/mp/library-scan/subscribe", data={"emby_item_id": "s1"},
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    sub_id = int(re.search(r"/tesee/subs/(\d+)", resp.headers["location"]).group(1))
    row = app.state.db.query_one("SELECT * FROM tesee_subs WHERE id=?", (sub_id,))
    assert row["owned_eps_count"] == 3 and row["missing_eps_json"] == "[3, 5]"


def test_assistant_chat_and_confirm(app, client):
    create_subscription(app.state.db, title="在追剧", media_type="tv", tmdb_id="1")
    resp = client.post("/mp/assistant/chat", data={"message": "我的订阅状态"},
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    page = client.get("/mp/assistant")
    assert "在追剧" in page.text

    resp = client.post("/mp/assistant/chat", data={"message": "建订阅《新剧》"},
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    page = client.get("/mp/assistant")
    assert "待确认动作" in page.text and "新建订阅：《新剧》" in page.text
    # 确认前未建订阅
    assert len(tesee_models.list_subs(app.state.db)) == 1
    action_id = int(re.search(r"/mp/assistant/actions/(\d+)/confirm", page.text).group(1))

    resp = client.post(f"/mp/assistant/actions/{action_id}/confirm",
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    titles = [s.title for s in tesee_models.list_subs(app.state.db)]
    assert "新剧" in titles


def test_mp_settings_secrets_not_echoed(app, client):
    resp = client.post("/settings/media", data={
        "opensubtitles_api_key": "OS-SECRET-1",
        "subtitle_provider": "opensubtitles",
        "subtitle_daily_max": "20",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    resp = client.post("/settings/downloader", data={
        "qb_password": "QB-SECRET-1",
        "qb_url": "http://127.0.0.1:9090",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    resp = client.post("/settings/notify", data={
        "tg_notify_enabled": "1", "tg_notify_subtitle": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    page = client.get("/settings")
    assert "OS-SECRET-1" not in page.text and "QB-SECRET-1" not in page.text
    assert app.state.settings.get_secret("opensubtitles_api_key") == "OS-SECRET-1"
    assert app.state.settings.get_secret("qb_password") == "QB-SECRET-1"
    assert app.state.settings.get("tg_notify_subtitle") == "1"


def test_downloads_list_uses_compact_cards(app, client):
    qb = FakeQB(torrents=[
        make_torrent("h-tesee", name="Tesee任务", category="tesee", progress=0.5),
    ])
    app.state.mp_qb = qb
    page = client.get("/mp/downloads")
    assert page.status_code == 200
    assert 'class="dl-list"' in page.text
    assert 'class="dl-progress"' in page.text
    assert "50.0%" in page.text or "50%" in page.text


def test_downloads_state_groups_and_cleanup_completed(app, client):
    qb = FakeQB(torrents=[
        make_torrent("h-dl", name="下载中任务", progress=0.5),
        make_torrent("h-done1", name="已完成一", progress=1.0),
        make_torrent("h-done2", name="已完成二", progress=1.0, state="stoppedUP"),
        make_torrent("h-paused", name="暂停任务", progress=0.3, state="stoppedDL"),
        make_torrent("h-queue", name="排队任务", progress=0.0, state="queuedDL"),
        make_torrent("h-err", name="出错任务", progress=0.2, state="missingFiles"),
        make_torrent("h-mp-done", name="MP已完成", category="moviepilot", progress=1.0),
    ])
    app.state.mp_qb = qb
    page = client.get("/mp/downloads")
    assert page.status_code == 200
    for label, count in [("全部", 7), ("正在下载", 1), ("已完成", 3),
                         ("已暂停", 1), ("排队·检查", 1), ("出错", 1)]:
        assert f'{label} <span class="dl-chip-count">{count}</span>' in page.text
    assert 'data-group="downloading"' in page.text
    assert 'data-group="completed"' in page.text
    assert 'data-group="error"' in page.text
    # 清理按钮只数 tesee 已完成（2），确认文案注明不删文件
    assert "一键清理已完成（2）" in page.text
    assert "不删已下载文件" in page.text
    resp = client.post("/mp/downloads/cleanup-completed", follow_redirects=False)
    assert resp.status_code in (302, 303)
    assert qb.actions == [("delete_many", ["h-done1", "h-done2"], False)]
    remaining = {t["hash"] for t in qb.torrents}
    assert remaining == {"h-dl", "h-paused", "h-queue", "h-err", "h-mp-done"}


def test_downloads_cleanup_no_completed_hides_button(app, client):
    qb = FakeQB(torrents=[make_torrent("h-dl", progress=0.5)])
    app.state.mp_qb = qb
    page = client.get("/mp/downloads")
    assert "一键清理已完成" not in page.text
    resp = client.post("/mp/downloads/cleanup-completed", follow_redirects=False)
    assert resp.status_code in (302, 303)
    assert qb.actions == []
