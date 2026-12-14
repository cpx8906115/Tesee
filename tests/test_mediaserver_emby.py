"""Emby 协议契约测试：鉴权/视图/条目/播放信息/流/进度/续播/下一集/
已看收藏/图片/字幕/授权门控/时长懒探测，全流程经 TestClient 验证。"""

from __future__ import annotations

import asyncio
import stat

import pytest
from fastapi.testclient import TestClient

from app.mediaserver.emby_api import make_emby_app
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)

PASSWORD = "secret123"


@pytest.fixture()
def emby(ms_runtime, tmp_path):
    scan_sample_libraries(ms_runtime, tmp_path)
    admin = ms_runtime.db.ms_create_user({
        "name": "davide", "password": PASSWORD, "is_admin": 1})
    viewer = ms_runtime.db.ms_create_user({
        "name": "viewer", "password": "viewer123", "is_admin": 0})
    # 用上下文管理器保持 TestClient 事件循环存活，后台探测任务才能跑完
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime, admin, viewer


def _auth(client, username="davide", password=PASSWORD, field="Pw"):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": username, field: password})
    assert resp.status_code == 200, resp.text
    return resp.json()


def _headers(token):
    return {"X-Emby-Token": token}


def _movie_id(runtime, name="测试电影"):
    items, _ = runtime.db.ms_query_items(recursive=True, search=name)
    return int(items[0]["id"])


def _episode_ids(runtime):
    items, _ = runtime.db.ms_query_items(
        recursive=True, types=["episode"], limit=None)
    items.sort(key=lambda e: int(e["episode_no"] or 0))
    return [int(e["id"]) for e in items]


def test_public_endpoints_and_auth_flow(emby):
    client, runtime, admin, _viewer = emby
    info = client.get("/System/Info/Public")
    assert info.status_code == 200
    assert info.json()["ServerName"] == "Tesee"
    assert info.json()["Id"] == runtime.server_id()
    assert client.get("/emby/System/Info/Public").status_code == 200

    public_users = client.get("/Users/Public")
    assert public_users.status_code == 200
    assert {u["Name"] for u in public_users.json()} == {"davide", "viewer"}

    bad = client.post("/Users/AuthenticateByName",
                      json={"Username": "davide", "Pw": "wrong"})
    assert bad.status_code == 401

    auth = _auth(client)
    assert auth["User"]["Id"] == str(admin)
    assert auth["User"]["Policy"]["IsAdministrator"] is True
    assert auth["ServerId"] == runtime.server_id()
    token = auth["AccessToken"]

    # Password 字段兼容
    auth2 = _auth(client, field="Password")
    assert auth2["AccessToken"]

    full_info = client.get("/System/Info", headers=_headers(token))
    assert full_info.status_code == 200
    assert full_info.json()["HttpServerPortNumber"] == 8140


def test_auth_three_ways_and_401(emby):
    client, _runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    url = f"/Users/{admin}/Views"
    assert client.get(url).status_code == 401
    assert client.get(url, headers={"X-Emby-Token": token}).status_code == 200
    assert client.get(
        url, headers={"X-MediaBrowser-Token": token}).status_code == 200
    assert client.get(f"{url}?api_key={token}").status_code == 200
    mediabrowser = (
        'MediaBrowser Client="SenPlayer", Device="iPhone", '
        f'DeviceId="abc", Version="1.0", Token="{token}"')
    assert client.get(
        url, headers={"X-Emby-Authorization": mediabrowser}).status_code == 200
    assert client.get(
        url, headers={"Authorization": mediabrowser}).status_code == 200
    assert client.get(
        url, headers={"X-Emby-Token": "bogus"}).status_code == 401


