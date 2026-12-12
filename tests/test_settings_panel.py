"""设置面板精简测试：5 顶层分组、旧锚点保留、高级折叠、
字段齐全、图片维护与清理端点往返。订阅/PT 已迁出设置中心。"""

from __future__ import annotations

import re
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402

PASSWORD = "panel-test-pass-1"
GROUP_IDS = (
    "group-common", "group-notify", "group-media",
    "group-transfer", "group-system",
)
SECTION_IDS = (
    "security", "pan-accounts", "media", "media-server",
    "archive-trigger", "downloader", "notify", "playback",
    "license", "system",
)
# 重组前全部字段抽样（每组至少一个，含各模板代表字段）
SAMPLE_FIELDS = (
    "media_server_port", "media_image_size_mode", "media_image_webp",
    "media_guangya_mount_prefix", "tmdb_api_key", "emby_url",
    "opensubtitles_api_key", "ua_fixed", "url_cache_expire",
    "hdhaven_app_id", "hdhaven_direct_max_points", "log_retention_days",
    "backup_password", "poll_interval_sec",
)
# 已迁到追更「追更设置」页的字段
SUBS_SAMPLE_FIELDS = (
    "auto_unlock", "candidate_score_weight_size",
)


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303, resp.text
        yield c


def _settings_html(client) -> str:
    resp = client.get("/settings")
    assert resp.status_code == 200, resp.text[:500]
    return resp.text


def test_panel_five_groups_and_sections(client):
    html = _settings_html(client)
    for gid in GROUP_IDS:
        assert f'id="{gid}"' in html
        assert f'href="#{gid}"' in html
    for sid in SECTION_IDS:
        assert f'id="{sid}"' in html, sid
    # 常用组顺序：网盘账号在媒体服务端之前，通知组在媒体组之前
    assert html.index('id="group-common"') < html.index('id="pan-accounts"')
    assert html.index('id="pan-accounts"') < html.index('id="media-server"')
    assert html.index('id="group-notify"') < html.index('id="group-media"')
    assert html.index('id="group-system"') > html.index('id="group-transfer"')
    # 订阅/PT 节已迁出，设置中心不再渲染
    assert 'id="group-subs"' not in html
    assert 'id="subs"' not in html and 'id="pt-sites"' not in html


def test_panel_advanced_details_and_fields(client):
    html = _settings_html(client)
    # 归档对照校验高级区已随 CD2 残留清理移除；bundled 社区授权
    # 下终局令牌高级区隐藏（A3），共 8 个高级区
    assert html.count('class="settings-advanced"') >= 8
    for field in SAMPLE_FIELDS:
        assert f'name="{field}"' in html, field
    # 订阅字段在追更设置页
    subs_html = client.get("/tesee/subs/settings").text
    for field in SUBS_SAMPLE_FIELDS:
        assert f'name="{field}"' in subs_html, field
    # 图片维护已收归媒体服务端面板
    panel_html = client.get("/media-server").text
    assert "图片维护" in panel_html
    assert 'action="/media-server/images/scan"' in panel_html
    assert 'action="/media-server/images/delete-orphans"' in panel_html
    assert 'action="/media-server/images/webp/start"' in panel_html
    assert 'action="/settings/media-server/images/scan"' not in html
    # 设置中心保留清理与图片尺寸配置
    assert "日志与数据清理" in html
    assert 'action="/settings/system/cleanup"' in html
    assert 'value="compact"' in html


def test_media_server_save_compact_and_webp(client, app):
    resp = client.post(
        "/settings/media-server/save",
        data={
            "media_server_enabled": "1",
            "media_server_port": "8140",
            "media_server_name": "Tesee",
            "media_auto_scan_hours": "6",
            "media_image_size_mode": "compact",
            "media_image_webp_present": "1",
            # media_image_webp 不传 = 关
        },
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text[:300]
    settings = app.state.settings
    assert settings.get("media_image_size_mode") == "compact"
    assert settings.get("media_image_webp") == "0"
    html = _settings_html(client)
    assert re.search(r'value="compact" selected', html)


def test_images_scan_and_delete_endpoints(client, app):
    data_dir = Path(app.state.data_dir)
    images = data_dir / "media-images"
    images.mkdir(parents=True, exist_ok=True)
    (images / "orphan.jpg").write_bytes(b"o" * 128)
    resp = client.post("/settings/media-server/images/scan",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert "/media-server" in resp.headers["location"]
    html = client.get("/media-server").text
    assert "孤儿 1 张" in html
    resp = client.post("/settings/media-server/images/delete-orphans",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert not (images / "orphan.jpg").exists()
    manifests = list(data_dir.glob("media-images-orphan-manifest-*.json"))
    assert len(manifests) == 1


def test_system_cleanup_endpoint(client, app):
    db = app.state.db
    db.execute(
        "INSERT INTO history(task_id, file_name, status, created) "
        "VALUES (1, 'old', 'success', '2020-01-01T00:00:00+00:00')")
    resp = client.post("/settings/system/cleanup",
                       data={"item": "history"}, follow_redirects=False)
    assert resp.status_code == 303
    assert db.query_all("SELECT COUNT(*) c FROM history")[0]["c"] == 0
