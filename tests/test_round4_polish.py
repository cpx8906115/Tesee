"""第四轮优化 + 美化：批量 enrich 等价性、SQL 过滤、轮询错峰、空状态与设计令牌。"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from pathlib import Path

from app import main as web
from app.db import Database
from app.tesee import models

ROOT = Path(__file__).resolve().parent.parent
TEMPLATES = ROOT / "app" / "templates"
STATIC = ROOT / "app" / "static"


def _db(tmp_path) -> Database:
    return Database(str(tmp_path / "tesee.db"))


# ---------------------------------------------------------------------------
# 批量 enrich：结果与逐个 enrich 等价，且运行记录只查一次
# ---------------------------------------------------------------------------

def test_batch_sync_enrich_matches_single_and_one_query(tmp_path):
    db = _db(tmp_path)
    t1 = db.create_sync_task({"name": "任务一", "media_dir": "/a", "strm_dir": "/b"})
    t2 = db.create_sync_task({"name": "任务二", "media_dir": "/c", "strm_dir": "/d"})
    t3 = db.create_sync_task({"name": "未运行", "media_dir": "/e", "strm_dir": "/f"})
    r1 = db.create_sync_run(t1)
    db.update_sync_run(r1, {"status": "success", "finished_at": "2026-12-09T01:00:00+00:00"})
    r2 = db.create_sync_run(t1)  # 更新的一条应成为 latest
    db.update_sync_run(r2, {"status": "failed", "finished_at": "2026-12-09T02:00:00+00:00"})
    r3 = db.create_sync_run(t2)  # running

    tasks = web._list_sync_tasks(db)
    singles = [web._enrich_sync_task(db, t) for t in tasks]

    calls = {"n": 0}
    orig = db.query_all

    def counting(sql, params=()):
        if "sync_runs" in sql:
            calls["n"] += 1
        return orig(sql, params)

    db.query_all = counting  # type: ignore[method-assign]
    try:
        batch = web._enrich_sync_tasks(db, tasks)
    finally:
        db.query_all = orig  # type: ignore[method-assign]

    assert batch == singles
    assert calls["n"] == 1  # 3 个任务只查一次 sync_runs
    by_id = {t["id"]: t for t in batch}
    assert by_id[t1]["last_run_id"] == r2
    assert by_id[t2]["running"] is True and by_id[t2]["last_run_id"] == r3
    assert by_id[t3]["last_status_label"] == "未运行"


def test_batch_rapid_and_clean_enrich_match_single(tmp_path):
    db = _db(tmp_path)
    rt = db.create_rapid_task({"name": "秒传一", "source_dir": "/s", "target_dir": "/t"})
    ct = db.create_clean_task({"name": "清理一", "root_dir": "/r"})
    rr = db.create_rapid_run(rt)
    db.update_rapid_run(rr, {"status": "success"})
    cr = db.create_clean_run(ct)
    db.update_clean_run(cr, {"status": "failed"})

    rapid_tasks = web._list_rapid_tasks(db)
    assert web._enrich_rapid_tasks(db, rapid_tasks) == [
        web._enrich_rapid_task(db, t) for t in rapid_tasks
    ]
    clean_tasks = web._list_clean_tasks(db)
    assert web._enrich_clean_tasks(db, clean_tasks) == [
        web._enrich_clean_task(db, t) for t in clean_tasks
    ]


def test_latest_runs_by_task_rejects_unknown_table(tmp_path):
    db = _db(tmp_path)
    try:
        db.latest_runs_by_task("history", [1])
    except ValueError:
        pass
    else:
        raise AssertionError("未知表名应被拒绝")
    assert db.latest_runs_by_task("sync_runs", []) == {}


# ---------------------------------------------------------------------------
# 今日归档成功数：SQL COUNT 与旧内存计数口径一致
# ---------------------------------------------------------------------------

def test_today_success_count_sql_matches_memory(tmp_path):
    db = _db(tmp_path)
    now = datetime.now(timezone.utc)
    today_local = datetime.now().date().isoformat()
    # 今日（本地）成功 2 条、失败 1 条；昨日成功 1 条
    for status, created in (
        ("success", now.isoformat(timespec="seconds")),
        ("ok", now.isoformat(timespec="seconds")),
        ("failed", now.isoformat(timespec="seconds")),
        ("success", (now - timedelta(days=1)).isoformat(timespec="seconds")),
    ):
        db.add_history({"status": status, "created": created, "file_name": "x.mkv"})
    expected = sum(
        1 for r in web._list_history(db, limit=1000, offset=0)
        if web._created_date_str(r.get("created")) == today_local
        and str(r.get("status") or "").lower() in web.SUCCESS_STATUSES
    )
    assert web._today_success_count(db) == expected == 2


def test_list_history_offset_not_mistaken_for_task_id(tmp_path):
    """回归：_list_history 曾把 offset 位置传参误作 task_id，列表恒空。"""
    db = _db(tmp_path)
    for i in range(3):
        db.add_history({"status": "success", "file_name": f"f{i}.mkv"})
    rows = web._list_history(db, limit=2, offset=0)
    assert len(rows) == 2
    rows2 = web._list_history(db, limit=2, offset=2)
    assert len(rows2) == 1
    assert rows[0]["id"] != rows2[0]["id"]


# ---------------------------------------------------------------------------
# models SQL 过滤：sub_id / unlock_ids / pan
# ---------------------------------------------------------------------------

def test_models_sql_filters(tmp_path):
    db = _db(tmp_path)
    s1 = models.create_sub(db, title="剧一")
    s2 = models.create_sub(db, title="剧二")
    u1 = models.add_unlock_log(db, sub_id=s1, title="剧一", status="ok")
    u2 = models.add_unlock_log(db, sub_id=s2, title="剧二", status="ok")
    models.add_transfer(db, unlock_id=u1, pan="guangya", status="ok")
    models.add_transfer(db, unlock_id=u1, pan="115", status="failed")
    models.add_transfer(db, unlock_id=u2, pan="guangya", status="ok")

    assert [u.id for u in models.list_unlock_logs(db, sub_id=s1)] == [u1]
    assert len(models.list_unlock_logs(db)) == 2
    assert len(models.list_transfers(db, unlock_ids={u1})) == 2
    assert models.list_transfers(db, unlock_ids=set()) == []
    assert len(models.list_transfers(db, pan="115")) == 1
    assert len(models.list_transfers(db, pan="guangya", status="ok")) == 2


# ---------------------------------------------------------------------------
# 前端：轮询错峰、海报优先级、空状态、设计令牌
# ---------------------------------------------------------------------------

def test_polling_stagger_and_inflight_guard():
    js = (STATIC / "app.js").read_text(encoding="utf-8")
    assert "SYSTEM_STAGGER_MS = 5000" in js
    assert "pollInFlight" in js
    assert "systemPolledOnce" in js
    # 仍是单个共享定时器
    assert js.count("setInterval(pollStatus") == 1


def test_poster_fetchpriority_first_row():
    discover = (TEMPLATES / "mp_discover.html").read_text(encoding="utf-8")
    assert 'loop.index <= 5' in discover and 'fetchpriority="high"' in discover
    subs = (TEMPLATES / "tesee_subs.html").read_text(encoding="utf-8")
    assert 'loop.index <= 2' in subs and 'fetchpriority="high"' in subs
    detail = (TEMPLATES / "tesee_sub_detail.html").read_text(encoding="utf-8")
    assert 'fetchpriority="high"' in detail and 'decoding="async"' in detail


def test_empty_state_macro_and_usage():
    macro = (TEMPLATES / "_empty_state.html").read_text(encoding="utf-8")
    assert "empty-state-icon" in macro and "empty-state-action" in macro
    for name in ("tasks.html", "history.html", "tesee_subs.html",
                 "tesee_transfers.html", "tesee_unlocks.html", "dashboard.html"):
        text = (TEMPLATES / name).read_text(encoding="utf-8")
        assert "empty_state(" in text, name
        assert 'from "_empty_state.html" import empty_state' in text, name


def test_design_tokens_and_motion_guards():
    css = (STATIC / "app.css").read_text(encoding="utf-8")
    for token in ("--space-4", "--radius-md", "--radius-pill",
                  "--shadow-hover", "--transition-fast", "--warn-border"):
        assert token in css, token
    assert "translateY(-1px)" in css  # 卡片 hover 微升
    assert "@keyframes page-in" in css
    assert "prefers-reduced-motion: reduce" in css
    # 已删除的无引用类不应再出现
    assert ".plain-list" not in css
    assert ".skeleton-poster-row" not in css
    # 重复选择器已合并（同级仅一处定义）
    assert css.count(".field-error {") == 1
    # 顶层（非媒体查询内）定义各一处；媒体查询内的尺寸覆盖不计
    assert css.count("\n.poster {") == 1
    assert css.count("\n.poster-lg {") == 1


def test_login_and_license_branding():
    login = (TEMPLATES / "login.html").read_text(encoding="utf-8")
    assert "auth-features" in login
    assert "云盘归档与 STRM 同步" in login
    lic = (TEMPLATES / "license.html").read_text(encoding="utf-8")
    assert "license-hero" in lic and "license-points" in lic
    assert "7 天宽限期" in lic


def test_dashboard_system_card_icons():
    dash = (TEMPLATES / "dashboard.html").read_text(encoding="utf-8")
    assert dash.count("sys-section-icon") == 4
    assert "badge badge-lg" in dash