def test_views_items_pagination_search_sort(emby):
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    views = client.get(f"/Users/{admin}/Views", headers=_headers(token)).json()
    assert views["TotalRecordCount"] == 2
    movie_view = [v for v in views["Items"]
                  if v["CollectionType"] == "movies"][0]
    assert movie_view["Type"] == "CollectionFolder"
    assert movie_view["RecursiveItemCount"] == 2

    items = client.get(
        f"/Users/{admin}/Items?ParentId={movie_view['Id']}",
        headers=_headers(token)).json()
    assert items["TotalRecordCount"] == 2
    names = [i["Name"] for i in items["Items"]]
    assert names == sorted(names)  # SortName 默认升序

    page = client.get(
        f"/Users/{admin}/Items?ParentId={movie_view['Id']}"
        "&StartIndex=1&Limit=1", headers=_headers(token)).json()
    assert page["TotalRecordCount"] == 2 and len(page["Items"]) == 1
    assert page["StartIndex"] == 1

    by_year = client.get(
        f"/Users/{admin}/Items?ParentId={movie_view['Id']}"
        "&SortBy=ProductionYear&SortOrder=Descending",
        headers=_headers(token)).json()
    assert by_year["Items"][0]["ProductionYear"] == 2024

    search = client.get(
        f"/Users/{admin}/Items?SearchTerm=测试&Recursive=true",
        headers=_headers(token)).json()
    assert search["TotalRecordCount"] >= 2

    hints = client.get(
        "/Search/Hints?SearchTerm=测试电影", headers=_headers(token)).json()
    assert hints["TotalRecordCount"] == 1
    assert hints["SearchHints"][0]["Type"] == "Movie"
    assert hints["SearchHints"][0]["ProductionYear"] == 2024

    # /emby 前缀等价
    prefixed = client.get(
        f"/emby/Users/{admin}/Items?ParentId={movie_view['Id']}",
        headers=_headers(token))
    assert prefixed.status_code == 200
    assert prefixed.json()["TotalRecordCount"] == 2


def test_series_seasons_episodes_and_detail(emby):
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    series_items, _ = runtime.db.ms_query_items(types=["series"], recursive=True)
    series_id = int(series_items[0]["id"])
    seasons = client.get(
        f"/Shows/{series_id}/Seasons?UserId={admin}",
        headers=_headers(token)).json()
    assert seasons["TotalRecordCount"] == 1
    season = seasons["Items"][0]
    assert season["Type"] == "Season" and season["IndexNumber"] == 1
    episodes = client.get(
        f"/Shows/{series_id}/Episodes?SeasonId={season['Id']}&UserId={admin}",
        headers=_headers(token)).json()
    assert episodes["TotalRecordCount"] == 3
    ep1 = episodes["Items"][0]
    assert ep1["Type"] == "Episode"
    assert ep1["IndexNumber"] == 1 and ep1["ParentIndexNumber"] == 1
    assert ep1["SeriesName"] == "测试剧集"
    assert ep1["ProviderIds"] == {"Tmdb": "10"}
    assert ep1["ImageTags"].get("Primary")

    detail = client.get(
        f"/Users/{admin}/Items/{ep1['Id']}", headers=_headers(token)).json()
    assert detail["Name"] == "第一集标题"
    assert detail["MediaSources"][0]["SupportsDirectPlay"] is True
    detail2 = client.get(f"/Items/{ep1['Id']}", headers=_headers(token))
    assert detail2.status_code == 200
    assert client.get("/Items/99999", headers=_headers(token)).status_code == 404


def test_playback_info_and_stream_range_and_redirect(emby):
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    local_id = _movie_id(runtime, "本地电影")
    info = client.post(
        f"/Items/{local_id}/PlaybackInfo", json={},
        headers=_headers(token)).json()
    source = info["MediaSources"][0]
    assert source["Protocol"] == "Http"
    assert source["SupportsTranscoding"] is False
    assert source["RunTimeTicks"] == 90 * 60 * 10_000_000
    assert f"api_key={token}" in source["DirectStreamUrl"]
    assert info["PlaySessionId"]
    subtitle_streams = [s for s in source["MediaStreams"]
                        if s["Type"] == "Subtitle"]
    assert len(subtitle_streams) == 1
    assert subtitle_streams[0]["Codec"] == "ass"
    assert subtitle_streams[0]["Language"] == "eng"
    assert subtitle_streams[0]["DeliveryMethod"] == "External"

    # 本地文件 Range 206
    resp = client.get(
        f"/Videos/{local_id}/stream?api_key={token}",
        headers={"Range": "bytes=0-99"})
    assert resp.status_code == 206
    assert len(resp.content) == 100
    assert resp.headers["content-range"].startswith("bytes 0-99/")

    # STRM http 源 302
    ep1 = _episode_ids(runtime)[0]
    resp = client.get(
        f"/Videos/{ep1}/stream?api_key={token}", follow_redirects=False)
    assert resp.status_code == 302
    assert resp.headers["location"] == "https://example.com/show/s01e01.mkv"

    # 字幕端点
    sub_url = subtitle_streams[0]["DeliveryUrl"]
    sub_resp = client.get(sub_url)
    assert sub_resp.status_code == 200
    assert "Script Info" in sub_resp.text
    assert client.get(
        f"/Videos/{local_id}/{local_id}/Subtitles/9/Stream.srt?api_key={token}"
    ).status_code == 404


