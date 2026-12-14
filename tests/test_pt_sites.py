"""PT 站点模块测试：NexusPHP 解析、站点 CRUD/Cookie 加密、搜索推送、订阅匹配去重。

全部用假站点客户端与假 qB，不连真实站点。
"""
from __future__ import annotations

import asyncio
import sys
from pathlib import Path

import httpx
import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app
from app.pt import models as pt_models
from app.pt.engine import PtCheckinEngine, PtSubsEngine, candidate_episodes, owned_episodes, score_candidate
from app.pt.nexus import NexusPHPClient, PTError, parse_attendance, parse_torrent_list, parse_user_info

PASSWORD = "TestPass123!"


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


LIST_HTML = """
<html><body><table class="torrents">
<tr><td>类别</td><td>标题</td><td>大小</td><td>做种</td><td>下载</td><td>完成</td></tr>
<tr>
 <td>剧集</td>
 <td><a href="details.php?id=101" title="大夏守墓人.S01E24.2160p.WEB-DL.H.265">大夏守墓人.S01E24.2160p</a><br/>大夏守墓人 第24集 4K</td>
 <td>1.5 GB</td><td><a href="seeders">42</a></td><td>3</td><td>120</td>
 <td><span title="2026-12-11 06:00:00">1小时前</span></td>
</tr>
<tr>
 <td>剧集</td>
 <td><a href="details.php?id=102">大夏守墓人.S01E01-E23.1080p.WEB-DL</a> <img alt="Free" src="free.gif"/></td>
 <td>20 GB</td><td>8</td><td>1</td><td>55</td>
 <td>2026-12-10 22:00:00</td>
</tr>
<tr>
 <td>电影</td>
 <td><a href="details.php?id=103">无关电影.Other.Movie.2026.1080p</a></td>
 <td>800 MB</td><td>2</td><td>0</td><td>9</td>
 <td>2026-12-09 10:00:00</td>
</tr>
</table></body></html>
"""

INDEX_HTML = """
<html><body>
<a href="userdetails.php?id=7">tester</a> 等级: <b>Power User</b>
上传量: 1.2 TB 下载量: 300 GB 分享率: 4.0 魔力值: 12,345
<a href="logout.php">登出</a>
</body></html>
"""

LOGIN_HTML = """<html><body><form action="login.php"><input name="password" type="password"/></form></body></html>"""

TORRENT_BYTES = b"d4:info d4:name4:test6:lengthi123eee"


class FakeSiteClient:
    def __init__(self, torrents=None, login_ok=True):
        self.torrents = torrents if torrents is not None else parse_torrent_list(LIST_HTML, "https://pt.example.com")
        self.login_ok = login_ok
        self.searches = []
        self.downloaded = []

    async def check_login(self):
        return parse_user_info(INDEX_HTML if self.login_ok else LOGIN_HTML)

    async def search(self, keyword, *, cat=""):
        self.searches.append((keyword, cat))
        return list(self.torrents)

    async def download_torrent(self, torrent_id):
        self.downloaded.append(str(torrent_id))
        return TORRENT_BYTES


class FakeQB:
    def __init__(self):
        self.added = []

    async def add_torrent_file(self, content, filename, *, category="tesee", savepath=""):
        self.added.append({"content": content, "filename": filename,
                           "category": category, "savepath": savepath})


def _make_site(app, fake=None, **kw):
    sid = pt_models.save_site(
        app.state.db, app.state.settings,
        name=kw.get("name", "测试站"), base_url="https://pt.example.com",
        cookie="c_secure_uid=1; c_secure_pass=abc", enabled=True, priority=10)
    app.state.pt_site_clients = {sid: fake or FakeSiteClient()}
    return sid


# ---------------------------------------------------------------------------
# 解析
# ---------------------------------------------------------------------------

def test_parse_torrent_list():
    rows = parse_torrent_list(LIST_HTML, "https://pt.example.com")
    assert [r["id"] for r in rows] == ["101", "102", "103"]
    first = rows[0]
    assert first["title"] == "大夏守墓人.S01E24.2160p.WEB-DL.H.265"  # title 属性优先
    assert first["size_bytes"] == int(1.5 * 1024 ** 3)
    assert first["seeders"] == 42 and first["leechers"] == 3 and first["completed"] == 120
    assert first["free"] is False
    assert first["download_url"] == "https://pt.example.com/download.php?id=101"
    pack = rows[1]
    assert pack["free"] is True and pack["promo"] == "免费"
    assert pack["seeders"] == 8
    assert rows[2]["size_bytes"] == 800 * 1024 ** 2


