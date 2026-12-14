"""媒体库封面测试：2x2 蒙太奇生成、DTO ImageTags、图片端点 ETag、
无海报库无 tag 且 404；管理员自定义封面上传（校验/优先于拼贴/
删除恢复自动）与面板端点。"""

from __future__ import annotations

import io
from urllib.parse import unquote

import pytest
from fastapi.testclient import TestClient
from PIL import Image

from app.mediaserver.emby_api import make_emby_app
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)

PASSWORD = "test1234"
COLORS = [(255, 0, 0), (0, 255, 0), (0, 0, 255), (255, 255, 0)]


def _seed_library_with_posters(runtime, count=4):
    db = runtime.db
    lib_id = db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    images_dir = runtime.data_dir / "media-images" / "posters"
    images_dir.mkdir(parents=True, exist_ok=True)
    for index in range(count):
        rel = f"media-images/posters/p{index}.jpg"
        Image.new("RGB", (120, 180), COLORS[index]).save(
            runtime.data_dir / rel, format="JPEG")
        db.ms_upsert_item({
            "library_id": lib_id, "type": "movie",
            "name": f"电影{index}", "sort_name": f"电影{index}",
            "path": f"/movies/m{index}.mkv", "poster_path": rel,
            "added_at": f"2026-12-1{index}T00:00:00+00:00",
        })
    return lib_id