def test_sessions_resume_nextup_played_favorite(emby):
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    headers = _headers(token)
    movie_id = _movie_id(runtime)
    ep_ids = _episode_ids(runtime)
    runtime_ticks = 100 * 60 * 10_000_000

    resp = client.post("/Sessions/Playing", json={
        "ItemId": str(movie_id), "PositionTicks": 0}, headers=headers)
    assert resp.status_code == 204
    resp = client.post("/Sessions/Playing/Progress", json={
        "ItemId": str(movie_id), "PositionTicks": runtime_ticks // 2},
        headers=headers)
    assert resp.status_code == 204

    resume = client.get(
        f"/Users/{admin}/Items/Resume", headers=headers).json()
    assert [i["Id"] for i in resume["Items"]] == [str(movie_id)]
    assert resume["Items"][0]["UserData"]["PlaybackPositionTicks"] == (
        runtime_ticks // 2)

    # Stopped 未达 90%：保留进度
    client.post("/Sessions/Playing/Stopped", json={
        "ItemId": str(movie_id), "PositionTicks": runtime_ticks // 2},
        headers=headers)
    detail = client.get(f"/Items/{movie_id}", headers=headers).json()
    assert detail["UserData"]["Played"] is False

    # Stopped 达 95%：判定看完、位置清零
    client.post("/Sessions/Playing/Stopped", json={
        "ItemId": str(movie_id),
        "PositionTicks": int(runtime_ticks * 0.95)}, headers=headers)
    detail = client.get(f"/Items/{movie_id}", headers=headers).json()
    assert detail["UserData"]["Played"] is True
    assert detail["UserData"]["PlaybackPositionTicks"] == 0
    assert detail["UserData"]["PlayCount"] == 1
    resume = client.get(
        f"/Users/{admin}/Items/Resume", headers=headers).json()
    assert resume["TotalRecordCount"] == 0

    # 看完第一集后 NextUp 给第二集
    ep_runtime = 24 * 60 * 10_000_000
    client.post("/Sessions/Playing/Stopped", json={
        "ItemId": str(ep_ids[0]),
        "PositionTicks": int(ep_runtime * 0.99)}, headers=headers)
    next_up = client.get(
        f"/Shows/NextUp?UserId={admin}", headers=headers).json()
    assert [i["Id"] for i in next_up["Items"]] == [str(ep_ids[1])]

    # Played / Favorite 切换
    resp = client.post(
        f"/Users/{admin}/FavoriteItems/{movie_id}", headers=headers)
    assert resp.json()["IsFavorite"] is True
    favs = client.get(
        f"/Users/{admin}/Items?Filters=IsFavorite&Recursive=true",
        headers=headers).json()
    assert favs["TotalRecordCount"] == 1
    resp = client.delete(
        f"/Users/{admin}/FavoriteItems/{movie_id}", headers=headers)
    assert resp.json()["IsFavorite"] is False
    resp = client.delete(
        f"/Users/{admin}/PlayedItems/{movie_id}", headers=headers)
    assert resp.json()["Played"] is False
    resp = client.post(
        f"/Users/{admin}/PlayedItems/{movie_id}", headers=headers)
    assert resp.json()["Played"] is True


def test_images_200_and_404(emby):
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    movie_id = _movie_id(runtime)
    poster = client.get(
        f"/Items/{movie_id}/Images/Primary?api_key={token}")
    assert poster.status_code == 200
    assert poster.content.startswith(b"\xff\xd8")
    backdrop = client.get(
        f"/Items/{movie_id}/Images/Backdrop?api_key={token}")
    assert backdrop.status_code == 200
    assert client.get(
        f"/Items/{movie_id}/Images/Logo?api_key={token}").status_code == 404
    assert client.get(
        f"/Items/{movie_id}/Images/Primary").status_code == 401


def test_user_scope_403(emby):
    client, _runtime, admin, viewer = emby
    viewer_token = _auth(client, "viewer", "viewer123")["AccessToken"]
    assert client.get(
        f"/Users/{admin}/Items",
        headers=_headers(viewer_token)).status_code == 403
    assert client.post(
        f"/Users/{admin}/PlayedItems/1",
        headers=_headers(viewer_token)).status_code == 403
    admin_token = _auth(client)["AccessToken"]
    # 管理员可代查只读
    assert client.get(
        f"/Users/{viewer}/Items",
        headers=_headers(admin_token)).status_code == 200
    # 管理员也不能代写播放状态
    assert client.post(
        f"/Users/{viewer}/PlayedItems/1",
        headers=_headers(admin_token)).status_code == 403


def test_license_gate_403(ms_runtime, tmp_path):
    class DeniedLicense:
        def feature_allowed(self, feature):
            return False

    ms_runtime.license_manager = DeniedLicense()
    client = TestClient(make_emby_app(ms_runtime))
    resp = client.get("/System/Info/Public")
    assert resp.status_code == 403
    assert resp.json()["error"] == "license_required"
    assert client.post("/Users/AuthenticateByName", json={}).status_code == 403


def test_lazy_runtime_probe(emby, tmp_path):
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    local_id = _movie_id(runtime, "本地电影")
    # 清掉时长并装假 ffprobe（输出 123.5 秒）
    runtime.db.ms_update_item(local_id, {"runtime_ticks": 0})
    fake = tmp_path / "ffprobe"
    fake.write_text(
        '#!/bin/sh\necho \'{"format": {"duration": "123.5"}}\'\n',
        encoding="utf-8")
    fake.chmod(fake.stat().st_mode | stat.S_IEXEC)
    runtime.ffprobe_path = str(fake)

    async def _trigger():
        info = client.post(
            f"/Items/{local_id}/PlaybackInfo", json={},
            headers=_headers(token))
        assert info.status_code == 200
        for _ in range(200):
            item = runtime.db.ms_get_item(local_id)
            if int(item["runtime_ticks"] or 0) > 0:
                break
            await asyncio.sleep(0.05)
        return runtime.db.ms_get_item(local_id)

    item = asyncio.run(_trigger())
    assert item["runtime_ticks"] == int(123.5 * 10_000_000)
    assert item["runtime_probed_at"]
    # 探测后 PlaybackInfo 带上时长
    info = client.post(
        f"/Items/{local_id}/PlaybackInfo", json={},
        headers=_headers(token)).json()
    assert info["MediaSources"][0]["RunTimeTicks"] == int(123.5 * 10_000_000)


def test_probe_failure_marks_probed(emby, tmp_path):
    _client, runtime, _admin, _viewer = emby
    local_id = _movie_id(runtime, "本地电影")
    runtime.db.ms_update_item(local_id, {"runtime_ticks": 0})
    fake = tmp_path / "ffprobe"
    fake.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
    fake.chmod(fake.stat().st_mode | stat.S_IEXEC)
    runtime.ffprobe_path = str(fake)
    item = runtime.db.ms_get_item(local_id)

    async def _run():
        assert runtime.maybe_probe(item) is True
        for _ in range(50):
            current = runtime.db.ms_get_item(local_id)
            if current["runtime_probed_at"]:
                break
            await asyncio.sleep(0.05)
        return runtime.db.ms_get_item(local_id)

    probed = asyncio.run(_run())
    assert probed["runtime_ticks"] == 0
    assert probed["runtime_probed_at"]
    # 已探测且条目未更新：不重复探测
    assert runtime.maybe_probe(probed) is False


def test_landing_page_root_and_web(emby):
    client, runtime, _admin, _viewer = emby
    for path in ("/", "/web/", "/web/index.html"):
        resp = client.get(path)
        assert resp.status_code == 200, path
        assert "text/html" in resp.headers["content-type"]
        assert runtime.server_name() in resp.text
        assert "媒体服务端运行中" in resp.text
        assert "SenPlayer" in resp.text and "Infuse" in resp.text
        # 默认按请求 Host 推导（TestClient 无端口 → 同源 /media），不写死个人域名
        assert "http://testserver/media" in resp.text
    # 直连媒体端口访问时推导到同主机管理端默认端口
    resp = client.get("/", headers={"host": "media.example.org:8140"})
    assert "http://media.example.org:8120/media" in resp.text
    # API 路由不受落地页影响
    assert client.get("/System/Info/Public").status_code == 200
    assert client.get("/emby/System/Info/Public").status_code == 200


def test_landing_page_web_url_override_and_license_lock(ms_runtime):
    ms_runtime.settings.set("media_web_url", "https://example.com/media")
    client = TestClient(make_emby_app(ms_runtime))
    resp = client.get("/")
    assert resp.status_code == 200
    assert "https://example.com/media" in resp.text

    class DeniedLicense:
        def feature_allowed(self, feature):
            return False

    ms_runtime.license_manager = DeniedLicense()
    locked = TestClient(make_emby_app(ms_runtime))
    resp = locked.get("/web/index.html")
    assert resp.status_code == 200
    assert "已锁定" in resp.text
    # API 仍被授权门控
    assert locked.get("/System/Info/Public").status_code == 403


def test_virtual_folders_endpoints(emby):
    """下载整理工具 枚举媒体库用：VirtualFolders / SelectableMediaFolders。"""
    client, runtime, admin, viewer = emby
    token = _auth(client)["AccessToken"]
    resp = client.get("/Library/VirtualFolders", headers=_headers(token))
    assert resp.status_code == 200, resp.text
    folders = resp.json()
    assert folders and all(
        f.get("Name") and f.get("ItemId") and f.get("Locations")
        for f in folders)
    assert {f["CollectionType"] for f in folders} <= {"movies", "tvshows", ""}
    resp = client.get("/Library/SelectableMediaFolders",
                      headers=_headers(token))
    assert resp.status_code == 200, resp.text
    selectable = resp.json()
    assert [s["Id"] for s in selectable] == [f["ItemId"] for f in folders]
    # API Key 鉴权同样可用（下载整理工具 走 apikey）
    _kid, raw = runtime.db.ms_create_api_key("mp-test")
    resp = client.get("/Library/SelectableMediaFolders",
                      headers=_headers(raw))
    assert resp.status_code == 200, resp.text
    # 无鉴权拒绝
    assert client.get("/Library/VirtualFolders").status_code in (401, 403)


def test_users_query_and_items_counts(emby):
    """下载整理工具 同步用：Users/Query 与 Items/Counts。"""
    client, runtime, admin, viewer = emby
    token = _auth(client)["AccessToken"]
    resp = client.get("/Users/Query", headers=_headers(token))
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["TotalRecordCount"] == len(body["Items"]) >= 1
    assert body["Items"][0]["Name"]
    resp = client.get("/Items/Counts", headers=_headers(token))
    assert resp.status_code == 200, resp.text
    counts = resp.json()
    for key in ("MovieCount", "SeriesCount", "EpisodeCount", "ItemCount"):
        assert isinstance(counts[key], int), key
    assert counts["ItemCount"] >= (
        counts["MovieCount"] + counts["SeriesCount"]
        + counts["EpisodeCount"])
    # API Key 鉴权同样可用
    _kid, raw = runtime.db.ms_create_api_key("mp-counts")
    assert client.get("/Items/Counts",
                      headers=_headers(raw)).status_code == 200
    assert client.get("/Users/Query",
                      headers=_headers(raw)).status_code == 200

def test_episodes_people_and_duplicate_season_rows(emby, monkeypatch):
    """单集列表带演职员（继承剧集）；重复季行去重且空季可取单集。"""
    client, runtime, admin, _viewer = emby
    token = _auth(client)["AccessToken"]
    headers = _headers(token)
    db = runtime.db
    series_items, _ = db.ms_query_items(types=["series"], recursive=True)
    series = series_items[0]
    series_id = int(series["id"])
    seasons = [s for s in db.ms_children(series_id)
               if str(s.get("type")) == "season"]
    assert len(seasons) == 1
    season_id = int(seasons[0]["id"])

    # 剧集演职员（单集应继承）
    actor_id = db.ms_upsert_person(9001, "测试演员")
    db.ms_set_item_people(series_id, [
        {"person_id": actor_id, "role": "主角", "kind": "Actor",
         "sort_order": 0}])

    # 重复季行：同季号第二行，名下只有 E4
    dup_season_id = db.ms_upsert_item({
        "library_id": series["library_id"], "parent_id": series_id,
        "type": "season", "name": "Season 1", "sort_name": "Season 1",
        "season_no": 1, "path": "/dup/Season 1"})
    assert dup_season_id != season_id
    db.ms_upsert_item({
        "library_id": series["library_id"], "parent_id": dup_season_id,
        "type": "episode", "name": "第四集标题", "sort_name": "第四集标题",
        "season_no": 1, "episode_no": 4, "path": "/dup/S01E04.strm",
        "source_path": "/dup/S01E04.mkv"})

    # Fields=People：单集带继承的演职员，且批量取人物不逐集查询
    people_calls = []
    original = db.ms_get_item_people_batch

    def counting(item_ids):
        people_calls.append(sorted(int(i) for i in item_ids))
        return original(item_ids)

    monkeypatch.setattr(db, "ms_get_item_people_batch", counting)
    episodes = client.get(
        f"/Shows/{series_id}/Episodes?SeasonId={season_id}"
        f"&Fields=People&UserId={admin}", headers=headers).json()
    assert episodes["TotalRecordCount"] == 4  # 合并重复季行单集
    assert [e["IndexNumber"] for e in episodes["Items"]] == [1, 2, 3, 4]
    for ep in episodes["Items"]:
        assert [p["Name"] for p in ep["People"]] == ["测试演员"]
        assert ep["People"][0]["Role"] == "主角"
    assert people_calls == [[series_id]]  # 批量只查一次剧集演职员

    # Fields 缺省同样带 People；Fields 不含 People 时不带
    episodes = client.get(
        f"/Shows/{series_id}/Episodes?SeasonId={season_id}&UserId={admin}",
        headers=headers).json()
    assert episodes["Items"][0]["People"][0]["Name"] == "测试演员"
    episodes = client.get(
        f"/Shows/{series_id}/Episodes?SeasonId={season_id}"
        f"&Fields=Overview&UserId={admin}", headers=headers).json()
    assert episodes["Items"][0].get("People")  # Fields 不含 People 也恒带演员表

    # Seasons 去重：只返回一行且为单集较多的原季行
    seasons_resp = client.get(
        f"/Shows/{series_id}/Seasons?UserId={admin}",
        headers=headers).json()
    assert seasons_resp["TotalRecordCount"] == 1
    assert seasons_resp["Items"][0]["Id"] == str(season_id)

    # SeasonId 传重复季行同样合并返回全部单集
    episodes = client.get(
        f"/Shows/{series_id}/Episodes?SeasonId={dup_season_id}"
        f"&UserId={admin}", headers=headers).json()
    assert episodes["TotalRecordCount"] == 4
    assert [e["IndexNumber"] for e in episodes["Items"]] == [1, 2, 3, 4]

    # Items ParentId=重复季行合并返回；ParentId=剧集季行去重
    items = client.get(
        f"/Users/{admin}/Items?ParentId={dup_season_id}",
        headers=headers).json()
    assert items["TotalRecordCount"] == 4
    assert [i["IndexNumber"] for i in items["Items"]] == [1, 2, 3, 4]
    items = client.get(
        f"/Users/{admin}/Items?ParentId={series_id}",
        headers=headers).json()
    season_items = [i for i in items["Items"] if i["Type"] == "Season"]
    assert [i["Id"] for i in season_items] == [str(season_id)]

    # SeasonId 指向不存在的季：保持现状返回空
    episodes = client.get(
        f"/Shows/{series_id}/Episodes?SeasonId=99999&UserId={admin}",
        headers=headers).json()
    assert episodes["TotalRecordCount"] == 0