def test_parse_user_info():
    info = parse_user_info(INDEX_HTML)
    assert info["logged_in"] is True
    assert info["username"] == "tester"
    assert info["user_class"] == "Power User"
    assert info["uploaded_bytes"] == int(1.2 * 1024 ** 4)
    assert info["downloaded_bytes"] == 300 * 1024 ** 3
    assert info["ratio"] == "4.0"
    assert info["bonus"] == "12,345"
    assert parse_user_info(LOGIN_HTML)["logged_in"] is False


def test_candidate_episodes_and_score():
    eps, complete = candidate_episodes("大夏守墓人.S01E01-E23.1080p", 59)
    assert eps == set(range(1, 24)) and complete is False
    eps, complete = candidate_episodes("某剧 全集 1080p", 12)
    assert eps == set(range(1, 13)) and complete is True
    free = score_candidate({"free": True, "seeders": 5, "title": "x 2160p"},
                           new_eps={1, 2}, target_res="2160p")
    plain = score_candidate({"free": False, "seeders": 5, "title": "x 2160p"},
                            new_eps={1, 2}, target_res="2160p")
    assert free > plain


# ---------------------------------------------------------------------------
# 站点 CRUD / Cookie
# ---------------------------------------------------------------------------

def test_site_crud_and_cookie_encrypted(app, client):
    resp = client.post("/settings/pt/sites/save", data={
        "name": "测试站", "base_url": "pt.example.com", "cookie": "c_secure_uid=9",
        "enabled": "1", "priority": "5", "category": "tesee"}, follow_redirects=False)
    assert resp.status_code == 303 and "err=" not in resp.headers["location"]
    sites = pt_models.list_sites(app.state.db, app.state.settings)
    assert len(sites) == 1
    site = sites[0]
    assert site["base_url"] == "https://pt.example.com"
    assert site["cookie_set"] is True
    # Cookie 经 secret 机制存储：明文不落 settings 表
    assert pt_models.get_site_cookie(app.state.settings, site["id"]) == "c_secure_uid=9"
    row = app.state.db.query_one(
        "SELECT value FROM settings WHERE key=?", (pt_models.cookie_key(site["id"]),))
    assert row is None or "c_secure_uid=9" not in str(row["value"])
    # 站点设置页不回显 Cookie（PT 管理已迁到 /pt/settings）
    page = client.get("/pt/settings")
    assert page.status_code == 200
    assert "c_secure_uid=9" not in page.text
    assert "PT 站点" in page.text and "测试站" in page.text
    # 连通性测试
    app.state.pt_site_clients = {site["id"]: FakeSiteClient()}
    resp = client.post(f"/settings/pt/sites/{site['id']}/test", follow_redirects=False)
    assert resp.status_code == 303 and "err=" not in resp.headers["location"]
    site = pt_models.get_site(app.state.db, site["id"], app.state.settings)
    assert site["last_check_ok"] == 1
    assert site["stats"]["username"] == "tester"
    # 删除后 Cookie 清除
    resp = client.post(f"/settings/pt/sites/{site['id']}/delete", follow_redirects=False)
    assert resp.status_code == 303
    assert pt_models.list_sites(app.state.db) == []
    assert pt_models.get_site_cookie(app.state.settings, site["id"]) == ""


def test_site_test_login_expired(app, client):
    sid = _make_site(app, FakeSiteClient(login_ok=False))
    resp = client.post(f"/settings/pt/sites/{sid}/test", follow_redirects=False)
    assert "err=" in resp.headers["location"]
    site = pt_models.get_site(app.state.db, sid)
    assert site["last_check_ok"] == 0


# ---------------------------------------------------------------------------
# 搜索与手动下载
# ---------------------------------------------------------------------------

