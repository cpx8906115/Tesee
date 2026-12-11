"""设置中心第二轮测试：搜索 / 完成度 / 导入导出 / 快照回滚 / 审计。

口径：
- 搜索为纯前端（settings.js + 模板 data-search），此处断言结构与关键逻辑标记；
- 完成度由后端 compute_completeness 计算，必需/可选分层；
- 导出默认脱敏（敏感键零明文），口令加密往返可恢复；
- 导入白名单 + 逐项校验，导入前自动快照，可一键回滚；
- 审计落库且敏感键不记值。
"""
from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.config import SettingsStore  # noqa: E402
from app.db import Database  # noqa: E402
from app.main import create_app  # noqa: E402
from app.settings_center import (  # noqa: E402
    REDACTED,
    build_export,
    compute_completeness,
    parse_import_document,
    validate_import_value,
)

PASSWORD = "test-password-123"
SECRET = "TMDB-SECRET-ROUND2-XYZ"


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303, resp.text
        yield c


def fresh_store(tmp_path) -> SettingsStore:
    db = Database(tmp_path / "unit.db")
    store = SettingsStore(db)
    store.seed_defaults()
    return store


# ---------------------------------------------------------------------------
# 搜索：data-search 属性与 settings.js 过滤逻辑结构
# ---------------------------------------------------------------------------

def test_search_data_attributes_and_js(client):
    html = client.get("/settings").text
    assert 'id="settings-search"' in html
    assert 'id="settings-search-empty"' in html
    assert "/static/settings.js" in html
    # 分组与设置项均带 data-search（键名可搜）
    assert 'id="media" data-search=' in html
    for key in ("tmdb_api_key", "emby_api_key", "ai_api_key", "tg_bot_token",
                "poll_interval_sec",
                "hdhaven_app_key", "jying_token", "tg_notify_archive"):
        assert f'data-search="{key}' in html or f' {key} ' in html or key in html
        assert key in html
    # 解锁门控键已迁追更设置页，data-search 随之迁移
    subs_html = client.get("/tesee/subs/settings").text
    for key in ("unlock_daily_max", "auto_unlock"):
        assert key in subs_html
    assert html.count("data-search=") > 60

    js = client.get("/static/settings.js").text
    # 过滤逻辑结构：按 data-search 匹配、命中高亮、滚动定位、闪烁、无结果提示
    assert "data-search" in js
    assert "search-hit" in js and "search-flash" in js
    assert "scrollIntoView" in js
    assert "settings-search-empty" in js
    # 折叠记忆 / 未保存提醒 / 密码显隐 / 即时校验
    assert "tesee-settings-collapse-v1" in js
    assert "localStorage" in js
    assert "beforeunload" in js
    assert "pw-toggle" in js
    assert "field-error" in js


def test_search_keywords_cover_group_and_item(client):
    html = client.get("/settings").text
    # 分组名与说明关键词进入 data-search
    assert "媒体服务" in html and "解锁" in html
    import re

    media_section = re.search(r'id="media" data-search="([^"]+)"', html)
    assert media_section and "TMDB" in media_section.group(1)
    tmdb_item = re.search(r'data-search="tmdb_api_key[^"]*"', html)
    assert tmdb_item, "TMDB 设置项缺少以键名开头的 data-search"


# ---------------------------------------------------------------------------
# 配置完成度
# ---------------------------------------------------------------------------

def test_completeness_empty_state(tmp_path):
    store = fresh_store(tmp_path)
    result = compute_completeness(store)
    assert result["ready"] is False
    assert result["required_ready"] is False
    required_pending = {i["id"] for i in result["required_pending"]}
    assert {"tmdb", "emby", "pan-any"} <= required_pending
    pending_ids = {i["id"] for i in result["pending"]}
    assert {"pan-p115", "pan-guangya", "pan-p123", "ai", "opensubtitles",
            "hdhaven", "jying", "tg", "unlock", "qb"} <= pending_ids
    for item in result["items"]:
        assert item["anchor"] in ("security", "pan-accounts", "media",
                                  "downloader", "notify", "playback", "system",
                                  "/tesee/subs/settings")
        assert isinstance(item["required"], bool)


def test_completeness_required_ready_and_full(tmp_path):
    store = fresh_store(tmp_path)
    store.set_secret("tmdb_api_key", "k")
    store.set("emby_url", "http://127.0.0.1:8096")
    store.set_secret("emby_api_key", "k")
    store.set_secret("p115_cookie", "cookie")
    result = compute_completeness(store)
    assert result["required_ready"] is True
    assert result["ready"] is False  # 可选项仍缺
    # 补齐全部可选项
    store.set_secret("guangya_refresh_token", "r")
    store.set_secret("p123_token", "t")
    store.set_secret("ai_api_key", "k")
    store.set_secret("opensubtitles_api_key", "k")
    store.set_secret("hdhaven_access_token", "t")
    store.set_secret("jying_token", "t")
    store.set_secret("tg_bot_token", "t")
    store.set("tg_chat_id", "123")
    store.set("auto_unlock", "1")
    store.set("unlock_daily_max", "20")
    store.set("unlock_max_per_run", "3")
    store.set("qb_username", "admin")
    result = compute_completeness(store)
    assert result["ready"] is True
    assert result["pending"] == []
    assert result["percent"] == 100