@pytest.fixture()
def emby(ms_runtime):
    lib_id = _seed_library_with_posters(ms_runtime)
    empty_lib = ms_runtime.db.ms_create_library({
        "name": "空库", "path": "/empty", "lib_type": "movies"})
    admin = ms_runtime.db.ms_create_user({
        "name": "davide", "password": PASSWORD, "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime, admin, lib_id, empty_lib


def _auth(client):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": "davide", "Pw": PASSWORD})
    assert resp.status_code == 200, resp.text
    return {"X-Emby-Token": resp.json()["AccessToken"]}


def test_montage_generation(ms_runtime):
    lib_id = _seed_library_with_posters(ms_runtime)
    cover = ms_runtime.generate_library_cover(lib_id)
    assert cover is not None and cover.is_file()
    assert cover.parent.name == "libraries"
    with Image.open(cover) as img:
        assert img.size == (800, 450)
        rgb = img.convert("RGB")
        # 最近入库在左上（added_at 最大者为电影3 黄色）
        corners = [
            rgb.getpixel((10, 10)), rgb.getpixel((790, 10)),
            rgb.getpixel((10, 440)), rgb.getpixel((790, 440))]
    expected = [COLORS[3], COLORS[2], COLORS[1], COLORS[0]]
    for got, want in zip(corners, expected):
        assert all(abs(g - w) < 24 for g, w in zip(got, want)), (got, want)
    # tag 由 mtime 派生且稳定
    tag = ms_runtime.library_cover_tag(lib_id)
    assert tag and tag == ms_runtime.library_cover_tag(lib_id)


def test_single_poster_fallback(ms_runtime):
    lib_id = _seed_library_with_posters(ms_runtime, count=1)
    cover = ms_runtime.generate_library_cover(lib_id)
    assert cover is not None
    with Image.open(cover) as img:
        assert img.size == (800, 450)
        pixel = img.convert("RGB").getpixel((400, 225))
    assert all(abs(g - w) < 24 for g, w in zip(pixel, COLORS[0]))


def test_views_dto_and_image_endpoint(emby):
    client, runtime, admin, lib_id, empty_lib = emby
    headers = _auth(client)
    views = client.get(
        f"/Users/{admin}/Views", headers=headers).json()["Items"]
    by_name = {v["Name"]: v for v in views}
    movie_view = by_name["电影"]
    assert movie_view["ImageTags"].get("Primary")
    assert movie_view["BackdropImageTags"] == [
        movie_view["ImageTags"]["Primary"]]
    empty_view = by_name["空库"]
    assert empty_view["ImageTags"] == {}
    assert empty_view["BackdropImageTags"] == []

    # 封面可能在后台重生成（ETag 随 mtime 变化）：取最新 ETag 后
    # 条件请求，至多重试 3 次等生成稳定，最终必须命中 304
    cached = None
    for _ in range(3):
        resp = client.get(
            f"/Items/{movie_view['Id']}/Images/Primary", headers=headers)
        assert resp.status_code == 200
        assert resp.headers["content-type"].startswith("image/")
        etag = resp.headers.get("etag")
        assert etag
        cached = client.get(
            f"/Items/{movie_view['Id']}/Images/Primary",
            headers={**headers, "If-None-Match": etag})
        if cached.status_code == 304:
            break
    assert cached is not None and cached.status_code == 304
    backdrop = client.get(
        f"/Items/{movie_view['Id']}/Images/Backdrop", headers=headers)
    assert backdrop.status_code == 200
    # 无海报库：端点 404
    missing = client.get(
        f"/Items/{empty_view['Id']}/Images/Primary", headers=headers)
    assert missing.status_code == 404
    # 库详情 DTO 同样带 tag
    detail = client.get(
        f"/Users/{admin}/Items/{movie_view['Id']}", headers=headers).json()
    assert detail["ImageTags"].get("Primary")


def _image_bytes(fmt="PNG", color=(10, 20, 30), size=(64, 36)):
    buf = io.BytesIO()
    Image.new("RGB", size, color).save(buf, format=fmt)
    return buf.getvalue()


def test_custom_cover_priority_and_delete_restore(ms_runtime):
    lib_id = _seed_library_with_posters(ms_runtime)
    auto = ms_runtime.generate_library_cover(lib_id)
    assert auto is not None and ms_runtime.library_cover_file(lib_id) == auto
    auto_tag = ms_runtime.library_cover_tag(lib_id)

    custom = ms_runtime.save_custom_library_cover(
        lib_id, _image_bytes(color=(200, 30, 30)))
    assert custom.name == f"{lib_id}.custom.webp"
    assert custom.parent == auto.parent  # 同在 data/media-images/libraries
    assert ms_runtime.custom_library_cover_file(lib_id) == custom
    # 自定义优先：取图/tag/生成都不再走自动拼贴
    assert ms_runtime.library_cover_file(lib_id) == custom
    assert ms_runtime.library_image_file(lib_id) == custom
    assert ms_runtime.generate_library_cover(lib_id) == custom
    tag = ms_runtime.library_cover_tag(lib_id)
    assert tag.startswith("custom-") and tag != auto_tag
    with Image.open(custom) as img:
        pixel = img.convert("RGB").getpixel((5, 5))
    assert all(abs(g - w) < 24 for g, w in zip(pixel, (200, 30, 30)))

    # 删除后恢复自动拼贴；重复删除返回 False
    assert ms_runtime.delete_custom_library_cover(lib_id) is True
    assert ms_runtime.custom_library_cover_file(lib_id) is None
    assert ms_runtime.library_cover_file(lib_id) == auto
    assert not ms_runtime.library_cover_tag(lib_id).startswith("custom-")
    assert ms_runtime.delete_custom_library_cover(lib_id) is False


def test_custom_cover_empty_library(ms_runtime):
    lib_id = ms_runtime.db.ms_create_library({
        "name": "空库", "path": "/empty", "lib_type": "movies"})
    assert ms_runtime.library_cover_tag(lib_id) == ""
    assert ms_runtime.library_cover_file(lib_id) is None
    # 无海报也可有自定义封面（首页/播放器据 tag 显示）
    ms_runtime.save_custom_library_cover(lib_id, _image_bytes("JPEG"))
    assert ms_runtime.library_cover_tag(lib_id).startswith("custom-")
    assert ms_runtime.library_image_file(lib_id) is not None
    assert ms_runtime.delete_custom_library_cover(lib_id) is True
    assert ms_runtime.library_cover_tag(lib_id) == ""


def test_custom_cover_validation(ms_runtime, monkeypatch):
    lib_id = _seed_library_with_posters(ms_runtime, count=1)
    with pytest.raises(ValueError, match="未选择"):
        ms_runtime.save_custom_library_cover(lib_id, b"")
    # 非图片字节（伪装扩展名也无用，按解码判定）
    with pytest.raises(ValueError, match="JPG/PNG/WebP/GIF"):
        ms_runtime.save_custom_library_cover(lib_id, b"not an image")
    # 不在允许格式内（BMP）
    with pytest.raises(ValueError, match="JPG/PNG/WebP/GIF"):
        ms_runtime.save_custom_library_cover(lib_id, _image_bytes("BMP"))
    # 超大小上限
    monkeypatch.setattr(ms_runtime, "CUSTOM_COVER_MAX_BYTES", 16)
    with pytest.raises(ValueError, match="不能超过"):
        ms_runtime.save_custom_library_cover(lib_id, _image_bytes())
    monkeypatch.undo()
    # 超像素上限（解压炸弹防护）
    monkeypatch.setattr(ms_runtime, "CUSTOM_COVER_MAX_PIXELS", 100)
    with pytest.raises(ValueError, match="尺寸过大"):
        ms_runtime.save_custom_library_cover(lib_id, _image_bytes())
    # 校验失败不落盘
    assert ms_runtime.custom_library_cover_file(lib_id) is None


def test_panel_custom_cover_upload_delete(tmp_path):
    from app.main import create_app

    app = create_app(tmp_path / "data", start_watcher=False)
    lib_id = int(app.state.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"}))
    with TestClient(app) as client:
        resp = client.post(
            "/setup",
            data={"username": "admin", "password": "panel-test-pass",
                  "confirm": "panel-test-pass"},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text

        # 未登录不能上传（管理员会话守卫）
        with TestClient(app) as anon:
            resp = anon.post(
                f"/media-server/libraries/{lib_id}/cover",
                files={"cover": ("c.png", _image_bytes(), "image/png")},
                follow_redirects=False)
            assert resp.status_code == 303
            assert "/login" in resp.headers["location"]

        # 上传合法图片：落盘 data/media-images/libraries/<id>.custom.webp
        resp = client.post(
            f"/media-server/libraries/{lib_id}/cover",
            files={"cover": ("c.png", _image_bytes(), "image/png")},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        assert "自定义封面已保存" in unquote(resp.headers["location"])
        saved = (tmp_path / "data" / "media-images" / "libraries"
                 / f"{lib_id}.custom.webp")
        assert saved.is_file()
        # 网页图片端点下发自定义封面，面板显示状态与删除入口
        img = client.get(f"/media/api/libraries/{lib_id}/image")
        assert img.status_code == 200
        assert img.headers["content-type"].startswith("image/")
        page = client.get("/media-server")
        assert page.status_code == 200
        assert "上传封面" in page.text and "自定义封面" in page.text
        assert "删除封面" in page.text

        # 非法类型被拒且不覆盖已有自定义封面
        before = saved.read_bytes()
        resp = client.post(
            f"/media-server/libraries/{lib_id}/cover",
            files={"cover": ("c.jpg", b"not an image", "image/jpeg")},
            follow_redirects=False)
        assert resp.status_code == 303
        assert "err=" in resp.headers["location"]
        assert saved.read_bytes() == before

        # 库不存在被拒
        resp = client.post(
            "/media-server/libraries/999999/cover",
            files={"cover": ("c.png", _image_bytes(), "image/png")},
            follow_redirects=False)
        assert "媒体库不存在" in unquote(resp.headers["location"])

        # 删除恢复自动：无海报库图片端点回到 404，面板不再显示删除入口
        resp = client.post(
            f"/media-server/libraries/{lib_id}/cover/delete",
            follow_redirects=False)
        assert resp.status_code == 303
        assert "已恢复自动拼贴" in unquote(resp.headers["location"])
        assert not saved.exists()
        assert client.get(
            f"/media/api/libraries/{lib_id}/image").status_code == 404
        assert "删除封面" not in client.get("/media-server").text