def test_search_and_manual_download(app, client):
    sid = _make_site(app)
    qb = FakeQB()
    app.state.mp_qb = qb
    page = client.get("/pt/search", params={"q": "大夏守墓人", "media_type": "tv", "sync": "1"})
    assert page.status_code == 200
    assert "大夏守墓人.S01E24" in page.text
    assert "免费" in page.text
    resp = client.post("/pt/search/download", data={
        "site_id": sid, "torrent_id": "101", "title": "大夏守墓人.S01E24",
        "media_type": "tv", "q": "大夏守墓人"}, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/mp/downloads")
    assert len(qb.added) == 1
    assert qb.added[0]["category"] == "tesee"
    assert qb.added[0]["savepath"] == "/downloads/tv"
    assert qb.added[0]["content"] == TORRENT_BYTES
    rec = pt_models.get_download(app.state.db, sid, "101")
    assert rec and rec["status"] == "pushed"


# ---------------------------------------------------------------------------
# PT 订阅匹配 / 去重 / 完成判定
# ---------------------------------------------------------------------------

def _seed_owned(app, tmdb_id=297924, episodes=(1, 2, 3)):
    db = app.state.db
    lib = db.ms_create_library({"name": "国漫", "kind": "tv", "root_paths": ["/media/x"]})
    series = db.ms_upsert_item({"library_id": lib, "type": "series", "name": "大夏守墓人",
                                "tmdb_id": tmdb_id, "path": "/media/x/大夏守墓人"})
    season = db.ms_upsert_item({"library_id": lib, "type": "season", "name": "Season 1",
                                "parent_id": series, "season_no": 1,
                                "path": "/media/x/大夏守墓人/Season 1"})
    for ep in episodes:
        db.ms_upsert_item({"library_id": lib, "type": "episode", "name": f"E{ep}",
                           "parent_id": season, "season_no": 1, "episode_no": ep,
                           "path": f"/media/x/大夏守墓人/Season 1/E{ep}.strm"})


def test_pt_sub_run_matches_missing_and_dedups(app, client):
    _seed_owned(app, episodes=(1, 2, 3))
    sid = _make_site(app)
    qb = FakeQB()
    sub_id = pt_models.create_sub(
        app.state.db, title="大夏守墓人", media_type="tv", tmdb_id="297924",
        season=1, total_eps=24, target_res="2160p")
    engine = PtSubsEngine(
        app.state.db, app.state.settings, qb=qb,
        site_client_factory=lambda site: app.state.pt_site_clients[int(site["id"])],
        request_interval_sec=0)
    summary = asyncio.run(engine.run_once())
    assert summary["checked"] == 1
    # 缺集 4-24：免费包 E01-E23 覆盖 4-23 + 单集 E24，共 2 个推送
    assert summary["pushed"] == 2, summary
    assert len(qb.added) == 2
    assert all(a["savepath"] == "/downloads/tv" for a in qb.added)
    sub = pt_models.get_sub(app.state.db, sub_id)
    assert sub["state"] == "done"
    assert sub["missing_eps"] == []
    # 第二轮：已齐，不再推送（去重）
    summary2 = asyncio.run(engine.run_once())
    assert summary2["pushed"] == 0
    assert len(qb.added) == 2
    # 无关标题种子未被推送
    assert pt_models.get_download(app.state.db, sid, "103") is None


def test_pt_sub_min_seeders_and_movie(app, client):
    sid = _make_site(app)
    qb = FakeQB()
    sub_id = pt_models.create_sub(
        app.state.db, title="大夏守墓人", media_type="tv", season=1,
        total_eps=24, min_seeders=10)
    engine = PtSubsEngine(
        app.state.db, app.state.settings, qb=qb,
        site_client_factory=lambda site: app.state.pt_site_clients[int(site["id"])],
        request_interval_sec=0)
    summary = asyncio.run(engine.run_once())
    # 做种下限 10：免费包（8 做种）被滤，只推 E24（42 做种）
    assert summary["pushed"] == 1
    sub = pt_models.get_sub(app.state.db, sub_id)
    assert sub["state"] == "following"
    assert 24 not in sub["missing_eps"] and 4 in sub["missing_eps"]


def test_pt_sub_movie_done_when_owned(app, client):
    db = app.state.db
    lib = db.ms_create_library({"name": "电影", "kind": "movie", "root_paths": ["/media/m"]})
    db.ms_upsert_item({"library_id": lib, "type": "movie", "name": "无关电影",
                       "tmdb_id": 555, "path": "/media/m/无关电影.strm"})
    _make_site(app)
    sub_id = pt_models.create_sub(
        db, title="无关电影", media_type="movie", tmdb_id="555")
    sub = pt_models.get_sub(db, sub_id)
    assert owned_episodes(db, sub) == {0}
    engine = PtSubsEngine(
        db, app.state.settings, qb=FakeQB(),
        site_client_factory=lambda site: app.state.pt_site_clients[int(site["id"])],
        request_interval_sec=0)
    summary = asyncio.run(engine.run_once())
    assert summary["pushed"] == 0
    assert pt_models.get_sub(db, sub_id)["state"] == "done"


def test_pt_subs_pages_and_create(app, client):
    _make_site(app)
    resp = client.post("/pt/subs/create", data={
        "title": "后西游记", "media_type": "tv", "season": "1",
        "total_eps": "15", "keywords": "Hou Xi You Ji"}, follow_redirects=False)
    assert resp.status_code == 303
    page = client.get("/pt/subs")
    assert page.status_code == 200 and "后西游记" in page.text
    subs = pt_models.list_subs(app.state.db)
    assert len(subs) == 1 and subs[0]["total_eps"] == 15


def test_nexus_client_download_validation():
    import httpx

    def handler(request):
        if "download.php" in str(request.url):
            return httpx.Response(200, content=b"<html>limit</html>")
        return httpx.Response(200, text=INDEX_HTML)

    transport = httpx.MockTransport(handler)
    client = NexusPHPClient("https://pt.example.com", "uid=1",
                            client=httpx.AsyncClient(transport=transport))
    with pytest.raises(PTError):
        asyncio.run(client.download_torrent("101"))
    info = asyncio.run(client.check_login())
    assert info["logged_in"] is True and info["username"] == "tester"


# ---------------------------------------------------------------------------
# 每日签到
# ---------------------------------------------------------------------------

ATT_PENDING_HTML = """
<html><body>
<a href="userdetails.php?id=7">tester</a> <a href="logout.php">登出</a>
<h1>签到</h1>
<form method="post" action="attendance.php">
<input type="hidden" name="csrf" value="tok123"/>
<input type="submit" name="submit" value="签到"/>
</form>
</body></html>
"""

ATT_SUCCESS_HTML = """
<html><body>
<a href="userdetails.php?id=7">tester</a> <a href="logout.php">登出</a>
<p>签到成功！本次签到获得 120 魔力值，您已连续签到 5 天。</p>
</body></html>
"""

ATT_ALREADY_HTML = """
<html><body>
<a href="userdetails.php?id=7">tester</a> <a href="logout.php">登出</a>
<p>您今天已经签到过了，明天再来吧。连续签到 5 天。</p>
</body></html>
"""


def test_parse_attendance_states():
    state = parse_attendance(ATT_PENDING_HTML)
    assert state["status"] == "pending" and state["has_form"] is True
    state = parse_attendance(ATT_SUCCESS_HTML)
    assert state["status"] == "ok"
    assert state["bonus"] == "120" and state["bonus_value"] == 120.0
    assert state["streak_days"] == 5
    state = parse_attendance(ATT_ALREADY_HTML)
    assert state["status"] == "already" and state["streak_days"] == 5
    assert parse_attendance(LOGIN_HTML)["status"] == "needs_login"


def _attendance_client(handler):
    import httpx

    transport = httpx.MockTransport(handler)
    return NexusPHPClient("https://pt.example.com", "uid=1",
                          client=httpx.AsyncClient(transport=transport))


def test_nexus_attendance_submit_and_recheck():
    calls = []

    def handler(request):
        calls.append((request.method, str(request.url)))
        if request.method == "POST":
            assert b"csrf=tok123" in request.content
            return httpx.Response(200, text=ATT_SUCCESS_HTML)
        return httpx.Response(200, text=ATT_PENDING_HTML)

    import httpx  # noqa: F401  (handler 内引用)

    result = asyncio.run(_attendance_client(handler).attendance())
    assert result["status"] == "ok" and result["bonus"] == "120"
    assert [c[0] for c in calls] == ["GET", "POST"]


def test_nexus_attendance_already_no_post():
    calls = []

    def handler(request):
        calls.append(request.method)
        return httpx.Response(200, text=ATT_ALREADY_HTML)

    result = asyncio.run(_attendance_client(handler).attendance())
    assert result["status"] == "already"
    assert calls == ["GET"]


def test_nexus_attendance_needs_login():
    def handler(request):
        return httpx.Response(200, text=LOGIN_HTML)

    result = asyncio.run(_attendance_client(handler).attendance())
    assert result["status"] == "needs_login"


class FakeCheckinClient:
    """脚本化签到客户端：results 逐次弹出（dict 或 Exception）。"""

    def __init__(self, results):
        self.results = list(results)
        self.calls = 0

    async def attendance(self):
        self.calls += 1
        item = self.results.pop(0) if self.results else {"status": "failed", "message": "无脚本"}
        if isinstance(item, Exception):
            raise item
        return item


def _checkin_engine(app, fake):
    return PtCheckinEngine(
        app.state.db, app.state.settings,
        site_client_factory=lambda site: fake,
        request_interval_sec=0, retry_delay_sec=0)


def test_checkin_engine_success_and_same_day_dedup(app, client):
    sid = _make_site(app)
    fake = FakeCheckinClient([
        {"status": "ok", "bonus": "88", "bonus_value": 88.0,
         "streak_days": 3, "message": "签到成功，获得 88 魔力"}])
    engine = _checkin_engine(app, fake)
    summary = asyncio.run(engine.run_once())
    assert summary["ok"] == 1 and summary["failed"] == 0
    assert fake.calls == 1
    row = pt_models.get_checkin(app.state.db, sid)
    assert row and row["status"] == "ok" and row["bonus"] == "88"
    assert row["streak_days"] == 3
    # 同日第二轮：已有 ok 记录，不重复请求站点
    summary2 = asyncio.run(engine.run_once())
    assert fake.calls == 1
    assert summary2["ok"] == 1 and summary2["details"][0]["skipped"] is True
    # 当日成功即停：force 也不重跑，成功记录不被覆盖
    summary3 = asyncio.run(engine.run_once(force=True))
    assert fake.calls == 1
    assert summary3["ok"] == 1 and summary3["failed"] == 0
    assert pt_models.get_checkin(app.state.db, sid)["status"] == "ok"


def test_checkin_engine_retry_once_then_ok(app, client):
    from datetime import datetime, timedelta

    sid = _make_site(app)
    fake = FakeCheckinClient([
        PTError("站点网络请求失败"),
        {"status": "already", "bonus": "", "bonus_value": None,
         "streak_days": 6, "message": "今日已签到"}])
    engine = _checkin_engine(app, fake)
    summary = asyncio.run(engine.run_once())
    assert fake.calls == 1  # 真失败不立即重试，间隔 ≥30 分钟
    assert summary["failed"] == 1
    row = pt_models.get_checkin(app.state.db, sid)
    assert row["status"] == "failed" and row["attempts"] == 1
    # 间隔未到：第二轮跳过，不发请求
    summary2 = asyncio.run(engine.run_once(force=True))
    assert fake.calls == 1
    assert summary2["details"][0]["skipped"] is True
    # 间隔已到：重试成功（already）
    old = (datetime.now() - timedelta(minutes=31)).isoformat()
    app.state.db.execute(
        "UPDATE pt_checkins SET checked_at=? WHERE site_id=?", (old, sid))
    summary3 = asyncio.run(engine.run_once())
    assert fake.calls == 2
    assert summary3["already"] == 1 and summary3["failed"] == 0
    assert pt_models.get_checkin(app.state.db, sid)["status"] == "already"


def test_checkin_engine_failure_daily_cap(app, client):
    from datetime import datetime, timedelta

    sid = _make_site(app)
    fake = FakeCheckinClient([])  # 脚本耗尽后恒 failed
    engine = _checkin_engine(app, fake)
    for _ in range(3):
        asyncio.run(engine.run_once())
        old = (datetime.now() - timedelta(minutes=31)).isoformat()
        app.state.db.execute(
            "UPDATE pt_checkins SET checked_at=? WHERE site_id=?", (old, sid))
    assert fake.calls == 3
    # 当日已达 3 次上限：不再请求站点
    summary = asyncio.run(engine.run_once(force=True))
    assert fake.calls == 3
    assert summary["details"][0]["skipped"] is True
    assert "明日再试" in summary["details"][0]["message"]
    assert pt_models.get_checkin(app.state.db, sid)["attempts"] == 3


def test_checkin_engine_needs_login_notifies(app, client, monkeypatch):
    import app.pt.engine as pt_engine_mod

    sent = []

    async def fake_notify(settings, event, text):
        sent.append((event, text))
        return True

    monkeypatch.setattr(pt_engine_mod, "tg_notify", fake_notify)
    sid = _make_site(app)
    fake = FakeCheckinClient([
        {"status": "needs_login", "bonus": "", "bonus_value": None,
         "streak_days": None, "message": "登录态失效，请更新 Cookie"}])
    engine = _checkin_engine(app, fake)
    summary = asyncio.run(engine.run_once())
    assert fake.calls == 1  # 登录失效不重试
    assert summary["failed"] == 1
    assert pt_models.get_checkin(app.state.db, sid)["status"] == "needs_login"
    assert sent and sent[0][0] == "pt_checkin" and "测试站" in sent[0][1]
    site = pt_models.get_site(app.state.db, sid)
    assert site["last_check_ok"] == 0  # 连通性状态同步


def test_checkin_web_route_and_settings_view(app, client):
    fake = FakeCheckinClient([
        {"status": "ok", "bonus": "50", "bonus_value": 50.0,
         "streak_days": 2, "message": "签到成功，获得 50 魔力"}])
    sid = _make_site(app, fake)
    resp = client.post(f"/settings/pt/sites/{sid}/checkin", follow_redirects=False)
    assert resp.status_code == 303 and "err=" not in resp.headers["location"]
    assert fake.calls == 1
    page = client.get("/pt/settings")
    assert page.status_code == 200
    assert "今日已签到" in page.text and "+50 魔力" in page.text
    assert "连续 2 天" in page.text and "立即签到" in page.text
    # 保存签到设置
    resp = client.post("/settings/pt/save", data={
        "pt_enabled": "1", "pt_checkin_enabled": "1", "pt_checkin_time": "8:5",
        "pt_poll_interval_sec": "1800", "pt_min_seeders": "1",
        "pt_max_per_run": "3"}, follow_redirects=False)
    assert resp.status_code == 303 and "err=" not in resp.headers["location"]
    from app.mp.common import sget

    assert sget(app.state.settings, "pt_checkin_time") == "08:05"


def test_scheduler_pt_checkin_next_run(app):
    from datetime import datetime

    from app.tesee.scheduler import Scheduler

    sched = Scheduler(app.state.db, app.state.settings, None, None,
                      pt_checkin_engine=_checkin_engine(app, FakeCheckinClient([])))
    after = datetime(2026, 12, 11, 6, 0, 0)
    nxt = sched._next_pt_checkin(after)
    # 未设置时间：明确默认 07:30（不再随机分钟）
    assert nxt == datetime(2026, 12, 11, 7, 30)
    assert sched._next_pt_checkin(after) == nxt  # 计算稳定
    # 已过今日时刻 → 次日
    nxt2 = sched._next_pt_checkin(datetime(2026, 12, 11, 23, 0, 0))
    assert nxt2 == datetime(2026, 12, 12, 7, 30)
    # 显式设置时间 → 精确执行
    from app.mp.common import sset

    sset(app.state.settings, "pt_checkin_time", "09:15")
    assert sched._next_pt_checkin(after) == datetime(2026, 12, 11, 9, 15, 0)
    assert sched._next_run_for("pt_checkin").endswith("09:15:00")
    # run_job_now 可手动触发（无站点 → checked 0）
    result = asyncio.run(sched.run_job_now("pt_checkin"))
    assert result["checked"] == 0


def test_parse_torrent_list_ignores_userdetails_header():
    from app.pt.nexus import parse_torrent_list
    html = """
    <tr><td>欢迎回来, <a href="userdetails.php?id=6955"><b>someuser</b></a> [退出]</td></tr>
    <tr><td><a href="details.php?id=123" title="Test Movie 2026 2160p">Test Movie</a></td>
    <td>2.5 GB</td><td>10</td><td>2</td><td>5</td></tr>
    """
    rows = parse_torrent_list(html, "https://example.com")
    assert len(rows) == 1 and rows[0]["id"] == "123"