def test_completeness_rendered_on_page(client):
    html = client.get("/settings").text
    assert "配置完成度" in html
    assert "待完善清单" in html
    assert "必需" in html and "可选" in html
    assert 'data-goto-anchor="media"' in html


# ---------------------------------------------------------------------------
# 导出：脱敏与加密
# ---------------------------------------------------------------------------

def test_export_redacts_secrets(app, client):
    app.state.settings.set_secret("tmdb_api_key", SECRET)
    app.state.settings.set_secret("tg_bot_token", "TG-SECRET-ROUND2")
    app.state.settings.set("ai_model", "qwen4-max")
    resp = client.get("/settings/export")
    assert resp.status_code == 200
    assert SECRET not in resp.text
    assert "TG-SECRET-ROUND2" not in resp.text
    doc = resp.json()
    assert doc["format"] == "tesee-settings-export"
    assert doc["encrypted"] is False
    assert doc["settings"]["tmdb_api_key"] == REDACTED
    assert doc["settings"]["ai_model"] == "qwen4-max"
    assert "tmdb_api_key" in doc["sensitive_keys"]
    # 永不导出应用自身凭据
    assert "session_secret" not in doc["settings"]
    assert "web_password_hash" not in doc["settings"]


def test_encrypted_export_import_roundtrip(tmp_path):
    store = fresh_store(tmp_path)
    store.set_secret("tmdb_api_key", SECRET)
    store.set("ai_model", "model-a")
    doc = build_export(store, passphrase="export-pass-1")
    assert doc["encrypted"] is True
    assert SECRET not in json.dumps(doc)
    # 正确口令可解密合并
    values = parse_import_document(doc, "export-pass-1")
    assert values["tmdb_api_key"] == SECRET
    assert values["ai_model"] == "model-a"
    # 错误口令拒绝
    with pytest.raises(ValueError):
        parse_import_document(doc, "wrong-pass")
    with pytest.raises(ValueError):
        parse_import_document(doc, None)


# ---------------------------------------------------------------------------
# 导入：校验、快照、回滚
# ---------------------------------------------------------------------------

def test_import_validation_rules():
    assert validate_import_value("poll_interval_sec", "5")[0] is False
    assert validate_import_value("poll_interval_sec", "300") == (True, "300", "")
    assert validate_import_value("log_level", "debug") == (True, "DEBUG", "")
    assert validate_import_value("log_level", "LOUD")[0] is False
    assert validate_import_value("ua_strategy", "fixed")[0] is True
    assert validate_import_value("ua_strategy", "random")[0] is False
    assert validate_import_value("auto_unlock", True) == (True, "1", "")
    assert validate_import_value("daily_briefing_time", "9:05") == (True, "09:05", "")
    assert validate_import_value("daily_briefing_time", "25:00")[0] is False
    assert validate_import_value("drive_min_interval_sec", "0.1")[0] is False
    assert validate_import_value("ai_model", ["x"])[0] is False


def test_import_rejects_illegal_keys_and_reports(app, client):
    doc = {
        "format": "tesee-settings-export", "version": 1, "encrypted": False,
        "settings": {
            "ai_model": "imported-model",
            "poll_interval_sec": "5",          # 越界
            "evil_key": "x",                    # 非白名单
            "session_secret": "pwned",          # 永不导入
            "tmdb_api_key": REDACTED,           # 脱敏占位跳过
        },
    }
    app.state.settings.set_secret("tmdb_api_key", SECRET)
    resp = client.post("/settings/import", data={"payload_text": json.dumps(doc)})
    assert resp.status_code == 200, resp.text
    result = resp.json()
    assert result["ok"] is True
    by_key = {e["key"]: e for e in result["report"]}
    assert by_key["ai_model"]["status"] == "applied"
    assert by_key["poll_interval_sec"]["status"] == "failed"
    assert by_key["evil_key"]["status"] == "failed"
    assert by_key["session_secret"]["status"] == "failed"
    assert by_key["tmdb_api_key"]["status"] == "skipped"
    assert result["counts"] == {"applied": 1, "skipped": 1, "failed": 3}
    assert app.state.settings.get("ai_model") == "imported-model"
    assert app.state.settings.get_secret("tmdb_api_key") == SECRET  # 占位未覆盖
    # 导入前已自动快照
    assert result["snapshot_id"] >= 1
    snap = app.state.db.latest_settings_snapshot()
    assert snap["source"] == "import"


