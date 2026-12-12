"""全局日志聚合测试：多来源统一倒序、分类/级别/关键词筛选、清理范围、旧入口重定向。"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.global_logs import query_global_logs  # noqa: E402
from app.main import create_app  # noqa: E402
from app.tesee import models  # noqa: E402

PASSWORD = "test-password-123"


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post("/setup", data={"username": "admin", "password": PASSWORD,
                                      "confirm": PASSWORD}, follow_redirects=False)
        assert resp.status_code == 303
        yield c


def _seed(db):
    models.add_log(db, "INFO", "web", "应用日志一条")
    db.execute("INSERT INTO history (file_name,status,title,created) VALUES (?,?,?,?)",
               ("a.mkv", "success", "归档片", "2999-01-01T00:00:00"))
    db.execute("INSERT INTO tesee_checkin_log (site,day,ts,ok,points,message) "
               "VALUES (?,?,?,?,?,?)",
               ("hdhaven", "2026-12-12", "2026-12-12T06:30:00", 1, 5, "签到成功"))
    db.execute("INSERT INTO play_records (item_name,result,drive,created) VALUES (?,?,?,?)",
               ("播放片", "failed", "p115", "2026-12-12T07:00:00"))


def test_global_logs_aggregate_and_filter(app, client):
    _seed(app.state.db)
    page = client.get("/logs")
    assert page.status_code == 200
    assert "全局日志" in page.text and "追更日志" not in page.text
    for text in ("应用日志一条", "归档片", "签到成功", "播放片"):
        assert text in page.text
    # 时间倒序：2999 归档在最前
    assert page.text.index("归档片") < page.text.index("播放片")
    page = client.get("/logs?category=checkin")
    assert "签到成功" in page.text and "归档片" not in page.text
    page = client.get("/logs?level=ERROR")
    assert "播放片" in page.text and "应用日志一条" not in page.text
    page = client.get("/logs?q=归档片")
    assert "归档片" in page.text and "播放片" not in page.text


def test_global_logs_clear_only_app_logs(app, client):
    _seed(app.state.db)
    resp = client.post("/logs/clear", follow_redirects=False)
    assert resp.status_code == 303
    assert models.count_logs(app.state.db) == 0
    rows, total = query_global_logs(app.state.db)
    assert total >= 3  # 归档/签到/播放业务记录不清


def test_slow_requests_hidden_by_default(app, client):
    _seed(app.state.db)
    for i in range(5):
        app.state.db.execute(
            "INSERT INTO slow_requests (method,path,duration_ms,status_code,created) "
            "VALUES (?,?,?,?,?)",
            ("GET", f"/media/api/items/{i}/image/Primary", 2119, 200,
             "2026-12-12T08:00:00+00:00"))
    # 默认视图与 WARNING 筛选都不刷屏
    page = client.get("/logs")
    assert "慢请求已隐藏" in page.text and "/image/Primary" not in page.text
    page = client.get("/logs?level=WARNING")
    assert "/image/Primary" not in page.text
    # 系统分类与显式开关可看
    assert "/image/Primary" in client.get("/logs?category=system").text
    assert "/image/Primary" in client.get("/logs?slow=1").text
    rows, total = query_global_logs(app.state.db)
    assert all(r["category"] != "system" for r in rows)
    rows, total = query_global_logs(app.state.db, include_slow=True)
    assert sum(1 for r in rows if r["category"] == "system") == 5


def test_mixed_ts_formats_sort_desc(app, client):
    db = app.state.db
    # 本地串 16:39（无时区）与 UTC ISO 02:17+00:00（=10:17 本地）：
    # 文本排序会把带 T 的旧日志顶到前面，归一化后新日志在前。
    db.execute("INSERT INTO history (file_name,status,title,created) VALUES (?,?,?,?)",
               ("new.mkv", "success", "新归档", "2026-12-12 16:39:00"))
    db.execute("INSERT INTO slow_requests (method,path,duration_ms,status_code,created) "
               "VALUES (?,?,?,?,?)",
               ("GET", "/old-slow", 3000, 200, "2026-12-12T02:17:24+00:00"))
    rows, _ = query_global_logs(db, include_slow=True)
    assert rows[0]["message"].startswith("新归档")


def test_old_tesee_logs_redirects(client):
    resp = client.get("/tesee/logs?level=ERROR", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"] == "/logs?level=ERROR"
