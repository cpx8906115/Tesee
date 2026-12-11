"""媒体库封面测试：2x2 蒙太奇生成、DTO ImageTags、图片端点 ETag、
无海报库无 tag 且 404。"""

from __future__ import annotations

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