def test_import_encrypted_via_endpoint(app, client):
    app.state.settings.set_secret("tmdb_api_key", SECRET)
    doc = client.post("/settings/export", data={"passphrase": "pw-123456"}).json()
    app.state.settings.set_secret("tmdb_api_key", "CHANGED")
    bad = client.post("/settings/import", data={
        "payload_text": json.dumps(doc), "passphrase": "nope"})
    assert bad.status_code == 400
    assert app.state.settings.get_secret("tmdb_api_key") == "CHANGED"
    good = client.post("/settings/import", data={
        "payload_text": json.dumps(doc), "passphrase": "pw-123456"})
    assert good.status_code == 200
    assert app.state.settings.get_secret("tmdb_api_key") == SECRET


def test_snapshot_rollback(app, client):
    app.state.settings.set("ai_model", "before-import")
    doc = {"format": "tesee-settings-export", "version": 1, "encrypted": False,
           "settings": {"ai_model": "after-import"}}
    resp = client.post("/settings/import", data={"payload_text": json.dumps(doc)})
    assert resp.json()["ok"] is True
    assert app.state.settings.get("ai_model") == "after-import"
    # 页面展示最近快照与回滚入口
    html = client.get("/settings").text
    assert "回滚到最近快照" in html and "最近快照" in html
    rb = client.post("/settings/rollback")
    assert rb.status_code == 200, rb.text
    assert rb.json()["ok"] is True
    assert app.state.settings.get("ai_model") == "before-import"
    # 回滚前已再快照（可再次回滚撤销）
    assert rb.json()["pre_rollback_snapshot_id"] > rb.json()["snapshot_id"]
    rb2 = client.post("/settings/rollback")
    assert rb2.json()["ok"] is True
    assert app.state.settings.get("ai_model") == "after-import"


def test_import_bad_document_rejected(client):
    resp = client.post("/settings/import", data={"payload_text": "not-json"})
    assert resp.status_code == 400
    resp = client.post("/settings/import", data={
        "payload_text": json.dumps({"format": "other", "version": 1, "settings": {}})})
    assert resp.status_code == 400
    resp = client.post("/settings/import", data={})
    assert resp.status_code == 400


# ---------------------------------------------------------------------------
# 变更审计
# ---------------------------------------------------------------------------

def test_audit_records_changes_without_secret_values(app, client):
    resp = client.post("/settings/media", data={
        "tmdb_api_key": SECRET, "ai_model": "audit-model",
        "ai_base_url": "", "emby_url": "", "subtitle_provider": "opensubtitles",
        "subtitle_daily_max": "20", "subtitle_auto_hour": "3",
        "subtitle_interval_sec": "3", "subtitle_languages": "zh-CN",
        "opensubtitles_username": "",
    }, follow_redirects=False)
    assert resp.status_code == 303
    rows = app.state.db.list_settings_audit(50)
    by_key = {r["key"]: r for r in rows}
    assert "ai_model" in by_key
    assert by_key["ai_model"]["new_summary"] == "audit-model"
    assert by_key["ai_model"]["source"] == "/settings/media"
    assert by_key["ai_model"]["sensitive"] == 0
    assert "tmdb_api_key" in by_key
    tmdb_row = by_key["tmdb_api_key"]
    assert tmdb_row["sensitive"] == 1
    assert tmdb_row["new_summary"] == "已设置"
    # 敏感值零泄漏：审计表与设置页均不含明文
    assert SECRET not in json.dumps(rows, ensure_ascii=False)
    html = client.get("/settings").text
    assert SECRET not in html
    assert "最近变更审计" in html
    assert "tmdb_api_key" in html
    # 值未变的重复保存不重复审计
    before = len(app.state.db.list_settings_audit(200))
    client.post("/settings/media", data={
        "ai_model": "audit-model", "ai_base_url": "", "emby_url": "",
        "subtitle_provider": "opensubtitles", "subtitle_daily_max": "20",
        "subtitle_auto_hour": "3", "subtitle_interval_sec": "3",
        "subtitle_languages": "zh-CN", "opensubtitles_username": "",
    }, follow_redirects=False)
    after = len(app.state.db.list_settings_audit(200))
    ai_rows = [r for r in app.state.db.list_settings_audit(200)
               if r["key"] == "ai_model"]
    assert len(ai_rows) == 1
    assert after >= before  # 其他键可能因表单回落产生变更，但 ai_model 不重复


def test_audit_unit_store(tmp_path):
    store = fresh_store(tmp_path)
    store.set("ai_model", "m1")
    store.set_secret("ai_api_key", "unit-secret")
    store.delete("ai_model")
    rows = store.db.list_settings_audit(20)
    keys = [(r["key"], r["sensitive"]) for r in rows]
    assert ("ai_api_key", 1) in keys
    assert "unit-secret" not in json.dumps(rows, ensure_ascii=False)
    delete_row = next(r for r in rows if r["key"] == "ai_model" and r["new_summary"] == "")
    assert delete_row["old_summary"] == "m1"
